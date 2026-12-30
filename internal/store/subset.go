package store

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/emailattribution"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/meetinglink"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/store/subsetcopy"
)

// ErrSubsetVCardResourcesRequireProfiles reports IncludeVCardResources
// without IncludeProfiles: native vCard bodies are only copied alongside the
// structured profiles they project into.
var ErrSubsetVCardResourcesRequireProfiles = errors.New(
	"vCard resources require profiles: set IncludeProfiles with IncludeVCardResources")

// CopySubset copies rowCount most recent messages (and all referenced database
// records) from srcDBPath into a new database in dstDir. The destination
// schema is initialized using the embedded store schema. Attachment metadata
// is copied, but files in the source attachment store are not; the result
// reports the distinct local files referenced by the selected messages.
//
// Identity policy: subsets are documented for sharing, so by default the
// participant boundary is message-derived — no participant, identifier,
// link edge, or person binding is copied for identities without selected
// messages. Link edges between included participants are preserved, and a
// durable person is copied only when every one of its bindings falls
// inside the subset (a partial profile under its original revision would
// misrepresent curated data). includeIdentity opts in to the full identity
// closure instead: participants are expanded through participant_links and
// shared person bindings until every included cluster and person binding set
// is complete, which exposes identifiers of linked identities that have no
// messages in the subset. Structured profile values and their provenance
// dependencies require the separate IncludeProfiles opt-in, and the native
// vCard bodies they were projected from require IncludeVCardResources on top
// of it. Person attribute definitions and values also require callers to
// explicitly use CopySubsetWithOptions with IncludeAttributes. When attributes
// are included, person-valued references
// follow the same boundary: references to excluded people are omitted by
// default, while IncludeIdentity follows references from included people and
// copies each target's complete identity profile.
//
// Security: validates srcDBPath for control characters and canonicalizes
// it before use in SQL. Callers must validate path containment.
func CopySubset(
	ctx context.Context,
	srcDBPath, dstDir string, rowCount int, includeIdentity bool,
) (*subsetcopy.Result, error) {
	return CopySubsetWithOptions(ctx, srcDBPath, dstDir, rowCount, subsetcopy.Options{
		IncludeIdentity: includeIdentity,
	})
}

// CopySubsetWithOptions copies a subset with explicitly selected sensitive
// metadata. IncludeAttributes copies current and historical attribute values —
// person- and organization-scoped — including their value content, provenance
// references, and actor metadata. IncludeProfiles copies current and
// historical structured profile values, media, contact observations,
// identity-review candidates and evidence, relationship types and edges
// between copied persons with their decision ledger, their provenance
// dependencies, and employment history: employments of copied people together
// with the organizations they reference and those organizations' profile
// rows. Organization attribute values ride IncludeAttributes but only exist
// in the subset when IncludeProfiles also ran, because the organizations
// themselves cross the boundary through employment references.
// IncludeVCardResources copies the native vCard resources of copied people:
// the opaque original wire bodies and the retired-UID aliases that resolve to
// them. A body is copied whole rather than decomposed, so it carries whatever
// the contact source recorded — custom properties, RELATED entries naming
// people outside the subset, and residue no structured table represents —
// which is why it needs its own authorization instead of riding
// IncludeProfiles. Complete merge packets also contain immutable merge-time
// snapshots, including values later redacted from live profile tables. Packets
// require IncludeAttributes in addition to IncludeProfiles and
// IncludeVCardResources; without it, scoped packets are counted as omitted.
// Native bodies require IncludeProfiles, whose structured fields they project
// into; asking for the bodies without the profiles is an error rather than a
// silent no-op.
func CopySubsetWithOptions(
	ctx context.Context,
	srcDBPath, dstDir string, rowCount int, options subsetcopy.Options,
) (*subsetcopy.Result, error) {
	if rowCount <= 0 {
		return nil, fmt.Errorf("rowCount must be positive, got %d", rowCount)
	}
	if options.IncludeVCardResources && !options.IncludeProfiles {
		return nil, ErrSubsetVCardResourcesRequireProfiles
	}

	start := time.Now()

	dstDBPath := filepath.Join(dstDir, "msgvault.db")
	if _, err := os.Stat(dstDBPath); err == nil {
		return nil, fmt.Errorf(
			"destination database already exists: %s", dstDBPath,
		)
	}

	// Track whether we created the dir so cleanup only removes
	// what we made.
	createdDir := false
	if _, err := os.Stat(dstDir); os.IsNotExist(err) {
		createdDir = true
	}

	if err := os.MkdirAll(dstDir, 0700); err != nil {
		return nil, fmt.Errorf("create destination directory: %w", err)
	}

	cleanup := func() {
		if createdDir {
			_ = os.RemoveAll(dstDir)
		} else {
			_ = os.Remove(dstDBPath)
			_ = os.Remove(dstDBPath + "-wal")
			_ = os.Remove(dstDBPath + "-shm")
		}
	}

	// Phase 1: create destination DB with schema
	st, err := OpenContext(ctx, dstDBPath)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("create destination database: %w", err)
	}
	if err := st.InitSchemaContext(ctx); err != nil {
		_ = st.Close()
		cleanup()
		return nil, fmt.Errorf("initialize schema: %w", err)
	}
	if err := st.Close(); err != nil {
		cleanup()
		return nil, fmt.Errorf("close schema database: %w", err)
	}

	// Validate source path before opening destination DB, so
	// ATTACH doesn't silently create an empty file for a bad path.
	srcDBPath, err = filepath.Abs(filepath.Clean(srcDBPath))
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("canonicalize source path: %w", err)
	}
	for _, r := range srcDBPath {
		if r < 0x20 || r == 0x7F {
			cleanup()
			return nil, fmt.Errorf(
				"source database path contains control character (0x%02X)", r,
			)
		}
	}
	if _, err := os.Stat(srcDBPath); err != nil {
		cleanup()
		return nil, fmt.Errorf("source database not found: %w", err)
	}

	// Phase 2: re-open with foreign keys OFF for bulk copy
	dsn := dstDBPath +
		"?_journal_mode=WAL&_busy_timeout=5000&_foreign_keys=OFF"
	db, err := sql.Open(sqliteutil.DriverName(), dsn)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("reopen database: %w", err)
	}

	// closeAndCleanup closes db before cleanup to ensure WAL/SHM
	// files are released before removal.
	closeAndCleanup := func() {
		_ = db.Close()
		cleanup()
	}

	escapedSrcPath := strings.ReplaceAll(srcDBPath, "'", "''")
	attachSQL := fmt.Sprintf(
		"ATTACH DATABASE '%s' AS src", escapedSrcPath,
	)
	if _, err := db.ExecContext(ctx, attachSQL); err != nil {
		closeAndCleanup()
		return nil, fmt.Errorf("attach source database: %w", err)
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		closeAndCleanup()
		return nil, fmt.Errorf("begin transaction: %w", err)
	}
	defer dbcore.RollbackUnlessDone(tx)

	// Older sources can hold attachment rows the hash guard rejects. Copy
	// them as they are; the post-copy upgrade below repairs them and
	// reinstalls the guard.
	for _, name := range attachmentBytesHashTriggers {
		if _, err := tx.ExecContext(ctx, `DROP TRIGGER IF EXISTS `+name); err != nil {
			_ = tx.Rollback()
			_, _ = db.ExecContext(ctx, "DETACH DATABASE src")
			closeAndCleanup()
			return nil, fmt.Errorf("drop attachment hash guard for copy: %w", err)
		}
	}
	result, err := copyData(ctx, db, tx, rowCount, options)
	if err != nil {
		_ = tx.Rollback()
		_, _ = db.ExecContext(ctx, "DETACH DATABASE src")
		closeAndCleanup()
		return nil, err
	}

	// The empty destination's schema initialization already recorded these
	// migrations. Rebuild derived meetings and hidden text flags from copied
	// data, including old sources without them, through the upgrade below.
	if _, err := tx.ExecContext(ctx, `DELETE FROM applied_migrations WHERE name IN (?, ?)`, migrationMeetingProjectionV1, migrationMessagesHiddenTextBackfill); err != nil {
		_ = tx.Rollback()
		closeAndCleanup()
		return nil, fmt.Errorf("reset copied derived data migrations: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM applied_migrations WHERE name = ?`, migrationAttachmentBytesHash); err != nil {
		_ = tx.Rollback()
		closeAndCleanup()
		return nil, fmt.Errorf("reset attachment hash migration: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `DELETE FROM applied_migrations WHERE name = ?`, migrationCalendarEventProjectionV1); err != nil {
		_ = tx.Rollback()
		closeAndCleanup()
		return nil, fmt.Errorf("reset copied calendar projection migration: %w", err)
	}

	// A source from before room policy copies chats without policy rows. Bootstrap
	// them after the copy, so copied overrides keep their tiers.
	if _, err := tx.ExecContext(ctx, `DELETE FROM applied_migrations WHERE name = ?`, migrationConversationPolicyBootstrap); err != nil {
		_ = tx.Rollback()
		closeAndCleanup()
		return nil, fmt.Errorf("reset copied conversation policy bootstrap: %w", err)
	}
	// Copied rooms arrive without the source's future-activity times, so the
	// empty destination's finished backfill must run again over them.
	if _, err := tx.ExecContext(ctx, `DELETE FROM archive_metadata WHERE key = ?`, conversationPolicyFutureActivityBackfillKey); err != nil {
		_ = tx.Rollback()
		closeAndCleanup()
		return nil, fmt.Errorf("reset copied conversation policy activity backfill: %w", err)
	}

	// A source that predates matrix_encrypted_events copies placeholders the
	// empty destination never registered.
	if _, err := tx.ExecContext(ctx, `DELETE FROM applied_migrations WHERE name = ?`, migrationMatrixEncryptedEventsV1); err != nil {
		_ = tx.Rollback()
		closeAndCleanup()
		return nil, fmt.Errorf("reset copied Matrix placeholder migration: %w", err)
	}

	if err := tx.Commit(); err != nil {
		_, _ = db.ExecContext(ctx, "DETACH DATABASE src")
		closeAndCleanup()
		return nil, fmt.Errorf("commit transaction: %w", err)
	}

	// Detach source before post-copy operations so PRAGMA
	// foreign_key_check only scans the destination database.
	if _, err := db.ExecContext(ctx, "DETACH DATABASE src"); err != nil {
		closeAndCleanup()
		return nil, fmt.Errorf("detach source database: %w", err)
	}

	if err := verifyForeignKeys(ctx, db); err != nil {
		closeAndCleanup()
		return nil, err
	}

	if err := updateConversationCounts(ctx, db); err != nil {
		closeAndCleanup()
		return nil, fmt.Errorf("update conversation counts: %w", err)
	}

	if ftsErr := populateFTS(ctx, db); ftsErr != nil {
		errMsg := ftsErr.Error()
		ftsUnavailable :=
			strings.HasSuffix(errMsg, "no such table: messages_fts") ||
				strings.HasSuffix(errMsg, "no such module: fts5")
		if !ftsUnavailable {
			fmt.Fprintf(
				os.Stderr,
				"warning: FTS index population failed: %v\n",
				ftsErr,
			)
		}
	}

	if err := db.Close(); err != nil {
		cleanup()
		return nil, fmt.Errorf("close copied subset database: %w", err)
	}
	normalized, err := OpenContext(ctx, dstDBPath)
	if err != nil {
		cleanup()
		return nil, fmt.Errorf("open copied subset for derived reconciliation: %w", err)
	}
	if err := normalized.InitSchemaContext(ctx); err != nil {
		_ = normalized.Close()
		cleanup()
		return nil, fmt.Errorf("reconcile copied subset derived data: %w", err)
	}
	// InitSchemaContext runs the attachment migration that restores hashes for
	// legacy content-addressed aliases. Count after that normalization so the
	// summary covers every local file the destination now references.
	if result.OmittedAttachmentFiles, err = countOmittedAttachmentFiles(
		ctx, normalized.DB(),
	); err != nil {
		_ = normalized.Close()
		cleanup()
		return nil, fmt.Errorf("count omitted attachment files: %w", err)
	}
	// The copy bypassed UpsertMessage, which queues chats for the member
	// projection, and schema creation ledgered the rebuild while empty.
	if err := normalized.rebuildChatMembersContext(ctx); err != nil {
		_ = normalized.Close()
		cleanup()
		return nil, fmt.Errorf("rebuild copied subset chat members: %w", err)
	}
	// Initial schema creation ledgered the inference migration before any
	// people existed. Recheck the transferred projection for legacy source
	// rows without state, preserving every copied positive revision.
	if options.IncludeAttributes || options.IncludeProfiles {
		if err := normalized.backfillCardDAVInferenceExportState(ctx); err != nil {
			_ = normalized.Close()
			cleanup()
			return nil, fmt.Errorf("initialize copied subset inference review: %w", err)
		}
	}
	if err := normalized.Close(); err != nil {
		cleanup()
		return nil, fmt.Errorf("close reconciled subset database: %w", err)
	}

	if info, err := os.Stat(dstDBPath); err == nil {
		result.DBSize = info.Size()
	}

	result.Elapsed = time.Since(start)
	return result, nil
}

func countOmittedAttachmentFiles(ctx context.Context, db *sql.DB) (int64, error) {
	var count int64
	if err := db.QueryRowContext(ctx, `SELECT COUNT(*) FROM (
		SELECT content_hash AS h FROM attachments
		WHERE `+ContentBearingAttachmentPredicate+`
		UNION
		SELECT thumbnail_hash AS h FROM attachments
		WHERE `+ThumbnailBearingAttachmentPredicate+`
	)`).Scan(&count); err != nil {
		return 0, err
	}
	return count, nil
}

// verifyForeignKeys runs PRAGMA foreign_key_check and returns an error
// if any violations are found.
func verifyForeignKeys(ctx context.Context, db *sql.DB) error {
	if _, err := db.ExecContext(ctx, "PRAGMA foreign_keys = ON"); err != nil {
		return fmt.Errorf("enable foreign keys: %w", err)
	}

	rows, err := db.QueryContext(ctx, "PRAGMA foreign_key_check")
	if err != nil {
		return fmt.Errorf("foreign key check: %w", err)
	}
	defer func() { _ = rows.Close() }()

	var violations []string
	for rows.Next() {
		var table, rowid, parent, fkid string
		if err := rows.Scan(&table, &rowid, &parent, &fkid); err != nil {
			violations = append(violations,
				fmt.Sprintf("scan error: %v", err))
		} else {
			violations = append(violations,
				fmt.Sprintf("%s(rowid=%s) -> %s", table, rowid, parent))
		}
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate foreign key check: %w", err)
	}

	if len(violations) > 0 {
		return fmt.Errorf(
			"foreign key violations: %s",
			strings.Join(violations, "; "),
		)
	}
	return nil
}

// copyData executes INSERT INTO ... SELECT in dependency order.
func copyData(ctx context.Context, db *sql.DB, tx *sql.Tx, rowCount int, options subsetcopy.Options) (*subsetcopy.Result, error) {
	result := &subsetcopy.Result{}

	if _, err := tx.ExecContext(ctx, fmt.Sprintf(`
		CREATE TEMP TABLE selected_messages AS
		SELECT id FROM src.messages
		WHERE %s
		ORDER BY COALESCE(sent_at, received_at, internal_date)
			DESC, id DESC LIMIT ?`, LiveMessagesWhere("", true)), rowCount); err != nil {
		return nil, fmt.Errorf("select messages: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE selected_message_sources AS
		SELECT DISTINCT source_id FROM src.messages
		WHERE id IN (SELECT id FROM selected_messages)`); err != nil {
		return nil, fmt.Errorf("select message sources: %w", err)
	}

	// Try copying with oauth_app column first; fall back to NULL
	// for source databases created before this column existed.
	res, err := tx.ExecContext(ctx, `
		INSERT INTO sources
			(id, source_type, identifier, display_name, google_user_id,
			 last_sync_at, sync_cursor, sync_config, oauth_app,
			 created_at, updated_at)
		SELECT id, source_type, identifier, display_name, google_user_id,
		       last_sync_at, sync_cursor, sync_config, oauth_app,
		       created_at, updated_at
		FROM src.sources
		WHERE id IN (SELECT source_id FROM selected_message_sources)`)
	if err != nil && isSQLiteError(err, "no such column") {
		res, err = tx.ExecContext(ctx, `
			INSERT INTO sources
				(id, source_type, identifier, display_name, google_user_id,
				 last_sync_at, sync_cursor, sync_config, oauth_app,
				 created_at, updated_at)
			SELECT id, source_type, identifier, display_name, google_user_id,
			       last_sync_at, sync_cursor, sync_config, NULL,
			       created_at, updated_at
			FROM src.sources
			WHERE id IN (SELECT source_id FROM selected_message_sources)`)
	}
	if err != nil {
		return nil, fmt.Errorf("copy sources: %w", err)
	}
	if result.Sources, err = res.RowsAffected(); err != nil {
		return nil, fmt.Errorf("sources rows affected: %w", err)
	}
	hasRouteFailures, err := subsetcopy.SourceTableExists(ctx, tx, "source_messaging_route_failures")
	if err != nil {
		return nil, fmt.Errorf("check source messaging route failure schema: %w", err)
	}
	if hasRouteFailures {
		if _, err := subsetcopy.ByName(ctx, tx, "source_messaging_route_failures",
			"source_id IN (SELECT source_id FROM selected_message_sources)"); err != nil {
			return nil, fmt.Errorf("copy source messaging route failures: %w", err)
		}
	}
	// Route lookup reports a Beeper source awaiting re-anchor from this marker.
	hasArchiveMetadata, err := subsetcopy.SourceTableExists(ctx, tx, "archive_metadata")
	if err != nil {
		return nil, fmt.Errorf("check archive metadata schema: %w", err)
	}
	if hasArchiveMetadata {
		if _, err := tx.ExecContext(ctx, `INSERT INTO archive_metadata (key, value)
			SELECT key, value FROM src.archive_metadata
			WHERE key IN (SELECT ? || CAST(source_id AS TEXT) FROM selected_message_sources)
			ON CONFLICT (key) DO UPDATE SET value = excluded.value`, beeperReanchorMarkerPrefix); err != nil {
			return nil, fmt.Errorf("copy Beeper re-anchor markers: %w", err)
		}
	}

	if err := tx.QueryRowContext(
		ctx,
		"SELECT COUNT(*) FROM selected_messages",
	).Scan(&result.Messages); err != nil {
		return nil, fmt.Errorf("count selected messages: %w", err)
	}

	res, err = subsetcopy.ByName(ctx, tx, "conversations", `id IN (
			SELECT DISTINCT conversation_id FROM src.messages
			WHERE id IN (SELECT id FROM selected_messages)
		)`)
	if err != nil {
		return nil, fmt.Errorf("copy conversations: %w", err)
	}
	if result.Conversations, err = res.RowsAffected(); err != nil {
		return nil, fmt.Errorf("conversations rows affected: %w", err)
	}

	if exists, err := subsetcopy.SourceTableExists(ctx, tx, "conversation_policy"); err != nil {
		return nil, fmt.Errorf("check conversation policy schema: %w", err)
	} else if exists {
		if _, err := subsetcopy.ByName(ctx, tx, "conversation_policy", `conversation_id IN (SELECT id FROM conversations)`); err != nil {
			return nil, fmt.Errorf("copy conversation policy: %w", err)
		}
	}
	// The bootstrap after the copy classifies rooms with the source's policy
	// settings. Default settings would promote every Cold room.
	if hasArchiveMetadata {
		if err := copySubsetConversationPolicySettings(ctx, tx); err != nil {
			return nil, err
		}
	}

	if err := subsetcopy.CopyPeople(ctx, tx, options, result); err != nil {
		return nil, err
	}

	if err := copyMessages(ctx, tx); err != nil {
		return nil, err
	}
	// Merge-protection markers are portable owning-row state. Copy them from
	// the selected messages directly so they remain useful even when a subset
	// omits the detailed merge provenance that originally justified them.
	hasArchiveOnlyMarkers, err := subsetcopy.SourceTableExists(
		ctx,
		tx, "source_merge_archive_only_messages",
	)
	if err != nil {
		return nil, fmt.Errorf("inspect source archive-only markers: %w", err)
	}
	if hasArchiveOnlyMarkers {
		if _, err := subsetcopy.ByName(ctx, tx, "source_merge_archive_only_messages",
			`message_id IN (SELECT id FROM selected_messages)`); err != nil {
			return nil, fmt.Errorf("copy source archive-only markers: %w", err)
		}
	}

	// The copy names content_changed_at whenever the source has it, which
	// supplies the value explicitly and so bypasses the column's DEFAULT, and on
	// a database created from schema.sql there is no AFTER INSERT trigger behind
	// that default (the default is the whole INSERT-time writer there — see
	// EnsureTriggers). So a NULL watermark in the source lands in the subset as
	// a NULL watermark and nothing ever stamps it: the change feed's range
	// predicate excludes NULL, and InitSchema's `WHERE content_changed_at IS
	// NULL` backfill already ran on this database while it was empty and is
	// recorded as applied, so it will not run again. The row would be invisible
	// to the feed for the life of the archive.
	//
	// Normally this updates nothing — every write path stamps the column, and
	// the source's own migration filled it. It is the copy that has to be
	// closed, not the writers: this statement is the only thing standing
	// between a single NULL anywhere upstream and a permanently unreportable
	// message.
	//
	// It names only content_changed_at, so no trigger on `messages` fires here:
	// the content-change trigger is UPDATE OF the content columns, and the
	// last_modified trigger is UPDATE OF every column except this one (see
	// lastModifiedUpdateOfColumns).
	//
	// It is not, however, what decides the watermarks of a message that has a
	// body. The `INSERT INTO message_bodies` further down fires two triggers
	// that write the parent row directly rather than reacting to an UPDATE of
	// it: trg_message_bodies_content_changed_ins, and schema.sql's pre-existing
	// trg_message_bodies_last_modified_ins. So a copied message WITH a body
	// leaves this function with both content_changed_at and last_modified set
	// to the time of the copy; only a bodyless one keeps the source's values.
	// (Measured: a source row stamped 2001-02-03 04:05:06 arrives copy-stamped
	// when it has a body and unchanged when it does not.)
	//
	// That is left alone rather than worked around. last_modified has behaved
	// this way for as long as those body triggers have existed, and
	// content_changed_at now simply matches it. Neither column promises to
	// survive a copy: a subset is a new archive, its feed consumers start from
	// an empty cursor, and all they require of the watermark is that it is
	// non-NULL and in the single textual shape the lexical cursor can order —
	// which a copy-time stamp and a copied source value both satisfy.
	// TestCopySubset_BodyTriggersRestampWatermarks pins the behaviour.
	if _, err := tx.ExecContext(ctx, fmt.Sprintf(
		`UPDATE messages SET content_changed_at = %s WHERE content_changed_at IS NULL`,
		(&SQLiteDialect{}).ContentChangedNow())); err != nil {
		return nil, fmt.Errorf("stamp missing content_changed_at watermarks: %w", err)
	}

	// Null out reply_to_message_id when the parent message wasn't
	// selected, to avoid FK violations from dangling references.
	if _, err := tx.ExecContext(ctx, `
		UPDATE messages SET reply_to_message_id = NULL
		WHERE reply_to_message_id IS NOT NULL
		  AND reply_to_message_id NOT IN (
			SELECT id FROM messages
		)`); err != nil {
		return nil, fmt.Errorf("clear orphan reply refs: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO message_bodies SELECT * FROM src.message_bodies
		WHERE message_id IN (SELECT id FROM selected_messages)`); err != nil {
		return nil, fmt.Errorf("copy message_bodies: %w", err)
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO message_raw SELECT * FROM src.message_raw
		WHERE message_id IN (SELECT id FROM selected_messages)`); err != nil {
		return nil, fmt.Errorf("copy message_raw: %w", err)
	}

	for _, table := range []string{"email_link_keys", "import_message_links"} {
		present, err := subsetcopy.SourceTableExists(ctx, tx, table)
		if err != nil {
			return nil, fmt.Errorf("check %s: %w", table, err)
		}
		if present {
			if _, err := subsetcopy.ByName(ctx, tx, table, `message_id IN (SELECT id FROM selected_messages)`); err != nil {
				return nil, fmt.Errorf("copy %s: %w", table, err)
			}
		}
	}

	if _, err := subsetcopy.ByName(ctx, tx, "message_recipients",
		`message_id IN (SELECT id FROM selected_messages)`); err != nil {
		return nil, fmt.Errorf("copy message_recipients: %w", err)
	}

	// Derived account attribution copies with its delivery evidence and the
	// confirmed identities its derivation reads, so a copied row stays
	// consistent with the rows its next refresh reads.
	hasDeliveryAddresses, err := subsetcopy.SourceTableExists(ctx, tx, "message_delivery_addresses")
	if err != nil {
		return nil, err
	}
	if hasDeliveryAddresses {
		if _, err := subsetcopy.ByName(ctx, tx, "message_delivery_addresses",
			`message_id IN (SELECT id FROM selected_messages)`); err != nil {
			return nil, fmt.Errorf("copy message_delivery_addresses: %w", err)
		}
	}
	if err := copySubsetAccountIdentities(ctx, tx, options.IncludeIdentity, hasDeliveryAddresses); err != nil {
		return nil, err
	}
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO reactions SELECT * FROM src.reactions
		WHERE message_id IN (SELECT id FROM selected_messages)`); err != nil {
		return nil, fmt.Errorf("copy reactions: %w", err)
	}
	if present, err := subsetcopy.SourceTableExists(ctx, tx, "reaction_source_events"); err != nil {
		return nil, fmt.Errorf("check reaction_source_events: %w", err)
	} else if present {
		if _, err := subsetcopy.ByName(ctx, tx, "reaction_source_events",
			`reaction_id IN (SELECT id FROM reactions)`); err != nil {
			return nil, fmt.Errorf("copy reaction_source_events: %w", err)
		}
	}
	// Matrix recovery state, so the subset can still decrypt its placeholders.
	for _, matrix := range []struct{ table, where string }{
		{"matrix_encrypted_events", `message_id IN (SELECT id FROM selected_messages)`},
		{"matrix_pending_edits", `target_message_id IN (SELECT id FROM selected_messages)`},
		{"matrix_megolm_claims", `conversation_id IN (SELECT id FROM conversations)`},
	} {
		if present, err := subsetcopy.SourceTableExists(ctx, tx, matrix.table); err != nil {
			return nil, fmt.Errorf("check %s: %w", matrix.table, err)
		} else if present {
			if _, err := subsetcopy.ByName(ctx, tx, matrix.table, matrix.where); err != nil {
				return nil, fmt.Errorf("copy %s: %w", matrix.table, err)
			}
		}
	}

	if _, err := subsetcopy.ByName(ctx, tx, "attachments",
		`message_id IN (SELECT id FROM selected_messages)`); err != nil {
		return nil, fmt.Errorf("copy attachments: %w", err)
	}
	hasPreservedAttachmentMarkers, err := subsetcopy.SourceTableExists(
		ctx,
		tx, "source_merge_preserved_attachments",
	)
	if err != nil {
		return nil, fmt.Errorf("inspect source preserved-attachment markers: %w", err)
	}
	if hasPreservedAttachmentMarkers {
		if _, err := subsetcopy.ByName(ctx, tx, "source_merge_preserved_attachments",
			`attachment_id IN (
				SELECT id FROM src.attachments
				WHERE message_id IN (SELECT id FROM selected_messages)
			)`); err != nil {
			return nil, fmt.Errorf("copy source preserved-attachment markers: %w", err)
		}
	}
	if err := copySourceMergeLifecycle(ctx, tx); err != nil {
		return nil, err
	}

	res, err = subsetcopy.ByName(ctx, tx, "labels", `source_id IN (SELECT source_id FROM selected_message_sources)
		   OR id IN (
			SELECT label_id FROM src.message_labels
			WHERE message_id IN (SELECT id FROM selected_messages)
		)`)
	if err != nil {
		return nil, fmt.Errorf("copy labels: %w", err)
	}
	if result.Labels, err = res.RowsAffected(); err != nil {
		return nil, fmt.Errorf("labels rows affected: %w", err)
	}
	if present, err := subsetcopy.SourceTableExists(ctx, tx, "source_merge_preserved_labels"); err != nil {
		return nil, fmt.Errorf("inspect archived label markers: %w", err)
	} else if present {
		if _, err := subsetcopy.ByName(ctx, tx, "source_merge_preserved_labels",
			`label_id IN (SELECT id FROM labels)`); err != nil {
			return nil, fmt.Errorf("copy archived label markers: %w", err)
		}
	}

	if _, err := tx.ExecContext(ctx, `
		INSERT INTO message_labels SELECT * FROM src.message_labels
		WHERE message_id IN (SELECT id FROM selected_messages)
		  AND label_id IN (SELECT id FROM labels)`); err != nil {
		return nil, fmt.Errorf("copy message_labels: %w", err)
	}
	if present, err := subsetcopy.SourceTableExists(ctx, tx, "imap_message_memberships"); err != nil {
		return nil, fmt.Errorf("inspect IMAP memberships: %w", err)
	} else if present {
		if _, err := subsetcopy.ByName(ctx, tx, "imap_message_memberships",
			`message_id IN (SELECT id FROM selected_messages) AND source_id IN (SELECT id FROM sources)`); err != nil {
			return nil, fmt.Errorf("copy IMAP memberships: %w", err)
		}
	}
	if present, err := subsetcopy.SourceTableExists(ctx, tx, "provider_mailbox_observations"); err != nil {
		return nil, fmt.Errorf("inspect provider mailbox observations: %w", err)
	} else if present {
		if _, err := subsetcopy.ByName(ctx, tx, "provider_mailbox_observations",
			`message_id IN (SELECT id FROM selected_messages)`); err != nil {
			return nil, fmt.Errorf("copy provider mailbox observations: %w", err)
		}
	}

	preservedLabels, err := preserveSubsetDraftEvidence(ctx, tx)
	if err != nil {
		return nil, fmt.Errorf("preserve subset draft evidence: %w", err)
	}
	result.Labels += preservedLabels
	for _, table := range []string{"loop_decisions", "message_commitments", "commitment_decisions"} {
		present, err := subsetcopy.SourceTableExists(ctx, tx, table)
		if err != nil {
			return nil, err
		}
		if !present {
			continue
		}
		if _, err := subsetcopy.ByName(ctx, tx, table, `message_id IN (SELECT id FROM selected_messages)`); err != nil {
			return nil, fmt.Errorf("copy %s: %w", table, err)
		}
	}
	if present, err := subsetcopy.SourceTableExists(ctx, tx, "meeting_link_decisions"); err != nil {
		return nil, err
	} else if present {
		if err := copySubsetMeetingDecisions(ctx, db, tx); err != nil {
			return nil, fmt.Errorf("copy meeting decisions: %w", err)
		}
	}

	// A Matrix cursor can carry pending relation events from rooms outside
	// the subset, so exports start Matrix sync over.
	if _, err := tx.ExecContext(ctx, `UPDATE sources SET sync_cursor = NULL WHERE source_type = 'matrix'`); err != nil {
		return nil, fmt.Errorf("clear Matrix subset cursors: %w", err)
	}

	if _, err := tx.ExecContext(
		ctx,
		"DROP TABLE IF EXISTS selected_messages",
	); err != nil {
		return nil, fmt.Errorf("drop temp table: %w", err)
	}
	if _, err := tx.ExecContext(
		ctx,
		"DROP TABLE IF EXISTS selected_message_sources",
	); err != nil {
		return nil, fmt.Errorf("drop source temp table: %w", err)
	}

	return result, nil
}

// copyMessages copies the selected messages, naming the columns the source and
// destination have in common, read from the two schemas at copy time.
func copyMessages(ctx context.Context, tx *sql.Tx) error {
	if _, err := subsetcopy.ByName(ctx, tx, "messages",
		`id IN (SELECT id FROM selected_messages)`); err != nil {
		return fmt.Errorf("copy messages: %w", err)
	}
	return nil
}

// copySourceMergeLifecycle preserves source settings and detailed merge audit
// rows only when every foreign-key endpoint remains inside the subset. The
// portable message and attachment markers are copied earlier by their owning
// rows, so incomplete audit packets do not weaken merge protection.
func copySourceMergeLifecycle(ctx context.Context, tx *sql.Tx) error {
	hasSettings, err := subsetcopy.SourceTableExists(ctx, tx, "source_settings")
	if err != nil {
		return fmt.Errorf("inspect source settings schema: %w", err)
	}
	if hasSettings {
		where := `source_id IN (SELECT id FROM sources)`
		hasMergeTarget, err := subsetcopy.SourceColumnExists(
			ctx,
			tx, "source_settings", "merged_into_source_id",
		)
		if err != nil {
			return fmt.Errorf("inspect source lifecycle reference: %w", err)
		}
		if hasMergeTarget {
			where += ` AND (merged_into_source_id IS NULL OR merged_into_source_id IN (
				SELECT id FROM sources
			))`
		}
		if _, err := subsetcopy.ByName(ctx, tx, "source_settings", where); err != nil {
			return fmt.Errorf("copy source settings: %w", err)
		}
	}

	for _, record := range []struct {
		table string
		where string
	}{
		{
			table: "source_merge_messages",
			where: `message_id IN (SELECT id FROM selected_messages)
				AND original_source_id IN (SELECT id FROM sources)
				AND (survivor_message_id IS NULL OR survivor_message_id IN (
					SELECT id FROM messages
				))`,
		},
		{
			table: "source_merge_conversations",
			where: `conversation_id IN (SELECT id FROM conversations)
				AND original_source_id IN (SELECT id FROM sources)
				AND destination_conversation_id IN (SELECT id FROM conversations)`,
		},
		{
			table: "source_merge_attachments",
			where: `attachment_id IN (SELECT id FROM attachments)
				AND original_attachment_id IN (SELECT id FROM attachments)
				AND original_source_id IN (SELECT id FROM sources)`,
		},
		{
			table: "source_merges",
			where: `from_source_id IN (SELECT id FROM sources)
				AND into_source_id IN (SELECT id FROM sources)`,
		},
	} {
		exists, err := subsetcopy.SourceTableExists(ctx, tx, record.table)
		if err != nil {
			return fmt.Errorf("inspect %s schema: %w", record.table, err)
		}
		if !exists {
			continue
		}
		if _, err := subsetcopy.ByName(ctx, tx, record.table, record.where); err != nil {
			return fmt.Errorf("copy %s: %w", record.table, err)
		}
	}
	return nil
}

// updateConversationCounts updates the denormalized counts on
// conversations to be consistent with the copied subset.
func updateConversationCounts(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `
		UPDATE conversations SET
			message_count = (
				SELECT COUNT(*) FROM messages
				WHERE conversation_id = conversations.id
			),
			participant_count = (
				SELECT COUNT(*) FROM conversation_participants
				WHERE conversation_id = conversations.id
			),
			last_message_at = (
				SELECT MAX(COALESCE(sent_at, received_at, internal_date))
				FROM messages
				WHERE conversation_id = conversations.id
			)`)
	return err
}

// populateFTS rebuilds the FTS5 index from the copied data.
func populateFTS(ctx context.Context, db *sql.DB) error {
	_, err := db.ExecContext(ctx, `
		INSERT OR REPLACE INTO messages_fts(
			rowid, message_id, subject, body,
			from_addr, to_addr, cc_addr
		)
		SELECT m.id, m.id, COALESCE(m.subject, ''),
			COALESCE(mb.body_text, ''),
			COALESCE(
				CASE WHEN m.message_type != 'email' AND m.message_type IS NOT NULL AND m.message_type != ''
				     THEN (SELECT COALESCE(p.phone_number, p.email_address) FROM participants p WHERE p.id = m.sender_id)
				END,
				(SELECT GROUP_CONCAT(`+identityindex.SenderAddressExpr("mr", "p")+`, ' ')
				 FROM message_recipients mr
				 JOIN participants p ON p.id = mr.participant_id
				 WHERE mr.message_id = m.id
				   AND mr.recipient_type = 'from'),
				''
			),
			COALESCE((
				SELECT GROUP_CONCAT(p.email_address, ' ')
				FROM message_recipients mr
				JOIN participants p ON p.id = mr.participant_id
				WHERE mr.message_id = m.id
				  AND mr.recipient_type = 'to'
			), ''),
			COALESCE((
				SELECT GROUP_CONCAT(p.email_address, ' ')
				FROM message_recipients mr
				JOIN participants p ON p.id = mr.participant_id
				WHERE mr.message_id = m.id
				  AND mr.recipient_type = 'cc'
			), '')
		FROM messages m
		LEFT JOIN message_bodies mb ON mb.message_id = m.id`)
	return err
}

// copySubsetAccountIdentities copies the confirmed identities of the subset's
// sources. By default it copies only the addresses an included message's
// attribution reads, matched within that message's own source: its account,
// delivery addresses, From/To/Cc addresses, and the source's own mailbox or
// calendar. An alias that no included message of its source uses stays out
// unless includeAll asks for every identity.
func copySubsetAccountIdentities(ctx context.Context, tx *sql.Tx, includeAll, hasDeliveryAddresses bool) error {
	present, err := subsetcopy.SourceTableExists(ctx, tx, "account_identities")
	if err != nil || !present {
		return err
	}
	where := `source_id IN (SELECT source_id FROM selected_message_sources)`
	if !includeAll {
		if err := selectSubsetIdentityKeys(ctx, tx, hasDeliveryAddresses); err != nil {
			return err
		}
		where += ` AND EXISTS (SELECT 1 FROM selected_identity_keys k
			WHERE k.source_id = account_identities.source_id AND k.address_key = account_identities.address_key)`
	}
	if _, err := subsetcopy.ByName(ctx, tx, "account_identities", where); err != nil {
		return fmt.Errorf("copy account_identities: %w", err)
	}
	for _, table := range []string{"selected_identity_keys", "selected_attribution_participants"} {
		if _, err := tx.ExecContext(ctx, `DROP TABLE IF EXISTS `+table); err != nil {
			return fmt.Errorf("drop %s: %w", table, err)
		}
	}
	return nil
}

// selectSubsetIdentityKeys fills selected_identity_keys with each source and
// address the attribution of an included message of that source can read.
func selectSubsetIdentityKeys(ctx context.Context, tx *sql.Tx, hasDeliveryAddresses bool) error {
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE selected_attribution_participants AS
		SELECT m.source_id, mr.participant_id FROM src.message_recipients mr
		JOIN src.messages m ON m.id = mr.message_id
		WHERE mr.message_id IN (SELECT id FROM selected_messages)
		  AND mr.recipient_type IN ('from', 'to', 'cc') AND mr.participant_id IS NOT NULL
		UNION ALL
		SELECT source_id, sender_id FROM src.messages
		WHERE id IN (SELECT id FROM selected_messages) AND sender_id IS NOT NULL`); err != nil {
		return fmt.Errorf("select subset attribution participants: %w", err)
	}
	selectors := []string{
		`SELECT ap.source_id AS source_id, LOWER(TRIM(p.email_address)) AS address_key
		 FROM selected_attribution_participants ap JOIN src.participants p ON p.id = ap.participant_id
		 WHERE p.email_address IS NOT NULL`,
		`SELECT ap.source_id, LOWER(TRIM(pi.identifier_value))
		 FROM selected_attribution_participants ap
		 JOIN src.participant_identifiers pi ON pi.participant_id = ap.participant_id`,
	}
	optional := []struct{ table, column, selector string }{
		{"message_recipients", "email_address", `SELECT m.source_id, LOWER(TRIM(mr.email_address))
			FROM src.message_recipients mr JOIN src.messages m ON m.id = mr.message_id
			WHERE mr.message_id IN (SELECT id FROM selected_messages)
			  AND mr.recipient_type IN ('from', 'to', 'cc') AND mr.email_address IS NOT NULL`},
		{"messages", "account_address", `SELECT source_id, account_address FROM src.messages
			WHERE id IN (SELECT id FROM selected_messages) AND account_address IS NOT NULL`},
	}
	for _, o := range optional {
		present, err := subsetcopy.SourceColumnExists(ctx, tx, o.table, o.column)
		if err != nil {
			return err
		}
		if present {
			selectors = append(selectors, o.selector)
		}
	}
	if hasDeliveryAddresses {
		selectors = append(selectors, `SELECT m.source_id, d.address FROM src.message_delivery_addresses d
			JOIN src.messages m ON m.id = d.message_id
			WHERE d.message_id IN (SELECT id FROM selected_messages)`)
	}
	if _, err := tx.ExecContext(ctx, `CREATE TEMP TABLE selected_identity_keys AS `+
		strings.Join(selectors, " UNION ALL ")); err != nil {
		return fmt.Errorf("select subset identity addresses: %w", err)
	}
	keys, err := subsetSourceMailboxes(ctx, tx)
	if err != nil {
		return err
	}
	pending, err := subsetPendingDeliveryAddresses(ctx, tx)
	if err != nil {
		return err
	}
	for _, key := range append(keys, pending...) {
		if _, err := tx.ExecContext(ctx, `INSERT INTO selected_identity_keys (source_id, address_key) VALUES (?, ?)`,
			key.sourceID, key.address); err != nil {
			return fmt.Errorf("select subset identity address: %w", err)
		}
	}
	return nil
}

type subsetIdentityKey struct {
	sourceID int64
	address  string
}

// subsetSourceMailboxes returns each included source's own mailbox and
// calendar mailbox, which attribution falls back to.
func subsetSourceMailboxes(ctx context.Context, tx *sql.Tx) ([]subsetIdentityKey, error) {
	rows, err := tx.QueryContext(ctx, `SELECT id, source_type, COALESCE(identifier, ''), sync_config FROM src.sources
		WHERE id IN (SELECT source_id FROM selected_message_sources)`)
	if err != nil {
		return nil, fmt.Errorf("read subset sources: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []subsetIdentityKey
	for rows.Next() {
		var sourceID int64
		var sourceType, identifier string
		var syncConfig sql.NullString
		if err := rows.Scan(&sourceID, &sourceType, &identifier, &syncConfig); err != nil {
			return nil, fmt.Errorf("scan subset source: %w", err)
		}
		for _, mailbox := range []string{accountSink(sourceType, identifier), calendarMailbox(syncConfig)} {
			if mailbox != "" {
				out = append(out, subsetIdentityKey{sourceID, mailbox})
			}
		}
	}
	return out, rows.Err()
}

// subsetPendingDeliveryAddresses reads the delivery headers of included email
// rows still pending attribution. Their delivery addresses are not stored
// yet, so the subset would otherwise drop an alias only those headers name.
// Reads use the same bounded prefix as derivation; undecodable payloads add
// nothing, as they add no evidence there.
func subsetPendingDeliveryAddresses(ctx context.Context, tx *sql.Tx) ([]subsetIdentityKey, error) {
	present, err := subsetcopy.SourceColumnExists(ctx, tx, "messages", "account_path")
	if err != nil || !present {
		return nil, err
	}
	rows, err := tx.QueryContext(ctx, `SELECT m.source_id, SUBSTR(r.raw_data, 1, ?), r.compression
		FROM src.messages m JOIN src.message_raw r ON r.message_id = m.id
		WHERE m.id IN (SELECT id FROM selected_messages)
		  AND m.account_path IS NULL AND COALESCE(m.message_type, '') IN ('', 'email')
		  AND r.raw_format = 'mime'`, accountHeaderRawPrefix)
	if err != nil {
		return nil, fmt.Errorf("read pending subset headers: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var out []subsetIdentityKey
	for rows.Next() {
		var sourceID int64
		var prefix []byte
		var compression sql.NullString
		if err := rows.Scan(&sourceID, &prefix, &compression); err != nil {
			return nil, fmt.Errorf("scan pending subset headers: %w", err)
		}
		headers, _ := decodeDeliveryHeaders(prefix, compression, emailattribution.MaxHeaderBytes)
		for _, address := range append(headers.Original, headers.Delivered...) {
			out = append(out, subsetIdentityKey{sourceID, address})
		}
	}
	return out, rows.Err()
}

// Managed draft records stay behind. Keep their authorship and any draft
// evidence that copied labels and IMAP memberships do not already preserve.
func preserveSubsetDraftEvidence(ctx context.Context, tx *sql.Tx) (int64, error) {
	drafts := `SELECT m.id FROM src.messages m JOIN src.sources s ON s.id = m.source_id
		WHERE m.id IN (SELECT id FROM selected_messages)
		  AND ` + draftEvidenceInSchemaSQL("src.", "m", "s")
	if _, err := tx.ExecContext(ctx, `UPDATE messages SET draft_authored = TRUE
		WHERE draft_authored = FALSE AND id IN (`+drafts+`)`); err != nil {
		return 0, err
	}
	missing := `SELECT m.id, m.source_id FROM messages m JOIN sources s ON s.id = m.source_id
		WHERE m.id IN (` + drafts + `) AND NOT ` + draftEvidenceSQL("m", "s")
	rows, err := tx.QueryContext(ctx, `SELECT source_id FROM (`+missing+`) GROUP BY source_id`)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	var sourceIDs []int64
	for rows.Next() {
		var sourceID int64
		if err := rows.Scan(&sourceID); err != nil {
			return 0, err
		}
		sourceIDs = append(sourceIDs, sourceID)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	for _, sourceID := range sourceIDs {
		name := fmt.Sprintf("msgvault-archive:%d:draft", sourceID)
		for {
			var used bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM labels WHERE source_id = ? AND name = ?)`, sourceID, name).Scan(&used); err != nil {
				return 0, err
			}
			if !used {
				break
			}
			name += ":archive"
		}
		var labelID int64
		if err := tx.QueryRowContext(ctx, `INSERT INTO labels(source_id, name, system_role)
			VALUES (?, ?, 'drafts') RETURNING id`, sourceID, name).Scan(&labelID); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO source_merge_preserved_labels(label_id) VALUES (?)`, labelID); err != nil {
			return 0, err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO message_labels(message_id, label_id)
			SELECT id, ? FROM (`+missing+`) WHERE source_id = ?`, labelID, sourceID); err != nil {
			return 0, err
		}
	}
	return int64(len(sourceIDs)), nil
}

func copySubsetMeetingDecisions(ctx context.Context, db *sql.DB, tx *sql.Tx) error {
	// The attached source and selected destination share this transaction's snapshot.
	rewrite := strings.NewReplacer(
		"FROM messages", "FROM src.messages", "JOIN messages", "JOIN src.messages",
		"FROM calendar_events", "FROM src.calendar_events", "JOIN calendar_events", "JOIN src.calendar_events",
		"FROM meeting_copy_survivors", "FROM src.meeting_copy_survivors",
		"FROM source_merge_messages", "FROM src.source_merge_messages",
		"FROM source_merge_archive_only_messages", "FROM src.source_merge_archive_only_messages",
	)
	s := &Store{db: newLoggedDB(db, nil), dialect: &SQLiteDialect{}}
	reader := reboundSQLReader{SQLReader: tx, rebind: rewrite.Replace}
	ctx = context.WithValue(ctx, readSnapshotKey{}, &readSnapshot{db: db, reader: reader})
	rows, err := tx.QueryContext(ctx, `SELECT id,left_message_id,left_kind,left_key,right_message_id,right_kind,right_key,decision FROM src.meeting_link_decisions ORDER BY id DESC`)
	if err != nil {
		return err
	}
	var edges []meetinglink.Edge
	for rows.Next() {
		var edge meetinglink.Edge
		if err := rows.Scan(&edge.ID, &edge.Left.ID, &edge.Left.Kind, &edge.Left.Key, &edge.Right.ID, &edge.Right.Kind, &edge.Right.Key, &edge.Decision); err != nil {
			return errors.Join(err, rows.Close()) //nolint:sqlclosecheck // Close before returning the scan error.
		}
		edges = append(edges, edge)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	resolve := func(id int64) (int64, bool, error) {
		id, ok, err := s.resolveMeetingMessage(ctx, id)
		if err != nil || !ok {
			return 0, false, err
		}
		var selected bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM selected_messages WHERE id=?)`, id).Scan(&selected); err != nil {
			return 0, false, err
		}
		return id, selected, nil
	}
	for _, edge := range edges {
		left, ok, err := resolve(edge.Left.ID)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		right, ok, err := resolve(edge.Right.ID)
		if err != nil {
			return err
		}
		if !ok {
			continue
		}
		if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO meeting_link_decisions(id,left_message_id,left_kind,left_key,right_message_id,right_kind,right_key,decision) VALUES(?,?,?,?,?,?,?,?)`, edge.ID, left, edge.Left.Kind, edge.Left.Key, right, edge.Right.Kind, edge.Right.Key, edge.Decision); err != nil {
			return err
		}
	}
	return nil
}

// copySubsetConversationPolicySettings copies the source's room policy
// settings. Configuration overrides name accounts and rooms, so only those for
// rooms the subset copied are kept.
func copySubsetConversationPolicySettings(ctx context.Context, tx *sql.Tx) error {
	var raw string
	err := tx.QueryRowContext(ctx, `SELECT value FROM src.archive_metadata WHERE key = ?`, conversationPolicySettingsKey).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("read conversation policy settings: %w", err)
	}
	var settings conversationpolicy.Settings
	if err := json.Unmarshal([]byte(raw), &settings); err != nil {
		return fmt.Errorf("decode conversation policy settings: %w", err)
	}
	kept := settings.Overrides[:0]
	for _, override := range settings.Overrides {
		var copied bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conversations c JOIN sources s ON s.id = c.source_id
			WHERE s.source_type = ? AND s.identifier = ? AND c.source_conversation_id = ?)`,
			override.SourceType, override.SourceIdentifier, override.ConversationID).Scan(&copied); err != nil {
			return fmt.Errorf("match conversation policy override: %w", err)
		}
		if copied {
			kept = append(kept, override)
		}
	}
	settings.Overrides = kept
	// Store the normalized form configuration writes, so the bootstrap after
	// the copy sees unchanged settings.
	_, value, err := normalizedConversationPolicySettings(settings)
	if err != nil {
		return fmt.Errorf("encode conversation policy settings: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO archive_metadata (key, value) VALUES (?, ?)
		ON CONFLICT (key) DO UPDATE SET value = excluded.value`, conversationPolicySettingsKey, value); err != nil {
		return fmt.Errorf("copy conversation policy settings: %w", err)
	}
	return nil
}
