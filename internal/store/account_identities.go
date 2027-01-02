package store

import (
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store/activityrecord"
	"go.kenn.io/msgvault/internal/store/dbcore"
)

const accountIdentityRevisionKey = dbcore.AccountIdentityRevisionKey

// AccountIdentityRevision returns the current account-identity revision (0
// if never bumped). Unlike IdentityRevision (which also bumps on plain
// participant link/unlink and covers the cheap owner_participants/
// participant_clusters refresh), this revision increments only on identity
// mutations that invalidate baked message data: AddAccountIdentity or
// RemoveAccountIdentity actually changing which participants are owners for
// a source, and participant merges (MergeParticipants, mergeParticipant)
// repointing messages.sender_id. Either invalidates the is_from_me flag
// baked into every message Parquet shard at export time, so callers use
// this revision to detect when a full cache rebuild (not the lightweight
// identity-only refresh) is required.
func (s *Store) AccountIdentityRevision() (int64, error) {
	return dbcore.AccountIdentityRevision(context.Background(), s.db)
}

// AccountIdentityRevisionContext is the request-aware form of
// AccountIdentityRevision.
func (s *Store) AccountIdentityRevisionContext(ctx context.Context) (int64, error) {
	return readArchiveMetadataRevisionContext(ctx, s.db, accountIdentityRevisionKey, "account identity")
}

// bumpAccountIdentityRevisionContext increments the account-identity revision
// inside tx, seeding the row with 0 first if it does not exist yet. Follows
// bumpIdentityRevision's approach in participant_links.go. Callers are the
// identity mutations that invalidate baked message data: AddAccountIdentity,
// RemoveAccountIdentity, and the participant-merge paths (MergeParticipants,
// mergeParticipant); none of them expose the new value, so unlike
// bumpIdentityRevision this returns only an error.
func (s *Store) bumpAccountIdentityRevisionContext(ctx context.Context, tx *loggedTx) error {
	if _, err := tx.ExecContext(ctx, s.dialect.InsertOrIgnore(
		`INSERT OR IGNORE INTO archive_metadata (key, value) VALUES (?, '0')`),
		accountIdentityRevisionKey); err != nil {
		return fmt.Errorf("seed account identity revision: %w", err)
	}
	var revision int64
	if err := tx.QueryRowContext(ctx,
		`UPDATE archive_metadata SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT)
		 WHERE key = ? RETURNING CAST(value AS INTEGER)`,
		accountIdentityRevisionKey).Scan(&revision); err != nil {
		return fmt.Errorf("bump account identity revision: %w", err)
	}
	if err := dbcore.SetMetadataValue(ctx, tx,
		activityrecord.GlobalAccountRevisionKey,
		strconv.FormatInt(revision, 10)); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM archive_metadata WHERE key >= ? AND key < ?`,
		activityrecord.SourceAccountRevisionPrefix,
		activityrecord.SourceAccountRevisionUpper); err != nil {
		return fmt.Errorf("clear subsumed source activity account revisions: %w", err)
	}
	return nil
}

// bumpAccountIdentityRevisionForSourceContext increments the archive-wide
// account-identity revision while constraining activity spine invalidation to
// sourceID. Account identities only match messages within their own source, so
// unrelated sources do not need to be reprojected.
func (s *Store) bumpAccountIdentityRevisionForSourceContext(
	ctx context.Context,
	tx *loggedTx,
	sourceID int64,
) error {
	if sourceID <= 0 {
		return s.bumpAccountIdentityRevisionContext(ctx, tx)
	}
	if _, err := tx.ExecContext(ctx, s.dialect.InsertOrIgnore(
		`INSERT OR IGNORE INTO archive_metadata (key, value) VALUES (?, '0')`),
		accountIdentityRevisionKey); err != nil {
		return fmt.Errorf("seed account identity revision: %w", err)
	}
	oldRevision, err := dbcore.AccountIdentityRevision(ctx, tx)
	if err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, s.dialect.InsertOrIgnore(
		`INSERT OR IGNORE INTO archive_metadata (key, value) VALUES (?, ?)`),
		activityrecord.GlobalAccountRevisionKey,
		strconv.FormatInt(oldRevision, 10)); err != nil {
		return fmt.Errorf("freeze global activity account revision: %w", err)
	}
	var revision int64
	if err := tx.QueryRowContext(ctx,
		`UPDATE archive_metadata SET value = CAST(CAST(value AS INTEGER) + 1 AS TEXT)
		 WHERE key = ? RETURNING CAST(value AS INTEGER)`,
		accountIdentityRevisionKey).Scan(&revision); err != nil {
		return fmt.Errorf("bump account identity revision: %w", err)
	}
	return dbcore.SetMetadataValue(ctx, tx,
		activityrecord.SourceAccountRevisionKey(sourceID),
		strconv.FormatInt(revision, 10))
}

// AccountIdentity is one confirmed "me" address for one source.
type AccountIdentity struct {
	SourceID     int64
	Address      string
	SourceSignal string
	ConfirmedAt  time.Time
}

// Callers comparing identifiers must use NormalizeIdentifierForCompare or
// EqualIdentifier; raw string equality violates the case-insensitive email
// and case-preserving non-email contract.
// looksLikeEmail returns true for tokens that have the shape of an
// email address. Emails are matched case-insensitively in the identity
// store; other identifier shapes (phone E.164, Matrix MXIDs like
// "@user:server.org", Slack/IRC handles) preserve case. The check is:
// at least one "@" not at index 0 and the substring after the last "@"
// contains a ".". This excludes Matrix MXIDs (which start with "@")
// and bare handles, and accepts conventional emails.
func looksLikeEmail(addr string) bool {
	at := strings.LastIndex(addr, "@")
	if at <= 0 || at == len(addr)-1 {
		return false
	}
	return strings.Contains(addr[at+1:], ".")
}

// AddAccountIdentity confirms an identifier for one source.
//
// Behavior:
//   - If (source_id, address) does not exist: insert with the given signal
//     and confirmed_at = now. An empty signal inserts an empty source_signal.
//   - If it exists and the signal is already in the row's source_signal set:
//     no-op.
//   - If it exists and the signal is not yet in the set: add it (set is kept
//     sorted alphabetically, comma-delimited). confirmed_at is NOT updated;
//     it records first confirmation.
//   - Empty signal on an existing row: no-op (no new evidence to record).
//   - All-whitespace identifier: no-op (returns nil).
//   - Comma in signal: error. Comma is reserved as the in-column delimiter.
//
// The function trims the identifier; case is preserved (the identifier
// column accommodates email, phone E.164, and synthetic identifiers like
// chat handles where case can be significant).
//
// Confirming a brand new (source_id, address) pair changes which participants
// are owners for the source. The same transaction repairs is_from_me in the
// primary store and bumps both the identity revision (the owner_participants
// cache dataset depends on it) and the account-identity revision (Parquet
// shards bake the flag and need a full cache rebuild). Merging a new signal
// into an already-confirmed address does not change that mapping, so it leaves
// attribution and both revisions untouched.
//
// Concurrency: the read-modify-write runs inside a transaction that first
// takes lockIdentityMutationTx's write lock, mirroring LinkParticipants so
// every identity mutation serializes against the others. PostgreSQL also
// takes a row-level lock on the account_identities row with
// SELECT ... FOR UPDATE so the merge sees the latest committed value.
// On a still-empty row two callers may both fall through INSERT — the
// unique-key violation is caught by the retry loop, which then sees the
// other writer's row and merges into it.
func (s *Store) AddAccountIdentity(sourceID int64, address, signal string) error {
	return s.AddAccountIdentityContext(context.Background(), sourceID, address, signal)
}

// AddAccountIdentityContext is the request-aware form of AddAccountIdentity.
func (s *Store) AddAccountIdentityContext(
	ctx context.Context,
	sourceID int64,
	address, signal string,
) error {
	return s.addAccountIdentityContext(
		ctx,
		sourceID,
		address,
		signal,
		func(ctx context.Context, tx *loggedTx, address string) error {
			return refreshIdentityMessageAttributionContext(ctx, tx, sourceID, []string{address}, "")
		},
	)
}

// AddAccountIdentityAndRefreshMessageAttributionContext confirms an identity
// and, only when the identity is brand new, marks matching earlier messages in
// the source as sent by the account. Identity creation and attribution repair
// run in the same transaction. excludeSourceMessageID keeps the meeting
// currently being retried on its normal persistence path.
func (s *Store) AddAccountIdentityAndRefreshMessageAttributionContext(
	ctx context.Context,
	sourceID int64,
	address, signal, excludeSourceMessageID string,
) error {
	return s.addAccountIdentityContext(
		ctx,
		sourceID,
		address,
		signal,
		func(ctx context.Context, tx *loggedTx, address string) error {
			return refreshIdentityMessageAttributionContext(
				ctx, tx, sourceID, []string{address}, excludeSourceMessageID,
			)
		},
	)
}

type accountIdentityInsertHook func(context.Context, *loggedTx, string) error

func (s *Store) addAccountIdentityContext(
	ctx context.Context,
	sourceID int64,
	address, signal string,
	onInsert accountIdentityInsertHook,
) error {
	addr := strings.TrimSpace(address)
	if addr == "" {
		return nil
	}
	if strings.Contains(signal, ",") {
		return fmt.Errorf("signal names cannot contain commas: %q", signal)
	}
	match := newIdentifierMatch(addr)

	const maxAttempts = 5
	for range maxAttempts {
		if err := ctx.Err(); err != nil {
			return err
		}
		err := s.addAccountIdentityOnce(ctx, sourceID, addr, signal, match, onInsert)
		if err == nil {
			return nil
		}
		if !s.dialect.IsConflictError(err) && !s.dialect.IsBusyError(err) {
			return err
		}
	}
	return fmt.Errorf("add account identity: gave up after %d retries", maxAttempts)
}

// addAccountIdentityOnce runs one merge attempt in a writer-locked
// transaction. The caller's retry loop handles unique-violation
// (concurrent INSERT race) and busy/snapshot errors (SQLite).
func (s *Store) addAccountIdentityOnce(
	ctx context.Context,
	sourceID int64,
	addr, signal string,
	match identifierMatch,
	onInsert accountIdentityInsertHook,
) error {
	var pending []int64
	err := s.withAttributionTxContext(ctx, attributionLock{Exclusive: true}, func(tx *loggedTx) error {
		pending = nil
		added, err := s.mergeAccountIdentitySignalsTx(ctx, tx, sourceID, addr, []string{signal}, match)
		if err != nil {
			return err
		}
		if added {
			if _, err := s.bumpIdentityRevisionScopedContext(ctx, tx); err != nil {
				return err
			}
			if err := s.bumpAccountIdentityRevisionForSourceContext(ctx, tx, sourceID); err != nil {
				return err
			}
			if onInsert != nil {
				if err := onInsert(ctx, tx, addr); err != nil {
					return err
				}
			}
			pending, err = s.markAccountAttributionPendingForAddressesTx(ctx, tx, sourceID, []string{addr})
			return err
		}
		return nil
	})
	if err != nil {
		return err
	}
	s.deriveAccountAttributionAfterCommit(ctx, sourceID, pending)
	return nil
}

// mergeAccountIdentitySignalsTx applies the row-level insert/signal-merge
// semantics shared by the single and batched confirmation paths. The caller
// must already hold lockIdentityMutationTxContext's writer lock. It reports
// whether a new ownership row was inserted; revision policy stays with the
// transaction owner so a batch can bump once per chunk.
func (s *Store) mergeAccountIdentitySignalsTx(
	ctx context.Context,
	tx *loggedTx,
	sourceID int64,
	addr string,
	signals []string,
	match identifierMatch,
) (bool, error) {
	inserted, _, err := s.mergeAccountIdentitySignalsTxWith(ctx, tx, sourceID, addr, signals, match, true)
	return inserted, err
}

// mergeAccountIdentitySignalsTxWith is the row-level merge. When allowInsert is
// false an absent row is left alone rather than created, which is what makes
// the refresh paths incapable of confirming ownership: the check happens inside
// the same writer-locked transaction as the write, so a removal that lands
// after the caller read the confirmed set cannot be undone. It reports whether
// a row was inserted and whether one was present to merge into.
//
// The lookup keys on address_key, the persisted comparison-canonical form,
// so both backends match under the same Go-owned rule and the partial unique
// index on (source_id, address_key) can reject a concurrent case-variant
// insert (the retry loop in the callers then re-reads and merges). Rows
// written by binaries that predate the column carry address_key = ” until
// the next store open repairs them; the fallback predicate matches those
// under the legacy case-aware rule so an in-session legacy row is merged
// into (and promoted to keyed) rather than shadowed by an insert that would
// then collide on the raw-bytes primary key. ORDER BY prefers the keyed row
// when a legacy duplicate coexists; the unique index guarantees at most one
// keyed row per key.
func (s *Store) mergeAccountIdentitySignalsTxWith(
	ctx context.Context,
	tx *loggedTx,
	sourceID int64,
	addr string,
	signals []string,
	match identifierMatch,
	allowInsert bool,
) (inserted, present bool, err error) {
	key := NormalizeIdentifierForCompare(addr)
	var existingAddr, existingKey, existing string
	selectSQL := `SELECT address, address_key, source_signal FROM account_identities
		WHERE source_id = ? AND (address_key = ?
			OR (address_key = '' AND ` + match.WhereClause("address") + `))
		ORDER BY address_key DESC LIMIT 1` + s.dialect.SelectForUpdate()
	err = tx.QueryRowContext(ctx, selectSQL, sourceID, key, match.BindValue()).
		Scan(&existingAddr, &existingKey, &existing)
	switch {
	case errors.Is(err, sql.ErrNoRows):
		if !allowInsert {
			return false, false, nil
		}
		merged := ""
		for _, signal := range signals {
			merged = mergeSignalSet(merged, signal)
		}
		if _, err := tx.ExecContext(ctx,
			`INSERT INTO account_identities (source_id, address, address_key, source_signal)
				VALUES (?, ?, ?, ?)`,
			sourceID, addr, key, merged,
		); err != nil {
			return false, false, fmt.Errorf("insert account identity: %w", err)
		}
		return true, true, nil
	case err != nil:
		return false, false, fmt.Errorf("read existing source_signal: %w", err)
	default:
		merged := existing
		for _, signal := range signals {
			merged = mergeSignalSet(merged, signal)
		}
		wantKey := NormalizeIdentifierForCompare(existingAddr)
		if merged != existing || existingKey != wantKey {
			if _, err := tx.ExecContext(ctx,
				`UPDATE account_identities SET source_signal = ?, address_key = ?
					WHERE source_id = ? AND address = ?`,
				merged, wantKey, sourceID, existingAddr,
			); err != nil {
				return false, true, fmt.Errorf("update source_signal: %w", err)
			}
		}
		return false, true, nil
	}
}

// MergeConfirmedAccountIdentitySignalsContext merges evidence into identities
// the source has already confirmed and never creates one. Candidates whose
// ownership row is absent are skipped, so a refresh that scanned the archive
// against a stale confirmed set cannot resurrect an identity removed while it
// ran. Signal-only merges preserve revisions and confirmed_at, so no revision
// is bumped and message attribution is left untouched.
func (s *Store) MergeConfirmedAccountIdentitySignalsContext(
	ctx context.Context,
	sourceID int64,
	candidates []IdentityConfirmation,
) ([]IdentityConfirmationOutcome, error) {
	normalized, err := normalizeIdentityConfirmations(candidates)
	if err != nil {
		return nil, err
	}
	outcomes := make([]IdentityConfirmationOutcome, 0, len(normalized))
	for start := 0; start < len(normalized); start += identityConfirmationChunkSize {
		if err := ctx.Err(); err != nil {
			return outcomes, err
		}
		end := min(start+identityConfirmationChunkSize, len(normalized))
		chunkOutcomes, err := s.mergeConfirmedAccountIdentityChunk(ctx, sourceID, normalized[start:end])
		if err != nil {
			return outcomes, err
		}
		outcomes = append(outcomes, chunkOutcomes...)
	}
	return outcomes, nil
}

func (s *Store) mergeConfirmedAccountIdentityChunk(
	ctx context.Context,
	sourceID int64,
	confirmations []normalizedIdentityConfirmation,
) ([]IdentityConfirmationOutcome, error) {
	const maxAttempts = 5
	for range maxAttempts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		outcomes, err := s.mergeConfirmedAccountIdentityChunkOnce(ctx, sourceID, confirmations)
		if err == nil {
			return outcomes, nil
		}
		if !s.dialect.IsConflictError(err) && !s.dialect.IsBusyError(err) {
			return nil, err
		}
	}
	return nil, fmt.Errorf("merge confirmed account identity signals: gave up after %d retries", maxAttempts)
}

func (s *Store) mergeConfirmedAccountIdentityChunkOnce(
	ctx context.Context,
	sourceID int64,
	confirmations []normalizedIdentityConfirmation,
) ([]IdentityConfirmationOutcome, error) {
	outcomes := make([]IdentityConfirmationOutcome, 0, len(confirmations))
	err := s.withAttributionTxContext(ctx, attributionLock{Exclusive: true}, func(tx *loggedTx) error {
		for _, confirmation := range confirmations {
			_, present, err := s.mergeAccountIdentitySignalsTxWith(
				ctx,
				tx,
				sourceID,
				confirmation.identifier,
				confirmation.signals,
				newIdentifierMatch(confirmation.identifier),
				false,
			)
			if err != nil {
				return err
			}
			if !present {
				continue
			}
			outcomes = append(outcomes, IdentityConfirmationOutcome{
				Identifier: confirmation.identifier,
				Added:      false,
				Signals:    confirmation.signals,
			})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	return outcomes, nil
}

// mergeSignalSet returns the comma-joined sorted union of the existing
// signal set and the new signal. Empty strings (in either argument) are
// treated as the empty set.
func mergeSignalSet(existing, signal string) string {
	set := make(map[string]struct{})
	if existing != "" {
		for s := range strings.SplitSeq(existing, ",") {
			if s != "" {
				set[s] = struct{}{}
			}
		}
	}
	if signal != "" {
		set[signal] = struct{}{}
	}
	if len(set) == 0 {
		return ""
	}
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return strings.Join(keys, ",")
}

// ListAccountIdentities returns all identities for one source, ordered by address.
func (s *Store) ListAccountIdentities(sourceID int64) ([]AccountIdentity, error) {
	return s.ListAccountIdentitiesContext(context.Background(), sourceID)
}

// ListAccountIdentitiesContext is the request-aware form of
// ListAccountIdentities.
func (s *Store) ListAccountIdentitiesContext(
	ctx context.Context,
	sourceID int64,
) ([]AccountIdentity, error) {
	return listAccountIdentitiesWith(ctx, s.db, sourceID)
}

func listAccountIdentitiesWith(ctx context.Context, q chunkQuerier, sourceID int64) ([]AccountIdentity, error) {
	rows, err := q.QueryContext(ctx, `
		SELECT source_id, address, source_signal, confirmed_at
		FROM account_identities
		WHERE source_id = ?
		ORDER BY address
	`, sourceID)
	if err != nil {
		return nil, fmt.Errorf("list account identities: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var out []AccountIdentity
	for rows.Next() {
		var ai AccountIdentity
		if err := rows.Scan(&ai.SourceID, &ai.Address, &ai.SourceSignal, &ai.ConfirmedAt); err != nil {
			return nil, fmt.Errorf("scan account identity: %w", err)
		}
		out = append(out, ai)
	}
	return out, rows.Err()
}

// RemoveAccountIdentity deletes (source_id, address) rows that match
// under the helper's case-aware rule. Returns the number of rows
// deleted (typically 0 or 1, but can be >1 in legacy databases that
// hold case-variant duplicates pre-dating the case-folding work).
//
// Email-shaped identifiers match case-insensitively because email is
// case-insensitive in practice; this avoids the UX trap where a row
// was inserted as foo@x.com but the user types Foo@x.com on remove.
// Synthetic identifiers (Matrix MXIDs, chat handles, phone numbers)
// match case-sensitively because case can be significant there. The
// shape check is in looksLikeEmail.
//
// Removing a confirmed identity changes which participants are owners
// for the source, so an actual deletion bumps both the identity revision
// (the owner_participants cache dataset depends on it) and the
// account-identity revision (the message-baked is_from_me flag depends on
// it); removing an address that was never confirmed is a no-op and leaves
// both unchanged. The delete runs inside a transaction that first takes
// lockIdentityMutationTx's write lock, mirroring LinkParticipants and
// AddAccountIdentity so every identity mutation serializes against the
// others.
func (s *Store) RemoveAccountIdentity(sourceID int64, address string) (int64, error) {
	return s.RemoveAccountIdentityContext(context.Background(), sourceID, address)
}

// RemoveAccountIdentityContext is the request-aware form of
// RemoveAccountIdentity.
func (s *Store) RemoveAccountIdentityContext(
	ctx context.Context,
	sourceID int64,
	address string,
) (int64, error) {
	match := newIdentifierMatch(address)
	var removed int64
	var pending []int64
	err := s.withAttributionTxContext(ctx, attributionLock{Exclusive: true}, func(tx *loggedTx) error {
		pending = nil
		var removedAddresses []string
		rows, err := tx.QueryContext(ctx,
			`SELECT address FROM account_identities WHERE source_id = ? AND `+match.WhereClause("address"),
			sourceID, match.BindValue())
		if err != nil {
			return fmt.Errorf("read account identity to remove: %w", err)
		}
		for rows.Next() {
			var addr string
			if err := rows.Scan(&addr); err != nil {
				_ = rows.Close()
				return fmt.Errorf("scan account identity to remove: %w", err)
			}
			removedAddresses = append(removedAddresses, addr)
		}
		if err := rows.Err(); err != nil {
			_ = rows.Close()
			return fmt.Errorf("read account identity to remove: %w", err)
		}
		_ = rows.Close()
		res, err := tx.ExecContext(ctx,
			`DELETE FROM account_identities WHERE source_id = ? AND `+match.WhereClause("address"),
			sourceID, match.BindValue(),
		)
		if err != nil {
			return fmt.Errorf("remove account identity: %w", err)
		}
		n, err := res.RowsAffected()
		if err != nil {
			return fmt.Errorf("rows affected: %w", err)
		}
		removed = n
		if n == 0 {
			return nil
		}
		var remaining int64
		if err := tx.QueryRowContext(ctx,
			`SELECT COUNT(*) FROM account_identities WHERE source_id = ?`, sourceID,
		).Scan(&remaining); err != nil {
			return fmt.Errorf("count remaining account identities: %w", err)
		}
		if remaining == 0 {
			if err := s.persistDefaultIdentityOptOutAfterLastRemovalContext(ctx, tx, sourceID); err != nil {
				return err
			}
		}
		if _, err := s.bumpIdentityRevisionScopedContext(ctx, tx); err != nil {
			return err
		}
		if err := s.bumpAccountIdentityRevisionForSourceContext(ctx, tx, sourceID); err != nil {
			return err
		}
		if err := refreshIdentityMessageAttributionContext(ctx, tx, sourceID, removedAddresses, ""); err != nil {
			return err
		}
		pending, err = s.markAccountAttributionPendingForAddressesTx(ctx, tx, sourceID, removedAddresses)
		return err
	})
	if err != nil {
		return 0, err
	}
	s.deriveAccountAttributionAfterCommit(ctx, sourceID, pending)
	return removed, nil
}

func (s *Store) persistDefaultIdentityOptOutAfterLastRemovalContext(
	ctx context.Context,
	tx *loggedTx,
	sourceID int64,
) error {
	var syncConfig sql.NullString
	if err := tx.QueryRowContext(ctx,
		`SELECT sync_config FROM sources WHERE id = ?`, sourceID,
	).Scan(&syncConfig); err != nil {
		return fmt.Errorf("read sync config after final identity removal: %w", err)
	}
	config := make(map[string]jsontext.Value)
	invalidConfig := false
	if syncConfig.Valid && strings.TrimSpace(syncConfig.String) != "" {
		invalidConfig = json.Unmarshal([]byte(syncConfig.String), &config) != nil
	}
	if invalidConfig {
		// Invalid non-object configuration also makes default confirmation
		// fail closed, so do not prevent identity removal over it.
		return nil
	}
	if config == nil {
		config = make(map[string]jsontext.Value)
	}
	if value, exists := config["no_default_identity"]; exists {
		var alreadyOptedOut bool
		if err := json.Unmarshal([]byte(value), &alreadyOptedOut); err == nil && alreadyOptedOut {
			return nil
		}
	}
	config["no_default_identity"] = jsontext.Value("true")
	encoded, err := json.Marshal(config, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("encode default identity preference after final removal: %w", err)
	}
	query := fmt.Sprintf(`UPDATE sources SET sync_config = %s, updated_at = %s WHERE id = ?`,
		s.dialect.JSONBindExpr(), s.dialect.Now())
	if _, err := tx.ExecContext(ctx, query, string(encoded), sourceID); err != nil {
		return fmt.Errorf("save default identity opt-out after final removal: %w", err)
	}
	return nil
}

// GetIdentitiesForScope returns the union of confirmed identifier addresses
// across the given source IDs. Empty input returns an empty map — no global
// default; an explicit empty scope means no identity matching.
//
// Identifiers are returned with the case the user stored. Callers comparing
// against email-shaped strings should lowercase both sides at compare time.
func (s *Store) GetIdentitiesForScope(ctx context.Context, sourceIDs []int64) (map[string]struct{}, error) {
	out := make(map[string]struct{})
	if len(sourceIDs) == 0 {
		return out, nil
	}

	placeholders := make([]string, len(sourceIDs))
	args := make([]any, len(sourceIDs))
	for i, id := range sourceIDs {
		placeholders[i] = "?"
		args[i] = id
	}
	query := `SELECT address FROM account_identities WHERE source_id IN (` +
		strings.Join(placeholders, ",") + `)`

	rows, err := s.db.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, fmt.Errorf("get identities for scope: %w", err)
	}
	defer func() { _ = rows.Close() }()

	for rows.Next() {
		var addr string
		if err := rows.Scan(&addr); err != nil {
			return nil, fmt.Errorf("scan identity address: %w", err)
		}
		out[addr] = struct{}{}
	}
	return out, rows.Err()
}
