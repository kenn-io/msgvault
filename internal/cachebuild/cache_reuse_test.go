package cachebuild

import (
	"database/sql"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/calsync"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/cachetest"
)

func TestBuildAutoAppendsEmailContributionsThenDeletes(t *testing.T) {
	c, st := cachetest.SingleMessageStore(t)
	path, dir := c.DatabaseDSN(), c.AnalyticsDir()
	_, err := st.DB().ExecContext(t.Context(), `
		INSERT INTO participants(id, email_address, domain) VALUES (1, 'sender@example.org', 'example.org');
		UPDATE messages SET sender_id = 1 WHERE id = 1`)
	require.NoError(t, err)
	_, err = Build(t.Context(), path, dir, true)
	require.NoError(t, err)
	logical := filepath.Join(dir, identityindex.DatasetLogicalContributions)
	original := cacheParquetFiles(t, logical)
	require.Len(t, original, 1)
	for id := 2; id <= 3; id++ {
		_, err = st.DB().ExecContext(t.Context(), `
			INSERT INTO messages(id, source_id, source_message_id, conversation_id, message_type, sent_at, sender_id)
			VALUES (?, 1, ?, 1, 'email', '2024-01-02 00:00:00', 1)`, id, "message-"+strconv.Itoa(id))
		require.NoError(t, err)
		_, err = BuildAuto(t.Context(), path, dir)
		require.NoError(t, err)
		current := cacheParquetFiles(t, logical)
		require.Len(t, current, id)
		require.Contains(t, current, "data.parquet")
		assert.True(t, os.SameFile(original["data.parquet"], current["data.parquet"]))
	}
	require.NoError(t, st.MarkMessageDeletedContext(t.Context(), 1, "message-2"))
	_, err = BuildAuto(t.Context(), path, dir)
	require.NoError(t, err)
	checkCacheAgainstFull(t, path, dir)
}

func TestScheduledCalendarRefreshReusesUnchangedPartitions(t *testing.T) {
	for _, tc := range []struct{ name, csv string }{{"scanner", ""}, {"csv", "1"}} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			cachetest.SetPairedCacheSnapshotMode(t, tc.csv != "")
			root := t.TempDir()
			dbPath, dir := filepath.Join(root, "archive.db"), filepath.Join(root, "analytics")
			st := testutil.NewSQLiteTestStoreAt(t, dbPath)
			api := gcal.NewMockAPI()
			api.Calendars = []gcal.Calendar{{ID: "primary", AccessRole: "owner"}}
			start := time.Date(2022, 3, 8, 11, 0, 0, 0, time.UTC)
			e := gcal.Event{ID: "event", Status: gcal.StatusConfirmed, Summary: "Planning",
				Organizer: gcal.Person{Email: "owner@example.com", DisplayName: "Owner"},
				Attendees: []gcal.Attendee{{Email: "guest@example.org", DisplayName: "Guest"}},
				Start:     gcal.EventDateTime{DateTime: start}, End: gcal.EventDateTime{DateTime: start.Add(time.Hour)}}
			// Give each edit its own year. A rewrite caused by a summary
			// change must not hide a missed organizer or attendee change.
			event := func(id string, year int) gcal.Event {
				ev := e
				ev.ID = id
				ev.Start.DateTime = start.AddDate(year-start.Year(), 0, 0)
				ev.End.DateTime = ev.Start.DateTime.Add(time.Hour)
				return ev
			}
			other := event("earlier", 2021)
			organizer := event("organizer", 2023)
			moved := event("time", 2024)
			attendees := event("attendees", 2025)
			crossYear := event("cross-year", 2026)
			cancelled := event("cancelled", 2027)
			api.FullEvents["primary"] = [][]gcal.Event{{e, other, organizer, moved, attendees, crossYear, cancelled}}
			api.FullSyncToken["primary"] = "0"
			syncer := calsync.New(api, st, calsync.Options{AccountEmail: "owner@example.com"})
			_, err := syncer.Full(t.Context())
			require.NoError(err)
			_, err = Build(t.Context(), dbPath, dir, true)
			require.NoError(err)
			original := cacheParquetFiles(t, dir)
			step := 0
			refresh := func(events ...gcal.Event) *Result {
				t.Helper()
				token := strconv.Itoa(step)
				step++
				api.IncEvents[token] = [][]gcal.Event{events}
				api.IncNextToken[token] = strconv.Itoa(step)
				r, err := syncer.Incremental(t.Context())
				require.NoError(err)
				require.Equal(1, r.CalendarsSynced)
				result, err := BuildScheduled(t.Context(), dbPath, dir, 0, time.Now)
				require.NoError(err)
				assert.False(NeedsBuild(dbPath, dir).NeedsBuild)
				current := cacheParquetFiles(t, dir)
				for _, path := range []string{"messages/year=2021/data_0.parquet", "relationship_activity/occurred_year=2021/data_0.parquet"} {
					require.Contains(original, path)
					require.Contains(current, path)
					assert.True(os.SameFile(original[path], current[path]), "unrelated partition %s rewritten at step %d", path, step)
				}
				return result
			}
			assert.True(refresh(e).Skipped)
			for name, old := range original {
				// Relationship scores must reflect the new evaluation time.
				if filepath.Dir(name) == identityindex.DatasetPeople {
					continue
				}
				updated, err := os.Stat(filepath.Join(dir, name))
				require.NoError(err)
				assert.True(os.SameFile(old, updated), "identical redelivery wrote %s", name)
			}
			// An ordinary append leaves multiple committed shards in one year.
			appendEvent := other
			appendEvent.ID = "same-year"
			assert.Equal(int64(1), refresh(appendEvent).StagedCount)
			shards, err := filepath.Glob(filepath.Join(dir, "messages", "year=2021", "*.parquet"))
			require.NoError(err)
			require.Len(shards, 2)
			appended := cacheParquetFiles(t, dir)
			e.Summary = "Rescheduled"
			organizer.Organizer = gcal.Person{}
			moved.Start.DateTime = moved.Start.DateTime.Add(time.Hour)
			moved.End.DateTime = moved.Start.DateTime.Add(time.Hour)
			attendees.Attendees = nil
			crossYear = event(crossYear.ID, 2028)
			cancelled.Status = gcal.StatusCancelled
			added := event("added", 2029)
			refresh(e, organizer, moved, attendees, crossYear, cancelled, added)
			checkCacheAgainstFull(t, dbPath, dir)
			for _, path := range shards {
				info, err := os.Stat(path)
				require.NoError(err)
				assert.True(os.SameFile(appended["messages/year=2021/"+filepath.Base(path)], info))
			}
			added.Status = gcal.StatusCancelled
			assert.False(refresh(added).Skipped)
			// A write-through edit has no completed sync to invalidate the cache.
			cancelled.Status = gcal.StatusConfirmed
			cancelled.Description = "Updated details"
			_, err = syncer.PersistEvent(t.Context(), api.Calendars[0], cancelled)
			require.NoError(err)
			require.True(NeedsBuild(dbPath, dir).NeedsBuild)
			_, err = BuildAuto(t.Context(), dbPath, dir)
			require.NoError(err)
			checkCacheAgainstFull(t, dbPath, dir)
			_, err = Build(t.Context(), dbPath, dir, true)
			require.NoError(err)
			path := "messages/year=2021/data_0.parquet"
			assert.False(os.SameFile(original[path], cacheParquetFiles(t, dir)[path]), "explicit rebuild must recreate files")
		})
	}
}

func cacheParquetFiles(tb testing.TB, dir string) map[string]os.FileInfo {
	tb.Helper()
	files := map[string]os.FileInfo{}
	require.NoError(tb, filepath.Walk(dir, func(path string, _ os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if filepath.Ext(path) == ".parquet" {
			rel, err := filepath.Rel(dir, path)
			if err != nil {
				return err
			}
			// Windows can defer looking up the file ID until SameFile.
			// Capture it by handle before publication can replace this path.
			f, err := os.Open(path)
			if err != nil {
				return err
			}
			info, statErr := f.Stat()
			if err := errors.Join(statErr, f.Close()); err != nil {
				return err
			}
			files[filepath.ToSlash(rel)] = info
		}
		return nil
	}))
	return files
}

func checkCacheAgainstFull(t *testing.T, dbPath, dir string) string {
	t.Helper()
	fresh := filepath.Join(t.TempDir(), "fresh")
	got, err := cachepub.ReadCacheSyncState(dir)
	require.NoError(t, err)
	// Compare every column, including time-dependent scores, at one cutoff.
	now := CacheExportNow
	CacheExportNow = func() time.Time { return got.LastSyncAt }
	defer func() { CacheExportNow = now }()
	_, err = Build(t.Context(), dbPath, fresh, true)
	require.NoError(t, err)
	assertSameCacheDatasets(t, dir, fresh)
	return fresh
}

func assertSameCacheDatasets(t *testing.T, dir, fresh string) {
	t.Helper()
	got, err := cachepub.ReadCacheSyncState(dir)
	require.NoError(t, err)
	want, err := cachepub.ReadCacheSyncState(fresh)
	require.NoError(t, err)
	assert.Equal(t, want.Stats, got.Stats)
	db, err := sql.Open("duckdb", "?threads=1&async_threads=1")
	require.NoError(t, err)
	defer func() { require.NoError(t, db.Close()) }()
	for _, ds := range cachepub.RequiredParquetDirs {
		selectRows := func(root string) string {
			return "SELECT * FROM read_parquet('" + quoteCacheSQL(filepath.Join(root, ds, "**", "*.parquet")) + "',union_by_name=true)"
		}
		actual, expected := selectRows(dir), selectRows(fresh)
		var diff int64
		err = db.QueryRowContext(t.Context(), "SELECT count(*) FROM (("+actual+" EXCEPT ALL "+expected+") UNION ALL ("+expected+" EXCEPT ALL "+actual+"))").Scan(&diff)
		require.NoError(t, err, ds)
		assert.Zero(t, diff, ds)
	}
}

func TestCacheReuseInterruptionAndRetry(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	c, st := cachetest.OpenAnalyticsStore(t)
	path, dir := c.DatabaseDSN(), c.AnalyticsDir()
	_, err := st.DB().ExecContext(t.Context(), `
 INSERT INTO sources (id,source_type,identifier) VALUES (1,'gmail','owner@example.com');
 INSERT INTO conversations (id,source_id,source_conversation_id,conversation_type) VALUES (1,1,'thread','email_thread');
 INSERT INTO messages (id,source_id,source_message_id,conversation_id,message_type,sent_at,subject)
 VALUES (1,1,'one',1,'email','2020-02-01 00:00:00','First'),
 (2,1,'two',1,'email','2022-02-01 00:00:00','Second');`)
	require.NoError(err)
	_, err = Build(t.Context(), path, dir, true)
	require.NoError(err)
	before, err := cachepub.ReadCacheSyncState(dir)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET subject='Updated',hidden_text_present=1 WHERE id=2`)
	require.NoError(err)
	require.True(NeedsBuild(path, dir).FullRebuild)
	interrupted := errors.New("stop before publication")
	buildCacheBeforePublicationMovesHook = func() error { return interrupted }
	t.Cleanup(func() { buildCacheBeforePublicationMovesHook = nil; cachePublicationAfterMoveHook = nil })
	_, err = BuildAuto(t.Context(), path, dir)
	require.ErrorIs(err, interrupted)
	buildCacheBeforePublicationMovesHook = nil
	after, err := cachepub.ReadCacheSyncState(dir)
	require.NoError(err)
	assert.Equal(before, after)
	assert.Empty(cacheStagingPaths(t, dir))
	ready, err := cachepub.InspectCacheReadiness(dir)
	require.NoError(err)
	require.Equal(cachepub.CacheReady, ready)
	assert.True(NeedsBuild(path, dir).NeedsBuild, "failed publication must retain pending edits")
	cachePublicationAfterMoveHook = func(dataset string) error {
		if dataset == TableMessages {
			return interrupted
		}
		return nil
	}
	_, err = BuildAuto(t.Context(), path, dir)
	require.ErrorIs(err, interrupted)
	cachePublicationAfterMoveHook = nil
	ready, err = cachepub.InspectCacheReadiness(dir)
	require.NoError(err)
	assert.NotEqual(cachepub.CacheReady, ready)
	_, err = BuildAuto(t.Context(), path, dir)
	require.NoError(err)
	assert.False(NeedsBuild(path, dir).NeedsBuild)
	checkCacheAgainstFull(t, path, dir)
}

func TestCacheReuseChecksEnvelopeAndRecoversMissingShard(t *testing.T) {
	for _, tc := range []struct{ name, csv string }{{"scanner", ""}, {"csv", "1"}} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			cachetest.SetPairedCacheSnapshotMode(t, tc.csv != "")
			root := cachetest.SetupSQLite(t)
			path, dir := filepath.Join(root, "test.db"), filepath.Join(root, "cache")
			db, err := sql.Open("sqlite3", path)
			require.NoError(err)
			defer func() { require.NoError(db.Close()) }()
			_, err = db.ExecContext(t.Context(), `
				CREATE TABLE sync_runs(id INTEGER PRIMARY KEY, source_id INTEGER, started_at DATETIME, completed_at DATETIME,
					status TEXT, sync_type TEXT, messages_added INTEGER, messages_updated INTEGER);
				INSERT INTO sync_runs VALUES (1,1,datetime('now'),datetime('now'),'completed','incremental',5,0);
				UPDATE messages SET sender_id = 1 WHERE id IN (2,3);
				INSERT INTO account_identities(source_id, address) VALUES (1,'alice@example.com');`)
			require.NoError(err)
			_, err = Build(t.Context(), path, dir, true)
			require.NoError(err)
			original := cacheParquetFiles(t, dir)
			// A confirmed envelope alias must match independently of the current
			// sender. Invalid but present addresses must still block fallback.
			_, err = db.ExecContext(t.Context(), `
				INSERT INTO account_identities(source_id, address) VALUES (1,'ALICE-ENVELOPE@example.com');
				UPDATE message_recipients SET email_address=CAST(x'ff' AS TEXT) WHERE message_id=2 AND recipient_type='from';
				UPDATE sync_runs SET messages_updated=2;`)
			require.NoError(err)
			_, err = BuildAuto(t.Context(), path, dir)
			require.NoError(err)
			labels := "labels/data.parquet"
			current := cacheParquetFiles(t, dir)
			require.Contains(current, labels)
			assert.True(os.SameFile(original[labels], current[labels]))
			fresh := checkCacheAgainstFull(t, path, dir)

			// Only the sync counter changes below. Keep the same scoring
			// cutoff so the full export also checks the recovered generation.
			state, err := cachepub.ReadCacheSyncState(fresh)
			require.NoError(err)
			now := CacheExportNow
			CacheExportNow = func() time.Time { return state.LastSyncAt }
			t.Cleanup(func() { CacheExportNow = now })

			// Lose a shard after readiness validation. A fresh source-only retry
			// must replace the entire generation, including earlier staged links.
			_, err = db.ExecContext(t.Context(), "UPDATE sync_runs SET messages_updated=3")
			require.NoError(err)
			attempts := 0
			BuildCacheBeforeMessagesExportHook = func() error {
				attempts++
				if attempts == 1 {
					return os.Rename(filepath.Join(dir, "messages", "year=2024", "data_0.parquet"), filepath.Join(root, "lost.parquet"))
				}
				return nil
			}
			t.Cleanup(func() { BuildCacheBeforeMessagesExportHook = nil })
			_, err = BuildAuto(t.Context(), path, dir)
			BuildCacheBeforeMessagesExportHook = nil
			require.NoError(err)
			require.Equal(2, attempts)
			assert.False(os.SameFile(current[labels], cacheParquetFiles(t, dir)[labels]))
			assert.Empty(cacheStagingPaths(t, dir))
			assertSameCacheDatasets(t, dir, fresh)
		})
	}
}

func TestCacheReusePolicyReconciliationLeavesPublishedFilesIntact(t *testing.T) {
	c, st := cachetest.PolicyFixture(t)
	path, dir := c.DatabaseDSN(), c.AnalyticsDir()
	_, err := Build(t.Context(), path, dir, true)
	require.NoError(t, err)
	before := snapshotCacheParquet(t, dir)
	// The snapshot still matches. Change visibility once its files have been
	// linked, then interrupt after the staged policy correction.
	require.NoError(t, st.AdvanceDerivedDataRevisionContext(t.Context()))
	require.True(t, NeedsBuild(path, dir).FullRebuild)
	interrupted := errors.New("stop after policy reconciliation")
	attempts := 0
	buildCacheBeforePublicationMovesHook = func() error {
		attempts++
		if attempts == 1 {
			staging := cacheStagingPaths(t, dir)
			require.Len(t, staging, 1)
			file := "messages/year=2024/data_0.parquet"
			original, staged := cacheParquetFiles(t, dir), cacheParquetFiles(t, staging[0])
			require.Contains(t, staged, file)
			require.True(t, os.SameFile(original[file], staged[file]))
			return st.SetConversationPolicyOverride(t.Context(), 1, "full-room", conversationpolicy.Cold)
		}
		return interrupted
	}
	t.Cleanup(func() { buildCacheBeforePublicationMovesHook = nil })
	_, err = BuildAuto(t.Context(), path, dir)
	buildCacheBeforePublicationMovesHook = nil
	require.ErrorIs(t, err, interrupted)
	require.Equal(t, 2, attempts)
	assert.Equal(t, before, snapshotCacheParquet(t, dir))
	require.True(t, NeedsBuild(path, dir).NeedsBuild)
	_, err = BuildAuto(t.Context(), path, dir)
	require.NoError(t, err)
	checkCacheAgainstFull(t, path, dir)
}
