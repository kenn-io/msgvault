package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store/personmerge"
	"go.kenn.io/msgvault/internal/store/subsetfixture"
)

func TestSubsetPersonMergePacketRebuildsDerivedActivity(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	sourcePath := createTestSourceDB(t, t.TempDir(), 4)
	source, err := Open(sourcePath)
	require.NoError(err)
	survivor, _, err := source.CreatePersonFromParticipant(2)
	require.NoError(err)
	absorbed, _, err := source.CreatePersonFromParticipant(3)
	require.NoError(err)
	occurredAt := time.Date(2024, 1, 1, 1, 0, 0, 0, time.UTC)
	_, err = source.DB().ExecContext(ctx, source.Rebind(`INSERT INTO activity_events (
		message_id, ref_kind, source_id, channel, occurred_at, date_origin,
		date_precision, timezone, utc_offset_minutes, local_date, direction,
		owner_address, projected_last_modified, projected_identity_revision,
		projected_account_identity_revision
	) VALUES (?, 'message', 1, 'email', ?, 'sent_at', 'timestamp',
		'UTC', 0, '2024-01-01', 'inbound', 'private-owner@example.com', ?, 1, 1)`),
		1, occurredAt, occurredAt)
	require.NoError(err)
	_, err = source.DB().ExecContext(ctx, source.Rebind(`INSERT INTO activity_event_persons
		(message_id, person_id, role, evidence, local_date)
		VALUES (?, ?, 'sender', 'direct', '2024-01-01')`), 1, survivor.ID)
	require.NoError(err)
	_, err = source.DB().ExecContext(ctx, source.Rebind(`INSERT INTO person_contact_state (
		person_id, first_contact_message_id, last_contact_message_id,
		last_contact_owner, interaction_count
	) VALUES (?, 1, 1, 'private-owner@example.com', 1)`), survivor.ID)
	require.NoError(err)

	merged, err := source.MergePersonsContext(ctx, PersonMergeRequest{
		SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: survivor.Revision,
		ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey:           "subset-derived-activity-merge", Actor: "test",
	})
	require.NoError(err)
	var snapshotBlob []byte
	var snapshotSHA256 string
	require.NoError(source.DB().QueryRowContext(ctx, source.Rebind(`SELECT
		snapshot_blob, snapshot_sha256 FROM person_merges WHERE id = ?`),
		merged.Merge.ID).Scan(&snapshotBlob, &snapshotSHA256))
	snapshot, err := personmerge.Decode(snapshotBlob, snapshotSHA256)
	require.NoError(err)
	snapshotTables := make([]string, 0, len(snapshot.Rows))
	for _, row := range snapshot.Rows {
		snapshotTables = append(snapshotTables, row.TableName)
	}
	assert.NotContains(snapshotTables, "activity_event_persons")
	assert.NotContains(snapshotTables, "person_contact_state")
	require.NoError(source.Close())

	destinationDir := filepath.Join(t.TempDir(), "subset")
	_, err = CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, 1, CopySubsetOptions{
		IncludeIdentity: true, IncludeProfiles: true,
		IncludeAttributes: true, IncludeVCardResources: true,
	})
	require.NoError(err)
	destination, err := Open(filepath.Join(destinationDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(destination.Close()) })
	_, err = destination.GetPersonContext(ctx, merged.Person.ID)
	require.NoError(err)
	_, err = destination.GetPersonMergeContext(ctx, merged.Merge.ID)
	require.NoError(err)
}

// createTestSourceDB creates a source database with schema and test
// data. Returns the path to the database.
func createTestSourceDB(t *testing.T, dir string, msgCount int) string {
	t.Helper()
	dbPath := filepath.Join(dir, "msgvault.db")
	st := sqliteTestStoreAt(t, dbPath)
	_ = st.Close()
	subsetfixture.SeedSource(t, dbPath, msgCount)
	return dbPath
}

func TestCopySubset_UpgradedAttachmentColumnOrder(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	srcDB := createTestSourceDB(t, t.TempDir(), 1)
	dstDir := filepath.Join(t.TempDir(), "dst")

	legacy, err := sql.Open(sqliteutil.DriverName(), srcDB+"?_foreign_keys=OFF")
	require.NoError(err)
	_, err = legacy.ExecContext(t.Context(), `
		DROP TRIGGER IF EXISTS trg_attachment_message_live_change;
		DROP TABLE attachments;
		CREATE TABLE attachments (
			id INTEGER PRIMARY KEY,
			message_id INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
			filename TEXT,
			mime_type TEXT,
			size INTEGER,
			content_hash TEXT,
			storage_path TEXT NOT NULL,
			media_type TEXT,
			width INTEGER,
			height INTEGER,
			duration_ms INTEGER,
			thumbnail_hash TEXT,
			thumbnail_path TEXT,
			source_attachment_id TEXT,
			attachment_metadata JSON,
			encryption_version INTEGER DEFAULT 0,
			created_at DATETIME DEFAULT CURRENT_TIMESTAMP
		);
	`)
	require.NoError(err, "restore pre-occurrence attachment schema")
	_, err = legacy.ExecContext(t.Context(), `DELETE FROM applied_migrations WHERE name = ?`, migrationAttachmentOccurrenceUnique)
	require.NoError(err, "reopen attachment occurrence migration")
	require.NoError(legacy.Close())

	upgraded, err := Open(srcDB)
	require.NoError(err)
	require.NoError(upgraded.InitSchema(), "upgrade attachment schema")
	hash := strings.Repeat("ab", 32)
	require.NoError(upgraded.UpsertAttachmentRecord(t.Context(), 1, AttachmentWrite{
		Filename: "evidence.pdf", MIMEType: "application/pdf", Size: 1234,
		ContentHash: hash, StoragePath: hash[:2] + "/" + hash,
		SourceAttachmentID: "teams:link:a1", Metadata: `{"origin":"upgraded"}`,
		Role: AttachmentRoleStandalone, RoleSource: AttachmentRoleSourceProviderExplicit,
		SourcePartKey: "teams:link:a1", ContentID: "evidence@example.invalid",
	}))
	_, err = upgraded.DB().ExecContext(t.Context(), `UPDATE attachments SET encryption_version = 7 WHERE message_id = 1`)
	require.NoError(err)
	require.NoError(upgraded.Close())

	result, err := CopySubset(t.Context(), srcDB, dstDir, 1, false)
	require.NoError(err, "copy subset from upgraded attachment schema")
	assert.Equal(int64(1), result.Messages)

	destination, err := sql.Open(sqliteutil.DriverName(), filepath.Join(dstDir, "msgvault.db"))
	require.NoError(err)
	defer func() { _ = destination.Close() }()
	var (
		filename, mimeType, contentHash, storagePath   string
		sourceAttachmentID, metadata, role, roleSource string
		sourcePartKey, contentID                       string
		size, encryptionVersion                        int64
	)
	require.NoError(destination.QueryRowContext(t.Context(), `
		SELECT filename, mime_type, size, content_hash, storage_path,
		       source_attachment_id, attachment_metadata, attachment_role,
		       role_source, source_part_key, content_id, encryption_version
		FROM attachments WHERE message_id = 1
	`).Scan(
		&filename, &mimeType, &size, &contentHash, &storagePath,
		&sourceAttachmentID, &metadata, &role, &roleSource,
		&sourcePartKey, &contentID, &encryptionVersion,
	))
	assert.Equal("evidence.pdf", filename)
	assert.Equal("application/pdf", mimeType)
	assert.Equal(int64(1234), size)
	assert.Equal(hash, contentHash)
	assert.Equal(hash[:2]+"/"+hash, storagePath)
	assert.Equal("teams:link:a1", sourceAttachmentID)
	assert.JSONEq(`{"origin":"upgraded"}`, metadata)
	assert.Equal(string(AttachmentRoleStandalone), role)
	assert.Equal(string(AttachmentRoleSourceProviderExplicit), roleSource)
	assert.Equal("teams:link:a1", sourcePartKey)
	assert.Equal("evidence@example.invalid", contentID)
	assert.Equal(int64(7), encryptionVersion)
}

// TestCopySubset_CommonColumnWithQuoteIsEscapedAndCopied covers a column
// present in both schemas whose name contains a double quote. That name is
// interpolated into the copy's SQL, so commonColumns escapes it — doubling the
// quote, the way SQL escapes one inside a quoted identifier — rather than
// refusing the copy. The name also carries an injection payload, which the
// escaping renders inert.
func TestCopySubset_CommonColumnWithQuoteIsEscapedAndCopied(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dir := t.TempDir()
	srcPath := filepath.Join(dir, "src.db")
	dstPath := filepath.Join(dir, "dst.db")

	// Closes the identifier, ends the statement, drops the table, and comments
	// out whatever the interpolator appends after it.
	const hostile = `we"ird" ); DROP TABLE t; --`
	quoted := `"` + strings.ReplaceAll(hostile, `"`, `""`) + `"`

	for _, path := range []string{srcPath, dstPath} {
		db, err := sql.Open(sqliteutil.DriverName(), path)
		require.NoError(err, "open %s", path)
		_, err = db.ExecContext(t.Context(), `CREATE TABLE t (id INTEGER, `+quoted+` TEXT)`)
		require.NoError(err, "create t in %s", path)
		require.NoError(db.Close(), "close %s", path)
	}

	srcDB, err := sql.Open(sqliteutil.DriverName(), srcPath)
	require.NoError(err, "open source db")
	_, err = srcDB.ExecContext(t.Context(), `INSERT INTO t (id, `+quoted+`) VALUES (1, 'carried')`)
	require.NoError(err, "seed source row")
	require.NoError(srcDB.Close(), "close source db")

	db, err := sql.Open(sqliteutil.DriverName(), dstPath)
	require.NoError(err, "open destination db")
	defer func() { _ = db.Close() }()
	_, err = db.ExecContext(t.Context(), fmt.Sprintf("ATTACH DATABASE '%s' AS src", srcPath))
	require.NoError(err, "attach source db")

	tx, err := db.BeginTx(t.Context(), nil)
	require.NoError(err, "begin transaction")
	defer func() { _ = tx.Rollback() }()

	cols, err := commonColumns(t.Context(), tx, "t")
	require.NoError(err, "commonColumns must render a quoted column name, not refuse it")
	assert.Equal([]string{`"id"`, quoted}, cols,
		"the embedded quote must be doubled, not dropped and not rejected")

	_, err = copyByName(t.Context(), tx, "t", "id = ?", 1)
	require.NoError(err, "copy through the escaped column list")

	var carried string
	require.NoError(tx.QueryRowContext(t.Context(), `SELECT `+quoted+` FROM t WHERE id = 1`).Scan(&carried),
		"read the copied value")
	assert.Equal("carried", carried, "the copy must carry the oddly named column's value")

	var tables int
	require.NoError(tx.QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 't'`).Scan(&tables),
		"read sqlite_master")
	assert.Equal(1, tables, "the payload riding in the column name must not have executed")
}

// TestCopySubset_UpgradedAuxiliaryColumnOrder covers copying from a source
// archive whose labels, participants, and conversations tables carry the
// upgraded column order: the legacy ALTER TABLE ADD COLUMN migrations append
// system_role, phone_number/canonical_id, and title/conversation_type at the
// end of their tables, while a fresh schema.sql database declares them
// mid-table. A positional SELECT * copy from such a source into a fresh
// subset lands values in the wrong columns — labels.system_role and
// labels.color swap, which loses the 'sent' role that sent-folder identity
// discovery depends on. The copy names its columns, so every value must land
// in its own column.
func TestCopySubset_UpgradedAuxiliaryColumnOrder(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	srcDir := t.TempDir()
	dstDir := filepath.Join(t.TempDir(), "dst")
	srcDB := createTestSourceDB(t, srcDir, 2)

	db, err := sql.Open(sqliteutil.DriverName(), srcDB+"?_foreign_keys=OFF")
	require.NoError(err, "open source db")
	// This fixture starts from today's schema and reverses column migrations to
	// reproduce an upgraded archive's physical order. Real upgrades add these
	// columns before installing person-sweep triggers; mirror that order so
	// SQLite does not validate current trigger bodies against an intermediate
	// historical table shape.
	require.NoError(dropPersonSweepSQLiteTriggers(db), "drop sweep triggers before reverse migration")

	// Rebuild each table into the shape the legacy ADD COLUMN migrations
	// produce: the late-added columns re-appended at the end, in migration
	// order. Indexes and triggers on the dropped columns go first — SQLite
	// refuses to drop a column referenced by either — and the activity
	// trigger is recreated afterwards with its schema.sql definition, since
	// a real upgraded archive carries it.
	for _, stmt := range []string{
		`ALTER TABLE labels DROP COLUMN system_role`,
		`ALTER TABLE labels ADD COLUMN system_role TEXT`,

		`DROP INDEX IF EXISTS idx_participants_phone`,
		`DROP INDEX IF EXISTS idx_participants_canonical`,
		`DROP TRIGGER IF EXISTS trg_embedding_changes_participant_display_name`,
		`DROP TRIGGER IF EXISTS participants_metadata_fts_insert`,
		`DROP TRIGGER IF EXISTS participants_metadata_fts_update`,
		`DROP TRIGGER IF EXISTS participants_metadata_fts_delete`,
		`ALTER TABLE participants DROP COLUMN phone_number`,
		`ALTER TABLE participants DROP COLUMN canonical_id`,
		`ALTER TABLE participants ADD COLUMN phone_number TEXT`,
		`ALTER TABLE participants ADD COLUMN canonical_id TEXT`,

		`DROP INDEX IF EXISTS idx_conversations_type`,
		`DROP TRIGGER IF EXISTS trg_embedding_changes_conversation_title`,
		`DROP TRIGGER IF EXISTS trg_message_code_checks_title`,
		`DROP TRIGGER IF EXISTS trg_activity_queue_conversation_type_update`,
		`DROP TRIGGER IF EXISTS trg_chat_members_messages_update`,
		`DROP TRIGGER IF EXISTS trg_chat_members_messages_delete`,
		`DROP TRIGGER IF EXISTS trg_chat_members_recipients_update`,
		`DROP TRIGGER IF EXISTS trg_chat_members_recipients_delete`,
		`DROP TRIGGER IF EXISTS trg_chat_members_conversation_type`,
		`ALTER TABLE conversations DROP COLUMN conversation_type`,
		`ALTER TABLE conversations DROP COLUMN title`,
		`ALTER TABLE conversations ADD COLUMN title TEXT`,
		`ALTER TABLE conversations ADD COLUMN conversation_type TEXT NOT NULL DEFAULT 'email_thread'`,
		`CREATE TRIGGER trg_activity_queue_conversation_type_update
		 AFTER UPDATE OF conversation_type ON conversations FOR EACH ROW
		 WHEN OLD.conversation_type IS NOT NEW.conversation_type
		 BEGIN
		     INSERT INTO activity_projection_queue (message_id, revision, queued_at)
		     SELECT id, 1, CURRENT_TIMESTAMP
		     FROM messages WHERE conversation_id = NEW.id
		     ON CONFLICT(message_id) DO UPDATE SET
		         revision = activity_projection_queue.revision + 1,
		         queued_at = CURRENT_TIMESTAMP;
		 END`,
	} {
		_, err = db.ExecContext(t.Context(), stmt)
		require.NoError(err, "rebuild upgraded order: %s", stmt)
	}
	for _, stmt := range personSweepSQLiteTriggerStatements() {
		_, err = db.ExecContext(t.Context(), stmt)
		require.NoError(err, "restore sweep triggers after reverse migration: %s", stmt)
	}

	_, err = db.ExecContext(t.Context(), `UPDATE labels
		SET system_role = 'sent', color = '#16a765' WHERE id = 2`)
	require.NoError(err, "seed upgraded label columns")
	_, err = db.ExecContext(t.Context(), `UPDATE participants
		SET phone_number = '+15550100', canonical_id = 'alice@example.com'
		WHERE id = 1`)
	require.NoError(err, "seed upgraded participant columns")
	_, err = db.ExecContext(t.Context(), `UPDATE conversations
		SET title = 'Thread 1', conversation_type = 'email_thread'`)
	require.NoError(err, "seed upgraded conversation columns")
	require.NoError(db.Close(), "close source db")
	// Restore current index maintenance through the real setup path after
	// reconstructing the historical column order.
	upgraded, err := Open(srcDB)
	require.NoError(err)
	require.NoError(upgraded.InitSchema())
	require.NoError(upgraded.Close())

	_, err = CopySubset(t.Context(), srcDB, dstDir, 100, false)
	require.NoError(err, "CopySubset from upgraded column order")

	dstDB, err := sql.Open(sqliteutil.DriverName(), filepath.Join(dstDir, "msgvault.db"))
	require.NoError(err, "open destination db")
	defer func() { _ = dstDB.Close() }()

	var systemRole, color sql.NullString
	require.NoError(dstDB.QueryRowContext(
		t.Context(),
		`SELECT system_role, color FROM labels WHERE id = 2`,
	).Scan(&systemRole, &color), "read copied label")
	assert.Equal("sent", systemRole.String, "labels.system_role")
	assert.Equal("#16a765", color.String, "labels.color")

	var phone, canonical, displayName, domain sql.NullString
	require.NoError(dstDB.QueryRowContext(
		t.Context(),
		`SELECT phone_number, canonical_id, display_name, domain
		 FROM participants WHERE id = 1`,
	).Scan(&phone, &canonical, &displayName, &domain),
		"read copied participant")
	assert.Equal("+15550100", phone.String, "participants.phone_number")
	assert.Equal("alice@example.com", canonical.String,
		"participants.canonical_id")
	assert.Equal("Alice", displayName.String, "participants.display_name")
	assert.Equal("example.com", domain.String, "participants.domain")

	var title, convType string
	require.NoError(dstDB.QueryRowContext(
		t.Context(),
		`SELECT title, conversation_type FROM conversations WHERE id = 1`,
	).Scan(&title, &convType), "read copied conversation")
	assert.Equal("Thread 1", title, "conversations.title")
	assert.Equal("email_thread", convType, "conversations.conversation_type")
}

// TestCopySubset_LegacyMessageRecipientsWithoutEnvelopeAddress covers a
// source archive from before message_recipients.email_address was added. The
// destination has the new column, so the copy must match columns by name and
// let the destination default the missing envelope snapshot to NULL.
func TestCopySubset_LegacyMessageRecipientsWithoutEnvelopeAddress(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	srcDB := createTestSourceDB(t, t.TempDir(), 2)
	dstDir := filepath.Join(t.TempDir(), "dst")

	db, err := sql.Open(sqliteutil.DriverName(), srcDB+"?_foreign_keys=OFF")
	require.NoError(err, "open source db")
	// A source old enough to lack the envelope column predates person-sweep
	// triggers. The fixture is constructed backwards from today's schema, so
	// remove those later triggers before rebuilding the legacy table.
	require.NoError(dropPersonSweepSQLiteTriggers(db), "drop sweep triggers before legacy recipient rebuild")
	for _, stmt := range []string{
		`DROP INDEX IF EXISTS idx_message_recipients_envelope`,
		`DROP INDEX IF EXISTS idx_message_recipients_message`,
		`DROP INDEX IF EXISTS idx_message_recipients_participant`,
		`CREATE TABLE message_recipients_legacy (
			id INTEGER PRIMARY KEY,
			message_id INTEGER NOT NULL REFERENCES messages(id) ON DELETE CASCADE,
			participant_id INTEGER NOT NULL REFERENCES participants(id) ON DELETE CASCADE,
			recipient_type TEXT NOT NULL,
			display_name TEXT,
			UNIQUE(message_id, participant_id, recipient_type)
		)`,
		`INSERT INTO message_recipients_legacy
			(id, message_id, participant_id, recipient_type, display_name)
		 SELECT id, message_id, participant_id, recipient_type, display_name
		 FROM message_recipients`,
		`DROP TABLE message_recipients`,
		`ALTER TABLE message_recipients_legacy RENAME TO message_recipients`,
		`CREATE INDEX idx_message_recipients_message
			ON message_recipients(message_id)`,
		`CREATE INDEX idx_message_recipients_participant
			ON message_recipients(participant_id, recipient_type)`,
	} {
		_, err = db.ExecContext(t.Context(), stmt)
		require.NoError(err, "rebuild legacy message_recipients: %s", stmt)
	}
	require.NoError(db.Close(), "close source db")

	_, err = CopySubset(t.Context(), srcDB, dstDir, 100, false)
	require.NoError(err, "CopySubset from source without email_address")

	dstDB, err := sql.Open(sqliteutil.DriverName(), filepath.Join(dstDir, "msgvault.db"))
	require.NoError(err, "open destination db")
	defer func() { _ = dstDB.Close() }()

	var count int64
	require.NoError(dstDB.QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM message_recipients WHERE email_address IS NULL`,
	).Scan(&count), "count legacy recipients without envelope snapshots")
	assert.Equal(int64(4), count)
}

func TestCopySubsetKeepsPendingDraftOutOfReceived(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	srcDB := createTestSourceDB(t, t.TempDir(), 3)
	db, err := sql.Open(sqliteutil.DriverName(), srcDB)
	require.NoError(err)
	// Message 1 (alice to bob) is a draft archived before attribution: its
	// only draft evidence is an IMAP \Draft flag, which subsets do not copy.
	for _, stmt := range []string{
		`UPDATE messages SET account_address = NULL, account_path = NULL, draft_authored = FALSE`,
		`INSERT INTO imap_message_memberships (source_id, mailbox, uidvalidity, uid, message_id, flags)
		 VALUES (1, 'Scratch', 7, 1, 1, '["\\Draft"]')`,
		`INSERT INTO account_identities (source_id, address, address_key, source_signal)
		 VALUES (1, 'bob@example.com', 'bob@example.com', 'manual')`,
	} {
		_, err = db.ExecContext(t.Context(), stmt)
		require.NoError(err, stmt)
	}
	require.NoError(db.Close())

	dstDir := filepath.Join(t.TempDir(), "dst")
	_, err = CopySubset(t.Context(), srcDB, dstDir, 3, false)
	require.NoError(err)
	dst, err := Open(filepath.Join(dstDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { _ = dst.Close() })
	require.NoError(dst.InitSchema())
	_, err = dst.RepairAccountAttributionContext(t.Context(), 1, nil)
	require.NoError(err)

	var authored bool
	var path sql.NullString
	require.NoError(dst.DB().QueryRowContext(t.Context(), `SELECT draft_authored, account_path FROM messages WHERE id = 1`).
		Scan(&authored, &path))
	assert.True(authored, "the subset keeps the draft mark its IMAP flag gave it")
	assert.Equal(accountPathSent, path.String, "a copied draft is written, not received")
}

func TestCopySubsetMeetingDecisionOnDeduplicatedCopy(t *testing.T) {
	r := require.New(t)
	sourcePath := filepath.Join(t.TempDir(), "source.db")
	source := sqliteTestStoreAt(t, sourcePath)
	_, survivor := projectionFixture(t, source, "subset-kept", "meeting_json", `{}`)
	_, duplicate := projectionFixture(t, source, "subset-hidden", "meeting_json", `{}`)
	_, other := projectionFixture(t, source, "subset-other", "meeting_json", `{}`)
	ref := func(id int64) MeetingLinkRef { return MeetingLinkRef{Kind: "msg", MessageID: id} }
	_, err := source.DecideMeetingLinkContext(t.Context(), ref(duplicate), ref(other), "link")
	r.NoError(err)
	_, err = source.MergeDuplicates(t.Context(), survivor, []int64{duplicate}, "subset")
	r.NoError(err)
	r.NoError(source.Close())
	dir := filepath.Join(t.TempDir(), "subset")
	_, err = CopySubset(t.Context(), sourcePath, dir, 2, false)
	r.NoError(err)
	destination, err := Open(filepath.Join(dir, "msgvault.db"))
	r.NoError(err)
	t.Cleanup(func() { r.NoError(destination.Close()) })
	record, err := destination.MeetingRecordContext(t.Context(), ref(other))
	r.NoError(err)
	assert.Equal(t, []int64{survivor, other}, record.MessageIDs)

	limited := filepath.Join(t.TempDir(), "subset")
	_, err = CopySubset(t.Context(), sourcePath, limited, 1, false)
	r.NoError(err)
	partial, err := Open(filepath.Join(limited, "msgvault.db"))
	r.NoError(err)
	t.Cleanup(func() { r.NoError(partial.Close()) })
	record, err = partial.MeetingRecordContext(t.Context(), ref(other))
	r.NoError(err)
	assert.Equal(t, []int64{other}, record.MessageIDs)
}

func TestCopySubsetPreservesUndatedChoice(t *testing.T) {
	for _, tc := range []struct{ name, updated string }{
		{"single", `{"id":"event","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`},
		{"series", `{"id":"event","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := require.New(t)
			path := filepath.Join(t.TempDir(), "source.db")
			source := sqliteTestStoreAt(t, path)
			initial := `{"id":"event","status":"cancelled"}`
			data, event := calendarFixture(t, source, "subset-undated-event", initial)
			_, note := projectionFixture(t, source, "subset-undated-note", "meeting_json", `{}`)
			noteRef := MeetingLinkRef{Kind: "msg", MessageID: note}
			_, err := source.DecideMeetingLinkContext(t.Context(), MeetingLinkRef{Kind: "evt", MessageID: event}, noteRef, "link")
			r.NoError(err)
			data.RawMIME = []byte(tc.updated)
			_, err = source.PersistMessage(data)
			r.NoError(err)
			before, err := source.MeetingRecordContext(t.Context(), noteRef)
			r.NoError(err)
			r.Empty(before.Links)
			r.NoError(source.Close())
			dir := filepath.Join(t.TempDir(), "subset")
			_, err = CopySubset(t.Context(), path, dir, 2, false)
			r.NoError(err)
			dst, err := Open(filepath.Join(dir, "msgvault.db"))
			r.NoError(err)
			t.Cleanup(func() { r.NoError(dst.Close()) })
			var key string
			r.NoError(dst.DB().QueryRowContext(t.Context(), `SELECT left_key FROM meeting_link_decisions WHERE left_kind='evt'`).Scan(&key))
			r.Empty(key)
			record, err := dst.MeetingRecordContext(t.Context(), noteRef)
			r.NoError(err)
			r.Empty(record.Links)
			data.RawMIME = []byte(initial)
			_, err = dst.PersistMessage(data)
			r.NoError(err)
			record, err = dst.MeetingRecordContext(t.Context(), noteRef)
			r.NoError(err)
			r.Contains(record.MessageIDs, note)
			r.Len(record.Links, 1)
			r.Equal(event, record.Links[0].MessageID)
		})
	}
}

func TestCopySubsetUndatedEditGainsOriginalTime(t *testing.T) {
	r := require.New(t)
	path := filepath.Join(t.TempDir(), "source.db")
	source := sqliteTestStoreAt(t, path)
	data, edit := calendarFixture(t, source, "subset-undated-edit", `{"id":"edit","recurringEventId":"series","status":"cancelled"}`)
	_, note := projectionFixture(t, source, "subset-undated-edit-note", "meeting_json", `{}`)
	eventRef := MeetingLinkRef{Kind: "evt", MessageID: edit}
	noteRef := MeetingLinkRef{Kind: "msg", MessageID: note}
	_, err := source.DecideMeetingLinkContext(t.Context(), eventRef, noteRef, "link")
	r.NoError(err)
	data.RawMIME = []byte(`{"id":"edit","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-14T10:00:00Z"},"start":{"dateTime":"2027-03-15T10:00:00Z"},"end":{"dateTime":"2027-03-15T11:00:00Z"}}`)
	_, err = source.PersistMessage(data)
	r.NoError(err)
	r.NoError(source.Close())
	dir := filepath.Join(t.TempDir(), "subset")
	_, err = CopySubset(t.Context(), path, dir, 2, false)
	r.NoError(err)
	dst, err := Open(filepath.Join(dir, "msgvault.db"))
	r.NoError(err)
	t.Cleanup(func() { r.NoError(dst.Close()) })
	var key string
	r.NoError(dst.DB().QueryRowContext(t.Context(), `SELECT left_key FROM meeting_link_decisions WHERE left_kind='evt'`).Scan(&key))
	r.Empty(key)
	record, err := dst.MeetingRecordContext(t.Context(), eventRef)
	r.NoError(err)
	r.Contains(record.MessageIDs, note)
	record, err = dst.MeetingRecordContext(t.Context(), noteRef)
	r.NoError(err)
	r.Len(record.Links, 1)
	r.Equal(edit, record.Links[0].MessageID)
}

func TestCopySubsetRetainsInactiveSingleChoice(t *testing.T) {
	r := require.New(t)
	path := filepath.Join(t.TempDir(), "source.db")
	source := sqliteTestStoreAt(t, path)
	initial := `{"id":"single","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`
	data, event := calendarFixture(t, source, "subset-inactive-single", initial)
	_, note := projectionFixture(t, source, "subset-inactive-note", "meeting_json", `{}`)
	eventRef := MeetingLinkRef{Kind: "evt", MessageID: event}
	noteRef := MeetingLinkRef{Kind: "msg", MessageID: note}
	_, err := source.DecideMeetingLinkContext(t.Context(), eventRef, noteRef, "link")
	r.NoError(err)
	data.RawMIME = []byte(`{"id":"single","start":{"dateTime":"2027-03-21T10:00:00Z"},"end":{"dateTime":"2027-03-21T11:00:00Z"}}`)
	_, err = source.PersistMessage(data)
	r.NoError(err)
	_, err = source.DecideMeetingLinkContext(t.Context(), eventRef, noteRef, "unlink")
	r.NoError(err)
	var oldID, newID int64
	r.NoError(source.DB().QueryRowContext(t.Context(), `SELECT id FROM meeting_link_decisions WHERE decision='link'`).Scan(&oldID))
	r.NoError(source.DB().QueryRowContext(t.Context(), `SELECT id FROM meeting_link_decisions WHERE decision='split'`).Scan(&newID))
	r.Less(oldID, newID)
	r.NoError(source.Close())
	dir := filepath.Join(t.TempDir(), "subset")
	_, err = CopySubset(t.Context(), path, dir, 2, false)
	r.NoError(err)
	dst, err := Open(filepath.Join(dir, "msgvault.db"))
	r.NoError(err)
	t.Cleanup(func() { r.NoError(dst.Close()) })
	var copiedOld, copiedNew int64
	r.NoError(dst.DB().QueryRowContext(t.Context(), `SELECT id FROM meeting_link_decisions WHERE decision='link'`).Scan(&copiedOld))
	r.NoError(dst.DB().QueryRowContext(t.Context(), `SELECT id FROM meeting_link_decisions WHERE decision='split'`).Scan(&copiedNew))
	r.Equal(oldID, copiedOld)
	r.Equal(newID, copiedNew)
	data.RawMIME = []byte(initial)
	_, err = dst.PersistMessage(data)
	r.NoError(err)
	record, err := dst.MeetingRecordContext(t.Context(), eventRef)
	r.NoError(err)
	r.Contains(record.MessageIDs, note)
	record, err = dst.MeetingRecordContext(t.Context(), noteRef)
	r.NoError(err)
	r.Len(record.Links, 1)
	r.Equal(event, record.Links[0].MessageID)
}

func TestCopySubsetRetainsInactiveChoiceOnMergedCopy(t *testing.T) {
	r := require.New(t)
	path := filepath.Join(t.TempDir(), "source.db")
	source := sqliteTestStoreAt(t, path)
	initial := `{"id":"single","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"}}`
	originalData, original := calendarFixture(t, source, "subset-inactive-original", initial, "a@example.com")
	keptData, kept := calendarFixture(t, source, "subset-inactive-kept", initial, "b@example.com")
	_, note := projectionFixture(t, source, "subset-inactive-copy-note", "meeting_json", `{}`)
	noteRef := MeetingLinkRef{Kind: "msg", MessageID: note}
	_, err := source.DecideMeetingLinkContext(t.Context(), MeetingLinkRef{Kind: "evt", MessageID: original}, noteRef, "link")
	r.NoError(err)
	changed := `{"id":"single","start":{"dateTime":"2027-03-21T10:00:00Z"},"end":{"dateTime":"2027-03-21T11:00:00Z"}}`
	originalData.RawMIME = []byte(changed)
	keptData.RawMIME = []byte(changed)
	_, err = source.PersistMessage(originalData)
	r.NoError(err)
	_, err = source.PersistMessage(keptData)
	r.NoError(err)
	_, err = source.MergeDuplicates(t.Context(), kept, []int64{original}, "subset-inactive-copy")
	r.NoError(err)
	r.NoError(source.Close())
	dir := filepath.Join(t.TempDir(), "subset")
	_, err = CopySubset(t.Context(), path, dir, 2, false)
	r.NoError(err)
	dst, err := Open(filepath.Join(dir, "msgvault.db"))
	r.NoError(err)
	t.Cleanup(func() { r.NoError(dst.Close()) })
	var count int
	r.NoError(dst.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE id=?`, original).Scan(&count))
	r.Zero(count)
	keptData.RawMIME = []byte(initial)
	_, err = dst.PersistMessage(keptData)
	r.NoError(err)
	record, err := dst.MeetingRecordContext(t.Context(), noteRef)
	r.NoError(err)
	r.Len(record.Links, 1)
	r.Equal(kept, record.Links[0].MessageID)
}

func TestCopySubsetMeetingDecisionAcrossOccurrenceRepresentations(t *testing.T) {
	for _, keep := range []string{"exception", "series"} {
		t.Run(keep, func(t *testing.T) {
			r := require.New(t)
			sourcePath := filepath.Join(t.TempDir(), "source.db")
			source := sqliteTestStoreAt(t, sourcePath)
			seriesRaw := `{"id":"series","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`
			editRaw := `{"id":"edit","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-14T10:00:00Z"},"start":{"dateTime":"2027-03-14T12:00:00Z"},"end":{"dateTime":"2027-03-14T13:00:00Z"}}`
			var series, edit int64
			if keep == "exception" {
				_, series = calendarFixture(t, source, "subset-series", seriesRaw)
			}
			_, edit = calendarFixture(t, source, "subset-edit", editRaw)
			_, note := projectionFixture(t, source, "subset-note", "meeting_json", `{}`)
			_, err := source.DecideMeetingLinkContext(t.Context(), MeetingLinkRef{Kind: "evt", MessageID: edit}, MeetingLinkRef{Kind: "msg", MessageID: note}, "link")
			r.NoError(err)
			if keep == "series" {
				_, series = calendarFixture(t, source, "subset-series", seriesRaw)
			}
			selected, excluded := edit, series
			if keep == "series" {
				selected, excluded = series, edit
			}
			_, err = source.DB().ExecContext(t.Context(), `UPDATE messages SET sent_at = CASE WHEN id = ? THEN '2020-01-01T00:00:00Z' ELSE '2029-01-01T00:00:00Z' END WHERE id IN (?, ?, ?)`, excluded, series, edit, note)
			r.NoError(err)
			r.NoError(source.Close())
			dir := filepath.Join(t.TempDir(), "subset")
			_, err = CopySubset(t.Context(), sourcePath, dir, 2, false)
			r.NoError(err)
			destination, err := Open(filepath.Join(dir, "msgvault.db"))
			r.NoError(err)
			t.Cleanup(func() { r.NoError(destination.Close()) })
			record, err := destination.MeetingRecordContext(t.Context(), MeetingLinkRef{Kind: "msg", MessageID: note})
			r.NoError(err)
			if keep == "series" {
				r.Empty(record.Links)
				return
			}
			r.Len(record.Links, 1)
			assert.Equal(t, selected, record.Links[0].MessageID)
		})
	}
}

func TestCopySubsetMeetingDecisionKeepsNewestOccurrenceChoice(t *testing.T) {
	r := require.New(t)
	sourcePath := filepath.Join(t.TempDir(), "source.db")
	source := sqliteTestStoreAt(t, sourcePath)
	seriesRaw := `{"id":"series","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`
	editRaw := `{"id":"edit","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-14T10:00:00Z"},"start":{"dateTime":"2027-03-14T12:00:00Z"},"end":{"dateTime":"2027-03-14T13:00:00Z"}}`
	_, oldSeries := calendarFixture(t, source, "priority-old", seriesRaw, "old@example.com")
	_, note := projectionFixture(t, source, "priority-note", "meeting_json", `{}`)
	occurrence := MeetingLinkRef{Kind: "evt", MessageID: oldSeries, Identity: occurrenceIdentity(t, "20270314T100000Z")}
	noteRef := MeetingLinkRef{Kind: "msg", MessageID: note}
	_, err := source.DecideMeetingLinkContext(t.Context(), occurrence, noteRef, "unlink")
	r.NoError(err)
	_, edit := calendarFixture(t, source, "priority-edit", editRaw)
	_, err = source.DecideMeetingLinkContext(t.Context(), MeetingLinkRef{Kind: "evt", MessageID: edit}, noteRef, "link")
	r.NoError(err)
	_, series := calendarFixture(t, source, "priority-series", seriesRaw)
	_, err = source.MergeDuplicates(t.Context(), series, []int64{oldSeries}, "priority-subset")
	r.NoError(err)
	_, err = source.DB().ExecContext(t.Context(), `UPDATE messages SET sent_at=CASE WHEN id IN (?, ?) THEN '2029-01-01T00:00:00Z' ELSE '2020-01-01T00:00:00Z' END`, edit, note)
	r.NoError(err)
	r.NoError(source.Close())
	dir := filepath.Join(t.TempDir(), "subset")
	_, err = CopySubset(t.Context(), sourcePath, dir, 2, false)
	r.NoError(err)
	destination, err := Open(filepath.Join(dir, "msgvault.db"))
	r.NoError(err)
	t.Cleanup(func() { r.NoError(destination.Close()) })
	record, err := destination.MeetingRecordContext(t.Context(), noteRef)
	r.NoError(err)
	r.Len(record.Links, 1)
	assert.Equal(t, edit, record.Links[0].MessageID)
}

func TestCopySubsetMeetingDecisionOnEditedCopyInAnotherCalendar(t *testing.T) {
	r := require.New(t)
	sourcePath := filepath.Join(t.TempDir(), "source.db")
	source := sqliteTestStoreAt(t, sourcePath)
	seriesRaw := `{"id":"series","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`
	editRaw := `{"id":"edit","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-14T10:00:00Z"},"start":{"dateTime":"2027-03-15T10:00:00Z"},"end":{"dateTime":"2027-03-15T11:00:00Z"}}`
	_, series := calendarFixture(t, source, "subset-series-cross", seriesRaw, "original@example.com")
	_, original := calendarFixture(t, source, "subset-edit-cross", editRaw, "original@example.com")
	_, survivor := calendarFixture(t, source, "subset-edit-survivor", editRaw, "other@example.com")
	_, note := projectionFixture(t, source, "subset-cross-note", "meeting_json", `{}`)
	noteRef := MeetingLinkRef{Kind: "msg", MessageID: note}
	_, err := source.DecideMeetingLinkContext(t.Context(), MeetingLinkRef{Kind: "evt", MessageID: survivor}, noteRef, "unlink")
	r.NoError(err)
	_, err = source.DecideMeetingLinkContext(t.Context(), MeetingLinkRef{Kind: "evt", MessageID: original}, noteRef, "link")
	r.NoError(err)
	_, err = source.MergeDuplicates(t.Context(), survivor, []int64{original}, "subset-cross")
	r.NoError(err)
	before, err := source.MeetingRecordContext(t.Context(), noteRef)
	r.NoError(err)
	r.Len(before.Links, 1)
	_, err = source.DB().ExecContext(t.Context(), `UPDATE messages SET sent_at=CASE WHEN id IN (?, ?) THEN '2029-01-01T00:00:00Z' ELSE '2020-01-01T00:00:00Z' END`, survivor, note)
	r.NoError(err)
	r.NoError(source.Close())
	dir := filepath.Join(t.TempDir(), "subset")
	_, err = CopySubset(t.Context(), sourcePath, dir, 2, false)
	r.NoError(err)
	destination, err := Open(filepath.Join(dir, "msgvault.db"))
	r.NoError(err)
	t.Cleanup(func() { r.NoError(destination.Close()) })
	record, err := destination.MeetingRecordContext(t.Context(), noteRef)
	r.NoError(err)
	r.Len(record.Links, 1)
	r.Equal(survivor, record.Links[0].MessageID)
	var storedID int64
	r.NoError(destination.DB().QueryRowContext(t.Context(), `SELECT left_message_id FROM meeting_link_decisions WHERE left_kind='evt'`).Scan(&storedID))
	r.Equal(survivor, storedID)
	var count int
	r.NoError(destination.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE id=?`, series).Scan(&count))
	r.Zero(count)
}

func TestCopySubsetNoteOnlyAfterOccurrenceEdit(t *testing.T) {
	r := require.New(t)
	path := filepath.Join(t.TempDir(), "source.db")
	source := sqliteTestStoreAt(t, path)
	seriesData, series := calendarFixture(t, source, "subset-excluded-series", `{"id":"series","start":{"dateTime":"2027-03-14T10:00:00Z"},"end":{"dateTime":"2027-03-14T11:00:00Z"},"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]}`, "excluded@example.com")
	_, note := projectionFixture(t, source, "subset-only-note", "meeting_json", `{}`)
	slot := MeetingLinkRef{Kind: "evt", MessageID: series, Identity: occurrenceIdentity(t, "20270314T100000Z")}
	_, err := source.DecideMeetingLinkContext(t.Context(), slot, MeetingLinkRef{Kind: "msg", MessageID: note}, "link")
	r.NoError(err)
	_, edit := calendarFixture(t, source, "subset-excluded-edit", `{"id":"edit","recurringEventId":"series","originalStartTime":{"dateTime":"2027-03-14T10:00:00Z"},"start":{"dateTime":"2027-03-15T10:00:00Z"},"end":{"dateTime":"2027-03-15T11:00:00Z"}}`, "excluded@example.com")
	_, err = source.DB().ExecContext(t.Context(), `UPDATE messages SET sent_at=CASE WHEN id=? THEN '2029-01-01T00:00:00Z' ELSE '2020-01-01T00:00:00Z' END`, note)
	r.NoError(err)
	r.NoError(source.Close())
	dir := filepath.Join(t.TempDir(), "subset")
	_, err = CopySubset(t.Context(), path, dir, 1, false)
	r.NoError(err)
	dst, err := Open(filepath.Join(dir, "msgvault.db"))
	r.NoError(err)
	t.Cleanup(func() { r.NoError(dst.Close()) })
	var count int
	r.NoError(dst.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE id IN (?,?)`, series, edit).Scan(&count))
	r.Zero(count)
	r.NoError(dst.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sources WHERE id=?`, seriesData.Message.SourceID).Scan(&count))
	r.Zero(count)
	record, err := dst.MeetingRecordContext(t.Context(), MeetingLinkRef{Kind: "msg", MessageID: note})
	r.NoError(err)
	r.Empty(record.Links)
}

func TestCopySubsetRepairsLegacyAttachmentsWithoutHash(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	srcDB := createTestSourceDB(t, t.TempDir(), 2)
	dstDir := filepath.Join(t.TempDir(), "dst")
	hash := strings.Repeat("ab", 32)

	// A source written by an older release holds rows the guard rejects.
	src, err := sql.Open(sqliteutil.DriverName(), srcDB)
	require.NoError(err)
	defer func() { _ = src.Close() }()
	for _, name := range attachmentBytesHashTriggers {
		_, err := src.ExecContext(t.Context(), `DROP TRIGGER `+name)
		require.NoError(err)
	}
	_, err = src.ExecContext(t.Context(), `
		INSERT INTO attachments (message_id, filename, storage_path, attachment_state, source_attachment_id, thumbnail_path)
		VALUES (1, 'alias', ?, 'stored', 'slack:F1', NULL),
		       (1, 'lost', 'legacy/report.pdf', 'stored', NULL, NULL),
		       (2, 'thumb', 'https://files.example.com/a.png', 'pending', NULL, 'thumbs/a.jpg')`,
		hash[:2]+"/"+hash)
	require.NoError(err)

	_, err = CopySubset(t.Context(), srcDB, dstDir, 2, false)
	require.NoError(err)

	dst, err := sql.Open(sqliteutil.DriverName(), filepath.Join(dstDir, "msgvault.db"))
	require.NoError(err)
	defer func() { _ = dst.Close() }()
	got := map[string][3]string{}
	rows, err := dst.QueryContext(t.Context(), `
		SELECT filename, COALESCE(content_hash, ''), COALESCE(attachment_state, ''), COALESCE(thumbnail_path, '')
		FROM attachments WHERE filename IN ('alias', 'lost', 'thumb')`)
	require.NoError(err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var name string
		var row [3]string
		require.NoError(rows.Scan(&name, &row[0], &row[1], &row[2]))
		got[name] = row
	}
	require.NoError(rows.Err())
	assert.Equal(map[string][3]string{
		"alias": {hash, "stored", ""},
		"lost":  {"", "failed", ""},
		"thumb": {"", "pending", ""},
	}, got)

	_, err = dst.ExecContext(t.Context(), `UPDATE attachments SET content_hash = NULL WHERE filename = 'alias'`)
	assert.Error(err, "the copy reinstalls the guard")
}
