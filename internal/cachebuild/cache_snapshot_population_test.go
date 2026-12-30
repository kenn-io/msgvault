package cachebuild

import (
	"database/sql"
	"encoding/csv"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/cachetest"
)

func TestCacheCatchUpRepairsNewlyExportableOldMessage(t *testing.T) {
	for _, withAppend := range []bool{false, true} {
		t.Run(map[bool]string{false: "within_boundary", true: "with_append"}[withAppend], func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			c, st := cachetest.OpenAnalyticsStore(t)
			_, err := st.DB().ExecContext(t.Context(), `
				INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'owner@example.com');
				INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type)
					VALUES (1, 1, 'thread', 'email_thread');
				INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, sent_at)
					VALUES (1, 1, 'pending', 1, 'email', NULL),
					       (2, 1, 'message-2', 1, 'email', '2024-01-02 00:00:00');
				INSERT INTO labels (id, name) VALUES (1, 'synthetic');
			`)
			require.NoError(err)
			_, err = Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
			require.NoError(err)
			// Finishing this parent changes the message population below the
			// cache's ID boundary. Its journaled labels alone cannot repair it.
			_, err = st.DB().ExecContext(t.Context(), `
				UPDATE messages SET sent_at = '2024-01-01 00:00:00' WHERE id = 1;
				INSERT INTO message_labels (message_id, label_id) VALUES (1, 1);
				INSERT INTO sync_runs (source_id, started_at, completed_at, status, messages_added)
					VALUES (1, datetime('now'), datetime('now'), 'completed', 1);
			`)
			require.NoError(err)
			wantCount := int64(2)
			if withAppend {
				_, err = st.DB().ExecContext(t.Context(), `INSERT INTO messages
					(id, source_id, source_message_id, conversation_id, message_type, sent_at)
					VALUES (3, 1, 'message-3', 1, 'email', '2024-01-03 00:00:00')`)
				require.NoError(err)
				wantCount++
			} else {
				// The message edit journal detects the missing old message facts.
				light, err := NeedsBuildForServing(t.Context(), c.DatabaseDSN(), c.AnalyticsDir())
				require.NoError(err)
				assert.True(light.NeedsBuild)
				assert.True(light.HasRelatedRowDrift)
				assert.True(light.FullRebuild)
				assert.True(NeedsBuild(c.DatabaseDSN(), c.AnalyticsDir()).FullRebuild)
			}
			built, err := Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), false)
			require.NoError(err)
			assert.Equal(wantCount, built.StagedCount, "the old missing parent requires a full facts repair")
			assert.False(NeedsBuild(c.DatabaseDSN(), c.AnalyticsDir()).NeedsBuild)
			engine, err := OpenDaemonDuckDBEngine(t.Context(), c, st)
			require.NoError(err)
			t.Cleanup(func() { require.NoError(engine.Close()) })
			result, err := engine.QuerySQL(t.Context(), "SELECT COUNT(*) FROM messages")
			require.NoError(err)
			assert.EqualValues(wantCount, result.Rows[0][0])
		})
	}
}

// The staleness check ignores messages deleted at the source when it looks for
// new messages. A child-row refresh must not record the new addition count while
// such an exportable message sits above the cached boundary.
func TestCacheCatchUpExportsSourceDeletedMessageAboveBoundary(t *testing.T) {
	tests := []struct {
		name string
		csv  string
	}{
		{name: "scanner"},
		{name: "csv", csv: "1"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			cachetest.SetPairedCacheSnapshotMode(t, tt.csv != "")
			c, st := cachetest.OpenAnalyticsStore(t)
			_, err := st.DB().ExecContext(t.Context(), `
				INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'owner@example.com');
				INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type)
					VALUES (1, 1, 'thread', 'email_thread');
				INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, sent_at)
					VALUES (1, 1, 'message-1', 1, 'email', '2024-01-01 00:00:00');
				INSERT INTO labels (id, name) VALUES (1, 'synthetic');
			`)
			require.NoError(err)
			_, err = Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
			require.NoError(err)
			// The deletion time predates the cache build, so the deletion check
			// does not force a full rebuild on its own.
			_, err = st.DB().ExecContext(t.Context(), `
				INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type,
					sent_at, deleted_from_source_at)
					VALUES (2, 1, 'message-2', 1, 'email', '2024-01-02 00:00:00', '2024-01-03 00:00:00');
				INSERT INTO message_labels (message_id, label_id) VALUES (1, 1);
			`)
			require.NoError(err)
			stale := NeedsBuild(c.DatabaseDSN(), c.AnalyticsDir())
			require.False(stale.HasNew, "a source-deleted message is not live")
			require.True(stale.HasRelatedRowDrift)

			_, err = BuildAuto(t.Context(), c.DatabaseDSN(), c.AnalyticsDir())
			require.NoError(err)
			assert.False(NeedsBuild(c.DatabaseDSN(), c.AnalyticsDir()).NeedsBuild)
			engine, err := OpenDaemonDuckDBEngine(t.Context(), c, st)
			require.NoError(err)
			t.Cleanup(func() { require.NoError(engine.Close()) })
			result, err := engine.QuerySQL(t.Context(), "SELECT id FROM messages ORDER BY id")
			require.NoError(err)
			require.Len(result.Rows, 2)
			assert.EqualValues(2, result.Rows[1][0])
		})
	}
}

func TestCSVIncrementalBuildExportsOnlyNewChildRows(t *testing.T) {
	t.Setenv("MSGVAULT_FORCE_CSV_SNAPSHOT", "1")
	for _, tt := range []struct {
		name   string
		repair bool
	}{
		{name: "append"},
		{name: "repair", repair: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			// Relationship temperatures decay by whole UTC days from each
			// build's watermark, so builds on either side of midnight differ.
			// One instant for every build keeps the comparison to the data.
			buildAt := time.Now()
			CacheExportNow = func() time.Time { return buildAt }
			t.Cleanup(func() { CacheExportNow = time.Now })
			tmp := t.TempDir()
			dbPath := filepath.Join(tmp, "msgvault.db")
			incDir, fullDir := filepath.Join(tmp, "analytics-inc"), filepath.Join(tmp, "analytics-full")
			st := testutil.NewSQLiteTestStoreAt(t, dbPath)
			sourceID, alice, bob, _ := cacheExportParityParticipants(t, st)
			require.NoError(st.SetParticipantIdentifier(bob, "email", "bob@example.com"))
			_, _, err := st.CreatePersonFromParticipant(bob)
			require.NoError(err)
			alias, err := st.EnsureParticipantByIdentifier("email", "bob-alias@example.com", "Bob")
			require.NoError(err)
			_, err = st.LinkParticipants(bob, alias)
			require.NoError(err)
			label, err := st.EnsureLabel(t.Context(), sourceID, "INBOX", "Inbox", "system")
			require.NoError(err)
			addMessage := func(i int) {
				messageType := "meeting_transcript"
				if i == 2 {
					messageType = "email"
				}
				_, id := addCacheExportParityMessage(t, st, sourceID, bob, alice, i, messageType)
				require.Equal(int64(i), id)
				_, err := st.ReconcileMessageLabels(t.Context(), id, []int64{label}, true)
				require.NoError(err)
				require.NoError(st.UpsertAttachment(t.Context(), id, "document.txt", "text/plain", "", fmt.Sprintf("hash-%d", i), 42))
			}
			addMessage(1)
			require.NoError(st.Close())
			_, err = Build(t.Context(), dbPath, incDir, true)
			require.NoError(err)

			st, err = store.Open(dbPath)
			require.NoError(err)
			addMessage(2)
			addMessage(3)
			_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET sent_at = NULL WHERE id = 2`)
			require.NoError(err)
			if tt.repair {
				require.NoError(st.ReplaceMessageRecipients(1, "to", []int64{bob}, []string{"Updated"}))
			}
			_, err = st.DB().ExecContext(t.Context(), `INSERT INTO sync_runs (source_id, started_at, completed_at, status, messages_processed, messages_added)
				VALUES (?, datetime('now'), datetime('now'), 'completed', 1, 1)`, sourceID)
			require.NoError(err)
			require.NoError(st.Close())

			expected := map[string][]string{
				"message_recipients": {"3", "3"},
				"message_labels":     {"3"},
				"attachments":        {"3"},
			}
			if tt.repair {
				expected["message_recipients"] = []string{"1", "1", "2", "2", "3", "3"}
			}
			hookCalled := false
			BuildCacheBeforeMessagesExportHook = func() error {
				hookCalled = true
				dirs, err := filepath.Glob(filepath.Join(tmp, cacheStagingPrefix(incDir)+"*", ".cache-tmp-*"))
				require.NoError(err)
				require.Len(dirs, 1)
				for dataset, want := range expected {
					f, err := os.Open(filepath.Join(dirs[0], dataset+".csv"))
					require.NoError(err)
					records, err := csv.NewReader(f).ReadAll()
					require.NoError(f.Close())
					require.NoError(err)
					require.NotEmpty(records)
					column := -1
					for i, name := range records[0] {
						if name == "message_id" {
							column = i
						}
					}
					require.GreaterOrEqual(column, 0, dataset)
					var ids []string
					for _, row := range records[1:] {
						ids = append(ids, row[column])
					}
					assert.ElementsMatch(want, ids, dataset)
				}
				return nil
			}
			t.Cleanup(func() { BuildCacheBeforeMessagesExportHook = nil })
			built, err := Build(t.Context(), dbPath, incDir, false)
			BuildCacheBeforeMessagesExportHook = nil
			require.NoError(err)
			assert.True(hookCalled)
			assert.Equal(int64(1), built.StagedCount)
			duck, err := sql.Open("duckdb", "")
			require.NoError(err)
			t.Cleanup(func() { require.NoError(duck.Close()) })
			rows, err := duck.QueryContext(t.Context(), `SELECT message_id, group_id FROM read_parquet(?)`, filepath.Join(incDir, "meeting_groups", "*.parquet"))
			require.NoError(err)
			defer func() { require.NoError(rows.Close()) }()
			actualGroups := make(map[int64]int64)
			for rows.Next() {
				var messageID, groupID int64
				require.NoError(rows.Scan(&messageID, &groupID))
				actualGroups[messageID] = groupID
			}
			require.NoError(rows.Err())
			assert.Equal(map[int64]int64{1: 1, 3: 3}, actualGroups)
			_, err = Build(t.Context(), dbPath, fullDir, true)
			require.NoError(err)
			assertCacheExportParity(t, tmp, incDir, fullDir, cachepub.RequiredParquetDirs)
		})
	}
}

func TestCacheCatchUpRepairsInsertedMessageWithinBoundary(t *testing.T) {
	c, st := cachetest.OpenAnalyticsStore(t)
	_, err := st.DB().ExecContext(t.Context(), `
		INSERT INTO sources (id, source_type, identifier) VALUES (1, 'gmail', 'owner@example.com');
		INSERT INTO conversations (id, source_id, source_conversation_id, conversation_type) VALUES (1, 1, 'thread', 'email_thread');
		INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, sent_at) VALUES (2, 1, 'm2', 1, 'email', '2024-01-02');
	`)
	require.NoError(t, err)
	_, err = Build(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO messages (id, source_id, source_message_id, conversation_id, message_type, sent_at) VALUES (1, 1, 'm1', 1, 'email', '2024-01-01')`)
	require.NoError(t, err)
	assert.True(t, NeedsBuild(c.DatabaseDSN(), c.AnalyticsDir()).FullRebuild)
	built, err := BuildAuto(t.Context(), c.DatabaseDSN(), c.AnalyticsDir())
	require.NoError(t, err)
	assert.EqualValues(t, 2, built.StagedCount)
	assert.False(t, NeedsBuild(c.DatabaseDSN(), c.AnalyticsDir()).NeedsBuild)
}
