package cmd

import (
	"bytes"
	"encoding/json"
	"os"
	"slices"
	"strconv"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
)

func TestBeeperReplacementsDaemon(t *testing.T) {
	server, requests := newDaemonCLIRunnerTestServer(t, func(req daemonCLIRunTestRequest) {
		assert.Equal(t, []string{"sync-beeper", "replacements", "--json", "--pair=1=2", "--pair=2=3", "--source-id=7", "--yes"}, req.Args)
	}, `{"type":"complete"}`)
	root := &cobra.Command{Use: "msgvault", SilenceErrors: true}
	root.AddCommand(newSyncBeeperCmd())
	root.SetContext(configureRemoteDaemonForTest(t, server.URL, lifecycleTestConfig(t.TempDir())))
	root.SetArgs([]string{"sync-beeper", "replacements"})
	var usage *cliError
	require.ErrorAs(t, root.Execute(), &usage)
	assert.Equal(t, "usage", usage.Kind)
	assert.Zero(t, requests.Load())
	root.SetArgs([]string{"sync-beeper", "replacements", "--source-id", "7", "--pair", "1=2", "--pair", "2=3", "--json", "--yes"})
	require.NoError(t, root.Execute())
	assert.EqualValues(t, 1, requests.Load())
}

func TestBeeperReplacementsMaintenance(t *testing.T) {
	command := []string{"sync-beeper", "replacements", "--source-id=7"}
	assert.False(t, manualSyncCLICommand(command))
	assert.False(t, attachmentProducingCommand(command))
	for _, tc := range []struct {
		args    []string
		refresh bool
	}{
		{nil, false}, {[]string{"--pair=1=2"}, false}, {[]string{"--pair=1=2", "--yes=false"}, false},
		{[]string{"--pair=1=2", "--yes"}, true}, {[]string{"--pair=1=2", "--undo", "--yes=true"}, true},
		{[]string{"--pair=1=2", "--yes=1"}, true}, {[]string{"--pair=1=2", "--yes=TRUE"}, true},
		{[]string{"--pair=1=2", "--verbose", "--yes"}, true},
		{[]string{"--pair=1=2", "--undo", "--yes=1", "--log-level=debug"}, true},
		{[]string{"--pair=1=2", "--yes", "--log-sql", "--yes=false"}, false},
		{[]string{"--pair=1=2", "--log-level", "debug"}, false},
		{[]string{"--pair=1=2", "--yes", "--yes=0"}, false}, {[]string{"--", "--yes"}, false},
	} {
		args := slices.Concat(command, tc.args)
		assert.Equalf(t, tc.refresh, beeperReplacementWriteCLICommand(args), "%v", args)
	}
}

func TestBeeperReplacementsCLI(t *testing.T) {
	cfg, _ := policyCacheFixture(t)
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	run := func(args ...string) string {
		t.Helper()
		cmd := newSyncBeeperCmd()
		cmd.SetContext(withInvocation(t.Context(), testInvocationWithConfig(cfg)))
		var out bytes.Buffer
		cmd.SetOut(&out)
		cmd.SetArgs(append([]string{"replacements", "--source-id=1"}, args...))
		require.NoError(t, cmd.Execute())
		return out.String()
	}
	assert.Contains(t, run("--pair=2=1"), "preview")
	assert.Contains(t, run(), "empty")
	var report store.BeeperReplacementReport
	require.NoError(t, json.Unmarshal([]byte(run("--pair=2=1", "--yes", "--json")), &report))
	assert.Equal(t, "applied", report.State)
	assert.Contains(t, run(), "cold-room")
	assert.Contains(t, run("--pair=2=1", "--undo"), "preview")
	assert.Contains(t, run("--pair=2=1", "--undo", "--yes"), "undone")
	assert.Contains(t, run(), "empty")
}

func TestBeeperReplacementDuringAppend(t *testing.T) {
	for _, tc := range []struct {
		name                string
		forceCSV, linkFirst bool
	}{
		{"scanner", false, false}, {"csv", true, false},
		{"link before planning", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configureCacheSnapshotPath(t, tc.forceCSV)
			ctx := t.Context()
			cfg, st := policyCacheFixture(t)
			require.NoError(t, st.SetConversationPolicyOverride(ctx, 1, "cold-room", "full"))
			_, err := st.DB().ExecContext(ctx, `
				INSERT INTO sources(id,source_type,identifier) VALUES(2,'imap','other@example.test');
				INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type)
				VALUES(3,2,'unrelated','email_thread');
				INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,sent_at)
				VALUES(3,2,'unrelated',3,'email','2023-01-01 00:00:00')`)
			require.NoError(t, err)
			_, err = buildCache(ctx, cfg.DatabaseDSN(), cfg.AnalyticsDir(), true)
			require.NoError(t, err)
			_, err = st.DB().ExecContext(ctx, `INSERT INTO messages
				(id,source_id,source_message_id,conversation_id,message_type,sent_at,sender_id)
				VALUES(4,1,'new',2,'beeper','2025-01-01 00:00:00',1)`)
			require.NoError(t, err)
			plan := cacheNeedsBuild(cfg.DatabaseDSN(), cfg.AnalyticsDir())
			require.True(t, plan.HasNew)
			require.False(t, plan.FullRebuild)
			_, err = st.BeeperReplacementsContext(ctx, store.BeeperReplacementRequest{
				SourceID: 1, Apply: true, Pairs: []store.BeeperReplacementPair{{OldID: 1, NewID: 2}},
			})
			require.NoError(t, err)
			var result *buildResult
			if tc.linkFirst {
				linked := cacheNeedsBuild(cfg.DatabaseDSN(), cfg.AnalyticsDir())
				assert.False(t, linked.HasUsablePublication)
				assert.False(t, linked.FullRebuild, linked.Reason)
				result, err = buildCacheScheduled(ctx, cfg.DatabaseDSN(), cfg.AnalyticsDir(), time.Hour, time.Now)
			} else {
				result, err = buildCacheImpl(ctx, cfg.DatabaseDSN(), cfg.AnalyticsDir(), plan.FullRebuild, false)
			}
			require.NoError(t, err)
			assert.EqualValues(t, 1, result.StagedCount)
			assert.EqualValues(t, 4, result.ExportedCount)
			cached, err := openDaemonDuckDBEngine(ctx, cfg, st)
			require.NoError(t, err)
			t.Cleanup(func() { assert.NoError(t, cached.Close()) })
			person, err := cached.GetPerson(ctx, 1, query.Context{}, nil)
			require.NoError(t, err)
			require.NotNil(t, person)
			assert.EqualValues(t, 1, person.ActivityCount)
			assert.False(t, cacheNeedsBuild(cfg.DatabaseDSN(), cfg.AnalyticsDir()).NeedsBuild)
		})
	}
}

func TestBeeperReplacementDuringPublication(t *testing.T) {
	ctx := t.Context()
	cfg, st := policyCacheFixture(t)
	_, err := buildCache(ctx, cfg.DatabaseDSN(), cfg.AnalyticsDir(), true)
	require.NoError(t, err)
	req := store.BeeperReplacementRequest{
		SourceID: 1, Apply: true, Pairs: []store.BeeperReplacementPair{{OldID: 2, NewID: 1}},
	}
	t.Cleanup(func() { buildCacheBeforeStateWriteHook = nil })
	buildCacheBeforeStateWriteHook = func() {
		_, err := st.BeeperReplacementsContext(ctx, req)
		require.NoError(t, err)
	}
	_, err = buildCache(ctx, cfg.DatabaseDSN(), cfg.AnalyticsDir(), true)
	require.ErrorContains(t, err, "conversation grouping changed")
	buildCacheBeforeStateWriteHook = nil

	// Undo restores the original fingerprints, but the serving check must
	// reject the old revision until the builder acknowledges the snapshot.
	req.Undo = true
	_, err = st.BeeperReplacementsContext(ctx, req)
	require.NoError(t, err)
	stale, err := cacheNeedsBuildForServing(ctx, cfg.DatabaseDSN(), cfg.AnalyticsDir())
	require.NoError(t, err)
	assert.False(t, stale.HasUsablePublication)
	// A revision change alone must prevent the derived refresh from skipping publication.
	_, err = buildCacheScheduled(ctx, cfg.DatabaseDSN(), cfg.AnalyticsDir(), time.Hour, time.Now)
	require.NoError(t, err)
	assert.False(t, cacheNeedsBuild(cfg.DatabaseDSN(), cfg.AnalyticsDir()).NeedsBuild)
}

func TestBeeperReplacementCache(t *testing.T) {
	ctx := t.Context()
	cfg, st := policyCacheFixture(t)
	_, err := st.DB().ExecContext(ctx, `
 INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type,title)
 VALUES(3,1,'new','group_chat','Survivor'),(4,1,'other','group_chat','Other');
 INSERT INTO messages(id,source_id,source_message_id,conversation_id,message_type,sent_at,sender_id,snippet)
 VALUES(3,1,'m3',3,'beeper','2023-12-01 00:00:00',1,'earlier'),(4,1,'m4',4,'beeper','2023-11-01 00:00:00',1,'other');
 INSERT INTO participants(id,email_address,display_name,domain) VALUES(3,'member@example.test','First Room','example.test');
 INSERT INTO message_recipients(message_id,participant_id,recipient_type) VALUES(3,1,'from'),(4,1,'from'),(1,3,'to');
 UPDATE message_recipients SET email_address='member@example.test' WHERE participant_id=3;
 INSERT INTO conversation_participants(conversation_id, participant_id) VALUES(1,3),(2,2),(3,1);`)
	require.NoError(t, err)
	for _, key := range []string{"new", "other"} {
		require.NoError(t, st.SetConversationPolicyOverride(ctx, 1, key, "full"))
	}
	_, err = buildCache(ctx, cfg.DatabaseDSN(), cfg.AnalyticsDir(), true)
	require.NoError(t, err)
	req := store.BeeperReplacementRequest{
		SourceID: 1, Apply: true,
		Pairs: []store.BeeperReplacementPair{{OldID: 1, NewID: 3}, {OldID: 2, NewID: 3}},
	}
	_, err = st.BeeperReplacementsContext(ctx, req)
	require.NoError(t, err)
	refresh, err := buildCacheScheduled(ctx, cfg.DatabaseDSN(), cfg.AnalyticsDir(), 0, time.Now)
	require.NoError(t, err)
	assert.True(t, refresh.IdentityOnly)
	cached, err := query.NewDuckDBEngine(ctx, cfg.AnalyticsDir(), "", nil, query.DuckDBOptions{PolicyStore: st})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, cached.Close()) })
	live := query.NewSQLiteEngine(st.DB())
	explore := query.NewLiveExploreEngine(st.DB(), cfg.DatabaseDSN())
	t.Cleanup(func() { assert.NoError(t, explore.Close()) })
	t.Run("message filters and search", func(t *testing.T) {
		for _, engine := range []query.Engine{live, cached} {
			for _, id := range []int64{1, 3} {
				filter := query.MessageFilter{ConversationID: &id, MessageType: "beeper"}
				rows, err := engine.ListMessages(ctx, filter)
				require.NoError(t, err)
				if assert.Len(t, rows, 2) {
					assert.ElementsMatch(t, []int64{1, 3}, []int64{rows[0].ConversationID, rows[1].ConversationID})
				}
				stats, err := engine.GetTotalStats(ctx, query.StatsOptions{Filter: &filter})
				require.NoError(t, err)
				assert.EqualValues(t, len(rows), stats.MessageCount)
				years, err := engine.SubAggregate(ctx, filter, query.ViewTime, query.AggregateOptions{})
				require.NoError(t, err)
				assert.Len(t, years, 2)
				stats, err = engine.GetTotalStats(ctx, query.StatsOptions{Filter: &filter, SearchScope: true})
				require.NoError(t, err)
				assert.EqualValues(t, 1, stats.MessageCount)
				years, err = engine.SubAggregate(ctx, filter, query.ViewTime, query.AggregateOptions{SearchQuery: "message_type:beeper"})
				require.NoError(t, err)
				assert.Len(t, years, 1)
				// Navigation expands the group. Search stays on the physical room.
				hits, err := engine.SearchFast(ctx, search.Parse(""), filter, 10, 0)
				require.NoError(t, err)
				require.Len(t, hits, 1)
				assert.Equal(t, id, hits[0].ConversationID)
			}
			hits, err := engine.SearchFast(ctx, search.Parse("subject:needle"), query.MessageFilter{}, 10, 0)
			require.NoError(t, err)
			require.Len(t, hits, 1)
			assert.EqualValues(t, 1, hits[0].ConversationID)
			rows, err := engine.ListMessages(ctx, query.MessageFilter{ConversationID: new(int64(3)), SourceIDs: []int64{99}})
			require.NoError(t, err)
			assert.Empty(t, rows)
		}
	})
	t.Run("thread view", func(t *testing.T) {
		threads, err := cached.QuerySQL(ctx, "SELECT conversation_id, message_count FROM v_threads ORDER BY conversation_id")
		require.NoError(t, err)
		assert.Equal(t, [][]any{{int64(3), int64(2)}, {int64(4), int64(1)}}, threads.Rows)
		rooms, err := cached.QuerySQL(ctx, `SELECT t.conversation_id, m.conversation_id
			FROM messages m JOIN conversations r ON r.id = m.conversation_id
			JOIN v_threads t ON t.conversation_id = r.group_id
			WHERE m.message_type = 'beeper' ORDER BY m.id`)
		require.NoError(t, err)
		assert.Equal(t, [][]any{{int64(3), int64(1)}, {int64(3), int64(3)}, {int64(4), int64(4)}}, rooms.Rows)
	})
	t.Run("conversation pages", func(t *testing.T) {
		for offset, id := range []int64{3, 4} {
			filter := query.TextFilter{Pagination: query.Pagination{Limit: 1, Offset: offset}, SortDirection: query.SortDesc}
			want, err := live.ListConversations(ctx, filter)
			require.NoError(t, err)
			got, err := cached.ListConversations(ctx, filter)
			require.NoError(t, err)
			require.Len(t, got, 1)
			assert.Equal(t, want, got)
			assert.Equal(t, id, got[0].ConversationID)
			if offset == 0 {
				assert.EqualValues(t, 2, got[0].MessageCount)
				assert.Equal(t, "retained full", got[0].LastPreview)
			}
		}
	})
	t.Run("conversation messages and participants", func(t *testing.T) {
		for _, engine := range []query.TextEngine{live, cached} {
			for _, id := range []int64{1, 2, 3} {
				rows, err := engine.ListConversationMessages(ctx, id, query.TextFilter{})
				require.NoError(t, err)
				require.Len(t, rows, 2)
				assert.ElementsMatch(t, []int64{1, 3}, []int64{rows[0].ConversationID, rows[1].ConversationID})
			}
			member := query.TextFilter{ParticipantIDs: []int64{3}}
			chats, err := engine.ListConversations(ctx, member)
			require.NoError(t, err)
			require.Len(t, chats, 1)
			assert.EqualValues(t, 2, chats[0].MessageCount)
			cold := query.TextFilter{ParticipantIDs: []int64{2}}
			rows, err := engine.ListConversationMessages(ctx, 3, cold)
			require.NoError(t, err)
			assert.Empty(t, rows)
		}
	})
	t.Run("Explore pages and domain filter", func(t *testing.T) {
		for offset, id := range []int64{3, 4} {
			req := query.ExploreRequest{Page: query.PageSpec{Limit: 1, Offset: offset}}
			for _, engine := range []query.EntryExplorer{explore, cached} {
				result, err := engine.Explore(ctx, req)
				require.NoError(t, err)
				assert.EqualValues(t, 2, result.TotalCount)
				require.Len(t, result.Rows, 1)
				row := result.Rows[0]
				assert.Equal(t, "source:1:conversation:"+strconv.FormatInt(id, 10), row.Key)
				assert.Equal(t, &id, row.ConversationID)
				if offset == 0 {
					assert.Equal(t, "Survivor", row.Title)
					assert.Equal(t, "retained full", row.Preview)
					assert.EqualValues(t, 2, row.MessageCount)
				}
			}
		}
		for _, engine := range []query.EntryExplorer{explore, cached} {
			result, err := engine.Explore(ctx, query.ExploreRequest{Context: query.Context{Domains: []string{"example.test"}}})
			require.NoError(t, err)
			if assert.Len(t, result.Rows, 1) {
				assert.EqualValues(t, 2, result.Rows[0].MessageCount)
			}
		}
	})
	before := time.Date(2020, 1, 1, 0, 0, 0, 0, time.UTC)
	t.Run("group totals", func(t *testing.T) {
		for _, dimension := range []string{"participant", "domain"} {
			checkExploreGroupTotals(t, cached, dimension)
		}
	})
	t.Run("people activity", func(t *testing.T) {
		for _, after := range []*time.Time{nil, &before} {
			counts := map[int64]int64{}
			for offset := range 2 {
				search := query.PersonSearchRequest{Page: query.PageSpec{Limit: 1, Offset: offset}}
				search.Explore.Context.After = after
				people, err := cached.SearchPeople(ctx, search)
				require.NoError(t, err)
				require.Len(t, people.Rows, 1)
				counts[people.Rows[0].ID] = people.Rows[0].ActivityCount
			}
			assert.Equal(t, map[int64]int64{1: 2, 3: 1}, counts)
		}
	})
	t.Run("file provenance", func(t *testing.T) {
		file, err := st.GetFileMetadata(ctx, 1)
		require.NoError(t, err)
		require.NotNil(t, file)
		assert.EqualValues(t, 1, file.ConversationID)
		assert.EqualValues(t, 3, file.EntryConversationID)
		// The sender belongs to the successor roster only. Its membership
		// cannot establish a group role on the predecessor's attachment.
		for _, id := range []int64{1, 3} {
			scope := &query.PersonFileScope{ParticipantIDs: []int64{id}, Directions: []query.PersonFileDirection{query.PersonFileGroup}}
			files, err := cached.SearchFiles(ctx, query.FileSearchRequest{Person: scope})
			require.NoError(t, err)
			names, err := st.FilenameSuggestionRowsContext(ctx, []int64{1}, store.FilenameSuggestionScope{Person: scope})
			require.NoError(t, err)
			// Visual search applies this predicate before ranking attachments.
			predicate, args := personscope.MessagePredicate(*scope, "m", "c")
			var visualMatch bool
			require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT EXISTS (
				SELECT 1 FROM messages m JOIN conversations c ON c.id = m.conversation_id
				WHERE m.id = 1 AND (`+predicate+`))`, args...).Scan(&visualMatch))
			assert.Equal(t, visualMatch, len(files.Files) > 0)
			if id == 1 {
				assert.Empty(t, files.Files)
				assert.Empty(t, names)
				continue
			}
			require.Len(t, files.Files, 1)
			require.Len(t, names, 1)
			assert.EqualValues(t, 1, names[0].File.ConversationID)
			assert.EqualValues(t, 3, names[0].File.EntryConversationID)
			assert.Equal(t, "source:1:conversation:3", files.Files[0].EntryKey)
			assert.Equal(t, names[0].PersonProvenance.Roles, files.Files[0].PersonProvenance.Roles)
		}
	})
	t.Run("undo invalidates navigation", func(t *testing.T) {
		_, linked, err := live.ListConversationMessagesSnapshot(ctx, 3, query.TextFilter{})
		require.NoError(t, err)
		req.Undo = true
		_, err = st.BeeperReplacementsContext(ctx, req)
		require.NoError(t, err)
		_, err = cached.Explore(ctx, query.ExploreRequest{})
		require.ErrorIs(t, err, query.ErrCacheUnavailable)
		rows, split, err := live.ListConversationMessagesSnapshot(ctx, 3, query.TextFilter{})
		require.NoError(t, err)
		assert.NotEqual(t, linked, split)
		assert.Len(t, rows, 1)
		_, err = buildCacheScheduled(ctx, cfg.DatabaseDSN(), cfg.AnalyticsDir(), time.Hour, time.Now)
		require.NoError(t, err)
		chats, err := cached.ListConversations(ctx, query.TextFilter{})
		require.NoError(t, err)
		assert.Len(t, chats, 3)
	})
}

func TestBeeperReplacementCacheVisibility(t *testing.T) {
	ctx := t.Context()
	cfg, st := policyCacheFixture(t)
	_, err := st.DB().ExecContext(ctx, `
		UPDATE conversations SET title=CASE id WHEN 1 THEN 'Public' ELSE 'Private' END;
		UPDATE conversations SET conversation_type='direct_chat' WHERE id=2;
		INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type,title) VALUES(3,1,'empty','group_chat','Empty');
		INSERT INTO participants(id,email_address,display_name) VALUES(3,'member@example.test','Taylor');
		INSERT INTO conversation_participants(conversation_id,participant_id) VALUES(3,3),(2,2);`)
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, 1, "empty", "full"))
	_, err = buildCache(ctx, cfg.DatabaseDSN(), cfg.AnalyticsDir(), true)
	require.NoError(t, err)
	_, err = st.BeeperReplacementsContext(ctx, store.BeeperReplacementRequest{SourceID: 1, Apply: true, Pairs: []store.BeeperReplacementPair{{OldID: 1, NewID: 3}, {OldID: 3, NewID: 2}}})
	require.NoError(t, err)
	refreshed, err := buildCacheScheduled(ctx, cfg.DatabaseDSN(), cfg.AnalyticsDir(), time.Hour, time.Now)
	require.NoError(t, err)
	assert.True(t, refreshed.IdentityOnly)
	assert.False(t, refreshed.Skipped)
	cached, err := query.NewDuckDBEngine(ctx, cfg.AnalyticsDir(), "", nil, query.DuckDBOptions{PolicyStore: st})
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, cached.Close()) })
	live := query.NewSQLiteEngine(st.DB())
	for _, engine := range []query.TextEngine{live, cached} {
		chats, err := engine.ListConversations(ctx, query.TextFilter{ParticipantIDs: []int64{3}})
		require.NoError(t, err)
		if assert.Len(t, chats, 1) {
			assert.EqualValues(t, 2, chats[0].ConversationID)
			assert.Equal(t, "Public", chats[0].Title)
			assert.Equal(t, "retained full", chats[0].LastPreview)
		}
		chats, err = engine.ListConversations(ctx, query.TextFilter{ParticipantIDs: []int64{2}})
		require.NoError(t, err)
		assert.Empty(t, chats)
	}
	timeline, err := cached.RelationshipTimeline(ctx, query.RelationshipTimelineRequest{CanonicalID: 1})
	require.NoError(t, err)
	require.Len(t, timeline.Rows, 1)
	assert.Equal(t, "Public", timeline.Rows[0].Title)
	assert.Equal(t, "retained full", timeline.Rows[0].Preview)
	explore := query.NewLiveExploreEngine(st.DB(), cfg.DatabaseDSN())
	t.Cleanup(func() { assert.NoError(t, explore.Close()) })
	for _, engine := range []query.EntryExplorer{explore, cached} {
		page, err := engine.Explore(ctx, query.ExploreRequest{})
		require.NoError(t, err)
		require.Len(t, page.Rows, 1)
		assert.Equal(t, "Public", page.Rows[0].Title)
		assert.Equal(t, "group_chat", page.Rows[0].ConversationType)
	}
	for _, view := range []string{"v_threads", "analytical_entries"} {
		rows, err := cached.QuerySQL(ctx, "SELECT conversation_title, conversation_type FROM "+view)
		require.NoError(t, err)
		assert.Equal(t, [][]any{{"Public", "group_chat"}}, rows.Rows, view)
	}
	require.NoError(t, st.SetConversationPolicyOverride(ctx, 1, "empty", "cold"))
	_, err = buildCacheScheduled(ctx, cfg.DatabaseDSN(), cfg.AnalyticsDir(), time.Hour, time.Now)
	require.NoError(t, err)
	chats, err := cached.ListConversations(ctx, query.TextFilter{ParticipantIDs: []int64{3}})
	require.NoError(t, err)
	assert.Empty(t, chats)
}
