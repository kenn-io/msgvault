package store

import (
	"context"
	"database/sql"
	"fmt"
)

const (
	migrationPhoneUniqueIndex = "participants_phone_unique_index"

	sqliteCardDAVChatHandlesMigration   = `ALTER TABLE carddav_address_books ADD COLUMN chat_handles BOOLEAN NOT NULL DEFAULT FALSE`
	postgresCardDAVChatHandlesMigration = `ALTER TABLE carddav_address_books ADD COLUMN IF NOT EXISTS chat_handles BOOLEAN NOT NULL DEFAULT FALSE`

	sqlitePersonVCardProjectionRevisionMigration   = `ALTER TABLE persons ADD COLUMN vcard_projection_revision INTEGER NOT NULL DEFAULT 1`
	postgresPersonVCardProjectionRevisionMigration = `ALTER TABLE persons ADD COLUMN IF NOT EXISTS vcard_projection_revision BIGINT NOT NULL DEFAULT 1`

	identityMatchObservationConflictOriginMigrationDesc     = "identity_match_candidates.observation_conflict_origin"
	sqliteParticipantLinkIdentityMatchCandidateMigration    = `ALTER TABLE participant_links ADD COLUMN identity_match_candidate_id INTEGER`
	postgresParticipantLinkIdentityMatchCandidateMigration  = `ALTER TABLE participant_links ADD COLUMN IF NOT EXISTS identity_match_candidate_id BIGINT`
	sqliteIdentityMatchObservationConflictOriginMigration   = `ALTER TABLE identity_match_candidates ADD COLUMN observation_conflict_origin TEXT CHECK (observation_conflict_origin IN ('generated', 'promoted'))`
	postgresIdentityMatchObservationConflictOriginMigration = `ALTER TABLE identity_match_candidates ADD COLUMN IF NOT EXISTS observation_conflict_origin TEXT CHECK (observation_conflict_origin IN ('generated', 'promoted'))`
	sqliteIdentityMatchPreConflictStateMigration            = `ALTER TABLE identity_match_candidates ADD COLUMN pre_conflict_state TEXT CHECK (pre_conflict_state IN ('candidate', 'accepted', 'rejected'))`
	postgresIdentityMatchPreConflictStateMigration          = `ALTER TABLE identity_match_candidates ADD COLUMN IF NOT EXISTS pre_conflict_state TEXT CHECK (pre_conflict_state IN ('candidate', 'accepted', 'rejected'))`
	sqliteIdentityMatchApplicationPendingMigration          = `ALTER TABLE identity_match_candidates ADD COLUMN application_pending BOOLEAN NOT NULL DEFAULT TRUE`
	postgresIdentityMatchApplicationPendingMigration        = `ALTER TABLE identity_match_candidates ADD COLUMN IF NOT EXISTS application_pending BOOLEAN NOT NULL DEFAULT TRUE`
	sqliteIdentityMatchCandidateSourcesMigration            = `CREATE TABLE IF NOT EXISTS identity_match_candidate_sources (
		candidate_id INTEGER NOT NULL REFERENCES identity_match_candidates(id) ON DELETE CASCADE,
		source_id INTEGER NOT NULL REFERENCES sources(id) ON DELETE CASCADE,
		is_conservative BOOLEAN NOT NULL DEFAULT FALSE,
		PRIMARY KEY (candidate_id, source_id)
	)`
	postgresIdentityMatchCandidateSourcesMigration = `CREATE TABLE IF NOT EXISTS identity_match_candidate_sources (
		candidate_id BIGINT NOT NULL REFERENCES identity_match_candidates(id) ON DELETE CASCADE,
		source_id BIGINT NOT NULL REFERENCES sources(id) ON DELETE CASCADE,
		is_conservative BOOLEAN NOT NULL DEFAULT FALSE,
		PRIMARY KEY (candidate_id, source_id)
	)`
	sqliteIdentityMatchEvidenceSourcesMigration = `CREATE TABLE IF NOT EXISTS identity_match_evidence_sources (
		evidence_id INTEGER NOT NULL REFERENCES identity_match_evidence(id) ON DELETE CASCADE,
		source_id INTEGER NOT NULL REFERENCES sources(id) ON DELETE CASCADE,
		is_conservative BOOLEAN NOT NULL DEFAULT FALSE,
		PRIMARY KEY (evidence_id, source_id)
	)`
	postgresIdentityMatchEvidenceSourcesMigration = `CREATE TABLE IF NOT EXISTS identity_match_evidence_sources (
		evidence_id BIGINT NOT NULL REFERENCES identity_match_evidence(id) ON DELETE CASCADE,
		source_id BIGINT NOT NULL REFERENCES sources(id) ON DELETE CASCADE,
		is_conservative BOOLEAN NOT NULL DEFAULT FALSE,
		PRIMARY KEY (evidence_id, source_id)
	)`
	sqliteIdentityMatchCandidateSourcesConservativeMigration   = `ALTER TABLE identity_match_candidate_sources ADD COLUMN is_conservative BOOLEAN NOT NULL DEFAULT TRUE`
	postgresIdentityMatchCandidateSourcesConservativeMigration = `ALTER TABLE identity_match_candidate_sources ADD COLUMN IF NOT EXISTS is_conservative BOOLEAN NOT NULL DEFAULT TRUE`
	sqliteIdentityMatchEvidenceSourcesConservativeMigration    = `ALTER TABLE identity_match_evidence_sources ADD COLUMN is_conservative BOOLEAN NOT NULL DEFAULT TRUE`
	postgresIdentityMatchEvidenceSourcesConservativeMigration  = `ALTER TABLE identity_match_evidence_sources ADD COLUMN IF NOT EXISTS is_conservative BOOLEAN NOT NULL DEFAULT TRUE`
)

// ensureParticipantsPhoneUniqueIndex upgrades legacy databases whose
// idx_participants_phone was created as a non-unique partial index
// before the schema flipped it to UNIQUE. Because schema.sql now uses
// `CREATE UNIQUE INDEX IF NOT EXISTS idx_participants_phone …` and
// `IF NOT EXISTS` is satisfied by any index of the same name, legacy
// DBs would silently keep the non-unique index and EnsureParticipant-
// ByPhone's `ON CONFLICT (phone_number)` would have no matching unique
// constraint to bind to. The fix is a one-shot migration tracked in
// applied_migrations:
//
//  1. dedupe rows that share a phone_number (re-point participant_id
//     FKs from losers to the winner, then delete the losers),
//  2. drop the index unconditionally (drop is harmless if it was
//     already unique),
//  3. recreate it as UNIQUE.
//
// Works identically on SQLite and PostgreSQL (DROP INDEX IF EXISTS
// and partial UNIQUE indexes are supported on both).
// Bound to ctx throughout: this is a one-shot upgrade step run from
// InitSchemaContext, its index build runs with the pool-wide statement_timeout
// disabled, and on PostgreSQL the DROP/CREATE INDEX queues behind any
// conflicting lock on participants -- so on context.Background() it would
// ignore SIGINT and SIGTERM for as long as that lock is held.
func (s *Store) ensureParticipantsPhoneUniqueIndex(ctx context.Context) error {
	applied, err := s.IsMigrationAppliedContext(ctx, migrationPhoneUniqueIndex, 1)
	if err != nil {
		return err
	}
	if applied {
		return nil
	}
	// The legacy column loop runs later. On a resumed upgrade, merging
	// duplicates already needs link and candidate state, and checks CardDAV
	// chat handle sharing before bumping vCard projection revisions.
	if err := s.ensurePhoneMergeColumns(ctx); err != nil {
		return err
	}

	// Route the whole migration (dedupe + DROP + CREATE UNIQUE INDEX) through
	// ONE runMaintenance transaction, mirroring the attachment unique-index
	// migration in InitSchema. runMaintenance disables the pool-wide 30s
	// statement_timeout for this tx: both the dedupe DELETEs/UPDATEs and the
	// UNIQUE-index build over the full participants table scale with participant
	// count and can exceed 30s on a large archive (finding S1). Running them in
	// one tx also guarantees the index is built against the just-deduped table.
	// No-op timeout reset on SQLite.
	if err := s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
		if err := s.dedupeParticipantsByPhone(ctx, tx); err != nil {
			return fmt.Errorf("dedupe participants by phone: %w", err)
		}

		if _, err := tx.ExecContext(ctx, `DROP INDEX IF EXISTS idx_participants_phone`); err != nil {
			return fmt.Errorf("drop idx_participants_phone: %w", err)
		}

		if _, err := tx.ExecContext(ctx, `
			CREATE UNIQUE INDEX idx_participants_phone ON participants(phone_number)
			    WHERE phone_number IS NOT NULL
		`); err != nil {
			return fmt.Errorf("create unique idx_participants_phone: %w", err)
		}
		return nil
	}); err != nil {
		return err
	}

	return s.MarkMigrationAppliedContext(ctx, migrationPhoneUniqueIndex, 1)
}

func (s *Store) ensurePhoneMergeColumns(ctx context.Context) error {
	migrations := []string{
		sqliteCardDAVChatHandlesMigration,
		sqlitePersonVCardProjectionRevisionMigration,
		sqliteParticipantLinkIdentityMatchCandidateMigration,
		sqliteIdentityMatchObservationConflictOriginMigration,
		sqliteIdentityMatchPreConflictStateMigration,
		sqliteIdentityMatchApplicationPendingMigration,
		sqliteIdentityMatchCandidateSourcesMigration,
		sqliteIdentityMatchEvidenceSourcesMigration,
		sqliteIdentityMatchCandidateSourcesConservativeMigration,
		sqliteIdentityMatchEvidenceSourcesConservativeMigration,
	}
	if s.IsPostgreSQL() {
		migrations = []string{
			postgresCardDAVChatHandlesMigration,
			postgresPersonVCardProjectionRevisionMigration,
			postgresParticipantLinkIdentityMatchCandidateMigration,
			postgresIdentityMatchObservationConflictOriginMigration,
			postgresIdentityMatchPreConflictStateMigration,
			postgresIdentityMatchApplicationPendingMigration,
			postgresIdentityMatchCandidateSourcesMigration,
			postgresIdentityMatchEvidenceSourcesMigration,
			postgresIdentityMatchCandidateSourcesConservativeMigration,
			postgresIdentityMatchEvidenceSourcesConservativeMigration,
		}
	}
	for _, migrationSQL := range migrations {
		if _, err := s.db.ExecContext(ctx, migrationSQL); err != nil &&
			!s.dialect.IsDuplicateColumnError(err) {
			return fmt.Errorf("prepare phone merge columns: %w", err)
		}
	}
	return nil
}

// ensureIdentityMatchCandidateSourceSupportColumns upgrades support tables
// before the legacy support backfill runs. Rows from an older archive have no
// recoverable source provenance, so the new marker defaults them to
// conservative support; fresh writer rows keep the FALSE default.
func (s *Store) ensureIdentityMatchCandidateSourceSupportColumns(
	ctx context.Context,
) error {
	migrations := []string{
		sqliteIdentityMatchCandidateSourcesConservativeMigration,
		sqliteIdentityMatchEvidenceSourcesConservativeMigration,
	}
	if s.IsPostgreSQL() {
		migrations = []string{
			postgresIdentityMatchCandidateSourcesConservativeMigration,
			postgresIdentityMatchEvidenceSourcesConservativeMigration,
		}
	}
	for _, migrationSQL := range migrations {
		if _, err := s.db.ExecContext(ctx, migrationSQL); err != nil &&
			!s.dialect.IsDuplicateColumnError(err) {
			return fmt.Errorf("prepare identity match source support provenance: %w", err)
		}
	}
	return nil
}

// dedupeParticipantsByPhone merges rows that share a non-null
// phone_number. For each duplicate group the lowest id is kept;
// foreign-key references on the losers (message_recipients.
// participant_id, conversation_participants.participant_id,
// reactions.participant_id, messages.sender_id) are repointed to the
// winner. Rows that would violate a unique constraint after the
// repoint are deleted first so the merge is conflict-free. Then the
// loser participants are deleted, which CASCADEs any remaining
// references (participant_identifiers etc.).
//
// Runs on the caller-supplied maintenance transaction (ctx, tx) so the dedupe
// and the subsequent UNIQUE-index build share one statement_timeout-disabled tx
// (finding S1) and the index is built against the just-deduped table.
func (s *Store) dedupeParticipantsByPhone(ctx context.Context, tx *loggedTx) error {
	// Pull every participant id involved in a duplicate-phone
	// group, ordered so the per-phone winner (lowest id) comes
	// first within each group.
	rows, err := tx.QueryContext(ctx, `
		SELECT phone_number, id FROM participants
		 WHERE phone_number IS NOT NULL
		   AND phone_number IN (
		       SELECT phone_number FROM participants
		        WHERE phone_number IS NOT NULL
		        GROUP BY phone_number
		       HAVING COUNT(*) > 1
		   )
		 ORDER BY phone_number, id
	`)
	if err != nil {
		return fmt.Errorf("scan duplicate phone groups: %w", err)
	}
	groups := map[string][]int64{}
	for rows.Next() {
		var phone string
		var id int64
		if err := rows.Scan(&phone, &id); err != nil {
			_ = rows.Close()
			return fmt.Errorf("scan phone dup row: %w", err)
		}
		groups[phone] = append(groups[phone], id)
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return fmt.Errorf("iterate phone dup rows: %w", err)
	}
	if err := rows.Close(); err != nil {
		return fmt.Errorf("close phone dup rows: %w", err)
	}

	for _, ids := range groups {
		if len(ids) < 2 {
			continue
		}
		winner := ids[0]
		losers := ids[1:]
		for _, loser := range losers {
			if err := s.mergeParticipant(ctx, tx, winner, loser); err != nil {
				return err
			}
		}
	}
	return nil
}

// mergeParticipant moves every reference from loser onto winner,
// deleting any rows whose new (winner-scoped) key would clash with an
// existing row, fills the winner's empty metadata fields (email_address,
// domain, display_name) from the loser, then deletes loser from
// participants.
func (s *Store) mergeParticipant(ctx context.Context, tx *loggedTx, winner, loser int64) error {
	// This tx bumps the identity revision in step (6), so the
	// identity-mutation row lock must come before the table writes below —
	// BeginExclusive takes that row first and then LOCK TABLE, and the
	// reverse order here could deadlock against a serialized source removal
	// on the one-shot first open of a legacy database.
	if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
		return err
	}
	if err := s.lockParticipantObservationMergeTx(ctx, tx, loser, winner); err != nil {
		return fmt.Errorf(
			"lock participant observations (loser=%d, winner=%d): %w",
			loser,
			winner,
			err,
		)
	}
	// (1) message_recipients UNIQUE(message_id, participant_id, recipient_type).
	// Deliberately NOT the envelope-aware collision rule MergeParticipants
	// uses: this one-shot migration runs before the legacy ADD COLUMN loop in
	// InitSchemaContext, so whenever it actually merges rows the
	// email_address column does not exist yet — there is no envelope
	// evidence to preserve, and referencing the column here would fail.
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM message_recipients
		 WHERE participant_id = ?
		   AND EXISTS (
		       SELECT 1 FROM message_recipients mr2
		        WHERE mr2.participant_id = ?
		          AND mr2.message_id = message_recipients.message_id
		          AND mr2.recipient_type = message_recipients.recipient_type
		   )
	`, loser, winner); err != nil {
		return fmt.Errorf("dedupe message_recipients (loser=%d, winner=%d): %w", loser, winner, err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE message_recipients SET participant_id = ? WHERE participant_id = ?`,
		winner, loser,
	); err != nil {
		return fmt.Errorf("repoint message_recipients (loser=%d, winner=%d): %w", loser, winner, err)
	}

	// (2) conversation_participants PRIMARY KEY (conversation_id, participant_id)
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM conversation_participants
		 WHERE participant_id = ?
		   AND EXISTS (
		       SELECT 1 FROM conversation_participants cp2
		        WHERE cp2.participant_id = ?
		          AND cp2.conversation_id = conversation_participants.conversation_id
		   )
	`, loser, winner); err != nil {
		return fmt.Errorf("dedupe conversation_participants (loser=%d, winner=%d): %w", loser, winner, err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE conversation_participants SET participant_id = ? WHERE participant_id = ?`,
		winner, loser,
	); err != nil {
		return fmt.Errorf("repoint conversation_participants (loser=%d, winner=%d): %w", loser, winner, err)
	}

	// (3) reactions UNIQUE(message_id, participant_id, reaction_type, reaction_value)
	if err := repointReactionSourceEvents(ctx, tx, loser, winner); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM reactions
		 WHERE participant_id = ?
		   AND EXISTS (
		       SELECT 1 FROM reactions r2
		        WHERE r2.participant_id = ?
		          AND r2.message_id = reactions.message_id
		          AND r2.reaction_type = reactions.reaction_type
		          AND r2.reaction_value = reactions.reaction_value
		   )
	`, loser, winner); err != nil {
		return fmt.Errorf("dedupe reactions (loser=%d, winner=%d): %w", loser, winner, err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE reactions SET participant_id = ? WHERE participant_id = ?`,
		winner, loser,
	); err != nil {
		return fmt.Errorf("repoint reactions (loser=%d, winner=%d): %w", loser, winner, err)
	}

	// (4) messages.sender_id — nullable, no UNIQUE, plain UPDATE.
	if _, err := tx.ExecContext(ctx,
		`UPDATE messages SET sender_id = ? WHERE sender_id = ?`,
		winner, loser,
	); err != nil {
		return fmt.Errorf("repoint messages.sender_id (loser=%d, winner=%d): %w", loser, winner, err)
	}

	// (5) participant_identifiers has ON DELETE CASCADE and no
	// participant_id-only UNIQUE; the (identifier_type, identifier_value)
	// UNIQUE is global, not per-participant, so duplicate identifier rows
	// across the two participants must already have failed at insert
	// time. Move them onto the winner and rely on the unique constraint
	// failing only when a true duplicate exists; in practice phone-keyed
	// participants rarely have non-phone identifiers attached.
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM participant_identifiers
		 WHERE participant_id = ?
		   AND EXISTS (
		       SELECT 1 FROM participant_identifiers pi2
		        WHERE pi2.participant_id = ?
		          AND pi2.identifier_type = participant_identifiers.identifier_type
		          AND pi2.identifier_value = participant_identifiers.identifier_value
		   )
	`, loser, winner); err != nil {
		return fmt.Errorf("dedupe participant_identifiers (loser=%d, winner=%d): %w", loser, winner, err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE participant_identifiers SET participant_id = ? WHERE participant_id = ?`,
		winner, loser,
	); err != nil {
		return fmt.Errorf("repoint participant_identifiers (loser=%d, winner=%d): %w", loser, winner, err)
	}

	// (6) Repoint observations, identity candidates, and link edges before the
	// delete below. Candidate rows intentionally have no participant foreign
	// keys, while observations cascade with the participant, so both layers must
	// name the survivor before their support is reconciled.
	if err := s.rewriteObservationsForMergeTx(ctx, tx, loser, winner); err != nil {
		return fmt.Errorf(
			"rewrite participant observations (loser=%d, winner=%d): %w",
			loser,
			winner,
			err,
		)
	}
	edges, err := s.loadComponentEdgesTxContext(ctx, tx, loser, winner)
	if err != nil {
		return fmt.Errorf("load participant links (loser=%d, winner=%d): %w", loser, winner, err)
	}
	if err := s.rewriteIdentityMatchCandidatesForMergeTx(
		ctx, tx, loser, winner, edges,
	); err != nil {
		return fmt.Errorf("rewrite identity match candidates (loser=%d, winner=%d): %w", loser, winner, err)
	}
	// This one-shot legacy migration runs during schema setup before person
	// profiles can be created, so there are no person bindings to re-point.
	if err := s.rewriteLinksForMergeContext(ctx, tx, loser, winner); err != nil {
		return fmt.Errorf("rewrite participant links (loser=%d, winner=%d): %w", loser, winner, err)
	}
	if err := s.reconcileObservationIdentityMatchesForParticipantTxContext(ctx, tx, winner); err != nil {
		return fmt.Errorf(
			"reconcile observation identity matches (loser=%d, winner=%d): %w",
			loser,
			winner,
			err,
		)
	}
	// Bump unconditionally, even when the merge touched no link edges: see
	// the matching comment in MergeParticipants (messages.go).
	if _, err := s.bumpIdentityRevisionContext(ctx, tx); err != nil {
		return fmt.Errorf("bump identity revision (loser=%d, winner=%d): %w", loser, winner, err)
	}
	// Also bump the account-identity revision: the primary rows are repaired
	// after the survivor metadata is finalized below, but existing message
	// Parquet shards still require a full rebuild.
	if err := s.bumpAccountIdentityRevisionContext(ctx, tx); err != nil {
		return fmt.Errorf("bump account identity revision (loser=%d, winner=%d): %w", loser, winner, err)
	}

	// (7) Preserve contact metadata: fill the winner's empty fields from
	// the loser before the delete below discards them, mirroring the
	// coalesce in MergeParticipants (messages.go). email_address is
	// UNIQUE (idx_participants_email on both backends), so the loser must
	// release its value before the winner can take it — inside this same
	// tx, so a failure rolls the whole migration back. phone_number needs
	// no transfer: winner and loser share it by construction (that is
	// what made them a duplicate group). display_name is coalesced too
	// (phone-keyed participants often carry a name and nothing else).
	// With multiple losers this runs once per loser in ascending-id
	// order, so for each field the lowest-id loser holding a value wins;
	// later losers only fill fields still empty on the winner.
	var loserEmail, loserDomain, loserName sql.NullString
	if err := tx.QueryRowContext(ctx, `
		SELECT NULLIF(email_address, ''), NULLIF(domain, ''), NULLIF(display_name, '')
		  FROM participants WHERE id = ?`, loser,
	).Scan(&loserEmail, &loserDomain, &loserName); err != nil {
		return fmt.Errorf("read loser metadata (loser=%d): %w", loser, err)
	}
	if _, err := tx.ExecContext(ctx,
		`UPDATE participants SET email_address = NULL WHERE id = ?`, loser,
	); err != nil {
		return fmt.Errorf("release loser email (loser=%d): %w", loser, err)
	}
	if _, err := tx.ExecContext(ctx, `
		UPDATE participants SET
			email_address = COALESCE(NULLIF(email_address, ''), ?),
			domain        = COALESCE(NULLIF(domain, ''), ?),
			display_name  = COALESCE(NULLIF(display_name, ''), ?)
		WHERE id = ?`, loserEmail, loserDomain, loserName, winner,
	); err != nil {
		return fmt.Errorf("coalesce metadata onto winner (winner=%d, loser=%d): %w", winner, loser, err)
	}
	// The sender repoint plus the survivor's final email/identifiers can add or
	// remove identity evidence. Repair primary-store provenance atomically with
	// the legacy merge.
	if err := refreshParticipantMessageAttributionContext(ctx, tx, winner); err != nil {
		return fmt.Errorf(
			"refresh message attribution (winner=%d, loser=%d): %w",
			winner,
			loser,
			err,
		)
	}

	// (8) Finally drop the loser. participant_identifiers cascades; the
	// other FKs are already cleared by the repoints above.
	if err := rewritePersonMergeParticipantLineageTx(ctx, tx, loser, winner); err != nil {
		return err
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM participants WHERE id = ?`, loser); err != nil {
		return fmt.Errorf("delete loser participant id=%d: %w", loser, err)
	}
	return nil
}
