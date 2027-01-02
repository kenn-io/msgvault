package store

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store/rawmessage"
)

// IMAPMembershipObservation records one observed mailbox UID and its message identity.
type IMAPMembershipObservation struct {
	Mailbox                  string
	UIDValidity              uint32
	UID                      uint32
	SourceMessageID          string
	CanonicalSourceMessageID string
	RFC822MessageID          string
	RawSHA256                [32]byte
	RawSize                  int64
	Flags                    []string
	// ArchivedMessageID is the internal ID of the message a flag-only
	// observation's stored membership points at, or that sync matched a copy
	// with. It takes precedence over
	// CanonicalSourceMessageID, which relocation can move to another copy
	// within the same run. Zero means unknown.
	ArchivedMessageID int64
}

// IMAPMailboxDelta is the durable state change collected for one mailbox.
type IMAPMailboxDelta struct {
	Mailbox      string
	Trash        bool
	State        IMAPFolderState
	Memberships  []IMAPMembershipObservation
	VanishedUIDs []uint32
	KnownUIDs    []uint32 // complete resulting UID set; read by scoped applies
	Reset        bool
}

type normalizedIMAPMailboxDelta struct {
	delta       IMAPMailboxDelta
	mailbox     string
	uidValidity uint32
}

// GetIMAPKnownUIDs returns the saved UIDs for each mailbox in a source.
func (s *Store) GetIMAPKnownUIDs(ctx context.Context, sourceID int64) (map[string][]uint32, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT state.mailbox, membership.uid
		FROM imap_folder_state state
		LEFT JOIN imap_message_memberships membership
		  ON membership.source_id = state.source_id
		 AND membership.mailbox = state.mailbox
		 AND membership.uidvalidity = state.uidvalidity
		WHERE state.source_id = ?
		ORDER BY state.mailbox, membership.uid
	`, sourceID)
	if err != nil {
		return nil, fmt.Errorf("query known IMAP UIDs for source %d: %w", sourceID, err)
	}
	defer func() { _ = rows.Close() }()

	known := make(map[string][]uint32)
	for rows.Next() {
		var mailbox string
		var uid sql.Null[uint32]
		if err := rows.Scan(&mailbox, &uid); err != nil {
			return nil, fmt.Errorf("scan known IMAP UID: %w", err)
		}
		if _, ok := known[mailbox]; !ok {
			known[mailbox] = make([]uint32, 0)
		}
		if uid.Valid {
			known[mailbox] = append(known[mailbox], uid.V)
		}
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate known IMAP UIDs: %w", err)
	}
	return known, nil
}

// aliasUIDChunkSize bounds one alias query's bound parameters, well under
// SQLite's per-statement limit.
const aliasUIDChunkSize = 900

// GetIMAPSourceMessageAliases returns the canonical archived source identity
// for the named mailbox UIDs that are in the current saved epoch. Callers ask
// for the UIDs one run actually fetches: resolving the whole source instead
// reads every stored membership to use a handful of them.
func (s *Store) GetIMAPSourceMessageAliases(
	ctx context.Context, sourceID int64, mailbox string, uids []uint32,
) (map[string]string, error) {
	aliases := make(map[string]string, len(uids))
	for chunk := range slices.Chunk(uids, aliasUIDChunkSize) {
		if err := s.readIMAPMessageAliases(ctx, sourceID, mailbox, chunk, aliases); err != nil {
			return nil, err
		}
	}
	return aliases, nil
}

// readIMAPMessageAliases adds one chunk of UIDs to aliases. It is a separate
// function so each chunk closes its rows before the next query runs.
func (s *Store) readIMAPMessageAliases(
	ctx context.Context,
	sourceID int64,
	mailbox string,
	uids []uint32,
	aliases map[string]string,
) error {
	if len(uids) == 0 {
		return nil
	}
	args := make([]any, 0, len(uids)+2)
	args = append(args, sourceID, mailbox)
	for _, uid := range uids {
		args = append(args, uid)
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT membership.uid, messages.source_message_id
		FROM imap_message_memberships membership
		JOIN imap_folder_state state
		  ON state.source_id = membership.source_id
		 AND state.mailbox = membership.mailbox
		 AND state.uidvalidity = membership.uidvalidity
		JOIN messages ON messages.id = membership.message_id
		WHERE membership.source_id = ? AND membership.mailbox = ?
		  AND messages.source_message_id IS NOT NULL
		  AND membership.uid IN (?`+strings.Repeat(",?", len(uids)-1)+`)
	`, args...)
	if err != nil {
		return fmt.Errorf("query IMAP source message aliases: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var canonicalSourceMessageID string
		var uid uint32
		if err := rows.Scan(&uid, &canonicalSourceMessageID); err != nil {
			return fmt.Errorf("scan IMAP source message alias: %w", err)
		}
		aliases[fmt.Sprintf("%s|%d", mailbox, uid)] = canonicalSourceMessageID
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate IMAP source message aliases: %w", err)
	}
	return nil
}

// IMAPStoredMembership is the archived state of one mailbox UID.
type IMAPStoredMembership struct {
	// MessageID is the internal ID of the archived message the membership
	// points at.
	MessageID int64
	// SourceMessageID is the source message ID of the archived message the
	// membership points at.
	SourceMessageID string
	// Flags are the saved flags. Nil means the saved JSON did not decode, so
	// the row cannot be compared and should be rewritten.
	Flags []string
}

// GetIMAPStoredMemberships returns the archived membership of each requested
// UID in one mailbox epoch. A listing on a server without mod-sequences
// compares these flags with the server's to find flag changes that UIDNEXT
// cannot reveal. UIDs without a membership row, or whose message has no source
// message ID, are absent from the result.
func (s *Store) GetIMAPStoredMemberships(
	ctx context.Context,
	sourceID int64,
	mailbox string,
	uidValidity uint32,
	uids []uint32,
) (map[uint32]IMAPStoredMembership, error) {
	memberships := make(map[uint32]IMAPStoredMembership, len(uids))
	for chunk := range slices.Chunk(uids, aliasUIDChunkSize) {
		if err := s.readIMAPStoredMemberships(
			ctx, sourceID, mailbox, uidValidity, chunk, memberships,
		); err != nil {
			return nil, err
		}
	}
	return memberships, nil
}

// readIMAPStoredMemberships adds one chunk of UIDs to memberships. It is a
// separate function so each chunk closes its rows before the next query runs.
func (s *Store) readIMAPStoredMemberships(
	ctx context.Context,
	sourceID int64,
	mailbox string,
	uidValidity uint32,
	uids []uint32,
	memberships map[uint32]IMAPStoredMembership,
) error {
	if len(uids) == 0 {
		return nil
	}
	args := make([]any, 0, len(uids)+3)
	args = append(args, sourceID, mailbox, uidValidity)
	for _, uid := range uids {
		args = append(args, uid)
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT membership.uid, membership.message_id, messages.source_message_id, membership.flags
		FROM imap_message_memberships membership
		JOIN messages ON messages.id = membership.message_id
		WHERE membership.source_id = ? AND membership.mailbox = ?
		  AND membership.uidvalidity = ?
		  AND messages.source_message_id IS NOT NULL
		  AND membership.uid IN (?`+strings.Repeat(",?", len(uids)-1)+`)
	`, args...)
	if err != nil {
		return fmt.Errorf("query IMAP stored memberships: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var (
			uid        uint32
			membership IMAPStoredMembership
			flagsJSON  sql.NullString
		)
		if err := rows.Scan(&uid, &membership.MessageID, &membership.SourceMessageID, &flagsJSON); err != nil {
			return fmt.Errorf("scan IMAP stored membership: %w", err)
		}
		// Decode rather than compare text: SQLite returns the JSON we wrote,
		// PostgreSQL reformats it. An empty or NULL value is no flags, as in
		// loadIMAPMailboxMemberships.
		membership.Flags = []string{}
		if flagsJSON.Valid && flagsJSON.String != "" {
			if err := json.Unmarshal([]byte(flagsJSON.String), &membership.Flags); err != nil {
				membership.Flags = nil
			}
		}
		memberships[uid] = membership
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate IMAP stored memberships: %w", err)
	}
	return nil
}

// ApplyIMAPMailboxDeltas atomically replaces the source's authoritative IMAP
// mailbox topology, memberships, labels, tombstones, and cursors. Callers must
// pass one delta for every current mailbox; a non-nil empty slice means the
// authoritative current topology is empty and retires every saved mailbox.
// An observed live source-key holder survives a generation change unless
// independent identity evidence resolves the observation to another message.
func (s *Store) ApplyIMAPMailboxDeltas(sourceID int64, deltas []IMAPMailboxDelta) error {
	return s.applyIMAPMailboxDeltas(context.Background(), sourceID, 0, deltas, true)
}

// ApplyIMAPMailboxDeltasForSyncContext applies an authoritative topology only
// if syncRunID is still the latest generation for sourceID and is completed. The
// generation check and topology replacement share one transaction and source
// lock, so a newer StartSync cannot interleave between them.
func (s *Store) ApplyIMAPMailboxDeltasForSyncContext(
	ctx context.Context,
	sourceID int64,
	syncRunID int64,
	deltas []IMAPMailboxDelta,
) error {
	if syncRunID <= 0 {
		return fmt.Errorf("apply IMAP mailbox deltas: invalid sync generation %d", syncRunID)
	}
	return s.applyIMAPMailboxDeltas(ctx, sourceID, syncRunID, deltas, true)
}

// ApplyIMAPScannedMailboxDeltasForSyncContext reconciles only the mailboxes
// named by deltas. Other mailboxes retain their saved topology.
// Callers must supply complete observations and KnownUIDs for each scanned
// mailbox and the latest source generation, whose status must be completed.
func (s *Store) ApplyIMAPScannedMailboxDeltasForSyncContext(
	ctx context.Context,
	sourceID int64,
	syncRunID int64,
	deltas []IMAPMailboxDelta,
) error {
	if syncRunID <= 0 {
		return errors.New("apply scanned IMAP mailbox deltas: sync run ID is required")
	}
	return s.applyIMAPMailboxDeltas(ctx, sourceID, syncRunID, deltas, false)
}

func (s *Store) applyIMAPMailboxDeltas(
	ctx context.Context,
	sourceID int64,
	syncRunID int64,
	deltas []IMAPMailboxDelta,
	fullTopology bool,
) error {
	if deltas == nil {
		return errors.New("apply IMAP mailbox deltas: nil authoritative topology")
	}
	return s.withAttributionTxContext(ctx, attributionLock{Sources: []int64{sourceID}}, func(tx *loggedTx) error {
		if syncRunID > 0 {
			if err := s.validateCurrentSyncGeneration(
				ctx, tx, sourceID, syncRunID, SyncStatusCompleted,
			); err != nil {
				return err
			}
		}
		normalizedDeltas, err := normalizeIMAPMailboxDeltas(deltas)
		if err != nil {
			return err
		}
		resolver := imapMembershipResolver{ctx: ctx, tx: tx, sourceID: sourceID, sqlite: !s.IsPostgreSQL()}
		if err := resolver.primeIdentities(ctx, normalizedDeltas); err != nil {
			return err
		}
		generations, err := imapMembershipGenerations(ctx, tx, sourceID)
		if err != nil {
			return err
		}
		affected := make(map[int64]struct{})
		if err := resolver.retireObsoleteKeys(ctx, normalizedDeltas, generations, fullTopology, affected); err != nil {
			return err
		}

		if fullTopology {
			scopedPending, err := hasIMAPScopedApplyPending(ctx, tx, sourceID)
			if err != nil {
				return err
			}
			if scopedPending {
				// A previous scoped sync may have kept labels without memberships.
				// A full scan can resolve those labels even when memberships are unchanged.
				// Labels without provider IDs include archived labels, not live mailboxes.
				if err := captureIMAPScopedReconcileMessageIDs(ctx, tx, sourceID, affected); err != nil {
					return err
				}
				if _, err := tx.ExecContext(ctx, `
					DELETE FROM sync_checkpoints
					WHERE source_id = ? AND checkpoint_type = 'imap_scoped_apply_pending'
				`, sourceID); err != nil {
					return fmt.Errorf("clear IMAP scoped apply checkpoint: %w", err)
				}
			}
			if err := s.captureUntrackedIMAPMessageIDs(ctx, tx, sourceID, len(generations) != 0, affected); err != nil {
				return err
			}
			currentMailboxes := make(map[string]struct{}, len(normalizedDeltas))
			for _, normalized := range normalizedDeltas {
				currentMailboxes[normalized.mailbox] = struct{}{}
			}
			if err := retireAbsentIMAPMailboxes(
				ctx, tx, sourceID, currentMailboxes, generations, affected,
			); err != nil {
				return err
			}
		} else {
			if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
				INSERT INTO sync_checkpoints (source_id, checkpoint_type, checkpoint_value, updated_at)
				VALUES (?, 'imap_scoped_apply_pending', '1', %s)
				ON CONFLICT(source_id, checkpoint_type) DO UPDATE SET
					checkpoint_value = excluded.checkpoint_value,
					updated_at = %s
			`, s.dialect.Now(), s.dialect.Now()), sourceID); err != nil {
				return fmt.Errorf("save IMAP scoped apply checkpoint: %w", err)
			}
		}
		for _, normalized := range normalizedDeltas {
			delta := normalized.delta
			// A Reset delta is authoritative for the whole mailbox, but almost
			// every row it republishes is identical to the saved one. Read the
			// saved rows once and diff against them, so only real changes are
			// written and only their messages have labels rebuilt below.
			var stored map[imapMembershipUID]storedIMAPMembership
			if delta.Reset {
				loaded, err := loadIMAPMailboxMemberships(ctx, tx, sourceID, normalized.mailbox)
				if err != nil {
					return fmt.Errorf("load memberships for mailbox %q: %w", normalized.mailbox, err)
				}
				stored = loaded
				observed := make(map[imapMembershipUID]struct{}, len(delta.Memberships))
				for _, observation := range delta.Memberships {
					observed[imapMembershipUID{
						uidValidity: normalized.uidValidity, uid: observation.UID,
					}] = struct{}{}
				}
				// Whatever the reset does not republish is gone from the mailbox.
				// This runs before any insert, as the wholesale delete did.
				if err := deleteUnobservedIMAPMemberships(
					ctx,
					tx, sourceID, normalized.mailbox, stored, observed, affected,
				); err != nil {
					return err
				}
			}

			for _, uid := range delta.VanishedUIDs {
				if err := captureIMAPMembershipMessageIDs(
					ctx,
					tx, affected,
					`SELECT message_id FROM imap_message_memberships
					 WHERE source_id = ? AND mailbox = ? AND uidvalidity = ? AND uid = ?`,
					sourceID, normalized.mailbox, normalized.uidValidity, uid,
				); err != nil {
					return fmt.Errorf("capture vanished UID %d in mailbox %q: %w", uid, normalized.mailbox, err)
				}
				if _, err := tx.ExecContext(ctx, `
					DELETE FROM imap_message_memberships
					WHERE source_id = ? AND mailbox = ? AND uidvalidity = ? AND uid = ?
				`, sourceID, normalized.mailbox, normalized.uidValidity, uid); err != nil {
					return fmt.Errorf("remove vanished UID %d in mailbox %q: %w", uid, normalized.mailbox, err)
				}
				delete(stored, imapMembershipUID{uidValidity: normalized.uidValidity, uid: uid})
			}

			for _, observation := range delta.Memberships {
				observation.Mailbox = normalized.mailbox
				observation.UIDValidity = normalized.uidValidity
				messageID, err := resolver.resolve(ctx, observation)
				if err != nil {
					return err
				}
				flags := observation.Flags
				if flags == nil {
					flags = []string{}
				}
				if delta.Reset {
					key := imapMembershipUID{
						uidValidity: observation.UIDValidity, uid: observation.UID,
					}
					prior, saved := stored[key]
					delete(stored, key)
					// Servers may return the same flags in a different order.
					if saved && prior.flagsDecoded &&
						prior.messageID == messageID &&
						slices.Equal(slices.Sorted(slices.Values(prior.flags)), slices.Sorted(slices.Values(flags))) {
						// Identical membership: writing it would only move updated_at.
						continue
					}
				}
				if observation.SourceMessageID != "" {
					if err := captureIMAPMembershipMessageIDs(
						ctx,
						tx, affected,
						`SELECT id FROM messages WHERE source_id = ? AND source_message_id = ?`,
						sourceID, observation.SourceMessageID,
					); err != nil {
						return fmt.Errorf("capture observed IMAP message: %w", err)
					}
				}
				affected[messageID] = struct{}{}
				if err := captureIMAPMembershipMessageIDs(
					ctx,
					tx, affected,
					`SELECT message_id FROM imap_message_memberships
					 WHERE source_id = ? AND mailbox = ? AND uidvalidity = ? AND uid = ?`,
					sourceID, observation.Mailbox, observation.UIDValidity, observation.UID,
				); err != nil {
					return fmt.Errorf("capture replaced IMAP membership: %w", err)
				}

				flagsJSON, err := json.Marshal(flags, json.Deterministic(true))
				if err != nil {
					return fmt.Errorf("marshal IMAP flags: %w", err)
				}
				if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
					INSERT INTO imap_message_memberships
						(source_id, mailbox, uidvalidity, uid, message_id, flags, updated_at)
					VALUES (?, ?, ?, ?, ?, %s, %s)
					ON CONFLICT(source_id, mailbox, uidvalidity, uid) DO UPDATE SET
						message_id = excluded.message_id,
						flags = excluded.flags,
						updated_at = %s
				`, s.dialect.JSONBindExpr(), s.dialect.Now(), s.dialect.Now()),
					sourceID, observation.Mailbox, observation.UIDValidity,
					observation.UID, messageID, string(flagsJSON),
				); err != nil {
					return fmt.Errorf("upsert IMAP membership for mailbox %q UID %d: %w",
						observation.Mailbox, observation.UID, err)
				}
			}
		}

		if !fullTopology {
			for _, delta := range normalizedDeltas {
				if err := captureIMAPMembershipMessageIDs(ctx, tx, affected, `
					SELECT ml.message_id FROM message_labels ml
					JOIN labels l ON l.id = ml.label_id
					WHERE l.source_id = ? AND l.source_label_id = ?
					AND NOT EXISTS (
						SELECT 1 FROM imap_message_memberships m
						WHERE m.source_id = l.source_id AND m.mailbox = l.source_label_id
						AND m.message_id = ml.message_id
					) AND NOT EXISTS (
						SELECT 1 FROM source_merge_archive_only_messages marker
						WHERE marker.message_id = ml.message_id
					)
				`, sourceID, delta.mailbox); err != nil {
					return fmt.Errorf("capture untracked labels for IMAP mailbox %q: %w", delta.mailbox, err)
				}
				if err := captureIMAPMembershipMessageIDs(ctx, tx, affected, `
					SELECT m.message_id FROM imap_message_memberships m
					WHERE m.source_id = ? AND m.mailbox = ? AND NOT EXISTS (
						SELECT 1 FROM message_labels ml JOIN labels l ON l.id = ml.label_id
						WHERE ml.message_id = m.message_id AND l.source_id = m.source_id
						AND l.source_label_id = m.mailbox
					)
				`, sourceID, delta.mailbox); err != nil {
					return fmt.Errorf("capture missing labels for IMAP mailbox %q: %w", delta.mailbox, err)
				}
			}
		}
		scanned := make(map[string]struct{}, len(normalizedDeltas))
		var liveArgs, trashArgs []any
		for _, delta := range normalizedDeltas {
			scanned[delta.mailbox] = struct{}{}
			if delta.delta.Trash {
				trashArgs = append(trashArgs, delta.mailbox)
			} else {
				liveArgs = append(liveArgs, delta.mailbox)
			}
		}
		// A marked message counts as restored only when this apply saw it in
		// a mailbox outside Trash and in no Trash mailbox it scanned. A scoped
		// apply cannot see the mailboxes it skips, so their saved memberships
		// and labels never clear a mark.
		restoredCondition := `1=0`
		restoredArgs := []any{}
		if len(liveArgs) > 0 {
			restoredCondition = `EXISTS (
				SELECT 1 FROM imap_message_memberships live
				WHERE live.source_id = messages.source_id AND live.message_id = messages.id
				AND live.mailbox IN (?` + strings.Repeat(",?", len(liveArgs)-1) + `))`
			restoredArgs = append(restoredArgs, liveArgs...)
			if len(trashArgs) > 0 {
				restoredCondition += ` AND NOT EXISTS (
					SELECT 1 FROM imap_message_memberships trash
					WHERE trash.source_id = messages.source_id AND trash.message_id = messages.id
					AND trash.mailbox IN (?` + strings.Repeat(",?", len(trashArgs)-1) + `))`
				restoredArgs = append(restoredArgs, trashArgs...)
			}
			// Mailbox roles can change without a membership delta. Recheck
			// marked messages that now meet the restore condition.
			if err := captureIMAPMembershipMessageIDs(ctx, tx, affected, `
				SELECT messages.id FROM messages
				WHERE messages.source_id = ? AND messages.deleted_from_source_at IS NOT NULL
				AND `+restoredCondition,
				append([]any{sourceID}, restoredArgs...)...); err != nil {
				return fmt.Errorf("capture IMAP messages outside Trash: %w", err)
			}
		}
		for _, messageID := range sortedIMAPMessageIDs(affected) {
			mailboxes, err := s.imapMembershipMailboxes(ctx, tx, sourceID, messageID)
			if err != nil {
				return err
			}
			labelIDs := make([]int64, 0, len(mailboxes))
			hasFolder := len(mailboxes) > 0
			rows, err := tx.QueryContext(ctx, `
				SELECT l.id, l.source_id, l.source_label_id
				FROM message_labels ml JOIN labels l ON l.id = ml.label_id
				WHERE ml.message_id = ?
			`, messageID)
			if err != nil {
				return fmt.Errorf("query labels for IMAP message %d: %w", messageID, err)
			}
			for rows.Next() {
				var id int64
				var labelSource sql.NullInt64
				var mailbox sql.NullString
				if err := rows.Scan(&id, &labelSource, &mailbox); err != nil {
					_ = rows.Close()
					return fmt.Errorf("scan labels for IMAP message %d: %w", messageID, err)
				}
				if labelSource.Valid && labelSource.Int64 == sourceID && mailbox.Valid {
					if _, ok := scanned[mailbox.String]; fullTopology || ok {
						continue
					}
					hasFolder = true
				}
				labelIDs = append(labelIDs, id)
			}
			if err := rows.Err(); err != nil {
				_ = rows.Close()
				return fmt.Errorf("iterate labels for IMAP message %d: %w", messageID, err)
			}
			if err := rows.Close(); err != nil {
				return fmt.Errorf("close labels for IMAP message %d: %w", messageID, err)
			}
			for _, mailbox := range mailboxes {
				if _, ok := scanned[mailbox]; !fullTopology && !ok {
					continue
				}
				labelID, err := ensureIMAPMailboxLabel(ctx, tx, sourceID, mailbox)
				if err != nil {
					return err
				}
				labelIDs = append(labelIDs, labelID)
			}
			changed, err := s.reconcileMessageLabelsTxContext(ctx, tx, messageID, labelIDs, true)
			if err != nil {
				return fmt.Errorf("replace labels for IMAP message %d: %w", messageID, err)
			}
			if !changed {
				if err := s.refreshAccountAttributionIfOutboundChangedTx(ctx, tx, messageID, func() error { return nil }); err != nil {
					return fmt.Errorf("refresh attribution for IMAP message %d: %w", messageID, err)
				}
			}
			if !hasFolder {
				if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
					UPDATE messages SET deleted_from_source_at = %s
					WHERE id = ? AND source_id = ? AND deleted_from_source_at IS NULL
				`, s.dialect.Now()), messageID, sourceID); err != nil {
					return fmt.Errorf("tombstone IMAP message %d: %w", messageID, err)
				}
			} else if err := s.clearMessageDeletedFromSourceTx(ctx, tx,
				`id = ? AND source_id = ? AND `+restoredCondition,
				append([]any{messageID, sourceID}, restoredArgs...)...); err != nil {
				return fmt.Errorf("clear IMAP tombstone for message %d: %w", messageID, err)
			}
		}

		for _, normalized := range normalizedDeltas {
			delta := normalized.delta
			if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
				INSERT INTO imap_folder_state
					(source_id, mailbox, uidvalidity, uidnext, highest_modseq, updated_at)
				VALUES (?, ?, ?, ?, ?, %s)
				ON CONFLICT(source_id, mailbox) DO UPDATE SET
					uidvalidity = excluded.uidvalidity,
					uidnext = excluded.uidnext,
					highest_modseq = excluded.highest_modseq,
					updated_at = %s
			`, s.dialect.Now(), s.dialect.Now()),
				sourceID, normalized.mailbox, normalized.uidValidity, delta.State.UIDNext,
				strconv.FormatUint(delta.State.HighestModSeq, 10),
			); err != nil {
				return fmt.Errorf("upsert IMAP folder state for %q: %w", normalized.mailbox, err)
			}
		}
		return nil
	})
}

// imapMembershipUID identifies one saved membership row within a mailbox.
type imapMembershipUID struct {
	uidValidity uint32
	uid         uint32
}

type storedIMAPMembership struct {
	messageID int64
	flags     []string
	// flagsDecoded is false when the saved flags JSON did not parse. Such a row
	// cannot be compared, so it is always rewritten.
	flagsDecoded bool
}

// loadIMAPMailboxMemberships reads every saved membership of one mailbox so a
// Reset delta can diff against it. Flags are decoded rather than compared as
// stored text: SQLite returns the JSON we wrote, PostgreSQL reformats it.
func loadIMAPMailboxMemberships(
	ctx context.Context,
	tx *loggedTx, sourceID int64, mailbox string,
) (map[imapMembershipUID]storedIMAPMembership, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT uidvalidity, uid, message_id, flags
		FROM imap_message_memberships
		WHERE source_id = ? AND mailbox = ?
	`, sourceID, mailbox)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	stored := make(map[imapMembershipUID]storedIMAPMembership)
	for rows.Next() {
		var (
			key       imapMembershipUID
			messageID int64
			flagsJSON sql.NullString
		)
		if err := rows.Scan(&key.uidValidity, &key.uid, &messageID, &flagsJSON); err != nil {
			return nil, err
		}
		saved := storedIMAPMembership{messageID: messageID, flags: []string{}, flagsDecoded: true}
		if flagsJSON.Valid && flagsJSON.String != "" {
			if err := json.Unmarshal([]byte(flagsJSON.String), &saved.flags); err != nil {
				saved.flags, saved.flagsDecoded = nil, false
			}
		}
		stored[key] = saved
	}
	return stored, rows.Err()
}

// deleteUnobservedIMAPMemberships removes the saved rows of a mailbox that a
// Reset delta does not republish, drops them from stored, and marks their
// messages for label reconciliation.
func deleteUnobservedIMAPMemberships(
	ctx context.Context,
	tx *loggedTx,
	sourceID int64,
	mailbox string,
	stored map[imapMembershipUID]storedIMAPMembership,
	observed map[imapMembershipUID]struct{},
	affected map[int64]struct{},
) error {
	keys := make([]imapMembershipUID, 0, len(stored))
	for key, prior := range stored {
		if _, kept := observed[key]; kept {
			continue
		}
		keys = append(keys, key)
		affected[prior.messageID] = struct{}{}
		delete(stored, key)
	}
	if len(keys) == 0 {
		return nil
	}
	if len(stored) == 0 {
		// Nothing survived: an emptied mailbox, or a new UIDVALIDITY epoch.
		// One statement instead of one per row.
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM imap_message_memberships
			WHERE source_id = ? AND mailbox = ?
		`, sourceID, mailbox); err != nil {
			return fmt.Errorf("reset IMAP memberships for mailbox %q: %w", mailbox, err)
		}
		return nil
	}
	slices.SortFunc(keys, func(a, b imapMembershipUID) int {
		if a.uidValidity != b.uidValidity {
			return cmp.Compare(a.uidValidity, b.uidValidity)
		}
		return cmp.Compare(a.uid, b.uid)
	})
	for _, key := range keys {
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM imap_message_memberships
			WHERE source_id = ? AND mailbox = ? AND uidvalidity = ? AND uid = ?
		`, sourceID, mailbox, key.uidValidity, key.uid); err != nil {
			return fmt.Errorf("remove absent UID %d in mailbox %q: %w", key.uid, mailbox, err)
		}
	}
	return nil
}

const untrackedIMAPMessagePredicates = `
		  AND messages.deleted_from_source_at IS NULL
		  AND NOT EXISTS (
			SELECT 1 FROM source_merge_archive_only_messages marker
			WHERE marker.message_id = messages.id
		  )
		  AND NOT EXISTS (
			SELECT 1 FROM imap_message_memberships membership
			WHERE membership.source_id = messages.source_id
			  AND membership.message_id = messages.id
		  )
	`

func untrackedIMAPMessagesQuery(sqlite, incremental bool) string {
	index, changed := "", ""
	if incremental {
		changed = " AND messages.content_changed_at >= ?"
		if sqlite {
			index = " INDEXED BY idx_messages_source_content_changed"
		}
	}
	return `
		SELECT messages.id
		FROM messages` + index + `
		WHERE messages.source_id = ?` + changed + untrackedIMAPMessagePredicates
}

func (s *Store) captureUntrackedIMAPMessageIDs(
	ctx context.Context, tx *loggedTx, sourceID int64, hasMembership bool, affected map[int64]struct{},
) error {
	var checkpoint string
	err := tx.QueryRowContext(ctx, `SELECT checkpoint_value FROM sync_checkpoints
		WHERE source_id = ? AND checkpoint_type = 'imap_untracked_complete_through'`, sourceID).Scan(&checkpoint)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read IMAP capture checkpoint: %w", err)
	}
	incremental := err == nil
	args := []any{sourceID}
	if incremental {
		previous, err := time.Parse(time.RFC3339Nano, checkpoint)
		if err != nil {
			return fmt.Errorf("parse IMAP capture checkpoint: %w", err)
		}
		args = append(args, s.dialect.TimestampParam(previous))
	}
	sqlite := !s.IsPostgreSQL()
	boundSQL, redactedSQL := pgContentCommitBoundSQL, pgRedactedMessageWritersSQL
	if sqlite {
		boundSQL, redactedSQL = s.dialect.ContentChangedNow(), "0"
	}
	var bound sqliteutil.RequiredTimestamp
	var redacted int
	if err := tx.QueryRowContext(ctx, "SELECT "+boundSQL+", "+redactedSQL).Scan(&bound, &redacted); err != nil {
		return fmt.Errorf("read IMAP capture bound: %w", err)
	}
	// Save the bound before reading candidates. PostgreSQL writers can commit
	// during capture; the bound keeps their stamps in the next apply's window.
	// Both the checkpoint and reconciliation roll back if apply fails.
	// A redacted PostgreSQL writer leaves the old checkpoint in place so its
	// uncommitted stamp remains in the next apply's capture window.
	if redacted == 0 {
		if _, err := tx.ExecContext(ctx, `INSERT INTO sync_checkpoints (source_id, checkpoint_type, checkpoint_value)
		VALUES (?, 'imap_untracked_complete_through', ?)
		ON CONFLICT(source_id, checkpoint_type) DO UPDATE SET
			checkpoint_value = excluded.checkpoint_value, updated_at = CURRENT_TIMESTAMP`, sourceID, bound.Time.UTC().Format(time.RFC3339Nano)); err != nil {
			return fmt.Errorf("save IMAP capture checkpoint: %w", err)
		}
	}
	// Imports and cleared tombstones move content_changed_at. After the first
	// full capture, only those changed rows can have become live and untracked.
	useSourceContentChangedIndex := false
	if sqlite && incremental {
		var err error
		useSourceContentChangedIndex, err = s.sqliteIndexExists(ctx, tx, "idx_messages_source_content_changed")
		if err != nil {
			return fmt.Errorf("check source content_changed_at index: %w", err)
		}
	}
	if err := captureIMAPMembershipMessageIDs(ctx, tx, affected,
		untrackedIMAPMessagesQuery(useSourceContentChangedIndex, incremental), args...); err != nil {
		return fmt.Errorf("capture live messages without IMAP membership: %w", err)
	}

	if hasMembership || incremental {
		return nil
	}

	// The membership table is introduced after messages and mailbox labels may
	// already exist. Live rows were captured above; on the first authoritative
	// baseline also include tombstoned rows that still carry legacy labels. The
	// checkpoint records that this baseline has completed.
	if err := captureIMAPMembershipMessageIDs(
		ctx,
		tx, affected, `
			SELECT messages.id
			FROM message_labels
			JOIN messages ON messages.id = message_labels.message_id
			WHERE messages.source_id = ?
			  AND messages.deleted_from_source_at IS NOT NULL
			  AND NOT EXISTS (
				SELECT 1 FROM source_merge_archive_only_messages marker
				WHERE marker.message_id = messages.id
			  )
		`, sourceID,
	); err != nil {
		return fmt.Errorf("capture initial IMAP baseline messages: %w", err)
	}
	return nil
}

// Seek each column separately so SQLite skips all UIDs of the previous epoch.
func imapMembershipGenerationSeekQuery() string {
	return `SELECT mailbox, uidvalidity FROM imap_message_memberships
		WHERE source_id = ? AND mailbox = ? AND uidvalidity > ?
		ORDER BY uidvalidity LIMIT 1`
}

func imapMembershipMailboxSeekQuery() string {
	return `SELECT mailbox, uidvalidity FROM imap_message_memberships
		WHERE source_id = ? AND mailbox > ?
		ORDER BY mailbox, uidvalidity LIMIT 1`
}

func imapMembershipGenerations(ctx context.Context, tx *loggedTx, sourceID int64) ([]imapMembershipUIDGeneration, error) {
	var generations []imapMembershipUIDGeneration
	var generation imapMembershipUIDGeneration
	err := tx.QueryRowContext(ctx, `SELECT mailbox, uidvalidity FROM imap_message_memberships
		WHERE source_id = ? ORDER BY mailbox, uidvalidity LIMIT 1`, sourceID).
		Scan(&generation.mailbox, &generation.uidValidity)
	for err == nil {
		generations = append(generations, generation)
		mailbox := generation.mailbox
		err = tx.QueryRowContext(ctx, imapMembershipGenerationSeekQuery(), sourceID, mailbox, generation.uidValidity).
			Scan(&generation.mailbox, &generation.uidValidity)
		if errors.Is(err, sql.ErrNoRows) {
			err = tx.QueryRowContext(ctx, imapMembershipMailboxSeekQuery(), sourceID, mailbox).
				Scan(&generation.mailbox, &generation.uidValidity)
		}
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, fmt.Errorf("read IMAP membership generations: %w", err)
	}
	return generations, nil
}

type imapMembershipUIDGeneration struct {
	mailbox     string
	uidValidity uint32
}

func retireAbsentIMAPMailboxes(
	ctx context.Context,
	tx *loggedTx,
	sourceID int64,
	current map[string]struct{},
	generations []imapMembershipUIDGeneration,
	affected map[int64]struct{},
) error {
	rows, err := tx.QueryContext(ctx, `
		SELECT mailbox FROM imap_folder_state WHERE source_id = ?
		ORDER BY mailbox
	`, sourceID)
	if err != nil {
		return fmt.Errorf("query prior IMAP mailbox topology: %w", err)
	}
	retired := make(map[string]struct{})
	for rows.Next() {
		var mailbox string
		if err := rows.Scan(&mailbox); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan prior IMAP mailbox topology: %w", err)
		}
		if _, ok := current[mailbox]; !ok {
			retired[mailbox] = struct{}{}
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate prior IMAP mailbox topology: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close prior IMAP mailbox topology: %w", err)
	}

	for _, generation := range generations {
		if _, ok := current[generation.mailbox]; !ok {
			retired[generation.mailbox] = struct{}{}
		}
	}

	for mailbox := range retired {
		if err := captureIMAPMembershipMessageIDs(
			ctx,
			tx, affected,
			`SELECT message_id FROM imap_message_memberships WHERE source_id = ? AND mailbox = ?`,
			sourceID, mailbox,
		); err != nil {
			return fmt.Errorf("capture retired memberships for mailbox %q: %w", mailbox, err)
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM imap_message_memberships
			WHERE source_id = ? AND mailbox = ?
		`, sourceID, mailbox); err != nil {
			return fmt.Errorf("retire IMAP memberships for mailbox %q: %w", mailbox, err)
		}
		if _, err := tx.ExecContext(ctx, `
			DELETE FROM imap_folder_state
			WHERE source_id = ? AND mailbox = ?
		`, sourceID, mailbox); err != nil {
			return fmt.Errorf("retire IMAP folder state for mailbox %q: %w", mailbox, err)
		}
	}
	return nil
}

func normalizeIMAPMailboxDeltas(deltas []IMAPMailboxDelta) ([]normalizedIMAPMailboxDelta, error) {
	normalized := make([]normalizedIMAPMailboxDelta, 0, len(deltas))
	for i, delta := range deltas {
		mailbox := delta.Mailbox
		var err error
		mailbox, err = mergeIMAPMailbox(mailbox, delta.State.Mailbox)
		if err != nil {
			return nil, fmt.Errorf("normalize IMAP delta %d: %w", i, err)
		}

		uidValidity := delta.State.UIDValidity
		for _, observation := range delta.Memberships {
			mailbox, err = mergeIMAPMailbox(mailbox, observation.Mailbox)
			if err != nil {
				return nil, fmt.Errorf("normalize IMAP delta %d: %w", i, err)
			}
			if observation.UIDValidity == 0 {
				continue
			}
			if uidValidity == 0 {
				uidValidity = observation.UIDValidity
				continue
			}
			if observation.UIDValidity != uidValidity {
				return nil, fmt.Errorf(
					"normalize IMAP delta %d: conflicting UIDVALIDITY values %d and %d",
					i, uidValidity, observation.UIDValidity,
				)
			}
		}
		normalized = append(normalized, normalizedIMAPMailboxDelta{
			delta: delta, mailbox: mailbox, uidValidity: uidValidity,
		})
	}
	return normalized, nil
}

func mergeIMAPMailbox(current, candidate string) (string, error) {
	if candidate == "" {
		return current, nil
	}
	if current == "" {
		return candidate, nil
	}
	if candidate != current {
		return "", fmt.Errorf("conflicting mailbox values %q and %q", current, candidate)
	}
	return current, nil
}

func captureIMAPMembershipMessageIDs(
	ctx context.Context,
	tx *loggedTx, affected map[int64]struct{}, query string, args ...any,
) error {
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var messageID int64
		if err := rows.Scan(&messageID); err != nil {
			return err
		}
		affected[messageID] = struct{}{}
	}
	return rows.Err()
}

type imapMembershipResolver struct {
	ctx               context.Context
	tx                *loggedTx
	sourceID          int64
	sqlite            bool
	rawMessages       map[int64]map[[32]byte]int64
	canonicalMessages map[string]int64
	archivedMessages  map[int64]bool
	legacyMessages    map[string]int64
}

func (r *imapMembershipResolver) retireObsoleteKeys(
	ctx context.Context, deltas []normalizedIMAPMailboxDelta, generations []imapMembershipUIDGeneration, fullTopology bool, affected map[int64]struct{},
) error {
	current := make(map[string]normalizedIMAPMailboxDelta, len(deltas))
	for _, delta := range deltas {
		current[delta.mailbox] = delta
	}
	rows, err := r.tx.QueryContext(ctx, `
		SELECT mailbox, uidvalidity FROM imap_folder_state WHERE source_id = ?
	`, r.sourceID)
	if err != nil {
		return fmt.Errorf("read IMAP key generations: %w", err)
	}
	previous := make(map[string]uint32)
	staleMemberships := make(map[string]bool)
	for rows.Next() {
		var mailbox string
		var generation uint32
		if err := rows.Scan(&mailbox, &generation); err != nil {
			_ = rows.Close()
			return err
		}
		previous[mailbox] = generation
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, generation := range generations {
		if _, known := previous[generation.mailbox]; !known {
			previous[generation.mailbox] = 0
		}
		if generation.uidValidity != current[generation.mailbox].uidValidity {
			staleMemberships[generation.mailbox] = true
		}
	}

	for _, delta := range deltas {
		if _, ok := previous[delta.mailbox]; !ok {
			previous[delta.mailbox] = 0
		}
	}
	// Capture once per source before retirement rewrites keys. UIDs from a
	// replaced generation are judged by the identity rules that retire its key.
	if !fullTopology {
		if err := r.captureScannedUntracked(current, previous, affected); err != nil {
			return err
		}
	}
	for mailbox, generation := range previous {
		delta, present := current[mailbox]
		if !fullTopology && !present {
			continue
		}
		if present && generation == delta.uidValidity && !staleMemberships[mailbox] {
			continue
		}
		if err := r.retireMailboxKeys(ctx, mailbox, generation, delta, present); err != nil {
			return err
		}
	}
	return nil
}

func (r *imapMembershipResolver) retireMailboxKeys(ctx context.Context, mailbox string, previous uint32, delta normalizedIMAPMailboxDelta, present bool) error {
	observations := make(map[uint32]IMAPMembershipObservation, len(delta.delta.Memberships))
	for _, observation := range delta.delta.Memberships {
		observation.Mailbox, observation.UIDValidity = mailbox, delta.uidValidity
		observations[observation.UID] = observation
	}
	// Validate the final UID separator below to exclude nested mailboxes.
	pattern := strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(mailbox+"|") + "%"
	predicate := `source_message_id LIKE ? ESCAPE '\'`
	args := []any{mailbox, delta.uidValidity, mailbox, delta.uidValidity, r.sourceID, pattern}
	if r.sqlite {
		// SQLite's default LIKE cannot use the binary source-key index. The
		// byte after '|' is '}', so these bounds cover exactly this prefix.
		predicate = `source_message_id >= ? AND source_message_id < ?`
		args[len(args)-1] = mailbox + "|"
		args = append(args, mailbox+"}")
	}
	rows, err := r.tx.QueryContext(ctx, `
		SELECT messages.id, messages.source_message_id, messages.deleted_from_source_at IS NOT NULL,
		  EXISTS (SELECT 1 FROM imap_message_memberships m WHERE m.source_id = messages.source_id AND m.message_id = messages.id),
		  EXISTS (SELECT 1 FROM imap_message_memberships m WHERE m.source_id = messages.source_id AND m.message_id = messages.id
		    AND m.mailbox = ? AND messages.source_message_id = m.mailbox || '|' || CAST(m.uid AS TEXT) AND m.uidvalidity <> ?),
		  EXISTS (SELECT 1 FROM imap_message_memberships m WHERE m.source_id = messages.source_id AND m.message_id = messages.id
		    AND m.mailbox = ? AND messages.source_message_id = m.mailbox || '|' || CAST(m.uid AS TEXT) AND m.uidvalidity = ?)
		FROM messages WHERE source_id = ? AND `+predicate, args...)
	if err != nil {
		return fmt.Errorf("read obsolete IMAP keys for %q: %w", mailbox, err)
	}
	type candidate struct {
		id      int64
		key     string
		uid     uint32
		deleted bool
	}
	var candidates []candidate
	for rows.Next() {
		var c candidate
		var memberships, old, protected bool
		if err := rows.Scan(&c.id, &c.key, &c.deleted, &memberships, &old, &protected); err != nil {
			_ = rows.Close()
			return err
		}
		keyMailbox, uid, ok := decodeIMAPSourceKey(c.key)
		if !ok || keyMailbox != mailbox {
			continue
		}
		c.uid = uid
		_, observed := observations[c.uid]
		if protected {
			continue
		}
		changed := !present || (previous != 0 && previous != delta.uidValidity)
		// Consider old memberships at this UID; every holder when its mailbox
		// changes generation or is retired, including live untracked imports;
		// and legacy tombstoned orphans whose UID is observed again.
		if old || changed || (previous == 0 && c.deleted && !memberships && observed) {
			candidates = append(candidates, c)
		}
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, c := range candidates {
		if observation, ok := observations[c.uid]; ok {
			id, err := r.resolveIdentity(ctx, observation, true)
			// Sync validates content before apply. Missing or ambiguous identity
			// alone does not displace a live incumbent, but cannot revive an orphan.
			if !c.deleted && errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if id == c.id {
				continue
			}
		}
		if _, err := r.tx.ExecContext(ctx, `UPDATE messages SET source_message_id = 'msgvault-invalidated:' || CAST(id AS TEXT)
			WHERE source_id = ? AND id = ? AND source_message_id = ?`, r.sourceID, c.id, c.key); err != nil {
			return fmt.Errorf("retire IMAP source key: %w", err)
		}
	}
	return nil
}

func decodeIMAPSourceKey(key string) (mailbox string, uid uint32, ok bool) {
	mailbox, text, found := strings.CutLast(key, "|")
	if !found {
		return "", 0, false
	}
	value, err := strconv.ParseUint(text, 10, 32)
	if err != nil || value == 0 || text != strconv.FormatUint(value, 10) {
		return "", 0, false
	}
	return mailbox, uint32(value), true
}

// captureScannedUntracked marks live rows without memberships whose source key
// names a scanned mailbox at a UID missing from its complete resulting UID set,
// or at any UID when the mailbox has a new generation.
func (r *imapMembershipResolver) captureScannedUntracked(
	deltas map[string]normalizedIMAPMailboxDelta, previous map[string]uint32, affected map[int64]struct{},
) error {
	rows, err := r.tx.QueryContext(r.ctx, `SELECT id, source_message_id FROM messages WHERE messages.source_id = ? AND messages.source_message_id IS NOT NULL `+untrackedIMAPMessagePredicates, r.sourceID)
	if err != nil {
		return fmt.Errorf("read untracked IMAP messages: %w", err)
	}
	defer func() { _ = rows.Close() }()
	present := make(map[string]map[uint32]struct{}, len(deltas))
	for mailbox, delta := range deltas {
		uids := make(map[uint32]struct{}, len(delta.delta.KnownUIDs))
		for _, uid := range delta.delta.KnownUIDs {
			uids[uid] = struct{}{}
		}
		present[mailbox] = uids
	}
	for rows.Next() {
		var id int64
		var key sql.NullString
		if err := rows.Scan(&id, &key); err != nil {
			return fmt.Errorf("scan untracked IMAP message: %w", err)
		}
		if !key.Valid {
			continue
		}
		mailbox, uid, ok := decodeIMAPSourceKey(key.String)
		if !ok {
			continue
		}
		delta, scanned := deltas[mailbox]
		if !scanned {
			continue
		}
		newGeneration := previous[mailbox] != 0 && previous[mailbox] != delta.uidValidity
		if _, ok := present[mailbox][uid]; newGeneration || !ok {
			affected[id] = struct{}{}
		}
	}
	return rows.Err()
}

func hasIMAPScopedApplyPending(ctx context.Context, tx *loggedTx, sourceID int64) (bool, error) {
	var marker string
	err := tx.QueryRowContext(ctx, `
		SELECT checkpoint_value FROM sync_checkpoints
		WHERE source_id = ? AND checkpoint_type = 'imap_scoped_apply_pending'
	`, sourceID).Scan(&marker)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("read IMAP scoped apply checkpoint: %w", err)
	}
	return true, nil
}

func captureIMAPScopedReconcileMessageIDs(
	ctx context.Context, tx *loggedTx, sourceID int64, affected map[int64]struct{},
) error {
	if err := captureIMAPMembershipMessageIDs(ctx, tx, affected, `
		SELECT ml.message_id FROM labels l
		JOIN message_labels ml ON ml.label_id = l.id
		WHERE l.source_id = ? AND l.source_label_id IS NOT NULL
		AND EXISTS (
			SELECT 1 FROM imap_message_memberships m
			WHERE m.source_id = l.source_id AND m.message_id = ml.message_id
		)
		AND NOT EXISTS (
			SELECT 1 FROM imap_message_memberships present
			WHERE present.source_id = l.source_id AND present.message_id = ml.message_id
			AND present.mailbox = l.source_label_id
		)
		GROUP BY ml.message_id
	`, sourceID); err != nil {
		return fmt.Errorf("capture stale IMAP labels for full reconciliation: %w", err)
	}
	if err := captureIMAPMembershipMessageIDs(ctx, tx, affected, `
		SELECT m.message_id FROM imap_message_memberships m
		WHERE m.source_id = ?
		AND NOT EXISTS (
			SELECT 1 FROM message_labels ml
			CROSS JOIN labels l
			WHERE ml.message_id = m.message_id AND l.id = ml.label_id
			AND l.source_id = m.source_id AND l.source_label_id = m.mailbox
		)
		GROUP BY m.message_id
	`, sourceID); err != nil {
		return fmt.Errorf("capture missing IMAP labels for full reconciliation: %w", err)
	}
	if err := captureIMAPMembershipMessageIDs(ctx, tx, affected, `
		SELECT messages.id FROM labels l
		JOIN message_labels ml ON ml.label_id = l.id
		JOIN messages ON messages.id = ml.message_id
		WHERE l.source_id = ? AND l.source_label_id IS NOT NULL
		AND (messages.source_id <> l.source_id OR messages.deleted_from_source_at IS NULL)
		AND NOT EXISTS (
			SELECT 1 FROM source_merge_archive_only_messages marker
			WHERE marker.message_id = messages.id
		)
		AND NOT EXISTS (
			SELECT 1 FROM imap_message_memberships m
			WHERE m.source_id = l.source_id AND m.message_id = messages.id
		)
		GROUP BY messages.id
	`, sourceID); err != nil {
		return fmt.Errorf("capture untracked IMAP labels for full reconciliation: %w", err)
	}
	return nil
}

// Snapshot identity evidence before key retirement and membership changes can invalidate it.
func (r *imapMembershipResolver) primeIdentities(
	ctx context.Context,
	deltas []normalizedIMAPMailboxDelta,
) error {
	r.canonicalMessages = make(map[string]int64)
	r.archivedMessages = make(map[int64]bool)
	for _, normalized := range deltas {
		for _, observation := range normalized.delta.Memberships {
			if id := observation.ArchivedMessageID; id > 0 {
				if _, loaded := r.archivedMessages[id]; !loaded {
					var found int64
					err := r.tx.QueryRowContext(ctx, `SELECT id FROM messages WHERE source_id = ? AND id = ?`, r.sourceID, id).Scan(&found)
					if err != nil && !errors.Is(err, sql.ErrNoRows) {
						return fmt.Errorf("snapshot archived IMAP identity: %w", err)
					}
					r.archivedMessages[id] = err == nil
				}
			}
			if key := observation.CanonicalSourceMessageID; key != "" {
				if _, loaded := r.canonicalMessages[key]; loaded {
					continue
				}
				var id int64
				err := r.tx.QueryRowContext(ctx, `SELECT id FROM messages WHERE source_id = ? AND source_message_id = ?`, r.sourceID, key).Scan(&id)
				if err != nil && !errors.Is(err, sql.ErrNoRows) {
					return fmt.Errorf("snapshot canonical IMAP identity: %w", err)
				}
				r.canonicalMessages[key] = id
			}
			if observation.CanonicalSourceMessageID != "" ||
				observation.RawSHA256 == ([32]byte{}) {
				continue
			}
			if _, _, err := r.resolveRawSHA256(ctx, observation.RawSHA256, observation.RawSize); err != nil {
				return fmt.Errorf(
					"snapshot IMAP raw identity for mailbox %q UID %d: %w",
					normalized.mailbox, observation.UID, err,
				)
			}
		}
	}
	return nil
}

func (r *imapMembershipResolver) resolve(ctx context.Context, observation IMAPMembershipObservation) (int64, error) {
	return r.resolveIdentity(ctx, observation, false)
}

func (r *imapMembershipResolver) resolveIdentity(ctx context.Context, observation IMAPMembershipObservation, independent bool) (int64, error) {
	var messageID int64
	// An archived internal ID survives relocation, which rekeys the message
	// to another copy and leaves the canonical source message ID unmatched.
	if id := observation.ArchivedMessageID; id > 0 && r.archivedMessages[id] {
		return id, nil
	}
	if observation.CanonicalSourceMessageID != "" {
		if id := r.canonicalMessages[observation.CanonicalSourceMessageID]; id != 0 {
			return id, nil
		}
	}
	if observation.RawSHA256 != ([32]byte{}) {
		messageID, ok, err := r.resolveRawSHA256(ctx, observation.RawSHA256, observation.RawSize)
		if err != nil {
			return 0, err
		}
		if ok {
			return messageID, nil
		}
	}
	if !independent && observation.SourceMessageID != "" {
		err := r.tx.QueryRowContext(ctx, `
			SELECT id FROM messages WHERE source_id = ? AND source_message_id = ?
		`, r.sourceID, observation.SourceMessageID).Scan(&messageID)
		if err == nil {
			return messageID, nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return 0, fmt.Errorf("resolve IMAP membership by source message ID: %w", err)
		}
	}
	if observation.RFC822MessageID != "" {
		if independent {
			ids := make(map[int64]struct{})
			for _, candidate := range imapRFC822MessageIDCandidates(observation.RFC822MessageID) {
				if err := captureIMAPMembershipMessageIDs(ctx, r.tx, ids, `
					SELECT id FROM messages
					WHERE source_id = ? AND rfc822_message_id = ?
					  AND NOT EXISTS (
						SELECT 1 FROM source_merge_archive_only_messages marker
						WHERE marker.message_id = messages.id
					  )
					LIMIT 2
				`, r.sourceID, candidate); err != nil {
					return 0, fmt.Errorf("resolve independent IMAP identity: %w", err)
				}
			}
			if len(ids) == 1 {
				for id := range ids {
					return id, nil
				}
			}
			if len(ids) > 1 {
				return 0, fmt.Errorf("resolve IMAP membership for mailbox %q UID %d: unresolved independent identity: %w", observation.Mailbox, observation.UID, sql.ErrNoRows)
			}
		}
		if !independent {
			for _, candidate := range imapRFC822MessageIDCandidates(observation.RFC822MessageID) {
				err := r.tx.QueryRowContext(ctx, `
				SELECT id FROM messages
				WHERE source_id = ? AND rfc822_message_id = ?
				  AND NOT EXISTS (
					SELECT 1 FROM source_merge_archive_only_messages marker
					WHERE marker.message_id = messages.id
				  )
				ORDER BY id
				LIMIT 1
			`, r.sourceID, candidate).Scan(&messageID)
				if err == nil {
					return messageID, nil
				}
				if !errors.Is(err, sql.ErrNoRows) {
					return 0, fmt.Errorf("resolve IMAP membership by RFC822 Message-ID: %w", err)
				}
			}
		}
		id, err := r.resolveLegacyMessageID(observation.RFC822MessageID)
		if err != nil {
			return 0, err
		}
		if id != 0 {
			return id, nil
		}
	}
	return 0, fmt.Errorf(
		"resolve IMAP membership for mailbox %q UID %d: no message matches source ID %q or RFC822 Message-ID %q: %w",
		observation.Mailbox, observation.UID, observation.SourceMessageID, observation.RFC822MessageID, sql.ErrNoRows)
}

func (r *imapMembershipResolver) resolveRawSHA256(
	ctx context.Context,
	digest [32]byte,
	rawSize int64,
) (int64, bool, error) {
	if r.rawMessages == nil {
		r.rawMessages = make(map[int64]map[[32]byte]int64)
	}
	messages, loaded := r.rawMessages[rawSize]
	if !loaded {
		messages = make(map[[32]byte]int64)
		r.rawMessages[rawSize] = messages
		query := `
			SELECT messages.id, message_raw.raw_data, message_raw.compression
			FROM messages
			JOIN message_raw ON message_raw.message_id = messages.id
			WHERE messages.source_id = ? AND message_raw.raw_format = 'mime'
			  AND messages.deleted_from_source_at IS NULL
			  AND EXISTS (
				SELECT 1 FROM imap_message_memberships membership
				WHERE membership.source_id = messages.source_id
				  AND membership.message_id = messages.id
			  )
		`
		args := []any{r.sourceID}
		if rawSize > 0 {
			query += ` AND messages.size_estimate = ?`
			args = append(args, rawSize)
		}
		query += ` ORDER BY messages.id`
		rows, err := r.tx.QueryContext(ctx, query, args...)
		if err != nil {
			return 0, false, fmt.Errorf("load IMAP raw membership identities: %w", err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var (
				messageID   int64
				rawData     []byte
				compression sql.NullString
			)
			if err := rows.Scan(&messageID, &rawData, &compression); err != nil {
				return 0, false, fmt.Errorf("scan IMAP raw membership identity: %w", err)
			}
			decoded, err := rawmessage.Decode(rawData, compression)
			if err != nil {
				return 0, false, fmt.Errorf("decode IMAP raw membership identity: %w", err)
			}
			rawDigest := sha256.Sum256(decoded)
			if existingMessageID, exists := messages[rawDigest]; !exists {
				messages[rawDigest] = messageID
			} else if existingMessageID != messageID {
				// Zero marks an ambiguous digest. The caller must fall back to
				// exact source identity instead of choosing an arbitrary row.
				messages[rawDigest] = 0
			}
		}
		if err := rows.Err(); err != nil {
			return 0, false, fmt.Errorf("iterate IMAP raw membership identities: %w", err)
		}
	}
	messageID, ok := messages[digest]
	return messageID, ok && messageID != 0, nil
}

func imapRFC822MessageIDCandidates(messageID string) []string {
	messageID = strings.TrimSpace(messageID)
	normalized := strings.TrimSuffix(strings.TrimPrefix(messageID, "<"), ">")
	candidates := []string{messageID}
	for _, candidate := range []string{normalized, "<" + normalized + ">"} {
		if candidate != "" && !slices.Contains(candidates, candidate) {
			candidates = append(candidates, candidate)
		}
	}
	return candidates
}

func imapMembershipMailboxesQuery(sqlite bool) string {
	index := ""
	if sqlite {
		// Small, stale statistics can favor the primary key's source prefix
		// for grouping, reading the whole source for each affected message.
		index = " INDEXED BY idx_imap_message_memberships_source_message"
	}
	return `
		SELECT mailbox FROM imap_message_memberships` + index + `
		WHERE source_id = ? AND message_id = ?
		GROUP BY mailbox
		ORDER BY mailbox
	`
}

func (s *Store) imapMembershipMailboxes(
	ctx context.Context, tx *loggedTx, sourceID, messageID int64,
) ([]string, error) {
	useIndex := false
	if !s.IsPostgreSQL() {
		var err error
		useIndex, err = s.sqliteIndexExists(ctx, tx, "idx_imap_message_memberships_source_message")
		if err != nil {
			return nil, fmt.Errorf("check IMAP membership source index: %w", err)
		}
	}
	rows, err := tx.QueryContext(ctx, imapMembershipMailboxesQuery(useIndex), sourceID, messageID)
	if err != nil {
		return nil, fmt.Errorf("query memberships for IMAP message %d: %w", messageID, err)
	}
	defer func() { _ = rows.Close() }()
	var mailboxes []string
	for rows.Next() {
		var mailbox string
		if err := rows.Scan(&mailbox); err != nil {
			return nil, fmt.Errorf("scan membership for IMAP message %d: %w", messageID, err)
		}
		mailboxes = append(mailboxes, mailbox)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate memberships for IMAP message %d: %w", messageID, err)
	}
	return mailboxes, nil
}

func ensureIMAPMailboxLabel(ctx context.Context, tx *loggedTx, sourceID int64, mailbox string) (int64, error) {
	var labelID int64
	err := tx.QueryRowContext(ctx, `
		SELECT id FROM labels WHERE source_id = ? AND source_label_id = ?
	`, sourceID, mailbox).Scan(&labelID)
	if err == nil {
		return labelID, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return 0, fmt.Errorf("find label for IMAP mailbox %q: %w", mailbox, err)
	}
	// ensureLabelWith is shared with EnsureLabel and EnsureLabelsBatch, which
	// have no ctx of their own, so it takes a querier rather than a context.
	// boundQuerier carries ctx to its statements without changing that
	// signature or any other caller.
	flips := labelFlipsTx(ctx, tx, sourceID)
	if err := flips.captureLabels(nil, []string{mailbox}); err != nil {
		return 0, err
	}
	labelID, _, err = ensureLabelWith(
		boundQuerier{ctx: ctx, q: tx}, sourceID, mailbox, mailbox, "user", nil, flips,
	)
	if err != nil {
		return 0, fmt.Errorf("ensure label for IMAP mailbox %q: %w", mailbox, err)
	}
	return labelID, nil
}

func sortedIMAPMessageIDs(ids map[int64]struct{}) []int64 {
	sorted := make([]int64, 0, len(ids))
	for id := range ids {
		sorted = append(sorted, id)
	}
	slices.Sort(sorted)
	return sorted
}

// IMAPLabelRepairSummary reports what RepairIMAPSourceLabels found and, when
// applying, changed.
type IMAPLabelRepairSummary struct {
	// Scanned counts messages with at least one imap_message_memberships row.
	Scanned int
	// Changed counts messages whose message_labels did not already match
	// their stored memberships.
	Changed int
}

var errIMAPLabelRepairDryRun = errors.New("imap label repair dry run rollback")

// RepairIMAPSourceLabels rebuilds message_labels for every message that has
// an imap_message_memberships row in sourceID, from those membership rows —
// the same rebuild ApplyIMAPMailboxDeltas performs for its affected set, run
// here over the whole source on demand. It exists because an add-only label
// merge (ReconcileMessageLabels with replace=false) can leave a stray label
// that no later Reset ever revisits, when the message's membership rows
// never change again.
//
// It does not touch deleted_from_source_at: a message with no membership
// rows never appears in the set this repairs, so there is nothing to
// tombstone from this data. Tombstone reconciliation stays a Reset-only
// concern.
//
// With apply false, every write happens inside the same transaction and is
// then rolled back, so Changed still reports what would happen.
func (s *Store) RepairIMAPSourceLabels(
	ctx context.Context, sourceID int64, apply bool,
) (IMAPLabelRepairSummary, error) {
	var summary IMAPLabelRepairSummary
	txErr := s.withAttributionTxContext(ctx, attributionLock{Sources: []int64{sourceID}}, func(tx *loggedTx) error {
		messageIDs, err := distinctIMAPMembershipMessageIDs(ctx, tx, sourceID)
		if err != nil {
			return err
		}
		for _, messageID := range messageIDs {
			if err := ctx.Err(); err != nil {
				return err
			}
			if s.imapLabelRepairPerMessageHook != nil {
				s.imapLabelRepairPerMessageHook(messageID)
			}
			mailboxes, err := s.imapMembershipMailboxes(ctx, tx, sourceID, messageID)
			if err != nil {
				return err
			}
			labelIDs := make([]int64, 0, len(mailboxes))
			for _, mailbox := range mailboxes {
				labelID, err := ensureIMAPMailboxLabel(ctx, tx, sourceID, mailbox)
				if err != nil {
					return err
				}
				labelIDs = append(labelIDs, labelID)
			}
			changed, err := s.reconcileMessageLabelsTxContext(ctx, tx, messageID, labelIDs, true)
			if err != nil {
				return fmt.Errorf("reconcile labels for IMAP message %d: %w", messageID, err)
			}
			summary.Scanned++
			if changed {
				summary.Changed++
			}
		}
		// Checked once more here, not just per-message above: without this,
		// a cancellation landing exactly after the last message would fall
		// through to the dry-run branch below and get reported as a normal
		// completion instead of surfaced as a cancellation error.
		if err := ctx.Err(); err != nil {
			return err
		}
		if summary.Changed > 0 {
			// message_labels is exported into the analytics cache; bumping
			// the revision is what tells that cache the export is stale, the
			// same signal RepairListIDs and AddMessageLabels give it.
			if err := s.bumpDerivedDataRevisionContext(ctx, tx); err != nil {
				return err
			}
		}
		if !apply {
			return errIMAPLabelRepairDryRun
		}
		return nil
	})
	if txErr != nil {
		if errors.Is(txErr, errIMAPLabelRepairDryRun) {
			return summary, nil
		}
		// database/sql rolls back a transaction in a background goroutine as
		// soon as its context is cancelled, racing the ctx.Err() checks
		// above — the query in flight when that goroutine wins can surface
		// a raw driver error ("transaction has already been committed or
		// rolled back") instead. Normalize: whenever the context is
		// actually done, report that instead of whatever the race produced.
		if ctxErr := ctx.Err(); ctxErr != nil {
			return IMAPLabelRepairSummary{}, ctxErr
		}
		return IMAPLabelRepairSummary{}, txErr
	}
	return summary, nil
}

func distinctIMAPMembershipMessageIDs(ctx context.Context, tx *loggedTx, sourceID int64) ([]int64, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT DISTINCT message_id FROM imap_message_memberships
		WHERE source_id = ?
		  AND NOT EXISTS (
			SELECT 1 FROM source_merge_archive_only_messages marker
			WHERE marker.message_id = imap_message_memberships.message_id
		  )
		ORDER BY message_id
	`, sourceID)
	if err != nil {
		return nil, fmt.Errorf("query IMAP membership message IDs for source %d: %w", sourceID, err)
	}
	defer func() { _ = rows.Close() }()
	var messageIDs []int64
	for rows.Next() {
		var messageID int64
		if err := rows.Scan(&messageID); err != nil {
			return nil, fmt.Errorf("scan IMAP membership message ID: %w", err)
		}
		messageIDs = append(messageIDs, messageID)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate IMAP membership message IDs: %w", err)
	}
	return messageIDs, nil
}

// ErrIMAPMembershipNotCurrent reports a message whose stored mailbox UID is not
// part of the mailbox's last synced state.
var ErrIMAPMembershipNotCurrent = errors.New("message has no current mailbox record; sync the account and try again")

// IMAPUIDValidityForMessagesContext returns the synced UIDVALIDITY of every
// mailbox named by the given "mailbox|uid" source message IDs. A server that
// renumbers a mailbox changes this value, and the same ID then names another
// message. Every ID must be in the synced state of its mailbox.
func (s *Store) IMAPUIDValidityForMessagesContext(
	ctx context.Context, sourceID int64, sourceMessageIDs []string,
) (map[string]uint32, error) {
	mailboxes := make(map[string]uint32)
	current := make(map[string]bool, len(sourceMessageIDs))
	for chunk := range slices.Chunk(sourceMessageIDs, aliasUIDChunkSize) {
		if err := s.readIMAPUIDValidity(ctx, sourceID, chunk, mailboxes, current); err != nil {
			return nil, err
		}
	}
	for _, id := range sourceMessageIDs {
		if !current[id] {
			return nil, fmt.Errorf("IMAP message %q: %w", id, ErrIMAPMembershipNotCurrent)
		}
	}
	return mailboxes, nil
}

func (s *Store) readIMAPUIDValidity(
	ctx context.Context, sourceID int64, ids []string, mailboxes map[string]uint32, current map[string]bool,
) error {
	args := make([]any, 0, len(ids)+1)
	args = append(args, sourceID)
	for _, id := range ids {
		args = append(args, id)
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT m.source_message_id, membership.mailbox, membership.uidvalidity, membership.uid
		FROM messages m
		JOIN imap_message_memberships membership
		  ON membership.message_id = m.id
		 AND membership.source_id = m.source_id
		JOIN imap_folder_state state
		  ON state.source_id = membership.source_id
		 AND state.mailbox = membership.mailbox
		 AND state.uidvalidity = membership.uidvalidity
		WHERE m.source_id = ?
		  AND m.source_message_id IN (?`+strings.Repeat(",?", len(ids)-1)+`)
	`, args...)
	if err != nil {
		return fmt.Errorf("query IMAP mailbox state for messages: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var sourceMessageID, mailbox string
		var uidValidity, uid uint32
		if err := rows.Scan(&sourceMessageID, &mailbox, &uidValidity, &uid); err != nil {
			return fmt.Errorf("scan IMAP mailbox state for messages: %w", err)
		}
		// A message can be in several mailboxes; its ID names one of them.
		if sourceMessageID == fmt.Sprintf("%s|%d", mailbox, uid) {
			mailboxes[mailbox] = uidValidity
			current[sourceMessageID] = true
		}
	}
	return rows.Err()
}
