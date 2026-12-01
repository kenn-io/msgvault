package store

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/sqliteutil"
)

func metadataTrigramStore(t *testing.T) *Store {
	t.Helper()
	st, err := OpenForTest(t.Context(), filepath.Join(t.TempDir(), "metadata.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, st.Close()) })
	schema, err := os.ReadFile("schema.sql")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), string(schema))
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `
 INSERT INTO sources(id,source_type,identifier) VALUES(1,'gmail','archive@example.org');
 INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type) VALUES(1,1,'synthetic-thread','email_thread');
 INSERT INTO participants(id,email_address,display_name,phone_number) VALUES(1,'sender@example.org','ÉCOLE Contact','+15550001111');
 INSERT INTO messages(id,conversation_id,source_id,message_type,source_message_id,subject,snippet,sender_id) VALUES(1,1,1,'email','synthetic-1','prefix Needle suffix','preview',1);
 INSERT INTO message_recipients(id,message_id,participant_id,recipient_type,display_name) VALUES(1,1,1,'to','Occurrence Alias');
 `)
	require.NoError(t, err)
	return st
}

func metadataTrigramCount(t *testing.T, st *Store, table, term string) int {
	t.Helper()
	var count int
	arg := `"` + strings.ReplaceAll(strings.ToLower(term), `"`, `""`) + `"`
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM "+table+" WHERE "+table+" MATCH ?", arg).Scan(&count))
	return count
}

func TestMetadataTrigramLifecycle(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := metadataTrigramStore(t)
	require.NoError(st.InitSchema())
	assert.Equal(1, metadataTrigramCount(t, st, "messages_metadata_fts", "eedle"))
	assert.Equal(1, metadataTrigramCount(t, st, "participants_metadata_fts", "école"))
	assert.Equal(1, metadataTrigramCount(t, st, "participants_metadata_fts", "00011"))
	assert.Equal(1, metadataTrigramCount(t, st, "recipients_metadata_fts", "rrence"))
	require.NoError(st.InitSchema(), "reopen does not duplicate index entries")
	assert.Equal(1, metadataTrigramCount(t, st, "messages_metadata_fts", "eedle"))
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET subject=NULL,snippet='other-marker' WHERE id=1;
 UPDATE participants SET display_name='Renamed Contact' WHERE id=1;
 UPDATE message_recipients SET display_name='Replaced Alias' WHERE id=1;`)
	require.NoError(err)
	assert.Zero(metadataTrigramCount(t, st, "messages_metadata_fts", "eedle"))
	assert.Equal(1, metadataTrigramCount(t, st, "messages_metadata_fts", "her-mark"))
	assert.Zero(metadataTrigramCount(t, st, "participants_metadata_fts", "école"))
	assert.Equal(1, metadataTrigramCount(t, st, "participants_metadata_fts", "named"))
	assert.Zero(metadataTrigramCount(t, st, "recipients_metadata_fts", "rrence"))
	assert.Equal(1, metadataTrigramCount(t, st, "recipients_metadata_fts", "placed"))
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO messages(id,conversation_id,source_id,message_type,source_message_id,subject) VALUES(2,1,1,'email','synthetic-2','inserted needle');
 INSERT INTO participants(id,display_name) VALUES(2,'Inserted Person');
 INSERT INTO message_recipients(id,message_id,participant_id,recipient_type,display_name) VALUES(2,2,2,'to','Inserted Alias');`)
	require.NoError(err)
	assert.Equal(1, metadataTrigramCount(t, st, "messages_metadata_fts", "needle"))
	assert.Equal(1, metadataTrigramCount(t, st, "participants_metadata_fts", "inserted"))
	assert.Equal(1, metadataTrigramCount(t, st, "recipients_metadata_fts", "inserted"))
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM messages WHERE id=2; DELETE FROM participants WHERE id=2;`)
	require.NoError(err)
	assert.Zero(metadataTrigramCount(t, st, "messages_metadata_fts", "needle"))
	assert.Zero(metadataTrigramCount(t, st, "participants_metadata_fts", "inserted"))
	assert.Zero(metadataTrigramCount(t, st, "recipients_metadata_fts", "inserted"), "foreign key cascade deletes alias index")
}

func TestMetadataTrigramIndexesRelayAddress(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := metadataTrigramStore(t)
	requirements.NoError(st.InitSchema())
	_, err := st.DB().ExecContext(t.Context(), `UPDATE message_recipients SET recipient_type='from', email_address='relay@example.test', is_relayed=TRUE WHERE id=1`)
	requirements.NoError(err)
	assertions.Equal(1, metadataTrigramCount(t, st, "recipients_metadata_fts", "relay@example.test"))
	_, err = st.DB().ExecContext(t.Context(), `UPDATE archive_metadata SET value='1' WHERE key='metadata_fts_version'`)
	requirements.NoError(err)
	requirements.NoError(st.InitSchema())
	assertions.Equal(1, metadataTrigramCount(t, st, "recipients_metadata_fts", "relay@example.test"))
}

func TestMetadataTrigramUpgradePreservesUnchangedIndexes(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	st := metadataTrigramStore(t)
	requirements.NoError(st.InitSchema())
	_, err := st.DB().ExecContext(t.Context(), `
 INSERT INTO messages_metadata_fts(rowid,subject,snippet) VALUES(999,'preserved message','');
 INSERT INTO participants_metadata_fts(rowid,email_address,display_name,phone_number) VALUES(999,'','preserved participant','');
 UPDATE archive_metadata SET value='1' WHERE key='metadata_fts_version';
 DROP TRIGGER recipients_metadata_fts_insert;
 DROP TRIGGER recipients_metadata_fts_update;
 DROP TRIGGER recipients_metadata_fts_delete;
 DROP TABLE recipients_metadata_fts;
 CREATE VIRTUAL TABLE recipients_metadata_fts USING fts5(display_name, tokenize='trigram case_sensitive 1', detail=full, content='', contentless_delete=1);
 UPDATE message_recipients SET email_address='relay@example.test' WHERE id=1;`)
	requirements.NoError(err)
	requirements.NoError(st.ensureMetadataFTS(t.Context(), true))
	assertions.Equal(1, metadataTrigramCount(t, st, "messages_metadata_fts", "preserved message"))
	assertions.Equal(1, metadataTrigramCount(t, st, "participants_metadata_fts", "preserved participant"))
	assertions.Equal(1, metadataTrigramCount(t, st, "recipients_metadata_fts", "relay@example.test"))
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET subject='updated message' WHERE id=1;
 UPDATE participants SET display_name='updated participant' WHERE id=1;
 UPDATE message_recipients SET email_address='updated@example.test' WHERE id=1;`)
	requirements.NoError(err)
	assertions.Equal(1, metadataTrigramCount(t, st, "messages_metadata_fts", "updated message"))
	assertions.Equal(1, metadataTrigramCount(t, st, "participants_metadata_fts", "updated participant"))
	assertions.Equal(1, metadataTrigramCount(t, st, "recipients_metadata_fts", "updated@example.test"))
}

func TestMetadataTrigramUpgradeRepairsMissingUnchangedIndex(t *testing.T) {
	requirements := require.New(t)
	st := metadataTrigramStore(t)
	requirements.NoError(st.InitSchema())
	_, err := st.DB().ExecContext(t.Context(), `UPDATE archive_metadata SET value='1' WHERE key='metadata_fts_version'; DROP TABLE messages_metadata_fts;`)
	requirements.NoError(err)
	requirements.NoError(st.ensureMetadataFTS(t.Context(), true))
	assert.Equal(t, 1, metadataTrigramCount(t, st, "messages_metadata_fts", "needle"))
}

func TestMetadataTrigramUpgradeRollsBack(t *testing.T) {
	requirements := require.New(t)
	st := metadataTrigramStore(t)
	requirements.NoError(st.InitSchema())
	_, err := st.DB().ExecContext(t.Context(), `
 UPDATE archive_metadata SET value='1' WHERE key='metadata_fts_version';
 CREATE TRIGGER fail_metadata_upgrade BEFORE DELETE ON archive_metadata
 WHEN old.key='metadata_fts_version' BEGIN SELECT RAISE(ABORT, 'injected failure'); END;`)
	requirements.NoError(err)
	requirements.ErrorContains(st.ensureMetadataFTS(t.Context(), true), "injected failure")
	var version string
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT value FROM archive_metadata WHERE key='metadata_fts_version'`).Scan(&version))
	assert.Equal(t, "1", version)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE message_recipients SET display_name='after rollback' WHERE id=1`)
	requirements.NoError(err)
	assert.Equal(t, 1, metadataTrigramCount(t, st, "recipients_metadata_fts", "after rollback"))
}

func TestPreparedSchemaRestoresSourceTimelineForUpgrade(t *testing.T) {
	requirements := require.New(t)
	st := metadataTrigramStore(t)
	requirements.NoError(st.InitSchema())
	_, err := st.DB().ExecContext(t.Context(), `DROP INDEX idx_messages_source_sent_at; UPDATE archive_metadata SET value='11' WHERE key='schema_version'`)
	requirements.NoError(err)
	finish, err := st.PrepareSchemaForDaemonContext(t.Context())
	requirements.NoError(err)
	requirements.NotNil(finish)
	requirements.NoError(finish(t.Context()))
	rows, err := st.DB().QueryContext(t.Context(), `EXPLAIN QUERY PLAN SELECT id FROM messages WHERE coalesce(source_id, source_id)=? ORDER BY sent_at DESC LIMIT 10`, 1)
	requirements.NoError(err)
	defer rows.Close()
	var plan []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		requirements.NoError(rows.Scan(&id, &parent, &unused, &detail))
		plan = append(plan, detail)
	}
	requirements.NoError(rows.Err())
	assert.Contains(t, strings.Join(plan, "\n"), "idx_messages_source_sent_at")
	assert.NotContains(t, strings.Join(plan, "\n"), "USE TEMP B-TREE")
}

func TestPreparedSchemaBuildsWritePathIndexesBeforeDeferredWork(t *testing.T) {
	requirements := require.New(t)
	st := metadataTrigramStore(t)
	requirements.NoError(st.InitSchema())
	_, err := st.DB().ExecContext(t.Context(), `DROP INDEX idx_messages_source_content_changed;
 DROP INDEX idx_messages_rfc822_message_id_canonical;
 UPDATE archive_metadata SET value='11' WHERE key='schema_version'`)
	requirements.NoError(err)
	finish, err := st.PrepareSchemaForDaemonContext(t.Context())
	requirements.NoError(err)
	requirements.NotNil(finish)
	var count int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_master WHERE type='index' AND name IN ('idx_messages_source_content_changed', 'idx_messages_rfc822_message_id_canonical')`).Scan(&count))
	assert.Equal(t, 2, count)
}

func TestPreparedSchemaRetryPreservesIMAPAndDedupWrites(t *testing.T) {
	requirements := require.New(t)
	ctx := t.Context()
	st := metadataTrigramStore(t)
	requirements.NoError(st.InitSchema())
	source, err := st.GetOrCreateSource("imap", "retry@example.test")
	requirements.NoError(err)
	conversation, err := st.EnsureConversation(ctx, source.ID, "retry-thread", "")
	requirements.NoError(err)
	create := func(key string) int64 {
		id, err := st.UpsertMessage(&Message{SourceID: source.ID, ConversationID: conversation, SourceMessageID: key, MessageType: "email", RFC822MessageID: sql.NullString{String: "duplicate@example.test", Valid: true}})
		requirements.NoError(err)
		return id
	}
	create("first")
	delta := IMAPMailboxDelta{Mailbox: "INBOX", State: IMAPFolderState{Mailbox: "INBOX", UIDValidity: 1}, Memberships: []IMAPMembershipObservation{{UID: 1, SourceMessageID: "first"}}}
	requirements.NoError(st.ApplyIMAPMailboxDeltas(source.ID, []IMAPMailboxDelta{delta}))
	var checkpoint string
	requirements.NoError(st.DB().QueryRowContext(ctx, `SELECT checkpoint_value FROM sync_checkpoints WHERE source_id=? AND checkpoint_type='imap_untracked_complete_through'`, source.ID).Scan(&checkpoint))
	requirements.NotEmpty(checkpoint)
	_, err = st.DB().ExecContext(ctx, `DROP INDEX idx_messages_source_content_changed;
 DROP INDEX idx_messages_rfc822_message_id_canonical;
 UPDATE archive_metadata SET value='11' WHERE key='schema_version';
 UPDATE archive_metadata SET value='1' WHERE key='metadata_fts_version';
 CREATE TRIGGER fail_retry_metadata BEFORE DELETE ON archive_metadata WHEN old.key='metadata_fts_version' BEGIN SELECT RAISE(ABORT, 'injected failure'); END;`)
	requirements.NoError(err)
	finish, err := st.PrepareSchemaForDaemonContext(ctx)
	requirements.NoError(err)
	requirements.ErrorContains(finish(ctx), "injected failure")
	create("second")
	delta.Memberships = append(delta.Memberships, IMAPMembershipObservation{UID: 2, SourceMessageID: "second"})
	requirements.NoError(st.ApplyIMAPMailboxDeltas(source.ID, []IMAPMailboxDelta{delta}))
	groups, err := st.FindDuplicatesByRFC822ID(ctx, source.ID)
	requirements.NoError(err)
	requirements.Len(groups, 1)
	assert.Equal(t, 2, groups[0].Count)
	_, err = st.DB().ExecContext(ctx, `DROP TRIGGER fail_retry_metadata`)
	requirements.NoError(err)
	requirements.NoError(finish(ctx))
	groups, err = st.FindDuplicatesByRFC822ID(ctx, source.ID)
	requirements.NoError(err)
	requirements.Len(groups, 1)
	assert.Equal(t, 2, groups[0].Count)
}

func TestPreparedSchemaBuildsRecipientIndexesBeforeDeferredWork(t *testing.T) {
	requirements := require.New(t)
	st := metadataTrigramStore(t)
	requirements.NoError(st.InitSchema())
	_, err := st.DB().ExecContext(t.Context(), `DROP INDEX idx_message_recipients_email_from;
 DROP INDEX idx_message_recipients_normalized_email;
 UPDATE archive_metadata SET value='55' WHERE key='schema_version'`)
	requirements.NoError(err)
	finish, err := st.PrepareSchemaForDaemonContext(t.Context())
	requirements.NoError(err)
	requirements.NotNil(finish)
	var count int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_master WHERE type='index' AND name IN ('idx_message_recipients_email_from', 'idx_message_recipients_normalized_email')`).Scan(&count))
	assert.Equal(t, 2, count)
	version, err := st.SchemaVersionContext(t.Context())
	requirements.NoError(err)
	assert.Equal(t, 55, version)
	requirements.NoError(finish(t.Context()))
}

func TestPreparedSchemaUpgradeRetriesAfterWrites(t *testing.T) {
	requirements := require.New(t)
	st := metadataTrigramStore(t)
	requirements.NoError(st.InitSchema())
	_, err := st.DB().ExecContext(t.Context(), `
 UPDATE archive_metadata SET value='1' WHERE key='metadata_fts_version';
 UPDATE archive_metadata SET value='55' WHERE key='schema_version';
 DELETE FROM applied_migrations WHERE name='chat_members_v1';
 CREATE TRIGGER fail_metadata_upgrade BEFORE DELETE ON archive_metadata
 WHEN old.key='metadata_fts_version' BEGIN SELECT RAISE(ABORT, 'injected failure'); END;`)
	requirements.NoError(err)
	finish, err := st.PrepareSchemaForDaemonContext(t.Context())
	requirements.NoError(err)
	requirements.NotNil(finish)
	requirements.ErrorContains(finish(t.Context()), "injected failure")
	version, err := st.SchemaVersionContext(t.Context())
	requirements.NoError(err)
	assert.Equal(t, 55, version)
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER fail_metadata_upgrade;
 UPDATE message_recipients SET email_address='retry@example.test' WHERE id=1`)
	requirements.NoError(err)
	requirements.NoError(finish(t.Context()))
	version, err = st.SchemaVersionContext(t.Context())
	requirements.NoError(err)
	assert.Equal(t, SchemaVersion, version)
	assert.Equal(t, 1, metadataTrigramCount(t, st, "recipients_metadata_fts", "retry@example.test"))
}

func TestMetadataTrigramRepairsMissingIndex(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := metadataTrigramStore(t)
	require.NoError(st.InitSchema())
	_, err := st.DB().ExecContext(t.Context(), `DROP TABLE recipients_metadata_fts`)
	require.NoError(err)
	require.NoError(st.InitSchema())
	assert.Equal(1, metadataTrigramCount(t, st, "recipients_metadata_fts", "rrence"))
}

func TestMetadataTrigramCapabilityTransition(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := metadataTrigramStore(t)
	require.NoError(st.InitSchema())
	require.NoError(st.ensureMetadataFTS(t.Context(), false))
	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM archive_metadata WHERE key='metadata_fts_version'`).Scan(&count))
	assert.Zero(count)
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM sqlite_master WHERE type='trigger' AND name LIKE '%_metadata_fts_%'`).Scan(&count))
	assert.Zero(count)
	_, err := st.DB().ExecContext(t.Context(), `UPDATE messages SET subject='offline changed' WHERE id=1;
 UPDATE participants SET display_name='Offline Person' WHERE id=1;
 UPDATE message_recipients SET display_name='Offline Alias' WHERE id=1;`)
	require.NoError(err)
	require.NoError(st.ensureMetadataFTS(t.Context(), true))
	assert.Equal(1, metadataTrigramCount(t, st, "messages_metadata_fts", "offline"))
	assert.Equal(1, metadataTrigramCount(t, st, "participants_metadata_fts", "offline"))
	assert.Equal(1, metadataTrigramCount(t, st, "recipients_metadata_fts", "offline"))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(st.ensureMetadataFTS(ctx, true), context.Canceled)
}

// FTS5 deletes rowid ranges from _data on nearly every trigger-maintained
// insert. A plan that scans _data makes ingest time grow with index size.
func TestFTSDataRangeDeletesKeepRowidPlan(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	path := filepath.Join(t.TempDir(), "msgvault.db")
	plans := func(st *Store, phase string) {
		for _, table := range []string{"messages_fts_data", "messages_metadata_fts_data"} {
			var id, parent, unused int
			var detail string
			require.NoError(st.DB().QueryRowContext(
				t.Context(),
				"EXPLAIN QUERY PLAN SELECT block FROM "+table+" WHERE id >= ? AND id <= ?", 1, 2,
			).Scan(&id, &parent, &unused, &detail))
			assert.Contains(detail, "USING INTEGER PRIMARY KEY", table+" after "+phase)
		}
	}
	st, err := OpenForTest(t.Context(), path)
	require.NoError(err)
	require.NoError(st.InitSchema())
	plans(st, "schema initialization")
	require.NoError(st.Close())
	st, err = OpenForTest(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(st.Close()) })
	plans(st, "close-time statistics refresh")
	require.NoError(st.optimizeSQLite(t.Context()))
	plans(st, "scheduled statistics refresh")
}

// FTS5 reads its configuration the first time a connection uses an index.
// Inside a deferred transaction that read would pin a snapshot, and a commit
// from another connection before the write would make the write fail with
// SQLITE_BUSY_SNAPSHOT. New connections load the indexes before any
// transaction starts.
func TestMetadataTriggerWriteAfterConcurrentCommit(t *testing.T) {
	require := require.New(t)
	st := metadataTrigramStore(t)
	require.NoError(st.InitSchema())
	db, err := sql.Open(sqliteutil.DriverName(), st.dbPath+"?_busy_timeout=5000")
	require.NoError(err)
	t.Cleanup(func() { require.NoError(db.Close()) })
	conn, err := db.Conn(t.Context())
	require.NoError(err)
	t.Cleanup(func() { require.NoError(conn.Close()) })

	tx, err := conn.BeginTx(t.Context(), nil)
	require.NoError(err)
	defer func() { _ = tx.Rollback() }()
	update, err := tx.PrepareContext(t.Context(), `UPDATE messages SET subject = ? WHERE id = 1`)
	require.NoError(err)
	defer func() { require.NoError(update.Close()) }()
	_, err = st.DB().ExecContext(t.Context(), `UPDATE participants SET display_name = 'Concurrent Writer' WHERE id = 1`)
	require.NoError(err)
	_, err = update.ExecContext(t.Context(), "written after a concurrent commit")
	require.NoError(err)
	require.NoError(tx.Commit())
}
