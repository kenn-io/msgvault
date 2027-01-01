package store

import (
	"bytes"
	"compress/zlib"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"html"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/textutil"
)

// One-time data migrations run by InitSchema and gated on the
// applied_migrations ledger. Without the gate their no-op verification
// re-runs on every daemon start and scales with archive size (the
// last_modified backfill alone is a full messages-table scan — seconds of
// startup on a large archive).
const (
	migrationPersonFactOutcomes               = "person_fact_outcomes_v1"
	migrationPersonFactEvidenceCitedMessage   = "person_fact_evidence_cited_message_v1"
	migrationCalendarEventProjectionV1        = "calendar_event_projection_v1"
	migrationAppleWhatsAppNameProvenance      = "apple_whatsapp_name_provenance_v1"
	migrationNativeEmailObservationProvenance = "native_email_observation_provenance_v1"
	migrationGoogleChatDirect                 = "google_chat_direct_v1"
	migrationDeliveryPolicyApprovedChatsV1    = "delivery_policy_approved_chats_v1"
	migrationMessageImportSenderEvidence      = "message_import_sender_evidence_v1"
	migrationParticipantObservationIdentity   = "participant_contact_observation_identity_v2"
	migrationMeetingProjectionV1              = "meeting_projection_v1"
	migrationAttachmentsContentHashUnique     = "attachments_content_hash_unique_index"
	migrationAttachmentOccurrenceUnique       = "attachment_occurrence_unique_indexes_v1"
	migrationMessagesLastModifiedBackfill     = "messages_last_modified_backfill"
	migrationMessagesLastModifiedNullRepair   = "messages_last_modified_null_repair"
	migrationMessagesHiddenTextBackfill       = "messages_hidden_text_backfill_v1"
	migrationMessageEmbeddingRevisionBaseline = "message_embedding_revision_baseline_v1"
	migrationConversationPolicyCleanupSeed    = "conversation_policy_cleanup_seed_v1"
	// v3: messageIdentityAttributionMatch became envelope-authoritative and
	// gated email identifier matches on the sender lacking a primary email.
	// Archives that ran v2 reconciled under the old predicate, so the rename
	// re-runs reconciliation (and the cache-revision bump) once more.
	migrationMessageAttributionProvenance     = "message_attribution_provenance_v3"
	migrationArchiveIdentity                  = "archive_identity_v1"
	migrationMessagesContentChangedAtBackfill = "messages_content_changed_at_backfill"
	// v4: the visual invalidation triggers record a cleared pending vector
	// token in the visual_obsolete_tokens ledger, clear durable outcomes on
	// message context changes, and cover message_bodies deletion.
	// v5: hard-deleting a publication row (message or source cascade)
	// ledgers its current and pending tokens first, so backend vectors of
	// hard-deleted messages stay sweepable.
	// v6: a message_type change seeds stale placeholder publications for
	// the message's standalone attachments, so a message entering a
	// type-scoped visual lane is discovered by the sweep without an
	// attachment journal event or a full rebuild; out-of-scope placeholders
	// are tombstoned by the same sweep.
	// v7: the scope-entry seed only accepts canonical 64-hex hashes or
	// strict CAS paths; malformed owners would wedge the tombstone sweep.
	// v8: message_bodies deletion bumps content_changed_at so a deleted
	// body cannot pass the visual content-stamp CAS.
	// v9: the scope-entry seed revives a tombstoned publication back to
	// stale (a scope exit tombstones it; DO NOTHING left re-entry
	// unindexable until a full rebuild).
	// v10: List-ID became a message content column. Archives that recorded v9
	// retain a trigger definition without list_id until this migration replaces
	// it, leaving consumers on stale mailing-list routing data.
	// v11: attachment media interpretation changes when a live message moves to
	// another source or conversation, even when its attachment row is unchanged.
	// v12: journal attachment_state changes so the Docbank mirror replays them.
	// v13: changes of conversation titles, attachment names, and voice transcripts
	// withdraw the sign-in code check of a message.
	migrationMessageWatermarkTriggers       = "message_and_attachment_triggers_v14"
	migrationEmbeddingChangeJournalTriggers = "embedding_change_journal_triggers_v7"
	// v2: message updates share the content-column/value guard, participant
	// scope mirrors personscope, and metadata-only edge edits are not identity
	// reassignments.
	// v3: recipient role edits that cross the authoritative-role boundary are
	// scope relinks/unlinks; edits within the boundary remain source edits.
	// v6 removes the document text lane.
	migrationPersonSweepChangeTriggers     = "person_sweep_change_triggers_v6"
	migrationIdentityMatchSourceSupport    = "identity_match_source_support_v1"
	migrationCardDAVDisplayNameOwnership   = "carddav_display_name_ownership_v1"
	migrationCardDAVLocalPublicationOrigin = "carddav_local_publication_origin_v1"
	migrationVCardSourceResourceIdentity   = "vcard_source_resource_identity_v1"
	migrationOrganizationDomainIDNA        = "organization_domain_idna_v1"
	migrationGmailChatClassification       = "gmail_chat_classification_v1"
	migrationSyncRunResumeMetadata         = "sync_run_resume_metadata_v1"
	// v3: the SQLite conversation trigger narrowed from a blanket
	// AFTER UPDATE to conversation_type changes only; archives that
	// installed the blanket trigger need the repair to re-run.
	// v4: the messages trigger narrowed on both backends to
	// MessagesActivityColumns with a value-change guard, so embedding and
	// FTS bookkeeping sweeps no longer requeue the archive.
	// v5: is_sent joined MessagesActivityColumns, and messages projected while
	// unsent are requeued so the projector retracts them.
	// v6: membership changes mark one conversation for expansion by the drain.
	migrationActivityProjectionTriggers = "activity_projection_triggers_v6"
	migrationAppleDirectActivity        = "apple_direct_activity"
	migrationPersonInferenceProviderV2  = "person_inference_provider_v2"
	migrationPersonSweepCallsV2         = "person_sweep_calls_v2"
	migrationProviderConsentsV1         = "provider_consents_v1"
	// The partial unique index on account_identities(source_id, address_key)
	// is DDL that runs once per archive; the key backfill itself is not
	// ledgered because previous-release writers can reintroduce unkeyed rows
	// at any time (see ensureAccountIdentityAddressKeys).
	migrationAccountIdentityAddressKeyIndex = "account_identities_address_key_index_v1"
	// v2: the provider call journal accepts the person brief purposes
	// alongside the extraction pair.
	migrationPersonSweepBatchPurposeV2 = "person_sweep_batch_purpose_v2"
	// The fact ledger records a claim the person brief proposed with its own
	// origin, and an attempt records why a brief call produced no version.
	migrationPersonFactClaimOriginBrief     = "person_fact_claim_origin_brief_v1"
	migrationPersonSweepAttemptBriefFailure = "person_sweep_attempt_brief_failure_v1"
	migrationCardDAVMultipleAccounts        = "carddav_multiple_accounts_v1"
	migrationCardDAVInferenceExportState    = "carddav_inference_export_state_v1"
	migrationChatMembers                    = "chat_members_v1"
	// Account listings read per-source message counts that triggers keep
	// current; the migration installs them and recounts every source.
	migrationSourceMessageCounts = "source_message_counts_v1"
	// v2 reruns the backfill after the review began counting inferred names,
	// contact points, and postal addresses, which v1 did not see.
	migrationCardDAVInferenceExportStateV2 = "carddav_inference_export_state_v2"
	// V2 missed resolved keep-local cards without a desired publication.
	migrationCardDAVInferenceExportStateV3 = "carddav_inference_export_state_v3"
	// v4 reruns the backfill after the review began counting inferred dates,
	// categories, and media, which v1-v3 did not see.
	migrationCardDAVInferenceExportStateV4 = "carddav_inference_export_state_v4"
	migrationAttachmentBytesHash           = "attachment_bytes_hash_v1"
	migrationConversationPolicyBootstrap   = "conversation_policy_bootstrap_v1"
	// Hard deletes erase the message text person fact evidence quoted; this
	// erases text left behind by deletes that ran before they did.
	migrationPersonFactEvidenceErase = "person_fact_evidence_erase_v1"
	// Gmail's API returns snippets HTML-escaped (for example &#39;, &amp;).
	// Unescape pre-existing Gmail snippets once so archived rows match new syncs.
	migrationGmailSnippetUnescape = "gmail_snippet_unescape_v1"
)

// hiddenTextBackfillCursorKey is the archive_metadata key holding the last
// message ID the hidden text backfill committed, so an interrupted run resumes.
const hiddenTextBackfillCursorKey = "hidden_text_backfill_cursor"

const (
	gmailSnippetUnescapeCursorKey  = "gmail_snippet_unescape_cursor"
	gmailSnippetUnescapeMaxIDKey   = "gmail_snippet_unescape_max_id"
	gmailSnippetUnescapeEmptyBound = "empty"
	gmailSnippetUnescapeBatchSize  = 1000
)

func (s *Store) gmailSnippetUnescapeBatch() int {
	if s.gmailSnippetUnescapeBatchSizeOverride > 0 {
		return s.gmailSnippetUnescapeBatchSizeOverride
	}
	return gmailSnippetUnescapeBatchSize
}

// captureGmailSnippetUnescapeBound pins the highest pre-existing message ID
// before a deferred daemon upgrade allows post-upgrade syncs to insert already-
// unescaped Gmail snippets. Repeating it is a no-op once recorded or applied.
func (s *Store) captureGmailSnippetUnescapeBound(ctx context.Context) error {
	applied, err := s.IsMigrationAppliedContext(ctx, migrationGmailSnippetUnescape, 1)
	if err != nil {
		return fmt.Errorf("check Gmail snippet unescape migration: %w", err)
	}
	if applied {
		return nil
	}
	var existing string
	err = s.db.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key = ?`,
		gmailSnippetUnescapeMaxIDKey).Scan(&existing)
	if err == nil {
		return nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read Gmail snippet unescape bound: %w", err)
	}
	var maxID sql.NullInt64
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(id) FROM messages`).Scan(&maxID); err != nil {
		return fmt.Errorf("read max message ID for Gmail snippet unescape: %w", err)
	}
	bound := gmailSnippetUnescapeEmptyBound
	if maxID.Valid {
		bound = strconv.FormatInt(maxID.Int64, 10)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO archive_metadata (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO NOTHING`, gmailSnippetUnescapeMaxIDKey, bound); err != nil {
		return fmt.Errorf("record Gmail snippet unescape bound: %w", err)
	}
	return nil
}

// backfillGmailSnippetUnescape decodes HTML entities left in legacy Gmail
// message snippets in bounded, resumable transactions. It only visits Gmail
// rows up to the pre-upgrade max ID bound so newly synced unescaped snippets
// are never double-unescaped, refreshes affected conversation previews, and
// advances derived_data_revision whenever a batch updates at least one row.
func (s *Store) backfillGmailSnippetUnescape(ctx context.Context) error {
	complete := func() error {
		return s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
			if _, err := tx.ExecContext(ctx, `DELETE FROM archive_metadata WHERE key IN (?, ?)`,
				gmailSnippetUnescapeCursorKey, gmailSnippetUnescapeMaxIDKey); err != nil {
				return fmt.Errorf("clear Gmail snippet unescape metadata: %w", err)
			}
			return s.markMigrationAppliedContext(ctx, tx, migrationGmailSnippetUnescape, 1)
		})
	}

	var maxID int64
	boundSaved := false
	var boundValue string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key = ?`,
		gmailSnippetUnescapeMaxIDKey).Scan(&boundValue)
	switch {
	case err == nil:
		if boundValue == gmailSnippetUnescapeEmptyBound {
			return complete()
		}
		maxID, err = strconv.ParseInt(boundValue, 10, 64)
		if err != nil {
			return fmt.Errorf("parse Gmail snippet unescape bound %q: %w", boundValue, err)
		}
		boundSaved = true
	case errors.Is(err, sql.ErrNoRows):
		var maxIDNull sql.NullInt64
		if err := s.db.QueryRowContext(ctx, `SELECT MAX(id) FROM messages`).Scan(&maxIDNull); err != nil {
			return fmt.Errorf("read max message ID for Gmail snippet unescape: %w", err)
		}
		if !maxIDNull.Valid {
			return complete()
		}
		maxID = maxIDNull.Int64
	default:
		return fmt.Errorf("read Gmail snippet unescape bound: %w", err)
	}

	var hasGmail bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM sources WHERE source_type = 'gmail')`).Scan(&hasGmail); err != nil {
		return fmt.Errorf("check Gmail sources for snippet unescape: %w", err)
	}
	if !hasGmail {
		return complete()
	}

	var afterID int64
	var cursorValue string
	err = s.db.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key = ?`,
		gmailSnippetUnescapeCursorKey).Scan(&cursorValue)
	haveCursor := err == nil
	if haveCursor {
		if afterID, err = strconv.ParseInt(cursorValue, 10, 64); err != nil {
			return fmt.Errorf("parse Gmail snippet unescape cursor %q: %w", cursorValue, err)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read Gmail snippet unescape cursor: %w", err)
	}

	batchSize := s.gmailSnippetUnescapeBatch()
	started, lastLog := time.Now(), time.Now()
	var checked, updated int64
	for {
		// Target only provider-synced Gmail messages (email and Gmail Chat).
		// Exclude email-derived calendar_event rows, which already store plain-
		// text snippets. Draft rows (current, pending, retired, or labelled
		// DRAFT) are checked against message_bodies by primary key so locally
		// authored drafts (where snippet == TrimSpace(body_text)) keep literal
		// entities while provider-synced or adopted drafts still decode once.
		const candidateColumns = `m.id, m.conversation_id, m.snippet,
			(m.draft_authored
			 OR EXISTS (SELECT 1 FROM gmail_drafts d WHERE d.current_message_id = m.id)
			 OR EXISTS (SELECT 1 FROM gmail_drafts d WHERE d.pending_original_message_id = m.id)
			 OR EXISTS (SELECT 1 FROM message_labels ml
			            JOIN labels l ON l.id = ml.label_id
			            WHERE ml.message_id = m.id AND l.source_label_id = 'DRAFT'))`
		const candidateFilter = `
			  AND m.message_type IN ('email', 'google_chat')
			  AND EXISTS (SELECT 1 FROM sources src WHERE src.id = m.source_id AND src.source_type = 'gmail')
			  AND m.snippet LIKE '%&%'`
		query := `SELECT ` + candidateColumns + `
			FROM messages m
			WHERE m.id <= ?` + candidateFilter + `
			ORDER BY m.id
			LIMIT ?`
		args := []any{maxID, batchSize}
		if haveCursor {
			query = `SELECT ` + candidateColumns + `
				FROM messages m
				WHERE m.id > ? AND m.id <= ?` + candidateFilter + `
				ORDER BY m.id
				LIMIT ?`
			args = []any{afterID, maxID, batchSize}
		}

		type snippetCandidate struct {
			id              int64
			conversationID  int64
			snippet         string
			maybeLocalDraft bool
		}
		var candidates []snippetCandidate
		var batchUpdated int64
		if err := s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
			rows, err := tx.QueryContext(ctx, query, args...)
			if err != nil {
				return fmt.Errorf("read Gmail snippet unescape candidates: %w", err)
			}
			for rows.Next() {
				var c snippetCandidate
				if err := rows.Scan(&c.id, &c.conversationID, &c.snippet, &c.maybeLocalDraft); err != nil {
					_ = rows.Close()
					return fmt.Errorf("scan Gmail snippet unescape candidate: %w", err)
				}
				candidates = append(candidates, c)
			}
			err = rows.Err()
			closeErr := rows.Close()
			if err != nil {
				return fmt.Errorf("iterate Gmail snippet unescape candidates: %w", err)
			}
			if closeErr != nil {
				return fmt.Errorf("close Gmail snippet unescape candidates: %w", closeErr)
			}

			if len(candidates) > 0 && s.gmailSnippetUnescapeBatchHook != nil {
				if err := s.gmailSnippetUnescapeBatchHook(candidates[0].id, candidates[len(candidates)-1].id); err != nil {
					return err
				}
			}

			touchedConversations := make(map[int64]struct{})
			for _, c := range candidates {
				unescaped := html.UnescapeString(c.snippet)
				if unescaped == c.snippet {
					continue
				}
				if c.maybeLocalDraft {
					var bodyText sql.NullString
					err := tx.QueryRowContext(ctx, `SELECT body_text FROM message_bodies WHERE message_id = ?`, c.id).Scan(&bodyText)
					if err != nil && !errors.Is(err, sql.ErrNoRows) {
						return fmt.Errorf("read body text for draft message %d: %w", c.id, err)
					}
					if bodyText.Valid && strings.TrimSpace(bodyText.String) == c.snippet {
						continue
					}
				}
				repaired := textutil.ReplaceNUL(textutil.EnsureUTF8(unescaped))
				if repaired == c.snippet {
					continue
				}
				result, err := tx.ExecContext(ctx, `UPDATE messages SET snippet = ? WHERE id = ? AND snippet = ?`,
					repaired, c.id, c.snippet)
				if err != nil {
					return fmt.Errorf("unescape snippet for message %d: %w", c.id, err)
				}
				affected, err := result.RowsAffected()
				if err != nil {
					return fmt.Errorf("count unescaped snippet update for message %d: %w", c.id, err)
				}
				if affected > 0 {
					batchUpdated++
					touchedConversations[c.conversationID] = struct{}{}
				}
			}

			for _, convID := range slices.Sorted(maps.Keys(touchedConversations)) {
				if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
					UPDATE conversations
					SET last_message_preview = %s
					WHERE id = ?
					  AND last_message_preview IS NOT NULL
					  AND last_message_preview IS DISTINCT FROM %s
				`, latestConversationPreviewSubquery, latestConversationPreviewSubquery), convID); err != nil {
					return fmt.Errorf("refresh preview for conversation %d: %w", convID, err)
				}
			}

			if batchUpdated > 0 {
				if err := s.bumpDerivedDataRevisionContext(ctx, tx); err != nil {
					return err
				}
			}

			if len(candidates) < batchSize {
				if _, err := tx.ExecContext(ctx, `DELETE FROM archive_metadata WHERE key IN (?, ?)`,
					gmailSnippetUnescapeCursorKey, gmailSnippetUnescapeMaxIDKey); err != nil {
					return fmt.Errorf("clear Gmail snippet unescape metadata: %w", err)
				}
				return s.markMigrationAppliedContext(ctx, tx, migrationGmailSnippetUnescape, 1)
			}

			if !boundSaved {
				if _, err := tx.ExecContext(ctx, `INSERT INTO archive_metadata (key, value) VALUES (?, ?)
					ON CONFLICT (key) DO NOTHING`,
					gmailSnippetUnescapeMaxIDKey, strconv.FormatInt(maxID, 10)); err != nil {
					return fmt.Errorf("save Gmail snippet unescape bound: %w", err)
				}
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO archive_metadata (key, value) VALUES (?, ?)
				ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
				gmailSnippetUnescapeCursorKey, strconv.FormatInt(candidates[len(candidates)-1].id, 10)); err != nil {
				return fmt.Errorf("save Gmail snippet unescape cursor: %w", err)
			}
			return nil
		}); err != nil {
			return err
		}

		boundSaved = true
		checked += int64(len(candidates))
		updated += batchUpdated
		if len(candidates) < batchSize {
			if time.Since(started) >= 30*time.Second {
				slog.Info("unescaped legacy Gmail snippets",
					slog.Int64("checked", checked),
					slog.Int64("updated", updated),
					slog.Duration("elapsed", time.Since(started)))
			}
			return nil
		}
		afterID, haveCursor = candidates[len(candidates)-1].id, true
		if time.Since(lastLog) >= 30*time.Second {
			slog.Info("unescaping legacy Gmail snippets",
				slog.Int64("checked", checked),
				slog.Int64("updated", updated),
				slog.Int64("checked_to_id", afterID),
				slog.Duration("elapsed", time.Since(started)))
			lastLog = time.Now()
		}
	}
}

// backfillMessagesHiddenText walks non-empty HTML bodies in bounded transactions.
// Bodies are streamed in message-ID order, one at a time.
// Each batch commits its last ID with its flags, and the next run continues
// after it. content_changed_at stays unchanged; PostgreSQL's blanket
// last_modified and embedding triggers still run on flag updates.
func (s *Store) backfillMessagesHiddenText(ctx context.Context) error {
	const batchSize = 1000
	var afterID int64
	var cursorValue string
	err := s.db.QueryRowContext(ctx, `SELECT value FROM archive_metadata WHERE key = ?`,
		hiddenTextBackfillCursorKey).Scan(&cursorValue)
	haveCursor := err == nil
	if haveCursor {
		if afterID, err = strconv.ParseInt(cursorValue, 10, 64); err != nil {
			return fmt.Errorf("parse hidden text backfill cursor %q: %w", cursorValue, err)
		}
	} else if !errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("read hidden text backfill cursor: %w", err)
	}
	started, lastLog := time.Now(), time.Now()
	var checked, flagged int64
	for {
		// The first batch has no lower bound, since zero and negative IDs are legal.
		query := `SELECT b.message_id, b.body_html FROM message_bodies b
			WHERE b.body_html <> '' AND EXISTS (SELECT 1 FROM messages m WHERE m.id = b.message_id)
			ORDER BY b.message_id LIMIT ?`
		args := []any{batchSize}
		if haveCursor {
			query = `SELECT b.message_id, b.body_html FROM message_bodies b
				WHERE b.message_id > ? AND b.body_html <> '' AND EXISTS (SELECT 1 FROM messages m WHERE m.id = b.message_id)
				ORDER BY b.message_id LIMIT ?`
			args = []any{afterID, batchSize}
		}
		var ids []int64
		var hiddenIDs []int64
		if err := s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
			rows, err := tx.QueryContext(ctx, query, args...)
			if err != nil {
				return fmt.Errorf("read hidden text backfill IDs: %w", err)
			}
			for rows.Next() {
				var id int64
				var bodyHTML sql.NullString
				if err := rows.Scan(&id, &bodyHTML); err != nil {
					_ = rows.Close()
					return fmt.Errorf("scan hidden text backfill ID: %w", err)
				}
				ids = append(ids, id)
				if bodyHTML.Valid {
					checked++
					if mime.HTMLHasHiddenText(bodyHTML.String) {
						flagged++
						hiddenIDs = append(hiddenIDs, id)
					}
				}
			}
			err = rows.Err()
			closeErr := rows.Close()
			if err != nil {
				return fmt.Errorf("iterate hidden text backfill IDs: %w", err)
			}
			if closeErr != nil {
				return fmt.Errorf("close hidden text backfill IDs: %w", closeErr)
			}
			for _, id := range hiddenIDs {
				if _, err := tx.ExecContext(ctx, `UPDATE messages SET hidden_text_present = TRUE
					WHERE id = ? AND hidden_text_present = FALSE`, id); err != nil {
					return fmt.Errorf("backfill hidden text flag %d: %w", id, err)
				}
			}
			if len(ids) < batchSize {
				// Record completion with the cursor's removal, so a crash between them
				// can't lose both and restart the walk from the first message.
				if _, err := tx.ExecContext(ctx, `DELETE FROM archive_metadata WHERE key = ?`,
					hiddenTextBackfillCursorKey); err != nil {
					return fmt.Errorf("clear hidden text backfill cursor: %w", err)
				}
				return s.markMigrationAppliedContext(ctx, tx, migrationMessagesHiddenTextBackfill, 1)
			}
			if _, err := tx.ExecContext(ctx, `INSERT INTO archive_metadata (key, value) VALUES (?, ?)
				ON CONFLICT (key) DO UPDATE SET value = excluded.value`,
				hiddenTextBackfillCursorKey, strconv.FormatInt(ids[len(ids)-1], 10)); err != nil {
				return fmt.Errorf("save hidden text backfill cursor: %w", err)
			}
			return nil
		}); err != nil {
			return err
		}
		if len(ids) < batchSize {
			if time.Since(started) >= 30*time.Second {
				slog.Info("backfilled hidden text flags",
					slog.Int64("checked", checked),
					slog.Int64("flagged", flagged),
					slog.Duration("elapsed", time.Since(started)))
			}
			return nil
		}
		afterID, haveCursor = ids[len(ids)-1], true
		// Time-throttled so a small archive logs nothing during startup.
		if time.Since(lastLog) >= 30*time.Second {
			slog.Info("backfilling hidden text flags",
				slog.Int64("checked", checked),
				slog.Int64("flagged", flagged),
				slog.Int64("checked_to_id", afterID),
				slog.Duration("elapsed", time.Since(started)))
			lastLog = time.Now()
		}
	}
}

func (s *Store) backfillSyncRunResumeMetadata(
	ctx context.Context, tx *loggedTx,
) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE sync_runs
		SET sync_type = CASE (
			SELECT source_type FROM sources WHERE sources.id = sync_runs.source_id
		)
			WHEN 'mbox' THEN 'import-mbox'
			WHEN 'apple-mail' THEN 'import-emlx'
			WHEN 'pst' THEN 'import-pst'
			WHEN 'gcal' THEN 'full'
			ELSE 'full'
		END
		WHERE sync_type = ''
		  AND (
			source_id IN (
				SELECT id FROM sources WHERE source_type IN ('mbox', 'apple-mail', 'pst')
			)
			OR (
				cursor_before LIKE '{"kind":"gcal_full_v1","page_token":%'
				AND source_id IN (
					SELECT id FROM sources WHERE source_type = 'gcal'
				)
			)
			OR (
				status IN ('running', 'failed')
				AND cursor_before IS NOT NULL AND cursor_before != ''
				AND cursor_after IS NOT NULL AND cursor_after != ''
				AND source_id IN (
					SELECT id FROM sources WHERE source_type IN ('', 'gmail')
				)
			)
		  )
	`); err != nil {
		return fmt.Errorf("backfill sync run types: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE sync_runs
		SET request_fingerprint = ?
		WHERE request_fingerprint IS NULL
		  AND sync_type = 'full'
		  AND status IN ('running', 'failed')
		  AND cursor_after IS NOT NULL
		  AND cursor_after != ''
		  AND source_id IN (
			SELECT id FROM sources WHERE source_type IN ('', 'gmail')
		  )
	`, GmailHistoryRecoveryRequestFingerprint); err != nil {
		return fmt.Errorf("backfill Gmail history recovery request fingerprints: %w", err)
	}
	return nil
}

func (s *Store) classifyLegacyGmailChats(ctx context.Context, tx *loggedTx) error {
	if _, err := tx.ExecContext(ctx, `
		UPDATE conversations
		SET conversation_type = 'chat', updated_at = `+s.dialect.Now()+`
		WHERE conversation_type = 'email_thread'
		  AND id IN (
			SELECT m.conversation_id
			FROM labels label
			JOIN sources source ON source.id = label.source_id
			JOIN message_labels ml ON ml.label_id = label.id
			JOIN messages m ON m.id = ml.message_id AND m.source_id = source.id
			WHERE source.source_type = 'gmail'
			  AND label.source_label_id = 'CHAT'
			  AND m.message_type = 'email'
		  )
	`); err != nil {
		return fmt.Errorf("classify legacy Gmail chat conversations: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		UPDATE messages
		SET message_type = ?
		WHERE message_type = 'email'
		  AND id IN (
			SELECT ml.message_id
			FROM labels label
			JOIN sources source ON source.id = label.source_id
			JOIN message_labels ml ON ml.label_id = label.id
			JOIN messages candidate ON candidate.id = ml.message_id
				AND candidate.source_id = source.id
			WHERE source.source_type = 'gmail'
			  AND label.source_label_id = 'CHAT'
		  )
	`, MessageTypeGoogleChat); err != nil {
		return fmt.Errorf("classify legacy Gmail chat messages: %w", err)
	}
	return nil
}

type legacyOrganizationDomainIdentifier struct {
	id, organizationID int64
	stored, canonical  string
	active             bool
}

func (s *Store) canonicalizeLegacyOrganizationDomains(
	ctx context.Context, tx *loggedTx,
) error {
	affectedOrganizations := make(map[int64]struct{})
	rows, err := tx.QueryContext(ctx, `
		SELECT id, primary_domain
		FROM organizations
		WHERE primary_domain IS NOT NULL
		ORDER BY id
	`)
	if err != nil {
		return fmt.Errorf("list legacy organization primary domains: %w", err)
	}
	type primaryDomainUpdate struct {
		id        int64
		canonical string
	}
	var primaryUpdates []primaryDomainUpdate
	for rows.Next() {
		var id int64
		var stored string
		if err := rows.Scan(&id, &stored); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan legacy organization primary domain: %w", err)
		}
		canonical := NormalizeDomain(stored)
		if canonical != "" && canonical != stored {
			primaryUpdates = append(primaryUpdates, primaryDomainUpdate{id, canonical})
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate legacy organization primary domains: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close legacy organization primary domains: %w", err)
	}

	for _, update := range primaryUpdates {
		if _, err := tx.ExecContext(ctx, `
			UPDATE organizations
			SET primary_domain = ?
			WHERE id = ?
		`, update.canonical, update.id); err != nil {
			return fmt.Errorf("canonicalize organization %d primary domain: %w", update.id, err)
		}
		affectedOrganizations[update.id] = struct{}{}
	}

	rows, err = tx.QueryContext(ctx, `
		SELECT id, organization_id, normalized_value,
		       active_until IS NULL AND superseded_at IS NULL AS active
		FROM organization_identifiers
		WHERE identifier_kind = 'domain'
		ORDER BY organization_id, id
	`)
	if err != nil {
		return fmt.Errorf("list legacy organization domain identifiers: %w", err)
	}
	var identifiers []legacyOrganizationDomainIdentifier
	for rows.Next() {
		var identifier legacyOrganizationDomainIdentifier
		if err := rows.Scan(
			&identifier.id, &identifier.organizationID, &identifier.stored,
			&identifier.active,
		); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan legacy organization domain identifier: %w", err)
		}
		identifier.canonical = NormalizeDomain(identifier.stored)
		if identifier.canonical == "" {
			continue
		}
		identifiers = append(identifiers, identifier)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate legacy organization domain identifiers: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close legacy organization domain identifiers: %w", err)
	}

	type collisionKey struct {
		organizationID int64
		canonical      string
	}
	winners := make(map[collisionKey]int)
	var losers []int
	for index, identifier := range identifiers {
		if !identifier.active {
			continue
		}
		key := collisionKey{identifier.organizationID, identifier.canonical}
		winnerIndex, found := winners[key]
		if !found {
			winners[key] = index
			continue
		}
		winner := identifiers[winnerIndex]
		if identifier.stored == identifier.canonical && winner.stored != winner.canonical {
			losers = append(losers, winnerIndex)
			winners[key] = index
			continue
		}
		losers = append(losers, index)
	}

	now := time.Now().UTC()
	for _, index := range losers {
		identifier := identifiers[index]
		if _, err := tx.ExecContext(ctx, `
			UPDATE organization_identifiers
			SET active_until = CASE
			      WHEN active_from IS NULL OR active_from <= ? THEN ?
			      ELSE active_until
			    END,
			    superseded_at = ?,
			    updated_at = `+s.dialect.Now()+`
			WHERE id = ?
			  AND active_until IS NULL AND superseded_at IS NULL
		`, now, now, now, identifier.id); err != nil {
			return fmt.Errorf("retire colliding organization domain identifier %d: %w",
				identifier.id, err)
		}
		affectedOrganizations[identifier.organizationID] = struct{}{}
	}

	for _, identifier := range identifiers {
		if identifier.canonical == identifier.stored {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			UPDATE organization_identifiers
			SET normalized_value = ?
			WHERE id = ?
		`, identifier.canonical, identifier.id); err != nil {
			return fmt.Errorf("canonicalize organization domain identifier %d: %w",
				identifier.id, err)
		}
		if identifier.active {
			affectedOrganizations[identifier.organizationID] = struct{}{}
		}
	}
	organizationIDs := make([]int64, 0, len(affectedOrganizations))
	for organizationID := range affectedOrganizations {
		organizationIDs = append(organizationIDs, organizationID)
	}
	organizationPlaceholders, args := sortedIDPlaceholders(organizationIDs)
	if organizationPlaceholders == "" {
		return nil
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE organizations
		SET revision = revision + 1, updated_at = `+s.dialect.Now()+`
		WHERE id IN (`+organizationPlaceholders+`)
	`, args...); err != nil {
		return fmt.Errorf("bump canonicalized organization revisions: %w", err)
	}
	if err := s.bumpEmployedPersonVCardProjectionsTx(ctx, tx, organizationIDs...); err != nil {
		return err
	}
	return nil
}

// backfillLegacyIdentityMatchSourceSupport gives pre-support-table generated
// candidates and evidence a conservative source marker. Their exact source is
// not recoverable from the old rows, so each row that has no support records is
// attached to every source that exists during the upgrade. The marker keeps
// those associations from becoming subset-export dependencies. This prevents
// the removal of one unrelated source from deleting legacy review state while
// keeping unknown provenance out of shared archives. New rows always record
// their exact support through the normal writers.
func (s *Store) backfillLegacyIdentityMatchSourceSupport(
	ctx context.Context, tx *loggedTx,
) error {
	if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.dialect.InsertOrIgnore(`
		INSERT OR IGNORE INTO identity_match_candidate_sources
			(candidate_id, source_id, is_conservative)
		SELECT candidate.id, source.id, TRUE
		FROM (
			SELECT candidate.id
			FROM identity_match_candidates candidate
			LEFT JOIN identity_match_candidate_sources support
			  ON support.candidate_id = candidate.id
			WHERE candidate.source IN ('archive_observation', 'extraction', 'enrichment')
			GROUP BY candidate.id
			HAVING COUNT(support.source_id) = 0
		) candidate
		CROSS JOIN sources source
	`)); err != nil {
		return fmt.Errorf("backfill legacy identity match candidate support: %w", err)
	}
	if _, err := tx.ExecContext(ctx, s.dialect.InsertOrIgnore(`
		INSERT OR IGNORE INTO identity_match_evidence_sources
			(evidence_id, source_id, is_conservative)
		SELECT evidence.id, source.id, TRUE
		FROM (
			SELECT evidence.id
			FROM identity_match_evidence evidence
			LEFT JOIN identity_match_evidence_sources support
			  ON support.evidence_id = evidence.id
			WHERE evidence.source IN ('archive_observation', 'extraction', 'enrichment')
			GROUP BY evidence.id
			HAVING COUNT(support.source_id) = 0
		) evidence
		CROSS JOIN sources source
	`)); err != nil {
		return fmt.Errorf("backfill legacy identity match evidence support: %w", err)
	}
	return nil
}

func backfillLegacyMessageAttributionProvenance(
	ctx context.Context,
	tx *loggedTx,
) error {
	if err := backfillLegacyCalendarAttribution(ctx, tx); err != nil {
		return err
	}

	_, err := tx.ExecContext(ctx, `
		UPDATE messages
		SET source_is_from_me = FALSE,
		    identity_is_from_me = COALESCE(is_from_me, FALSE)
		WHERE source_is_from_me IS NULL
		  AND source_id IN (
		    SELECT id
		    FROM sources
		    WHERE source_type IN ('granola', 'circleback')
		  )
	`)
	if err != nil {
		return fmt.Errorf("backfill message attribution provenance: %w", err)
	}

	_, err = tx.ExecContext(ctx, `
		UPDATE messages
		SET source_is_from_me = COALESCE(is_from_me, FALSE),
		    identity_is_from_me = FALSE
		WHERE source_is_from_me IS NULL
	`)
	if err != nil {
		return fmt.Errorf("initialize source-native message attribution provenance: %w", err)
	}

	rows, err := tx.QueryContext(ctx, `
		SELECT id
		FROM sources
		WHERE source_type IN ('granola', 'circleback')
		   OR EXISTS (
		     SELECT 1
		     FROM account_identities ai
		     WHERE ai.source_id = sources.id
		   )
	`)
	if err != nil {
		return fmt.Errorf("list identity-derived attribution sources: %w", err)
	}
	var sourceIDs []int64
	for rows.Next() {
		var sourceID int64
		if err := rows.Scan(&sourceID); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan identity-derived attribution source: %w", err)
		}
		sourceIDs = append(sourceIDs, sourceID)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate identity-derived attribution sources: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close identity-derived attribution sources: %w", err)
	}

	for _, sourceID := range sourceIDs {
		if err := refreshSourceMessageAttributionContext(ctx, tx, sourceID); err != nil {
			return fmt.Errorf("reconcile source %d attribution: %w", sourceID, err)
		}
	}
	return nil
}

func backfillLegacyCalendarAttribution(
	ctx context.Context,
	tx *loggedTx,
) error {
	var lastMessageID int64
	for {
		if err := ctx.Err(); err != nil {
			return err
		}

		rows, err := tx.QueryContext(ctx, `
			SELECT m.id, mr.raw_data, mr.compression
			FROM messages m
			JOIN sources s ON s.id = m.source_id
			JOIN message_raw mr ON mr.message_id = m.id
			WHERE m.source_is_from_me IS NULL
			  AND COALESCE(m.is_from_me, FALSE) = TRUE
			  AND s.source_type = 'gcal'
			  AND mr.raw_format = 'gcal_json'
			  AND m.id > ?
			ORDER BY m.id
			LIMIT 500
		`, lastMessageID)
		if err != nil {
			return fmt.Errorf("list legacy calendar attribution: %w", err)
		}

		var (
			batchSize  int
			messageIDs []int64
		)
		for rows.Next() {
			var (
				messageID   int64
				rawData     []byte
				compression sql.NullString
			)
			if err := rows.Scan(&messageID, &rawData, &compression); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan legacy calendar attribution: %w", err)
			}
			lastMessageID = messageID
			batchSize++
			organizerSelf, ok := legacyCalendarOrganizerSelf(rawData, compression)
			if ok && !organizerSelf {
				messageIDs = append(messageIDs, messageID)
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("iterate legacy calendar attribution: %w", err)
		}
		if err := rows.Close(); err != nil {
			return fmt.Errorf("close legacy calendar attribution: %w", err)
		}

		if err := execInChunksContext(
			ctx,
			tx,
			messageIDs,
			nil,
			`UPDATE messages
			 SET source_is_from_me = FALSE,
			     identity_is_from_me = COALESCE(is_from_me, FALSE)
			 WHERE id IN (%s)`,
		); err != nil {
			return fmt.Errorf("backfill calendar attribution provenance: %w", err)
		}
		if batchSize < 500 {
			return nil
		}
	}
}

func legacyCalendarOrganizerSelf(
	rawData []byte,
	compression sql.NullString,
) (bool, bool) {
	if compression.Valid && compression.String == "zlib" {
		reader, err := zlib.NewReader(bytes.NewReader(rawData))
		if err != nil {
			return false, false
		}
		defer func() { _ = reader.Close() }()
		rawData, err = io.ReadAll(reader)
		if err != nil {
			return false, false
		}
	}

	var event struct {
		Organizer *struct {
			Self bool `json:"self"`
		} `json:"organizer"`
	}
	if err := json.Unmarshal(rawData, &event); err != nil || event.Organizer == nil {
		return false, false
	}
	return event.Organizer.Self, true
}

// ensureMigrationLedgerVersionColumn adds the ledger version column before
// InitSchemaContext issues its first version-aware ledger query.
func (s *Store) ensureMigrationLedgerVersionColumn(ctx context.Context) error {
	statement := `ALTER TABLE applied_migrations ADD COLUMN version INTEGER NOT NULL DEFAULT 1`
	if s.IsPostgreSQL() {
		statement = `ALTER TABLE applied_migrations ADD COLUMN IF NOT EXISTS version INTEGER NOT NULL DEFAULT 1`
	}
	if _, err := s.db.ExecContext(ctx, statement); err != nil &&
		!s.dialect.IsDuplicateColumnError(err) {
		return fmt.Errorf("add migration ledger version: %w", err)
	}
	return nil
}

const markMigrationAppliedSQL = `
	INSERT INTO applied_migrations (name, version) VALUES (?, ?)
	ON CONFLICT (name) DO UPDATE SET
		version = excluded.version,
		applied_at = CURRENT_TIMESTAMP
	WHERE applied_migrations.version < excluded.version`

func (s *Store) markMigrationAppliedContext(
	ctx context.Context, q contextStatementQuerier, name string, version int,
) error {
	_, err := q.ExecContext(ctx, markMigrationAppliedSQL, name, version)
	if err != nil {
		return fmt.Errorf("mark migration %q applied: %w", name, err)
	}
	return nil
}

// IsMigrationApplied reports whether the named one-time data migration has
// reached version 1.
func (s *Store) IsMigrationApplied(name string) (bool, error) {
	return s.IsMigrationAppliedContext(context.Background(), name, 1)
}

// IsMigrationAppliedContext reports whether the named migration has reached
// the requested positive minimum implementation version.
func (s *Store) IsMigrationAppliedContext(
	ctx context.Context, name string, minimumVersion int,
) (bool, error) {
	if minimumVersion < 1 {
		return false, fmt.Errorf("migration version must be positive, got %d", minimumVersion)
	}
	var count int
	err := s.db.QueryRowContext(ctx,
		`SELECT COUNT(*) FROM applied_migrations WHERE name = ? AND version >= ?`,
		name, minimumVersion,
	).Scan(&count)
	if err != nil {
		return false, fmt.Errorf("check migration %q: %w", name, err)
	}
	return count > 0, nil
}

// MarkMigrationApplied records that version 1 of a migration has run without
// replacing a higher recorded version.
func (s *Store) MarkMigrationApplied(name string) error {
	return s.MarkMigrationAppliedContext(context.Background(), name, 1)
}

// MarkMigrationAppliedContext records a successfully applied positive migration
// version. It preserves the highest recorded version and only updates the
// timestamp when the version increases.
func (s *Store) MarkMigrationAppliedContext(
	ctx context.Context, name string, version int,
) error {
	if version < 1 {
		return fmt.Errorf("migration version must be positive, got %d", version)
	}
	return s.markMigrationAppliedContext(ctx, s.db, name, version)
}

// colonFreeSuffixSQL matches names that extend a prefix with a remainder free
// of colons, the same guard source merges use for rederive ledger keys.
const colonFreeSuffixSQL = `SUBSTR(name, 1, LENGTH(?)) = ? AND SUBSTR(name, LENGTH(?) + 1) NOT LIKE '%:%'`

// NextMigrationKeyContext returns the first recorded ledger name after `after`
// that extends prefix with a colon-free remainder, or "" when none remains.
// A name whose version was lowered to 0 counts as not recorded.
func (s *Store) NextMigrationKeyContext(ctx context.Context, prefix, after string) (string, error) {
	var name string
	err := s.db.QueryRowContext(ctx, `SELECT name FROM applied_migrations
		WHERE `+colonFreeSuffixSQL+` AND name > ? ORDER BY name LIMIT 1`, prefix, prefix, prefix, after).Scan(&name)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", fmt.Errorf("next migration after %q: %w", after, err)
	}
	return name, nil
}

// ReplaceMigrationContext atomically deletes ledger name old and records
// version 1 of name replacement. Either name may be empty to skip that step.
func (s *Store) ReplaceMigrationContext(ctx context.Context, old, replacement string) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		if old != "" {
			if _, err := tx.ExecContext(ctx, `DELETE FROM applied_migrations WHERE name = ?`, old); err != nil {
				return fmt.Errorf("forget migration %q: %w", old, err)
			}
		}
		if replacement == "" {
			return nil
		}
		return s.markMigrationAppliedContext(ctx, tx, replacement, 1)
	})
}

// ForgetMigrationsContext deletes ledger name and every name extending
// name+"#" with a colon-free remainder in one statement.
func (s *Store) ForgetMigrationsContext(ctx context.Context, name string) error {
	prefix := name + "#"
	if _, err := s.db.ExecContext(ctx, `DELETE FROM applied_migrations
		WHERE name = ? OR (`+colonFreeSuffixSQL+`)`, name, prefix, prefix, prefix); err != nil {
		return fmt.Errorf("forget migration %q: %w", name, err)
	}
	return nil
}

// backfillPersonFactOutcomes records only outcomes proved by the old ledger.
func (s *Store) backfillPersonFactOutcomes(ctx context.Context) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		rows, err := tx.QueryContext(ctx, `SELECT d.id, d.action, d.reason, c.relation, d.projection_kind, d.projection_row_id
			FROM person_fact_decisions d LEFT JOIN person_fact_claims c ON c.id = d.claim_id WHERE d.outcome IS NULL`)
		if err != nil {
			return fmt.Errorf("read old fact decisions: %w", err)
		}
		type update struct {
			id      int64
			outcome personfacts.DecisionOutcome
		}
		var updates []update
		for rows.Next() {
			var id int64
			var decision personfacts.Decision
			var relation, projectionKind sql.NullString
			var projection sql.NullInt64
			if err := rows.Scan(&id, &decision.Action, &decision.Reason, &relation, &projectionKind, &projection); err != nil {
				_ = rows.Close()
				return err
			}
			if projectionKind.Valid && projection.Valid {
				decision.Projection = &personfacts.ProjectionRef{Kind: projectionKind.String, RowID: projection.Int64}
			}
			outcome, known := personfacts.DecisionOutcomeFor(personfacts.OutcomeFacts{Decision: decision, Relation: personfacts.ClaimRelation(relation.String), Historical: true})
			if known {
				updates = append(updates, update{id, outcome})
			}
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return err
		}
		if err := rows.Close(); err != nil {
			return err
		}
		for _, item := range updates {
			if _, err := tx.ExecContext(ctx, `UPDATE person_fact_decisions SET outcome = ? WHERE id = ? AND outcome IS NULL`, item.outcome, item.id); err != nil {
				return fmt.Errorf("backfill fact decision %d: %w", item.id, err)
			}
		}
		return nil
	})
}

// backfillPersonFactEvidenceCitedMessage records the cited message of evidence
// written before the column existed and indexes it.
func (s *Store) backfillPersonFactEvidenceCitedMessage(ctx context.Context) error {
	const batch = 1000
	for after, more := int64(0), true; more; {
		err := s.withTxContext(ctx, func(tx *loggedTx) error {
			rows, err := tx.QueryContext(ctx, `SELECT id, source_ref FROM person_fact_evidence
				WHERE source_class = 'archive' AND cited_message_id IS NULL AND id > ?
				ORDER BY id LIMIT ?`, after, batch)
			if err != nil {
				return fmt.Errorf("read uncited person fact evidence: %w", err)
			}
			cited := map[int64]int64{}
			n := 0
			for rows.Next() {
				var id int64
				var sourceRef string
				if err := rows.Scan(&id, &sourceRef); err != nil {
					_ = rows.Close()
					return err
				}
				n++
				after = id
				if ref, err := peoplesweep.DecodePersonSweepEvidenceRef(sourceRef); err == nil {
					cited[id] = ref.MessageID
				}
			}
			if err := errors.Join(rows.Err(), rows.Close()); err != nil {
				return err
			}
			more = n == batch
			for id, messageID := range cited {
				if _, err := tx.ExecContext(ctx, `UPDATE person_fact_evidence SET cited_message_id = ? WHERE id = ?`, messageID, id); err != nil {
					return fmt.Errorf("backfill person fact evidence %d: %w", id, err)
				}
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	if _, err := s.db.ExecContext(ctx, `CREATE INDEX IF NOT EXISTS idx_person_fact_evidence_cited_message
		ON person_fact_evidence(cited_message_id)`); err != nil {
		return fmt.Errorf("index person fact evidence by cited message: %w", err)
	}
	return s.queueMessagesMovedBeforeUpgrade(ctx)
}

// queueMessagesMovedBeforeUpgrade queues the people of evidence whose cited
// message now sits outside a Full room. Moves before this release left no
// refresh behind, so a fact can still rest on such a message.
func (s *Store) queueMessagesMovedBeforeUpgrade(ctx context.Context) error {
	return s.withConversationPolicyWrite(ctx, func(tx *loggedTx) error {
		return s.queueMovedMessagePeopleTx(ctx, tx, `FROM person_fact_evidence e JOIN messages m ON m.id = e.cited_message_id
			WHERE NOT `+FullMessageWhere("m"))
	})
}

// queueMovedMessagePeopleTx queues the messages that evidence (alias e) cites
// in the given FROM and WHERE clauses for a people refresh, and wakes the
// cleanup consumer. It advances the policy revision once, so the refresh is not
// skipped as a replay of an earlier resolution of the same room, and does
// nothing when no evidence is selected. It also bumps the revision of
// enrichment-authorized people who cite them.
func (s *Store) queueMovedMessagePeopleTx(ctx context.Context, tx *loggedTx, evidenceFrom string, args ...any) error {
	var selected bool
	if err := tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 `+evidenceFrom+`)`, args...).Scan(&selected); err != nil || !selected {
		return err
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO archive_metadata(key,value) VALUES (?,'1')
		ON CONFLICT(key) DO UPDATE SET value=CAST(CAST(archive_metadata.value AS BIGINT)+1 AS TEXT)`, conversationPolicyRevisionKey); err != nil {
		return fmt.Errorf("advance policy revision for moved messages: %w", err)
	}
	// Fence in-flight enrichment lookups built from the old rooms: they check
	// the person's revision at dispatch and at result commit.
	if _, err := tx.ExecContext(ctx, `UPDATE persons SET revision = revision + 1, updated_at = `+s.dialect.Now()+`
		WHERE id IN (SELECT e.person_id `+evidenceFrom+`) AND `+personEnrichmentAuthorizedSQL("persons.id"), args...); err != nil {
		return fmt.Errorf("fence person enrichment for moved messages: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO conversation_policy_people_refresh_messages(message_id, policy_revision)
		SELECT DISTINCT e.cited_message_id, (SELECT CAST(value AS BIGINT) FROM archive_metadata WHERE key=?)
		`+evidenceFrom+`
		ON CONFLICT(message_id) DO UPDATE SET policy_revision=excluded.policy_revision`,
		append([]any{conversationPolicyRevisionKey}, args...)...); err != nil {
		return fmt.Errorf("queue moved message people refresh: %w", err)
	}
	_, err := tx.ExecContext(ctx, advanceConversationPolicyCleanupSQL)
	return err
}
