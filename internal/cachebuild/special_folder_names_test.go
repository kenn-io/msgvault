package cachebuild

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/cachetest"
)

func TestSpecialFolderNamesBuildAndQuery(t *testing.T) {
	folders := []string{
		"O'Brien archive",
		"archive [2024]",
		"archive=2024",
		"id=2024",
		"=2024",
		"O'Brien [2024] a=1",
	}
	if runtime.GOOS != "windows" {
		folders = append(folders, "mail? alice", filepath.Join("**", "**", "archive [2]"))
	}

	for _, mode := range []struct {
		name     string
		forceCSV bool
	}{
		{name: "sqlite_scanner", forceCSV: false},
		{name: "csv_fallback", forceCSV: true},
	} {
		t.Run(mode.name, func(t *testing.T) {
			for _, folder := range folders {
				t.Run(folder, func(t *testing.T) {
					cachetest.SetPairedCacheSnapshotMode(t, mode.forceCSV)
					baseDir := t.TempDir()
					root := filepath.Join(baseDir, folder)
					// Keep the SQLite DB outside ?-containing folders so this
					// Parquet path test does not depend on SQLite URI encoding.
					dbPath := filepath.Join(root, "msgvault.db")
					if strings.Contains(folder, "?") {
						dbPath = filepath.Join(baseDir, "msgvault.db")
					}
					require.NoError(t, os.MkdirAll(root, 0o755))
					analyticsDir := filepath.Join(root, "analytics")

					st, err := store.OpenForTest(t.Context(), dbPath)
					require.NoError(t, err)
					t.Cleanup(func() { _ = st.Close() })
					require.NoError(t, st.InitSchema())

					src, err := st.GetOrCreateSource("gmail", "owner@example.com")
					require.NoError(t, err)
					conv, err := st.EnsureConversation(t.Context(), src.ID, "conv-1", "Hello")
					require.NoError(t, err)
					sender, err := st.EnsureParticipant("alice@example.com", "Alice", "example.com")
					require.NoError(t, err)
					for i := 1; i <= 5; i++ {
						msg := &store.Message{
							SourceID:        src.ID,
							ConversationID:  conv,
							SourceMessageID: fmt.Sprintf("msg-%d", i),
							MessageType:     store.MessageTypeEmail,
							Subject:         sql.NullString{String: fmt.Sprintf("Hello %d", i), Valid: true},
							Snippet:         sql.NullString{String: "Hi there", Valid: true},
							SentAt:          sql.NullTime{Time: time.Date(2024, 6, 15, 12, i, 0, 0, time.UTC), Valid: true},
							SizeEstimate:    100,
						}
						_, err = st.PersistMessage(&store.MessagePersistData{
							Message: msg,
							Recipients: []store.RecipientSet{
								{Type: "from", ParticipantIDs: []int64{sender}, EmailAddresses: []string{"alice@example.com"}},
							},
						})
						require.NoError(t, err)
					}

					res, err := Build(t.Context(), dbPath, analyticsDir, true)
					require.NoError(t, err, "Build failed for %q", folder)
					require.False(t, res.Skipped)

					// Verify incremental append succeeds (catches hive column mismatch on archive=2024).
					extraMsg := &store.Message{
						SourceID:        src.ID,
						ConversationID:  conv,
						SourceMessageID: "msg-6",
						MessageType:     store.MessageTypeEmail,
						Subject:         sql.NullString{String: "Follow-up", Valid: true},
						Snippet:         sql.NullString{String: "More", Valid: true},
						SentAt:          sql.NullTime{Time: time.Date(2024, 6, 16, 12, 0, 0, 0, time.UTC), Valid: true},
						SizeEstimate:    100,
					}
					_, err = st.PersistMessage(&store.MessagePersistData{
						Message: extraMsg,
						Recipients: []store.RecipientSet{
							{Type: "from", ParticipantIDs: []int64{sender}, EmailAddresses: []string{"alice@example.com"}},
						},
					})
					require.NoError(t, err)
					incRes, err := Build(t.Context(), dbPath, analyticsDir, false)
					require.NoError(t, err, "Incremental Build failed for %q", folder)
					require.False(t, incRes.Skipped)

					// For bracketed directories, verify a non-append rebuild reuses unchanged parquet shards
					// instead of falling back to a full rewrite due to an unescaped glob.
					if strings.Contains(folder, "[") {
						olderMsg := &store.Message{
							SourceID:        src.ID,
							ConversationID:  conv,
							SourceMessageID: "msg-2023",
							MessageType:     store.MessageTypeEmail,
							Subject:         sql.NullString{String: "Earlier year", Valid: true},
							Snippet:         sql.NullString{String: "Earlier", Valid: true},
							SentAt:          sql.NullTime{Time: time.Date(2023, 5, 1, 12, 0, 0, 0, time.UTC), Valid: true},
							SizeEstimate:    100,
						}
						_, err = st.PersistMessage(&store.MessagePersistData{
							Message: olderMsg,
							Recipients: []store.RecipientSet{
								{Type: "from", ParticipantIDs: []int64{sender}, EmailAddresses: []string{"alice@example.com"}},
							},
						})
						require.NoError(t, err)
						_, err = Build(t.Context(), dbPath, analyticsDir, true)
						require.NoError(t, err)

						beforeFiles := cacheParquetFiles(t, analyticsDir)
						const year2023Rel = "messages/year=2023/data_0.parquet"
						require.Contains(t, beforeFiles, year2023Rel)

						// Mutate a 2024 message subject to force a reuse-capable rebuild.
						_, err = st.DB().ExecContext(t.Context(), "UPDATE messages SET subject = 'Edited' WHERE source_message_id = 'msg-1'")
						require.NoError(t, err)
						_, err = BuildScheduled(t.Context(), dbPath, analyticsDir, 0, time.Now)
						require.NoError(t, err, "Reuse scheduled Build failed for %q", folder)
						afterFiles := cacheParquetFiles(t, analyticsDir)
						require.Contains(t, afterFiles, year2023Rel)
						assert.True(t, os.SameFile(beforeFiles[year2023Rel], afterFiles[year2023Rel]), "unchanged 2023 partition must reuse committed parquet file via hard link")
					}

					aEng, err := analytics.Open(t.Context(), analyticsDir, dbPath, st.DB())
					require.NoError(t, err, "analytics.Open failed for %q", folder)
					t.Cleanup(func() { _ = aEng.Close() })

					// Verify messages view preserves all distinct message IDs even under id=2024.
					wantIDs := 6
					if strings.Contains(folder, "[") {
						wantIDs = 7
					}
					var distinctIDs int
					require.NoError(t, aEng.DB().QueryRowContext(t.Context(), "SELECT COUNT(DISTINCT id) FROM messages").Scan(&distinctIDs))
					assert.Equal(t, wantIDs, distinctIDs, "ancestor key=value folder must not shadow message id column")

					senders, err := aEng.Aggregate(t.Context(), query.ViewSenders, query.AggregateOptions{Limit: 10})
					require.NoError(t, err, "Aggregate ViewSenders failed for %q", folder)
					assert.NotEmpty(t, senders)

					domains, err := aEng.Aggregate(t.Context(), query.ViewDomains, query.AggregateOptions{Limit: 10})
					require.NoError(t, err, "Aggregate ViewDomains failed for %q", folder)
					assert.NotEmpty(t, domains)

					// Verify analytics participant queries handle apostrophes and special folder names.
					canonID, err := aEng.ResolveCanonicalParticipant(t.Context(), sender)
					require.NoError(t, err, "ResolveCanonicalParticipant failed for %q", folder)
					assert.Equal(t, sender, canonID)

					groups, err := aEng.ExploreGroups(t.Context(), query.ExploreGroupRequest{
						Dimension: "participant",
						Page:      query.PageSpec{Limit: 10},
					})
					require.NoError(t, err, "ExploreGroups(participant) failed for %q", folder)
					assert.NotEmpty(t, groups.Rows)

					// Verify restricted archive SQL engine works for bracketed and question-mark folders.
					restricted, err := query.NewArchiveDuckDBEngine(t.Context(), analyticsDir)
					require.NoError(t, err, "NewArchiveDuckDBEngine failed for %q", folder)
					t.Cleanup(func() { _ = restricted.Close() })
					var restrictedCount int
					require.NoError(t, restricted.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&restrictedCount))
					assert.Equal(t, wantIDs, restrictedCount)
				})
			}
		})
	}
}
