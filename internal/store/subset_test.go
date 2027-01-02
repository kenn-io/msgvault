package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/meetinglink"
	"go.kenn.io/msgvault/internal/store/dbschema"
	"go.kenn.io/msgvault/internal/store/subsetcopy"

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
	_, err = CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, 1, subsetcopy.Options{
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

// TestCopySubset_UpgradedColumnOrder covers copying from a source archive
// whose labels, participants, conversations, and attachments tables carry the
// upgraded column order: the legacy ALTER TABLE ADD COLUMN migrations append
// system_role, phone_number/canonical_id, and title/conversation_type at the
// end of their tables, while a fresh schema.sql database declares them
// mid-table. A positional SELECT * copy from such a source into a fresh
// subset lands values in the wrong columns — labels.system_role and
// labels.color swap, which loses the 'sent' role that sent-folder identity
// discovery depends on. The copy names its columns, so every value must land
// in its own column.
func TestCopySubset_UpgradedColumnOrder(t *testing.T) {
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
	require.NoError(dbschema.DropPersonSweepSQLiteTriggers(db), "drop sweep triggers before reverse migration")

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
	_, err = db.ExecContext(t.Context(), `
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
	_, err = db.ExecContext(t.Context(), `DELETE FROM applied_migrations WHERE name = ?`, migrationAttachmentOccurrenceUnique)
	require.NoError(err, "reopen attachment occurrence migration")
	for _, stmt := range dbschema.PersonSweepSQLiteTriggerStatements() {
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

	var (
		filename, mimeType, contentHash, storagePath   string
		sourceAttachmentID, metadata, role, roleSource string
		sourcePartKey, contentID                       string
		size, encryptionVersion                        int64
	)
	require.NoError(dstDB.QueryRowContext(t.Context(), `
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

// TestCopySubset_LegacyRecipientsAndAttachments covers a
// source archive from before message_recipients.email_address was added. The
// destination has the new column, so the copy must match columns by name and
// let the destination default the missing envelope snapshot to NULL. The copy
// must also repair attachments stored without a content hash.
func TestCopySubset_LegacyRecipientsAndAttachments(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	srcDB := createTestSourceDB(t, t.TempDir(), 2)
	dstDir := filepath.Join(t.TempDir(), "dst")

	db, err := sql.Open(sqliteutil.DriverName(), srcDB+"?_foreign_keys=OFF")
	require.NoError(err, "open source db")
	// A source old enough to lack the envelope column predates person-sweep
	// triggers. The fixture is constructed backwards from today's schema, so
	// remove those later triggers before rebuilding the legacy table.
	require.NoError(dbschema.DropPersonSweepSQLiteTriggers(db), "drop sweep triggers before legacy recipient rebuild")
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
	hash := strings.Repeat("ab", 32)

	// The same release could store attachment rows the hash guard now rejects.
	for _, name := range attachmentBytesHashTriggers {
		_, err := db.ExecContext(t.Context(), `DROP TRIGGER `+name)
		require.NoError(err)
	}
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO attachments (message_id, filename, storage_path, attachment_state, source_attachment_id, thumbnail_path)
		VALUES (1, 'alias', ?, 'stored', 'slack:F1', NULL),
		       (1, 'lost', 'legacy/report.pdf', 'stored', NULL, NULL),
		       (2, 'thumb', 'https://files.example.com/a.png', 'pending', NULL, 'thumbs/a.jpg')`,
		hash[:2]+"/"+hash)
	require.NoError(err)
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

	got := map[string][3]string{}
	rows, err := dstDB.QueryContext(t.Context(), `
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

	_, err = dstDB.ExecContext(t.Context(), `UPDATE attachments SET content_hash = NULL WHERE filename = 'alias'`)
	assert.Error(err, "the copy reinstalls the guard")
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

// meetingSubsetCase saves meeting choices in the source archive and returns the
// check to run on a copy of it. Each case uses its own calendars and event IDs,
// so many cases share one source and one copy.
type meetingSubsetCase struct {
	name string
	save func(t *testing.T, source *Store) (check func(t *testing.T, copied *Store), selected []int64)
}

func msgRef(id int64) meetinglink.Ref { return meetinglink.Ref{Kind: "msg", MessageID: id} }
func evtRef(id int64) meetinglink.Ref { return meetinglink.Ref{Kind: "evt", MessageID: id} }

func timedEvent(id, day, extra string) string {
	return `{"id":"` + id + `","start":{"dateTime":"2027-03-` + day + `T10:00:00Z"},"end":{"dateTime":"2027-03-` + day + `T11:00:00Z"}` + extra + `}`
}

func weeklyEvent(id string) string {
	return timedEvent(id, "14", `,"recurrence":["RRULE:FREQ=WEEKLY;COUNT=2"]`)
}

// editedEvent moves the first occurrence of a weekly series by a day.
func editedEvent(id, series string) string {
	return timedEvent(id, "15", `,"recurringEventId":"`+series+`","originalStartTime":{"dateTime":"2027-03-14T10:00:00Z"}`)
}

// runMeetingSubsetCases saves every case in one source, copies the selected
// messages, and checks each case on the copy.
func runMeetingSubsetCases(t *testing.T, cases []meetingSubsetCase) {
	t.Helper()
	r := require.New(t)
	path := filepath.Join(t.TempDir(), "source.db")
	source := sqliteTestStoreAt(t, path)
	checks := make([]func(*testing.T, *Store), len(cases))
	var selected []int64
	for i, tc := range cases {
		check, ids := tc.save(t, source)
		checks[i] = check
		selected = append(selected, ids...)
	}
	_, err := source.DB().ExecContext(t.Context(), `UPDATE messages SET sent_at = '2020-01-01T00:00:00Z'`)
	r.NoError(err)
	for _, id := range selected {
		_, err = source.DB().ExecContext(t.Context(), `UPDATE messages SET sent_at = '2029-01-01T00:00:00Z' WHERE id = ?`, id)
		r.NoError(err)
	}
	r.NoError(source.Close())
	dir := filepath.Join(t.TempDir(), "subset")
	_, err = CopySubset(t.Context(), path, dir, len(selected), false)
	r.NoError(err)
	copied, err := Open(filepath.Join(dir, "msgvault.db"))
	r.NoError(err)
	t.Cleanup(func() { r.NoError(copied.Close()) })
	for i, tc := range cases {
		t.Run(tc.name, func(t *testing.T) { checks[i](t, copied) })
	}
}

func requireMessageCopied(t *testing.T, copied *Store, id int64, want bool) {
	t.Helper()
	var got bool
	require.NoError(t, copied.DB().QueryRowContext(t.Context(), `SELECT EXISTS (SELECT 1 FROM messages WHERE id = ?)`, id).Scan(&got))
	require.Equal(t, want, got)
}

func requireDecidedLink(t *testing.T, copied *Store, note, event int64) {
	t.Helper()
	record, err := copied.MeetingRecordContext(t.Context(), msgRef(note))
	require.NoError(t, err)
	require.Len(t, record.Links, 1)
	require.Equal(t, event, record.Links[0].MessageID)
}

func requireNoLinks(t *testing.T, copied *Store, note int64) {
	t.Helper()
	record, err := copied.MeetingRecordContext(t.Context(), msgRef(note))
	require.NoError(t, err)
	require.Empty(t, record.Links)
}

func TestCopySubsetKeepsMeetingChoices(t *testing.T) {
	undatedChoice := func(name, updated string) meetingSubsetCase {
		return meetingSubsetCase{"undated choice/" + name, func(t *testing.T, source *Store) (func(*testing.T, *Store), []int64) {
			t.Helper()
			r := require.New(t)
			initial := `{"id":"undated-` + name + `","status":"cancelled"}`
			data, event := calendarFixture(t, source, "undated-event-"+name, initial, "undated-"+name+"@example.com")
			_, note := projectionFixture(t, source, "undated-note-"+name, "meeting_json", `{}`)
			_, err := source.DecideMeetingLinkContext(t.Context(), evtRef(event), msgRef(note), "link")
			r.NoError(err)
			data.RawMIME = []byte(updated)
			_, err = source.PersistMessage(data)
			r.NoError(err)
			requireNoLinks(t, source, note)
			return func(t *testing.T, copied *Store) {
				t.Helper()
				r := require.New(t)
				var key string
				r.NoError(copied.DB().QueryRowContext(t.Context(), `SELECT left_key FROM meeting_link_decisions WHERE left_message_id = ?`, event).Scan(&key))
				r.Empty(key)
				requireNoLinks(t, copied, note)
				data.RawMIME = []byte(initial)
				_, err := copied.PersistMessage(data)
				r.NoError(err)
				requireDecidedLink(t, copied, note, event)
			}, []int64{event, note}
		}}
	}
	runMeetingSubsetCases(t, []meetingSubsetCase{
		undatedChoice("single", timedEvent("undated-single", "14", "")),
		undatedChoice("series", weeklyEvent("undated-series")),
		{"undated edit gains its original time", func(t *testing.T, source *Store) (func(*testing.T, *Store), []int64) {
			t.Helper()
			r := require.New(t)
			data, edit := calendarFixture(t, source, "gains-edit", `{"id":"gains-edit","recurringEventId":"gains-series","status":"cancelled"}`, "gains@example.com")
			_, note := projectionFixture(t, source, "gains-note", "meeting_json", `{}`)
			_, err := source.DecideMeetingLinkContext(t.Context(), evtRef(edit), msgRef(note), "link")
			r.NoError(err)
			data.RawMIME = []byte(editedEvent("gains-edit", "gains-series"))
			_, err = source.PersistMessage(data)
			r.NoError(err)
			return func(t *testing.T, copied *Store) {
				t.Helper()
				r := require.New(t)
				var key string
				r.NoError(copied.DB().QueryRowContext(t.Context(), `SELECT left_key FROM meeting_link_decisions WHERE left_message_id = ?`, edit).Scan(&key))
				r.Empty(key)
				record, err := copied.MeetingRecordContext(t.Context(), evtRef(edit))
				r.NoError(err)
				r.Contains(record.MessageIDs, note)
				requireDecidedLink(t, copied, note, edit)
			}, []int64{edit, note}
		}},
		{"inactive choice on a single event", func(t *testing.T, source *Store) (func(*testing.T, *Store), []int64) {
			t.Helper()
			r := require.New(t)
			initial := timedEvent("inactive-single", "14", "")
			data, event := calendarFixture(t, source, "inactive-single", initial, "inactive@example.com")
			_, note := projectionFixture(t, source, "inactive-note", "meeting_json", `{}`)
			_, err := source.DecideMeetingLinkContext(t.Context(), evtRef(event), msgRef(note), "link")
			r.NoError(err)
			data.RawMIME = []byte(timedEvent("inactive-single", "21", ""))
			_, err = source.PersistMessage(data)
			r.NoError(err)
			_, err = source.DecideMeetingLinkContext(t.Context(), evtRef(event), msgRef(note), "unlink")
			r.NoError(err)
			decisionIDs := func(t *testing.T, st *Store) (link, split int64) {
				t.Helper()
				require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT
					(SELECT id FROM meeting_link_decisions WHERE left_message_id = ? AND decision = 'link'),
					(SELECT id FROM meeting_link_decisions WHERE left_message_id = ? AND decision = 'split')`, event, event).Scan(&link, &split))
				return link, split
			}
			oldID, newID := decisionIDs(t, source)
			r.Less(oldID, newID)
			return func(t *testing.T, copied *Store) {
				t.Helper()
				r := require.New(t)
				copiedOld, copiedNew := decisionIDs(t, copied)
				r.Equal(oldID, copiedOld)
				r.Equal(newID, copiedNew)
				data.RawMIME = []byte(initial)
				_, err := copied.PersistMessage(data)
				r.NoError(err)
				record, err := copied.MeetingRecordContext(t.Context(), evtRef(event))
				r.NoError(err)
				r.Contains(record.MessageIDs, note)
				requireDecidedLink(t, copied, note, event)
			}, []int64{event, note}
		}},
		{"inactive choice on a merged copy", func(t *testing.T, source *Store) (func(*testing.T, *Store), []int64) {
			t.Helper()
			r := require.New(t)
			initial, changed := timedEvent("merged-single", "14", ""), timedEvent("merged-single", "21", "")
			originalData, original := calendarFixture(t, source, "merged-original", initial, "merged-a@example.com")
			keptData, kept := calendarFixture(t, source, "merged-kept", initial, "merged-b@example.com")
			_, note := projectionFixture(t, source, "merged-note", "meeting_json", `{}`)
			_, err := source.DecideMeetingLinkContext(t.Context(), evtRef(original), msgRef(note), "link")
			r.NoError(err)
			for _, data := range []*MessagePersistData{originalData, keptData} {
				data.RawMIME = []byte(changed)
				_, err = source.PersistMessage(data)
				r.NoError(err)
			}
			_, err = source.MergeDuplicates(t.Context(), kept, []int64{original}, "merged-copy")
			r.NoError(err)
			return func(t *testing.T, copied *Store) {
				t.Helper()
				requireMessageCopied(t, copied, original, false)
				keptData.RawMIME = []byte(initial)
				_, err := copied.PersistMessage(keptData)
				require.NoError(t, err)
				requireDecidedLink(t, copied, note, kept)
			}, []int64{kept, note}
		}},
		{"choice on a deduplicated copy", func(t *testing.T, source *Store) (func(*testing.T, *Store), []int64) {
			t.Helper()
			survivor, other := saveDeduplicatedNoteChoice(t, source, "selected")
			return func(t *testing.T, copied *Store) {
				t.Helper()
				record, err := copied.MeetingRecordContext(t.Context(), msgRef(other))
				require.NoError(t, err)
				require.Equal(t, []int64{survivor, other}, record.MessageIDs)
			}, []int64{survivor, other}
		}},
	})
}

// saveDeduplicatedNoteChoice links a note to another note, then hides the
// chosen note behind survivor.
func saveDeduplicatedNoteChoice(t *testing.T, source *Store, prefix string) (survivor, other int64) {
	t.Helper()
	_, survivor = projectionFixture(t, source, prefix+"-kept", "meeting_json", `{}`)
	_, duplicate := projectionFixture(t, source, prefix+"-hidden", "meeting_json", `{}`)
	_, other = projectionFixture(t, source, prefix+"-other", "meeting_json", `{}`)
	_, err := source.DecideMeetingLinkContext(t.Context(), msgRef(duplicate), msgRef(other), "link")
	require.NoError(t, err)
	_, err = source.MergeDuplicates(t.Context(), survivor, []int64{duplicate}, prefix+"-dedup")
	require.NoError(t, err)
	return survivor, other
}

func TestCopySubsetMeetingChoicesWithExcludedMessages(t *testing.T) {
	runMeetingSubsetCases(t, []meetingSubsetCase{
		{"edited occurrence without its series", func(t *testing.T, source *Store) (func(*testing.T, *Store), []int64) {
			t.Helper()
			_, series := calendarFixture(t, source, "exception-series", weeklyEvent("exception-series"), "exception@example.com")
			_, edit := calendarFixture(t, source, "exception-edit", editedEvent("exception-edit", "exception-series"), "exception@example.com")
			_, note := projectionFixture(t, source, "exception-note", "meeting_json", `{}`)
			_, err := source.DecideMeetingLinkContext(t.Context(), evtRef(edit), msgRef(note), "link")
			require.NoError(t, err)
			return func(t *testing.T, copied *Store) {
				t.Helper()
				requireMessageCopied(t, copied, series, false)
				requireDecidedLink(t, copied, note, edit)
			}, []int64{edit, note}
		}},
		{"series without the chosen edited occurrence", func(t *testing.T, source *Store) (func(*testing.T, *Store), []int64) {
			t.Helper()
			_, edit := calendarFixture(t, source, "master-edit", editedEvent("master-edit", "master-series"), "master@example.com")
			_, note := projectionFixture(t, source, "master-note", "meeting_json", `{}`)
			_, err := source.DecideMeetingLinkContext(t.Context(), evtRef(edit), msgRef(note), "link")
			require.NoError(t, err)
			_, series := calendarFixture(t, source, "master-series", weeklyEvent("master-series"), "master@example.com")
			return func(t *testing.T, copied *Store) {
				t.Helper()
				requireMessageCopied(t, copied, edit, false)
				requireMessageCopied(t, copied, series, true)
				requireNoLinks(t, copied, note)
			}, []int64{series, note}
		}},
		{"newest occurrence choice", func(t *testing.T, source *Store) (func(*testing.T, *Store), []int64) {
			t.Helper()
			r := require.New(t)
			_, oldSeries := calendarFixture(t, source, "priority-old", weeklyEvent("priority-series"), "priority-old@example.com")
			_, note := projectionFixture(t, source, "priority-note", "meeting_json", `{}`)
			occurrence := meetinglink.Ref{Kind: "evt", MessageID: oldSeries, Identity: occurrenceIdentity(t, "20270314T100000Z")}
			_, err := source.DecideMeetingLinkContext(t.Context(), occurrence, msgRef(note), "unlink")
			r.NoError(err)
			_, edit := calendarFixture(t, source, "priority-edit", editedEvent("priority-edit", "priority-series"), "priority@example.com")
			_, err = source.DecideMeetingLinkContext(t.Context(), evtRef(edit), msgRef(note), "link")
			r.NoError(err)
			_, series := calendarFixture(t, source, "priority-series", weeklyEvent("priority-series"), "priority@example.com")
			_, err = source.MergeDuplicates(t.Context(), series, []int64{oldSeries}, "priority-subset")
			r.NoError(err)
			return func(t *testing.T, copied *Store) {
				t.Helper()
				requireDecidedLink(t, copied, note, edit)
			}, []int64{edit, note}
		}},
		{"edited copy in another calendar", func(t *testing.T, source *Store) (func(*testing.T, *Store), []int64) {
			t.Helper()
			r := require.New(t)
			edited := editedEvent("cross-edit", "cross-series")
			_, series := calendarFixture(t, source, "cross-series", weeklyEvent("cross-series"), "cross-original@example.com")
			_, original := calendarFixture(t, source, "cross-edit", edited, "cross-original@example.com")
			_, survivor := calendarFixture(t, source, "cross-survivor", edited, "cross-other@example.com")
			_, note := projectionFixture(t, source, "cross-note", "meeting_json", `{}`)
			_, err := source.DecideMeetingLinkContext(t.Context(), evtRef(survivor), msgRef(note), "unlink")
			r.NoError(err)
			_, err = source.DecideMeetingLinkContext(t.Context(), evtRef(original), msgRef(note), "link")
			r.NoError(err)
			_, err = source.MergeDuplicates(t.Context(), survivor, []int64{original}, "cross-subset")
			r.NoError(err)
			before, err := source.MeetingRecordContext(t.Context(), msgRef(note))
			r.NoError(err)
			r.Len(before.Links, 1)
			return func(t *testing.T, copied *Store) {
				t.Helper()
				requireDecidedLink(t, copied, note, survivor)
				var storedID int64
				require.NoError(t, copied.DB().QueryRowContext(t.Context(), `SELECT left_message_id FROM meeting_link_decisions WHERE left_kind = 'evt' AND right_message_id = ?`, note).Scan(&storedID))
				require.Equal(t, survivor, storedID)
				requireMessageCopied(t, copied, series, false)
			}, []int64{survivor, note}
		}},
		{"note without its edited occurrence", func(t *testing.T, source *Store) (func(*testing.T, *Store), []int64) {
			t.Helper()
			seriesData, series := calendarFixture(t, source, "excluded-series", weeklyEvent("excluded-series"), "excluded@example.com")
			_, note := projectionFixture(t, source, "excluded-note", "meeting_json", `{}`)
			slot := meetinglink.Ref{Kind: "evt", MessageID: series, Identity: occurrenceIdentity(t, "20270314T100000Z")}
			_, err := source.DecideMeetingLinkContext(t.Context(), slot, msgRef(note), "link")
			require.NoError(t, err)
			_, edit := calendarFixture(t, source, "excluded-edit", editedEvent("excluded-edit", "excluded-series"), "excluded@example.com")
			return func(t *testing.T, copied *Store) {
				t.Helper()
				requireMessageCopied(t, copied, series, false)
				requireMessageCopied(t, copied, edit, false)
				var sources int
				require.NoError(t, copied.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sources WHERE id = ?`, seriesData.Message.SourceID).Scan(&sources))
				require.Zero(t, sources)
				requireNoLinks(t, copied, note)
			}, []int64{note}
		}},
		{"note without its deduplicated copy", func(t *testing.T, source *Store) (func(*testing.T, *Store), []int64) {
			t.Helper()
			survivor, other := saveDeduplicatedNoteChoice(t, source, "limited")
			return func(t *testing.T, copied *Store) {
				t.Helper()
				requireMessageCopied(t, copied, survivor, false)
				record, err := copied.MeetingRecordContext(t.Context(), msgRef(other))
				require.NoError(t, err)
				require.Equal(t, []int64{other}, record.MessageIDs)
			}, []int64{other}
		}},
	})
}

func TestCopySubset_CopiesOnlyLabelsOnSelectedMessages(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	srcDir := t.TempDir()
	dstDir := filepath.Join(t.TempDir(), "dst")
	srcDB := createTestSourceDB(t, srcDir, 2)

	db, err := sql.Open(sqliteutil.DriverName(), srcDB+"?_foreign_keys=ON")
	require.NoError(err)
	_, err = db.ExecContext(t.Context(), `
		INSERT INTO labels (id, source_id, name, label_type)
		VALUES
			(10, 1, 'Private', 'user'),
			(11, 1, 'Selected', 'user'),
			(12, 1, 'Unused', 'user'),
			(13, NULL, 'Unused Global', 'user');
		INSERT INTO message_labels (message_id, label_id)
		VALUES
			(1, 10),
			(2, 11);
	`)
	require.NoError(err)
	require.NoError(db.Close())

	// Message 2 is newer than message 1, so rowCount=1 selects only message 2
	// (which has seeded label 'Work' (id=3) plus 'Selected' (id=11)).
	result, err := CopySubset(t.Context(), srcDB, dstDir, 1, false)
	require.NoError(err)
	assert.Equal(int64(2), result.Labels)

	dstDB, err := sql.Open(sqliteutil.DriverName(), filepath.Join(dstDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { _ = dstDB.Close() })

	rows, err := dstDB.QueryContext(t.Context(), `SELECT name FROM labels ORDER BY name`)
	require.NoError(err)
	defer func() { _ = rows.Close() }()
	var got []string
	for rows.Next() {
		var name string
		require.NoError(rows.Scan(&name))
		got = append(got, name)
	}
	require.NoError(rows.Err())
	assert.Equal([]string{"Selected", "Work"}, got)

	fkRows, err := dstDB.QueryContext(t.Context(), `PRAGMA foreign_key_check`)
	require.NoError(err)
	defer func() { _ = fkRows.Close() }()
	assert.False(fkRows.Next(), "subset must have no foreign key violations")
	require.NoError(fkRows.Err())
}
