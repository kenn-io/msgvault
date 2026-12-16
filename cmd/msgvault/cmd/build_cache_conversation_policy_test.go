package cmd

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
)

func policyCacheFixture(t *testing.T) (*config.Config, *store.Store) {
	t.Helper()
	c, s := openTestDaemonAnalyticsStore(t)
	_, err := s.DB().ExecContext(t.Context(), `
 INSERT INTO sources(id,source_type,identifier) VALUES(1,'beeper','policy@example.com');
 INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type) VALUES(1,1,'full-room','group_chat'),(2,1,'cold-room','group_chat');
 INSERT INTO participants(id,email_address,display_name) VALUES(1,'full@example.com','Full Sender'),(2,'cold@example.com','Cold Sender');
 INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,sent_at,sender_id,subject,snippet,has_attachments,attachment_count,size_estimate) VALUES(1,1,'m1',1,'beeper','2024-01-01 00:00:00',1,'needle full','retained full',1,1,10),(2,1,'m2',2,'beeper','2024-01-02 00:00:00',2,'needle cold','retained cold',1,1,20);
 INSERT INTO message_recipients(message_id,participant_id,recipient_type) VALUES(1,1,'from'),(2,2,'from');
 INSERT INTO attachments(id,message_id,filename,mime_type,size,storage_path) VALUES(1,1,'full.txt','text/plain',3,'full.txt'),(2,2,'cold.txt','text/plain',7,'cold.txt');
 `)
	require.NoError(t, err)
	require.NoError(t, s.SetConversationPolicyOverride(t.Context(), 1, "full-room", conversationpolicy.Full))
	require.NoError(t, s.SetConversationPolicyOverride(t.Context(), 1, "cold-room", conversationpolicy.Cold))
	return c, s
}

func TestBuildCacheAttachmentChangeRefreshesExploreGroupTotals(t *testing.T) {
	c, s := policyCacheFixture(t)
	_, err := s.DB().ExecContext(t.Context(), `UPDATE participants SET domain = 'example.com';
		UPDATE message_recipients SET email_address = 'full@example.com' WHERE message_id = 1`)
	require.NoError(t, err)
	_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(t, err)
	_, err = s.DB().ExecContext(t.Context(), `UPDATE attachments SET size = 30 WHERE id = 1`)
	require.NoError(t, err)
	_, err = buildCacheScheduled(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), 0, time.Now)
	require.NoError(t, err)
	e, err := query.NewDuckDBEngine(t.Context(), c.AnalyticsDir(), "", nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, e.Close()) })
	for _, dimension := range []string{"participant", "domain"} {
		totals := checkExploreGroupTotals(t, e, dimension)
		require.Len(t, totals.Rows, 1, "%s", dimension)
		assert.EqualValues(t, 30, totals.Rows[0].EstimatedBytes)
	}
}

func checkExploreGroupTotals(t *testing.T, e *query.DuckDBEngine, dimension string) *query.ExploreGroupResponse {
	t.Helper()
	request := query.ExploreGroupRequest{Dimension: dimension}
	cached, err := e.ExploreGroups(t.Context(), request)
	require.NoError(t, err)
	// A date filter before the fixture messages bypasses precomputed totals.
	before := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	request.Explore.Context.After = &before
	recomputed, err := e.ExploreGroups(t.Context(), request)
	require.NoError(t, err)
	assert.Equal(t, recomputed, cached, dimension)
	return cached
}

func TestBuildCacheExportsColdLexicalButNotRelationships(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	c, s := policyCacheFixture(t)
	_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)
	state, err := query.ReadCacheSyncState(c.AnalyticsDir())
	requirements.NoError(err)
	revision, err := s.ConversationPolicyRevision(t.Context())
	requirements.NoError(err)
	assertions.Equal(revision, state.ConversationPolicyRevision)
	assertions.Equal(int64(1), state.Stats.TotalMessages)
	e, err := query.NewDuckDBEngine(t.Context(), c.AnalyticsDir(), "", nil)
	requirements.NoError(err)
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	for _, view := range []string{"messages", "v_messages", "analytical_entries"} {
		result, err := e.QuerySQL(t.Context(), "SELECT COUNT(*) FROM "+view)
		requirements.NoError(err)
		assertions.EqualValues(1, result.Rows[0][0], view)
	}
	explored, err := e.Explore(t.Context(), query.ExploreRequest{})
	requirements.NoError(err)
	assertions.Equal(int64(1), explored.TotalCount)
	files, err := e.SearchFiles(t.Context(), query.FileSearchRequest{})
	requirements.NoError(err)
	assertions.Equal(int64(1), files.TotalCount)
	stats, err := e.GetTotalStats(t.Context(), query.StatsOptions{SearchScope: true})
	requirements.NoError(err)
	assertions.Equal(int64(1), stats.MessageCount)
	textStats, err := e.GetTextStats(t.Context(), query.TextStatsOptions{})
	requirements.NoError(err)
	assertions.Equal(int64(1), textStats.MessageCount)
	for _, name := range []string{"relationship_activity", "relationship_people", "relationship_daily", "relationship_logical_contributions", "relationship_temperature_contributions"} {
		result, err := e.QuerySQL(t.Context(), "SELECT COUNT(*) FROM read_parquet('"+strings.ReplaceAll(filepath.ToSlash(filepath.Join(c.AnalyticsDir(), name, "**", "*.parquet")), "'", "''")+"') WHERE canonical_id=2")
		requirements.NoError(err)
		assertions.EqualValues(0, result.Rows[0][0], name)
	}
	result, err := e.QuerySQL(t.Context(), "SELECT COUNT(*) FROM read_parquet('"+strings.ReplaceAll(filepath.ToSlash(filepath.Join(c.AnalyticsDir(), "explore_group_totals", "**", "*.parquet")), "'", "''")+"') WHERE dimension = 'participant' AND group_value = '2'")
	requirements.NoError(err)
	assertions.EqualValues(0, result.Rows[0][0])
	rows, err := e.SearchFast(t.Context(), search.Parse("needle"), query.MessageFilter{}, 10, 0)
	requirements.NoError(err)
	assertions.Len(rows, 1)
	rows, err = e.SearchFast(t.Context(), search.Parse("needle include:cold"), query.MessageFilter{}, 10, 0)
	requirements.NoError(err)
	assertions.Len(rows, 2)
	page, err := e.SearchFastWithStats(t.Context(), search.Parse("needle include:cold"), "needle include:cold", query.MessageFilter{}, query.ViewSenders, 10, 0)
	requirements.NoError(err)
	assertions.Equal(int64(2), page.TotalCount)
	assertions.Len(page.Messages, 2)
	defaultPage, err := e.SearchFastWithStats(t.Context(), search.Parse("needle"), "needle", query.MessageFilter{}, query.ViewSenders, 10, 0)
	requirements.NoError(err)
	assertions.Equal(int64(1), defaultPage.TotalCount)
	detail, err := e.ListConversationMessages(t.Context(), 2, query.TextFilter{})
	requirements.NoError(err)
	assertions.Len(detail, 1)
	physical, err := e.QuerySQL(t.Context(), "SELECT conversation_tier,COUNT(*) FROM read_parquet('"+strings.ReplaceAll(filepath.ToSlash(filepath.Join(c.AnalyticsDir(), "messages", "**", "*.parquet")), "'", "''")+"') GROUP BY conversation_tier ORDER BY conversation_tier")
	requirements.NoError(err)
	requirements.Len(physical.Rows, 2)
	assertions.Equal("cold", physical.Rows[0][0])
	assertions.EqualValues(1, physical.Rows[0][1])
	assertions.Equal("full", physical.Rows[1][0])
	for _, dataset := range []string{"message_recipients", "attachments"} {
		physical, err := e.QuerySQL(t.Context(), "SELECT COUNT(*) FROM read_parquet('"+strings.ReplaceAll(filepath.ToSlash(filepath.Join(c.AnalyticsDir(), dataset, "*.parquet")), "'", "''")+"') WHERE message_id=2")
		requirements.NoError(err)
		assertions.EqualValues(1, physical.Rows[0][0], "Cold archival children: "+dataset)
	}

	jobs := newCacheBuildJobs(t.Context(), nil, func(context.Context, buildCacheMode) error { return nil })
	result, _, err = runDaemonSQLQueryWithJobs(t.Context(), c, s, e, "SELECT COUNT(*) FROM messages", daemonSQLQueryOptions{archiveOnly: true}, jobs)
	requirements.NoError(err)
	requirements.NotNil(result)
	assertions.EqualValues(1, result.Rows[0][0])
}

func TestBuildCacheFullRebuildReconcilesPolicyChange(t *testing.T) {
	pinnedNow := time.Date(2024, 2, 1, 12, 0, 0, 0, time.UTC)
	cases := []struct {
		name           string
		phase          string
		targetRoom     string
		targetTier     conversationpolicy.Tier
		forceCSV       bool
		wantFullMsgs   int64
		wantFullSender string
		wantColdSender string
	}{
		{
			name:           "demote-during-snapshot",
			phase:          "snapshot",
			targetRoom:     "full-room",
			targetTier:     conversationpolicy.Cold,
			wantFullMsgs:   1, // 2023 email remains full; 2024 full-room demoted
			wantFullSender: "",
			wantColdSender: "",
		},
		{
			name:           "demote-before-moves",
			phase:          "before-moves",
			targetRoom:     "full-room",
			targetTier:     conversationpolicy.Cold,
			wantFullMsgs:   1,
			wantFullSender: "",
			wantColdSender: "",
		},
		{
			name:           "promote-cold-to-full",
			phase:          "snapshot",
			targetRoom:     "cold-room",
			targetTier:     conversationpolicy.Full,
			wantFullMsgs:   3, // 2023 email + both 2024 rooms
			wantFullSender: "Full Sender",
			wantColdSender: "Cold Sender",
		},
		{
			name:           "csv-fallback-demote",
			phase:          "snapshot",
			targetRoom:     "full-room",
			targetTier:     conversationpolicy.Cold,
			forceCSV:       true,
			wantFullMsgs:   1,
			wantFullSender: "",
			wantColdSender: "",
		},
		{
			name:           "csv-fallback-promote",
			phase:          "snapshot",
			targetRoom:     "cold-room",
			targetTier:     conversationpolicy.Full,
			forceCSV:       true,
			wantFullMsgs:   3,
			wantFullSender: "Full Sender",
			wantColdSender: "Cold Sender",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)

			origNow := cacheExportNow
			cacheExportNow = func() time.Time { return pinnedNow }
			t.Cleanup(func() { cacheExportNow = origNow })
			if tc.forceCSV {
				origGOOS := cacheSnapshotGOOS
				cacheSnapshotGOOS = "windows"
				t.Cleanup(func() { cacheSnapshotGOOS = origGOOS })
			}

			c, s := policyCacheFixture(t)
			// Populate display_name/email_address on message_recipients so Full/Cold
			// value-level eligibility toggles real participant display names and
			// emails, and add an unaffected 2023 email partition with an identifier.
			_, err := s.DB().ExecContext(t.Context(), `
				UPDATE message_recipients SET display_name = 'Full Sender', email_address = 'full@example.com' WHERE message_id = 1;
				UPDATE message_recipients SET display_name = 'Cold Sender', email_address = 'cold@example.com' WHERE message_id = 2;
				INSERT INTO sources(id,source_type,identifier) VALUES(2,'gmail','mail@example.com');
				INSERT INTO account_identities(source_id,address) VALUES(2,'mail@example.com');
				INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type) VALUES(3,2,'email-thread','email_thread');
				INSERT INTO participants(id,email_address,domain,display_name) VALUES(3,'email@example.com','example.com','Email Sender'),(4,'mail@example.com','example.com','Owner');
				INSERT INTO participant_identifiers(participant_id,identifier_type,identifier_value,display_value,is_primary)
				VALUES(1,'email','full@example.com','Full Sender',1),(2,'email','cold@example.com','Cold Sender',1),(3,'email','email@example.com','Email Sender',1);
				INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,sent_at,sender_id,subject,snippet,has_attachments,attachment_count,size_estimate)
				VALUES(3,2,'m3',3,'email','2023-06-01 00:00:00',3,'needle email','retained email',0,0,5);
				INSERT INTO message_recipients(message_id,participant_id,recipient_type,display_name,email_address)
				VALUES(3,3,'from','Email Sender','email@example.com'),(3,4,'to','Owner','mail@example.com');
			`)
			requirements.NoError(err)
			_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
			requirements.NoError(err)

			changed := false
			change := func() {
				if changed {
					return
				}
				changed = true
				require.NoError(t, s.SetConversationPolicyOverride(t.Context(), 1, tc.targetRoom, tc.targetTier))
			}
			if tc.phase == "snapshot" {
				buildCacheAfterSnapshotHook = change
			} else {
				buildCacheBeforePublicationMovesHook = func() error { change(); return nil }
			}
			t.Cleanup(func() { buildCacheAfterSnapshotHook = nil; buildCacheBeforePublicationMovesHook = nil })

			_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
			requirements.NoError(err)
			requirements.True(changed)

			state, err := query.ReadCacheSyncState(c.AnalyticsDir())
			requirements.NoError(err)
			liveRev, err := s.ConversationPolicyRevision(t.Context())
			requirements.NoError(err)
			assertions.Equal(liveRev, state.ConversationPolicyRevision)
			assertions.Equal(tc.wantFullMsgs, state.Stats.TotalMessages)
			assertions.False(cacheNeedsBuild(c.DatabaseDSN(), c.AnalyticsDir()).NeedsBuild,
				"reconciled full rebuild should converge without triggering another full rebuild")

			e, err := openDaemonDuckDBEngine(t.Context(), c, s)
			requirements.NoError(err)
			t.Cleanup(func() { require.NoError(t, e.Close()) })
			res, err := e.QuerySQL(t.Context(), "SELECT COUNT(*) FROM messages")
			requirements.NoError(err)
			assertions.EqualValues(tc.wantFullMsgs, res.Rows[0][0])

			groupKey, wantGroup := "1", 0
			if tc.targetRoom == "cold-room" {
				groupKey, wantGroup = "2", 1
			}
			totalsGlob := strings.ReplaceAll(filepath.ToSlash(filepath.Join(c.AnalyticsDir(), "explore_group_totals", "**", "*.parquet")), "'", "''")
			groups, err := e.QuerySQL(t.Context(), "SELECT COUNT(*) FROM read_parquet('"+totalsGlob+"') WHERE dimension = 'participant' AND group_value = '"+groupKey+"'")
			requirements.NoError(err)
			assertions.EqualValues(wantGroup, groups.Rows[0][0])

			// Verify Cold-only participant names and identifiers are not leaked.
			pRes, err := e.QuerySQL(t.Context(), "SELECT id, display_name, email_address FROM participants WHERE id IN (1, 2) ORDER BY id")
			requirements.NoError(err)
			requirements.Len(pRes.Rows, 2)
			assertions.Equal(tc.wantFullSender, pRes.Rows[0][1])
			assertions.Equal(tc.wantColdSender, pRes.Rows[1][1])
			if tc.targetRoom == "full-room" && tc.targetTier == conversationpolicy.Cold {
				assertions.Empty(pRes.Rows[0][2])
				idRes, err := e.QuerySQL(t.Context(), "SELECT COUNT(*) FROM participant_identifiers WHERE participant_id = 1")
				requirements.NoError(err)
				assertions.EqualValues(0, idRes.Rows[0][0])
			}

			// Verify rewritten year=2024 shard keeps exact physical schema (no hive year column).
			year2024Glob := strings.ReplaceAll(filepath.ToSlash(filepath.Join(c.AnalyticsDir(), "messages", "year=2024", "*.parquet")), "'", "''")
			schemaRes, err := e.QuerySQL(t.Context(), "DESCRIBE SELECT * FROM read_parquet('"+year2024Glob+"', hive_partitioning=false)")
			requirements.NoError(err)
			for _, row := range schemaRes.Rows {
				assertions.NotEqual("year", row[0], "physical message shard must not embed hive partition column year")
			}

			// Compare reconciled cache row-for-row against a fresh full rebuild.
			freshDir := filepath.Join(t.TempDir(), "fresh-analytics")
			buildCacheAfterSnapshotHook = nil
			buildCacheBeforePublicationMovesHook = nil
			_, err = buildCache(t.Context(), c.DatabaseDSN(), freshDir, true)
			requirements.NoError(err)
			assertCacheExportParity(t, t.TempDir(), c.AnalyticsDir(), freshDir, []string{
				tableMessages,
				"sources",
				tableParticipants,
				tableParticipantIdentifiers,
				"message_recipients",
				tableAttachments,
				tableConversations,
				"relationship_activity",
				"relationship_people",
				"relationship_domains",
				"relationship_daily",
				"relationship_logical_contributions",
				"relationship_temperature_contributions",
				"explore_group_totals",
			})
		})
	}
}

func TestBuildCachePolicyChangeExhaustingReconcileRetriesRejectsPublication(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	c, s := policyCacheFixture(t)
	_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)
	before, err := os.ReadFile(query.CacheStatePath(c.AnalyticsDir()))
	requirements.NoError(err)

	var attempts int
	buildCacheBeforePublicationMovesHook = func() error {
		attempts++
		tier := conversationpolicy.Cold
		if attempts%2 == 0 {
			tier = conversationpolicy.Full
		}
		return s.SetConversationPolicyOverride(t.Context(), 1, "full-room", tier)
	}
	t.Cleanup(func() { buildCacheBeforePublicationMovesHook = nil })

	_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.ErrorIs(err, store.ErrConversationPolicyStale)
	assertions.Equal(1+maxFullBuildPolicyReconcileAttempts, attempts)
	liveRev, revErr := s.ConversationPolicyRevision(t.Context())
	requirements.NoError(revErr)
	mismatch, ok := errors.AsType[*cachePolicyRevisionMismatchError](err)
	requirements.True(ok, "expected typed policy revision mismatch error")
	assertions.Equal(liveRev, mismatch.live)
	assertions.Less(mismatch.staged, mismatch.live)

	after, err := os.ReadFile(query.CacheStatePath(c.AnalyticsDir()))
	requirements.NoError(err)
	assertions.Equal(before, after)
}

func TestBuildCacheFullRebuildReconcilesAcrossMultiplePolicyBumps(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	c, s := policyCacheFixture(t)
	_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)

	var attempts int
	buildCacheBeforePublicationMovesHook = func() error {
		attempts++
		switch attempts {
		case 1:
			return s.SetConversationPolicyOverride(t.Context(), 1, "full-room", conversationpolicy.Cold)
		case 2:
			return s.SetConversationPolicyOverride(t.Context(), 1, "cold-room", conversationpolicy.Full)
		default:
			return nil
		}
	}
	t.Cleanup(func() { buildCacheBeforePublicationMovesHook = nil })

	_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)
	assertions.Equal(3, attempts, "initial publish + 2 reconciliations before settling on attempt 3")

	state, err := query.ReadCacheSyncState(c.AnalyticsDir())
	requirements.NoError(err)
	liveRev, err := s.ConversationPolicyRevision(t.Context())
	requirements.NoError(err)
	assertions.Equal(liveRev, state.ConversationPolicyRevision)
	assertions.Equal(int64(1), state.Stats.TotalMessages)
	assertions.False(cacheNeedsBuild(c.DatabaseDSN(), c.AnalyticsDir()).NeedsBuild)

	e, err := openDaemonDuckDBEngine(t.Context(), c, s)
	requirements.NoError(err)
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	res, err := e.QuerySQL(t.Context(), "SELECT id FROM messages")
	requirements.NoError(err)
	requirements.Len(res.Rows, 1)
	assertions.EqualValues(2, res.Rows[0][0], "promoted cold-room message 2 should be the sole Full message")
}

func TestBuildCacheFullRebuildWithoutRelatedJournalRejectsPolicyRace(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	c, s := policyCacheFixture(t)
	_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)
	before, err := os.ReadFile(query.CacheStatePath(c.AnalyticsDir()))
	requirements.NoError(err)

	// Simulate an archive without cache_related_change_journal (triggers referencing it
	// must be dropped first so SQLite allows the subsequent policy update).
	_, err = s.DB().ExecContext(t.Context(), `
		DROP TRIGGER IF EXISTS trg_cache_message_facts_update;
		DROP TRIGGER IF EXISTS trg_cache_message_facts_insert;
		DROP TABLE cache_related_change_journal;
	`)
	requirements.NoError(err)

	buildCacheAfterSnapshotHook = func() {
		require.NoError(t, s.SetConversationPolicyOverride(t.Context(), 1, "full-room", conversationpolicy.Cold))
	}
	t.Cleanup(func() { buildCacheAfterSnapshotHook = nil })

	_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.ErrorIs(err, store.ErrConversationPolicyStale)
	after, err := os.ReadFile(query.CacheStatePath(c.AnalyticsDir()))
	requirements.NoError(err)
	assertions.Equal(before, after)
}

func TestBuildCacheIncrementalPolicyChangeRejectsPublicationWithRevisions(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	c, s := policyCacheFixture(t)
	_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)
	// Insert a new message so incremental build runs (replaceAll = false).
	_, err = s.DB().ExecContext(t.Context(), `
		INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,sent_at,sender_id,subject,snippet,has_attachments,attachment_count,size_estimate)
		VALUES(3,1,'m3',1,'beeper','2024-01-03 00:00:00',1,'needle incremental','retained inc',0,0,10);
		INSERT INTO message_recipients(message_id,participant_id,recipient_type) VALUES(3,1,'from');
	`)
	requirements.NoError(err)
	before, err := os.ReadFile(query.CacheStatePath(c.AnalyticsDir()))
	requirements.NoError(err)
	initialRev, err := s.ConversationPolicyRevision(t.Context())
	requirements.NoError(err)

	buildCacheBeforePublicationMovesHook = func() error {
		return s.SetConversationPolicyOverride(t.Context(), 1, "full-room", conversationpolicy.Cold)
	}
	t.Cleanup(func() { buildCacheBeforePublicationMovesHook = nil })

	_, buildErr := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), false)
	requirements.ErrorIs(buildErr, store.ErrConversationPolicyStale)
	liveRev, err := s.ConversationPolicyRevision(t.Context())
	requirements.NoError(err)
	assertions.Greater(liveRev, initialRev)
	mismatch, ok := errors.AsType[*cachePolicyRevisionMismatchError](buildErr)
	requirements.True(ok, "expected typed policy revision mismatch error")
	assertions.Equal(initialRev, mismatch.staged)
	assertions.Equal(liveRev, mismatch.live)

	after, err := os.ReadFile(query.CacheStatePath(c.AnalyticsDir()))
	requirements.NoError(err)
	assertions.Equal(before, after)
}

func TestBuildCacheFullRebuildPolicyReconcileHandlesNoDataChangeRevisionBump(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	c, s := policyCacheFixture(t)
	_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)

	buildCacheAfterSnapshotHook = func() {
		tx, txErr := s.DB().BeginTx(t.Context(), nil)
		require.NoError(t, txErr)
		require.NoError(t, s.InvalidateConversationPolicyWorkTx(t.Context(), tx))
		require.NoError(t, tx.Commit())
	}
	t.Cleanup(func() { buildCacheAfterSnapshotHook = nil })

	_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)

	state, err := query.ReadCacheSyncState(c.AnalyticsDir())
	requirements.NoError(err)
	liveRev, err := s.ConversationPolicyRevision(t.Context())
	requirements.NoError(err)
	assertions.Equal(liveRev, state.ConversationPolicyRevision)
	assertions.False(cacheNeedsBuild(c.DatabaseDSN(), c.AnalyticsDir()).NeedsBuild)

	e, err := openDaemonDuckDBEngine(t.Context(), c, s)
	requirements.NoError(err)
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	res, err := e.QuerySQL(t.Context(), "SELECT COUNT(*) FROM messages")
	requirements.NoError(err)
	assertions.EqualValues(1, res.Rows[0][0])
}

func TestBeeperReplacementPolicyReconcile(t *testing.T) {
	ctx := t.Context()
	c, s := policyCacheFixture(t)
	_, err := s.DB().ExecContext(ctx, `INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type,title)
		VALUES(3,1,'empty','group_chat','Successor')`)
	require.NoError(t, err)
	require.NoError(t, s.SetConversationPolicyOverride(ctx, 1, "empty", conversationpolicy.Full))
	_, err = s.BeeperReplacementsContext(ctx, store.BeeperReplacementRequest{
		SourceID: 1, Apply: true, Pairs: []store.BeeperReplacementPair{{OldID: 1, NewID: 3}},
	})
	require.NoError(t, err)
	t.Cleanup(func() { buildCacheAfterSnapshotHook = nil })
	buildCacheAfterSnapshotHook = func() {
		require.NoError(t, s.SetConversationPolicyOverride(ctx, 1, "cold-room", conversationpolicy.Full))
	}
	_, err = buildCache(ctx, c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(t, err)
	assert.False(t, cacheNeedsBuild(c.DatabaseDSN(), c.AnalyticsDir()).NeedsBuild)

	// An empty survivor has no message tier to reconcile, but its title and
	// roster must not be published under the newer policy revision.
	buildCacheAfterSnapshotHook = func() {
		require.NoError(t, s.SetConversationPolicyOverride(ctx, 1, "empty", conversationpolicy.Cold))
	}
	_, err = buildCache(ctx, c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.ErrorIs(t, err, store.ErrConversationPolicyStale)
}

func TestBuildCacheFullRebuildPolicyReconcileRefusesWhenMessageFactsChange(t *testing.T) {
	for _, mutation := range []string{"reparent-message", "delete-message"} {
		t.Run(mutation, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)

			c, s := policyCacheFixture(t)
			_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
			requirements.NoError(err)
			before, err := os.ReadFile(query.CacheStatePath(c.AnalyticsDir()))
			requirements.NoError(err)

			buildCacheAfterSnapshotHook = func() {
				if mutation == "reparent-message" {
					// Simulate source merge moving a message from Full room 1 to Cold room 2.
					_, execErr := s.DB().ExecContext(t.Context(), `UPDATE messages SET conversation_id = 2 WHERE id = 1`)
					require.NoError(t, execErr)
				} else {
					// Simulate channel purge deleting a cached message.
					_, execErr := s.DB().ExecContext(t.Context(), `DELETE FROM messages WHERE id = 1`)
					require.NoError(t, execErr)
				}
				tx, txErr := s.DB().BeginTx(t.Context(), nil)
				require.NoError(t, txErr)
				require.NoError(t, s.InvalidateConversationPolicyWorkTx(t.Context(), tx))
				require.NoError(t, tx.Commit())
			}
			t.Cleanup(func() { buildCacheAfterSnapshotHook = nil })

			_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
			requirements.ErrorIs(err, store.ErrConversationPolicyStale)
			after, err := os.ReadFile(query.CacheStatePath(c.AnalyticsDir()))
			requirements.NoError(err)
			assertions.Equal(before, after)
		})
	}
}

func TestBuildCacheFullRebuildPolicyReconcileAllowsNonRoutingMessageEdit(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	c, s := policyCacheFixture(t)
	_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)

	buildCacheAfterSnapshotHook = func() {
		// Subject/snippet edits trigger trg_cache_message_facts_update without
		// moving conversation_id/source_id or changing exportability.
		_, execErr := s.DB().ExecContext(t.Context(), `UPDATE messages SET subject = 'edited subject' WHERE id = 1`)
		require.NoError(t, execErr)
		require.NoError(t, s.SetConversationPolicyOverride(t.Context(), 1, "full-room", conversationpolicy.Cold))
	}
	t.Cleanup(func() { buildCacheAfterSnapshotHook = nil })

	_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)

	state, err := query.ReadCacheSyncState(c.AnalyticsDir())
	requirements.NoError(err)
	liveRev, err := s.ConversationPolicyRevision(t.Context())
	requirements.NoError(err)
	assertions.Equal(liveRev, state.ConversationPolicyRevision)

	e, err := openDaemonDuckDBEngine(t.Context(), c, s)
	requirements.NoError(err)
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	res, err := e.QuerySQL(t.Context(), "SELECT COUNT(*) FROM messages")
	requirements.NoError(err)
	assertions.EqualValues(0, res.Rows[0][0])

	// The concurrent subject edit remains visible as drift for follow-up refresh.
	stale := cacheNeedsBuild(c.DatabaseDSN(), c.AnalyticsDir())
	assertions.True(stale.NeedsBuild)
	assertions.True(stale.HasUsablePublication)
}

func TestBuildCacheFullRebuildPolicyReconcilePreservesNonPolicyDerivedDrift(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	c, s := policyCacheFixture(t)
	_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)

	buildCacheAfterSnapshotHook = func() {
		require.NoError(t, s.AdvanceDerivedDataRevisionContext(t.Context()))
		require.NoError(t, s.SetConversationPolicyOverride(t.Context(), 1, "full-room", conversationpolicy.Cold))
	}
	t.Cleanup(func() { buildCacheAfterSnapshotHook = nil })

	_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)

	state, err := query.ReadCacheSyncState(c.AnalyticsDir())
	requirements.NoError(err)
	liveRev, err := s.ConversationPolicyRevision(t.Context())
	requirements.NoError(err)
	assertions.Equal(liveRev, state.ConversationPolicyRevision)

	// DuckDB serves the updated policy immediately (0 full messages).
	e, err := openDaemonDuckDBEngine(t.Context(), c, s)
	requirements.NoError(err)
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	res, err := e.QuerySQL(t.Context(), "SELECT COUNT(*) FROM messages")
	requirements.NoError(err)
	assertions.EqualValues(0, res.Rows[0][0])

	// Non-policy derived-data drift was NOT masked.
	stale := cacheNeedsBuild(c.DatabaseDSN(), c.AnalyticsDir())
	assertions.True(stale.NeedsBuild)
	assertions.True(stale.HasDerivedDataDrift)
	assertions.True(stale.HasUsablePublication)
}

func TestBuildCacheFullRebuildConvergesWhenPolicyMovesBeforeAndDuringSnapshot(t *testing.T) {
	t.Run("policy-only-before-and-during-snapshot", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)

		c, s := policyCacheFixture(t)
		_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
		requirements.NoError(err)

		buildCacheBeforeSnapshotHook = func() {
			require.NoError(t, s.SetConversationPolicyOverride(t.Context(), 1, "full-room", conversationpolicy.Cold))
		}
		buildCacheAfterSnapshotHook = func() {
			require.NoError(t, s.SetConversationPolicyOverride(t.Context(), 1, "cold-room", conversationpolicy.Full))
		}
		t.Cleanup(func() {
			buildCacheBeforeSnapshotHook = nil
			buildCacheAfterSnapshotHook = nil
		})

		_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
		requirements.NoError(err)

		state, err := query.ReadCacheSyncState(c.AnalyticsDir())
		requirements.NoError(err)
		liveRev, err := s.ConversationPolicyRevision(t.Context())
		requirements.NoError(err)
		assertions.Equal(liveRev, state.ConversationPolicyRevision)
		assertions.False(cacheNeedsBuild(c.DatabaseDSN(), c.AnalyticsDir()).NeedsBuild,
			"pure policy transitions before and during the export snapshot must converge without forcing another full rebuild")

		e, err := openDaemonDuckDBEngine(t.Context(), c, s)
		requirements.NoError(err)
		t.Cleanup(func() { require.NoError(t, e.Close()) })
		res, err := e.QuerySQL(t.Context(), "SELECT id FROM messages")
		requirements.NoError(err)
		requirements.Len(res.Rows, 1)
		assertions.EqualValues(2, res.Rows[0][0])
	})

	t.Run("non-policy-before-snapshot-is-still-detected", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)

		c, s := policyCacheFixture(t)
		_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
		requirements.NoError(err)

		buildCacheBeforeSnapshotHook = func() {
			require.NoError(t, s.AdvanceDerivedDataRevisionContext(t.Context()))
		}
		buildCacheAfterSnapshotHook = func() {
			require.NoError(t, s.SetConversationPolicyOverride(t.Context(), 1, "full-room", conversationpolicy.Cold))
		}
		t.Cleanup(func() {
			buildCacheBeforeSnapshotHook = nil
			buildCacheAfterSnapshotHook = nil
		})

		_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
		requirements.NoError(err)

		stale := cacheNeedsBuild(c.DatabaseDSN(), c.AnalyticsDir())
		assertions.True(stale.NeedsBuild)
		assertions.True(stale.HasDerivedDataDrift)
		assertions.True(stale.HasUsablePublication)
	})
}

func TestIdentityRefreshPolicyChangeForcesRebuild(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	c, s := policyCacheFixture(t)
	_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)
	requirements.NoError(s.SetConversationPolicyOverride(t.Context(), 1, "full-room", conversationpolicy.Cold))
	stale := cacheNeedsBuild(c.DatabaseDSN(), c.AnalyticsDir())
	assertions.True(stale.FullRebuild)
	assertions.False(stale.HasUsablePublication)
	_, err = refreshDerivedDatasetsOnly(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), false)
	requirements.ErrorIs(err, ErrDerivedRefreshRequiresFullBuild)
	_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), false)
	requirements.NoError(err)
	state, err := query.ReadCacheSyncState(c.AnalyticsDir())
	requirements.NoError(err)
	revision, err := s.ConversationPolicyRevision(t.Context())
	requirements.NoError(err)
	assertions.Equal(revision, state.ConversationPolicyRevision)
	assertions.Equal(int64(0), state.Stats.TotalMessages)
	e, err := openDaemonDuckDBEngine(t.Context(), c, s)
	requirements.NoError(err, "real rebuild must converge with live policy authority (native19092)")
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	result, err := e.QuerySQL(t.Context(), "SELECT COUNT(*) FROM messages")
	requirements.NoError(err)
	assertions.EqualValues(0, result.Rows[0][0])
	for _, name := range []string{"relationship_activity", "relationship_people", "relationship_daily", "relationship_logical_contributions", "relationship_temperature_contributions"} {
		count, err := e.QuerySQL(t.Context(), "SELECT COUNT(*) FROM read_parquet('"+strings.ReplaceAll(filepath.ToSlash(filepath.Join(c.AnalyticsDir(), name, "**", "*.parquet")), "'", "''")+"')")
		requirements.NoError(err)
		assertions.EqualValues(0, count.Rows[0][0], "rebuild removes old compact contributions: "+name)
	}
}

func TestCachePolicyMaintenanceInvalidatesBeforeExclusiveMutation(t *testing.T) {
	requirements := require.New(t)

	c, s := policyCacheFixture(t)
	_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)
	e, err := query.NewDuckDBEngine(t.Context(), c.AnalyticsDir(), "", nil)
	requirements.NoError(err)
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	release, err := lockCacheAndInvalidateSyncState(s, c.AnalyticsDir())
	requirements.NoError(err)
	defer func() { require.NoError(t, release()) }()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	requirements.NoError(s.SetConversationPolicyOverride(ctx, 1, "full-room", conversationpolicy.Cold))
	_, err = e.QuerySQL(ctx, "SELECT COUNT(*) FROM messages")
	requirements.ErrorIs(err, query.ErrCacheUnavailable)
	_, err = buildCacheLocked(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true, false)
	requirements.NoError(err)
	_, err = e.QuerySQL(t.Context(), "SELECT COUNT(*) FROM messages")
	requirements.NoError(err)
}

func TestConversationPolicyLexicalWorksWhileCacheRebuilds(t *testing.T) {
	requirements := require.New(t)

	c, s := policyCacheFixture(t)
	_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)
	e, err := query.NewDuckDBEngine(t.Context(), c.AnalyticsDir(), "", s.DB(), query.DuckDBOptions{DisableSQLiteScanner: true, PolicyStore: s})
	requirements.NoError(err)
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	called := false
	buildCacheAfterSnapshotHook = func() {
		called = true
		rows, err := e.SearchFast(t.Context(), search.Parse("needle include:cold"), query.MessageFilter{}, 10, 0)
		require.NoError(t, err)
		assert.Len(t, rows, 2)
	}
	t.Cleanup(func() { buildCacheAfterSnapshotHook = nil })
	_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)
	assert.True(t, called)
}

func TestIdentityRefreshPolicyRaceRejectsPublication(t *testing.T) {
	for _, phase := range []string{"snapshot", "publication"} {
		t.Run(phase, func(t *testing.T) {
			requirements := require.New(t)

			c, s := policyCacheFixture(t)
			_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
			requirements.NoError(err)
			before, err := os.ReadFile(query.CacheStatePath(c.AnalyticsDir()))
			requirements.NoError(err)
			_, err = s.DB().ExecContext(t.Context(), "UPDATE conversations SET title='Changed title' WHERE id=1")
			requirements.NoError(err)
			change := func() {
				require.NoError(t, s.SetConversationPolicyOverride(t.Context(), 1, "full-room", conversationpolicy.Cold))
			}
			if phase == "snapshot" {
				derivedRefreshBeforeSnapshotHook = change
			} else {
				buildCacheBeforePublicationMovesHook = func() error { change(); return nil }
			}
			t.Cleanup(func() { derivedRefreshBeforeSnapshotHook = nil; buildCacheBeforePublicationMovesHook = nil })
			_, err = refreshDerivedDatasetsOnly(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), false)
			if phase == "snapshot" {
				requirements.ErrorIs(err, ErrDerivedRefreshRequiresFullBuild)
			} else {
				requirements.ErrorIs(err, store.ErrConversationPolicyStale)
			}
			after, err := os.ReadFile(query.CacheStatePath(c.AnalyticsDir()))
			requirements.NoError(err)
			assert.Equal(t, before, after)
		})
	}
}

func TestBuildCachePolicyFenceHeldThroughPublication(t *testing.T) {
	c, s := policyCacheFixture(t)
	reached := false
	cachePublicationAfterMoveHook = func(string) error {
		if reached {
			return nil
		}
		reached = true
		ctx, cancel := context.WithTimeout(t.Context(), 100*time.Millisecond) //nolint:kennlint // deadlinetest: the deadline is the expected result; publication holds policy R through renames and marker commit
		defer cancel()
		release, err := s.AcquireSQLiteConversationPolicyFence(ctx, store.ConversationPolicyExclusive)
		if release != nil {
			release()
		}
		assert.ErrorIs(t, err, context.DeadlineExceeded, "publication must keep policy stable through every rename and marker commit")
		return nil
	}
	t.Cleanup(func() { cachePublicationAfterMoveHook = nil })
	_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	require.NoError(t, err)
	require.True(t, reached)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	require.NoError(t, s.SetConversationPolicyOverride(ctx, 1, "full-room", conversationpolicy.Cold))
}

func TestBuildCachePolicyCSVProjection(t *testing.T) {
	requirements := require.New(t)

	previous := cacheSnapshotGOOS
	cacheSnapshotGOOS = "windows"
	t.Cleanup(func() { cacheSnapshotGOOS = previous })
	c, s := policyCacheFixture(t)
	_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)
	e, err := openDaemonDuckDBEngine(t.Context(), c, s)
	requirements.NoError(err)
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	result, err := e.QuerySQL(t.Context(), "SELECT COUNT(*) FROM messages")
	requirements.NoError(err)
	assert.EqualValues(t, 1, result.Rows[0][0])
}

func TestIdentityRefreshPolicyKeepsColdChildStatisticsExcluded(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	c, s := policyCacheFixture(t)
	_, err := buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), "UPDATE attachments SET size=70 WHERE id=2")
	requirements.NoError(err)
	_, err = refreshDerivedDatasetsOnly(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)
	state, err := query.ReadCacheSyncState(c.AnalyticsDir())
	requirements.NoError(err)
	assertions.Equal(int64(3), state.Stats.AttachmentSizeBytes)
	assertions.Equal(int64(2), state.ArchivedMessageCount)
	revision, err := s.ConversationPolicyRevision(t.Context())
	requirements.NoError(err)
	assertions.Equal(revision, state.ConversationPolicyRevision)
	assertions.False(cacheNeedsBuild(c.DatabaseDSN(), c.AnalyticsDir()).NeedsBuild, "refresh converges without comparing Full count against archival count")
}

func TestBuildCachePolicyExplicitDeletionRetainsCold(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	c, s := policyCacheFixture(t)
	_, err := s.DB().ExecContext(t.Context(), "UPDATE sources SET source_type='gmail'; UPDATE messages SET message_type='email'")
	requirements.NoError(err)
	_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)
	e, err := query.NewDuckDBEngine(t.Context(), c.AnalyticsDir(), "", nil)
	requirements.NoError(err)
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	filtered, err := e.GetDeletionTargetsByFilter(t.Context(), query.MessageFilter{})
	requirements.NoError(err)
	requirements.Len(filtered, 1)
	assertions.Equal(int64(1), filtered[0].MessageID)
	explicit, err := e.GetDeletionTargetsByMessageIDs(t.Context(), []int64{2})
	requirements.NoError(err)
	requirements.Len(explicit, 1)
	assertions.Equal(int64(2), explicit[0].MessageID)
}

func TestDuckDBPolicyScannerRetainsExplicitColdScope(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("DuckDB sqlite_scanner is unavailable in Windows CI")
	}
	requirements := require.New(t)
	assertions := assert.New(t)

	c, s := policyCacheFixture(t)
	// A nil direct SQLite connection forces Search through the real scanner.
	e, err := query.NewDuckDBEngine(t.Context(), "", c.DatabaseDSN(), nil)
	requirements.NoError(err)
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	rows, err := e.Search(t.Context(), search.Parse("needle"), 10, 0)
	requirements.NoError(err)
	requirements.Len(rows, 1)
	assertions.Equal(int64(1), rows[0].ID)
	rows, err = e.Search(t.Context(), search.Parse("needle include:cold"), 10, 0)
	requirements.NoError(err)
	requirements.Len(rows, 2)
	_, err = s.DB().ExecContext(t.Context(), "UPDATE messages SET deleted_from_source_at=CURRENT_TIMESTAMP WHERE id=2")
	requirements.NoError(err)
	q := search.Parse("needle include:cold")
	q.DeletionScope = search.DeletionScopeDeleted
	rows, err = e.Search(t.Context(), q, 10, 0)
	requirements.NoError(err)
	requirements.Len(rows, 1)
	assertions.Equal(int64(2), rows[0].ID)
	q.IncludeCold = false
	rows, err = e.Search(t.Context(), q, 10, 0)
	requirements.NoError(err)
	assertions.Empty(rows)
}

func TestBuildCachePolicyLexicalNeverRelabelsExcludedTiers(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	c, s := policyCacheFixture(t)
	_, err := s.DB().ExecContext(t.Context(), `
 INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type) VALUES(3,1,'missing-room','group_chat'),(4,1,'stub-room','group_chat'),(5,1,'skip-room','group_chat');
 INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,sent_at,subject) VALUES(3,1,'m3',3,'beeper','2024-01-03','needle missing'),(4,1,'m4',4,'beeper','2024-01-04','needle stub'),(5,1,'m5',5,'beeper','2024-01-05','needle skip');
 INSERT INTO conversation_policy(conversation_id,effective_tier) VALUES(4,'stub'),(5,'skip');`)
	requirements.NoError(err)
	_, err = buildCache(t.Context(), c.DatabaseDSN(), c.AnalyticsDir(), true)
	requirements.NoError(err)
	e, err := query.NewDuckDBEngine(t.Context(), c.AnalyticsDir(), "", nil)
	requirements.NoError(err)
	t.Cleanup(func() { require.NoError(t, e.Close()) })
	for _, tc := range []struct {
		text string
		want int
	}{{"needle", 1}, {"needle include:cold", 2}} {
		rows, err := e.SearchFast(t.Context(), search.Parse(tc.text), query.MessageFilter{}, 20, 0)
		requirements.NoError(err)
		assertions.Len(rows, tc.want, tc.text)
	}
	for _, id := range []int64{2, 3, 4, 5} {
		rows, err := e.ListConversationMessages(t.Context(), id, query.TextFilter{})
		requirements.NoError(err)
		assertions.Len(rows, 1, "explicit archival conversation %d", id)
	}
	physical, err := e.QuerySQL(t.Context(), "SELECT id,conversation_tier FROM read_parquet('"+strings.ReplaceAll(filepath.ToSlash(filepath.Join(c.AnalyticsDir(), "messages", "**", "*.parquet")), "'", "''")+"') ORDER BY id")
	requirements.NoError(err)
	requirements.Len(physical.Rows, 5)
	assertions.Nil(physical.Rows[2][1])
	assertions.Equal("stub", physical.Rows[3][1])
	assertions.Equal("skip", physical.Rows[4][1])
}
