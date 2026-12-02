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
}

func TestMetadataTrigramUpgrade(t *testing.T) {
	for _, scenario := range []string{"preserve", "repair", "rollback"} {
		t.Run(scenario, func(t *testing.T) {
			requirements := require.New(t)
			st := metadataTrigramStore(t)
			requirements.NoError(st.InitSchema())
			metadataTrigramVersionOne(t, st)
			var err error
			switch scenario {
			case "preserve":
				_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET subject='preserved message' WHERE id=1;
 UPDATE participants SET display_name='preserved participant' WHERE id=1;
 UPDATE message_recipients SET email_address='relay@example.test' WHERE id=1;`)
				requirements.NoError(err)
				var messageData, participantData string
				requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT group_concat(hex(block), ',') FROM (SELECT block FROM messages_metadata_fts_data ORDER BY id)`).Scan(&messageData))
				requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT group_concat(hex(block), ',') FROM (SELECT block FROM participants_metadata_fts_data ORDER BY id)`).Scan(&participantData))
				requirements.NoError(st.ensureMetadataFTS(t.Context(), true))
				var afterMessageData, afterParticipantData string
				requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT group_concat(hex(block), ',') FROM (SELECT block FROM messages_metadata_fts_data ORDER BY id)`).Scan(&afterMessageData))
				requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT group_concat(hex(block), ',') FROM (SELECT block FROM participants_metadata_fts_data ORDER BY id)`).Scan(&afterParticipantData))
				assert.Equal(t, messageData, afterMessageData)
				assert.Equal(t, participantData, afterParticipantData)
				assert.Equal(t, 1, metadataTrigramCount(t, st, "messages_metadata_fts", "preserved message"))
				assert.Equal(t, 1, metadataTrigramCount(t, st, "participants_metadata_fts", "preserved participant"))
				assert.Equal(t, 1, metadataTrigramCount(t, st, "recipients_metadata_fts", "relay@example.test"))
				_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET subject='updated message' WHERE id=1;
 UPDATE participants SET display_name='updated participant' WHERE id=1;
 UPDATE message_recipients SET email_address='updated@example.test' WHERE id=1;`)
				requirements.NoError(err)
				assert.Equal(t, 1, metadataTrigramCount(t, st, "messages_metadata_fts", "updated message"))
				assert.Equal(t, 1, metadataTrigramCount(t, st, "participants_metadata_fts", "updated participant"))
				assert.Equal(t, 1, metadataTrigramCount(t, st, "recipients_metadata_fts", "updated@example.test"))
			case "repair":
				t.Run("version 1 missing messages", func(t *testing.T) {
					_, err := st.DB().ExecContext(t.Context(), `DROP TABLE messages_metadata_fts`)
					require.NoError(t, err)
					require.NoError(t, st.ensureMetadataFTS(t.Context(), true))
					assert.Equal(t, 1, metadataTrigramCount(t, st, "messages_metadata_fts", "needle"))
				})
			case "rollback":
				_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_metadata_upgrade BEFORE DELETE ON archive_metadata WHEN old.key='metadata_fts_version' BEGIN SELECT RAISE(ABORT, 'injected failure'); END`)
				requirements.NoError(err)
				requirements.ErrorContains(st.ensureMetadataFTS(t.Context(), true), "injected failure")
				var version string
				requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT value FROM archive_metadata WHERE key='metadata_fts_version'`).Scan(&version))
				assert.Equal(t, "1", version)
				_, err = st.DB().ExecContext(t.Context(), `UPDATE message_recipients SET display_name='after rollback' WHERE id=1`)
				requirements.NoError(err)
				assert.Equal(t, 1, metadataTrigramCount(t, st, "recipients_metadata_fts", "after rollback"))
			}
		})
	}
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

func metadataTrigramVersionOne(t *testing.T, st *Store) {
	t.Helper()
	_, err := st.DB().ExecContext(t.Context(), `
 DROP TRIGGER recipients_metadata_fts_insert;
 DROP TRIGGER recipients_metadata_fts_update;
 DROP TRIGGER recipients_metadata_fts_delete;
 DROP TABLE recipients_metadata_fts;
 CREATE VIRTUAL TABLE recipients_metadata_fts USING fts5(display_name, tokenize='trigram case_sensitive 1', detail=full, content='', contentless_delete=1);
 INSERT INTO recipients_metadata_fts(rowid, display_name) SELECT id, msgvault_unicode_lower(COALESCE(display_name, '')) FROM message_recipients;
 CREATE TRIGGER recipients_metadata_fts_insert AFTER INSERT ON message_recipients BEGIN INSERT INTO recipients_metadata_fts(rowid, display_name) VALUES(new.id, msgvault_unicode_lower(COALESCE(new.display_name, ''))); END;
 CREATE TRIGGER recipients_metadata_fts_delete AFTER DELETE ON message_recipients BEGIN DELETE FROM recipients_metadata_fts WHERE rowid=old.id; END;
 CREATE TRIGGER recipients_metadata_fts_update AFTER UPDATE OF id, display_name ON message_recipients WHEN old.id IS NOT new.id OR old.display_name IS NOT new.display_name BEGIN DELETE FROM recipients_metadata_fts WHERE rowid=old.id; INSERT INTO recipients_metadata_fts(rowid, display_name) VALUES(new.id, msgvault_unicode_lower(COALESCE(new.display_name, ''))); END;
 UPDATE archive_metadata SET value='1' WHERE key='metadata_fts_version';`)
	require.NoError(t, err)
}

func TestPrepareSchemaKeepsVersionUntilFinishSucceeds(t *testing.T) {
	requirements := require.New(t)
	st := metadataTrigramStore(t)
	requirements.NoError(st.InitSchema())
	metadataTrigramVersionOne(t, st)
	_, err := st.DB().ExecContext(t.Context(), `
 DROP INDEX idx_messages_source_content_changed;
 DROP INDEX idx_messages_rfc822_message_id_canonical;
 DROP INDEX idx_messages_source_sent_at;
 UPDATE archive_metadata SET value='55' WHERE key='schema_version';
 CREATE TRIGGER fail_metadata_upgrade BEFORE DELETE ON archive_metadata
 WHEN old.key='metadata_fts_version' BEGIN SELECT RAISE(ABORT, 'injected failure'); END;`)
	requirements.NoError(err)
	finish, err := st.PrepareSchemaForDaemonContext(t.Context())
	requirements.NoError(err)
	requirements.NotNil(finish)
	var count int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_master WHERE type='index' AND name IN ('idx_messages_source_content_changed', 'idx_messages_rfc822_message_id_canonical')`).Scan(&count))
	assert.Equal(t, 2, count)
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_master WHERE type='index' AND name='idx_messages_source_sent_at'`).Scan(&count))
	assert.Zero(t, count)
	requirements.ErrorContains(finish(t.Context()), "injected failure")
	version, err := st.SchemaVersionContext(t.Context())
	requirements.NoError(err)
	assert.Equal(t, 55, version)
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER fail_metadata_upgrade`)
	requirements.NoError(err)
	requirements.NoError(finish(t.Context()))
	version, err = st.SchemaVersionContext(t.Context())
	requirements.NoError(err)
	assert.Equal(t, SchemaVersion, version)
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM sqlite_master WHERE type='index' AND name='idx_messages_source_sent_at'`).Scan(&count))
	assert.Equal(t, 1, count)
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
