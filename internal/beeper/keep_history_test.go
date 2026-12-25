package beeper

import (
	"database/sql"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil/beepertest"
)

// newCursorlessKeepHistoryChat archives one message, replaces the live history
// with msgs as a reinstall does, and re-anchors with keep-history. msgs must
// end in two events: the overlap scan reads only those, so recovery saves
// neither an anchor nor a cursor.
func newCursorlessKeepHistoryChat(t *testing.T, chatID string, base time.Time, msgs []beepertest.Message) (*beepertest.Server, *Importer) {
	t.Helper()
	f := beepertest.New(t)
	f.PageSize = 1
	f.AddChat(budgetTestChat(chatID, 1, base))
	imp, _, done := newTestImporter(t, f)
	t.Cleanup(done)
	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(t, err)

	ch := f.Chat(chatID)
	ch.Msgs = msgs
	ch.LastActivity = msgs[len(msgs)-1].Timestamp
	applied, err := imp.Reanchor(t.Context(), ReanchorOptions{
		AccountID: "signal", Apply: true, MaxOverlapPages: 2,
		Resolutions: map[string]AnchorResolution{chatID: {Kind: AnchorResolutionKeepHistory}},
	})
	require.NoError(t, err)
	require.Zero(t, applied.AnchorsArmed)
	require.Empty(t, latestBeeperState(t, imp).Chats[chatID].Newest)
	return f, imp
}

func keepHistoryTestMsg(id string, sortKey int, at time.Time) beepertest.Message {
	return beepertest.Message{ID: id, SortKey: sortKey, Timestamp: at, Text: id, SenderID: "@signal_ann:beeper.local", SenderName: "Ann"}
}

func keepHistoryTestEvent(id string, sortKey int, at time.Time) beepertest.Message {
	return beepertest.Message{ID: id, SortKey: sortKey, Timestamp: at, IsHidden: true, SenderID: "@signal_ann:beeper.local"}
}

// addBusyEventChat adds a chat holding only an event from today, so a run that
// visits it moves the discovery watermark without saving an anchor.
func addBusyEventChat(f *beepertest.Server) {
	busy := budgetTestChat("!busy:example.test", 1, time.Now().UTC().Truncate(time.Second))
	busy.Msgs[0].IsHidden = true
	f.AddChat(busy)
}

func archivedSourceMessageIDs(t *testing.T, imp *Importer, ids ...string) []string {
	t.Helper()
	src, err := imp.store.GetOrCreateSource(sourceTypeBeeper, "signal")
	require.NoError(t, err)
	archived, err := imp.store.ArchivedSourceMessageIDs(t.Context(), src.ID, ids)
	require.NoError(t, err)
	return slices.Sorted(maps.Keys(archived))
}

func requireChatNotVisited(t *testing.T, f *beepertest.Server, imp *Importer, chatID string) {
	t.Helper()
	f.ResetRequests()
	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(t, err)
	for _, req := range f.Requests() {
		path, _, _ := strings.Cut(req, "?")
		require.NotEqual(t, "/v1/chats/"+chatID, path, "a caught-up quiet chat must not be visited again")
	}
}

func TestReanchorKeepHistoryInterruptedWalkArchivesEveryNewerMessage(t *testing.T) {
	t.Parallel()
	const chatID = "!kept:example.test"
	for name, interrupt := range map[string]func(*testing.T, *beepertest.Server, *Importer, ImportOptions){
		"limit": func(t *testing.T, _ *beepertest.Server, imp *Importer, opts ImportOptions) {
			t.Helper()
			opts.Limit = 2
			_, err := imp.Import(t.Context(), opts)
			require.NoError(t, err)
		},
		"stop": func(t *testing.T, f *beepertest.Server, imp *Importer, opts ImportOptions) {
			t.Helper()
			f.Mu.Lock()
			f.PagesServed = 0
			f.Mu.Unlock()
			opts.ShouldStop = stopAfterMessagePages(f, 2)
			sum, err := imp.Import(t.Context(), opts)
			require.NoError(t, err)
			require.True(t, sum.Stopped)
		},
		"fetch failure": func(t *testing.T, f *beepertest.Server, imp *Importer, opts ImportOptions) {
			t.Helper()
			f.Mu.Lock()
			f.FailMessageListCursor[chatID] = "202"
			f.Mu.Unlock()
			_, err := imp.Import(t.Context(), opts)
			var partial *PartialSyncError
			require.ErrorAs(t, err, &partial)
			f.Mu.Lock()
			delete(f.FailMessageListCursor, chatID)
			f.Mu.Unlock()
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			assert := assert.New(t)
			base := time.Now().Add(-12 * 24 * time.Hour).UTC().Truncate(time.Second)
			f, imp := newCursorlessKeepHistoryChat(t, chatID, base, []beepertest.Message{
				keepHistoryTestMsg("skipped", 100, base.Add(time.Minute)),
				keepHistoryTestEvent("event-0", 101, base.Add(2*time.Minute)),
				keepHistoryTestEvent("event-1", 102, base.Add(3*time.Minute)),
			})
			ids := []string{"skipped"}
			for i := range 4 {
				m := keepHistoryTestMsg(fmt.Sprintf("new-%d", i), 200+i, base.Add(time.Duration(10+i)*time.Minute))
				if i == 3 {
					m.LinkedMessageID = "new-0" // archived only by the resumed walk
				}
				f.AppendMsg(chatID, m)
				ids = append(ids, m.ID)
			}
			addBusyEventChat(f)

			opts := ImportOptions{AccountID: "signal", NoMedia: true}
			interrupt(t, f, imp, opts)
			require.Equal([]string{"new-2", "new-3"}, archivedSourceMessageIDs(t, imp, ids...))

			_, err := imp.Import(t.Context(), opts)
			require.NoError(err)
			assert.Equal([]string{"new-0", "new-1", "new-2", "new-3"}, archivedSourceMessageIDs(t, imp, ids...),
				"the next sync must fetch the rest and keep skipping the older history")
			var parent sql.NullString
			require.NoError(imp.store.DB().QueryRowContext(t.Context(), `
				SELECT p.source_message_id FROM messages m LEFT JOIN messages p ON p.id = m.reply_to_message_id
				WHERE m.source_message_id = 'new-3'`).Scan(&parent))
			assert.Equal("new-0", parent.String)
			requireChatNotVisited(t, f, imp, chatID)
		})
	}
}

// Events save no anchor, so a walk that stops among them has no verified
// position. It must still resume after another chat moves the watermark past
// the kept chat.
func TestReanchorKeepHistoryResumesBehindEventsAfterLimit(t *testing.T) {
	t.Parallel()
	const chatID = "!kept:example.test"
	for name, behindEvents := range map[string][]string{
		"messages behind the events": {"new-0", "new-1"},
		"only events":                {},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			assert := assert.New(t)
			base := time.Now().Add(-12 * 24 * time.Hour).UTC().Truncate(time.Second)
			f, imp := newCursorlessKeepHistoryChat(t, chatID, base, []beepertest.Message{
				keepHistoryTestEvent("event-0", 101, base.Add(2*time.Minute)),
				keepHistoryTestEvent("event-1", 102, base.Add(3*time.Minute)),
			})
			for i, id := range behindEvents {
				f.AppendMsg(chatID, keepHistoryTestMsg(id, 200+i, base.Add(time.Duration(10+i)*time.Minute)))
			}
			for i := range 3 {
				f.AppendMsg(chatID, keepHistoryTestEvent(fmt.Sprintf("later-event-%d", i), 300+i, base.Add(time.Duration(20+i)*time.Minute)))
			}
			addBusyEventChat(f)

			opts := ImportOptions{AccountID: "signal", NoMedia: true}
			limited := opts
			limited.Limit = 2
			sum, err := imp.Import(t.Context(), limited)
			require.NoError(err)
			require.Zero(sum.MessagesAdded)

			// This message arrives above the saved position, in a chat that is
			// already too quiet to be listed.
			f.AppendMsg(chatID, keepHistoryTestMsg("late", 400, base.Add(30*time.Minute)))
			_, err = imp.Import(t.Context(), opts)
			require.NoError(err)
			assert.Subset(archivedSourceMessageIDs(t, imp, "new-0", "new-1", "late"), behindEvents,
				"the next sync must resume behind the events")
			_, err = imp.Import(t.Context(), opts)
			require.NoError(err)
			assert.ElementsMatch(append([]string{"late"}, behindEvents...),
				archivedSourceMessageIDs(t, imp, "new-0", "new-1", "late"))
			requireChatNotVisited(t, f, imp, chatID)
		})
	}
}

func TestReanchorKeepHistoryWalkResumesAfterChatReturns(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	const chatID, other = "!kept:example.test", "!other:example.test"
	base := time.Now().Add(-12 * 24 * time.Hour).UTC().Truncate(time.Second)
	f, imp := newCursorlessKeepHistoryChat(t, chatID, base, []beepertest.Message{
		keepHistoryTestEvent("event-0", 101, base.Add(2*time.Minute)),
		keepHistoryTestEvent("event-1", 102, base.Add(3*time.Minute)),
	})
	for i := range 4 {
		f.AppendMsg(chatID, keepHistoryTestMsg(fmt.Sprintf("new-%d", i), 200+i, base.Add(time.Duration(10+i)*time.Minute)))
	}
	f.AddChat(budgetTestChat(other, 1, time.Now().UTC().Truncate(time.Second)))
	opts := ImportOptions{AccountID: "signal", NoMedia: true}
	limited := opts
	limited.Limit = 2
	_, err := imp.Import(t.Context(), limited)
	require.NoError(err)

	f.Mu.Lock()
	all := f.Chats
	f.Chats = all[1:]
	f.Mu.Unlock()
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	require.True(latestBeeperState(t, imp).Chats[chatID].Gone)

	f.Mu.Lock()
	f.Chats = all
	f.Mu.Unlock()
	f.AppendMsg(chatID, keepHistoryTestEvent("return", 300, time.Now().UTC().Truncate(time.Second)))
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	require.Equal([]string{"new-0", "new-1", "new-2", "new-3"},
		archivedSourceMessageIDs(t, imp, "new-0", "new-1", "new-2", "new-3"))
}

// Hidden events have no archived row, so each recheck of recent messages counts
// them again. They must not hold back a walk that a limited run left behind.
func TestReanchorKeepHistoryWalkAdvancesUnderSameLimit(t *testing.T) {
	t.Parallel()
	const chatID = "!kept:example.test"
	now := time.Now().UTC().Truncate(time.Second)
	base := now.Add(-12 * 24 * time.Hour)
	f, imp := newCursorlessKeepHistoryChat(t, chatID, base, []beepertest.Message{
		keepHistoryTestEvent("event-0", 101, base.Add(2*time.Minute)),
		keepHistoryTestEvent("event-1", 102, base.Add(3*time.Minute)),
	})
	want := make([]string, 0, 6)
	for i := range 6 {
		id := fmt.Sprintf("new-%d", i)
		f.AppendMsg(chatID, keepHistoryTestMsg(id, 200+i, base.Add(time.Duration(10+i)*time.Minute)))
		want = append(want, id)
	}
	opts := ImportOptions{AccountID: "signal", NoMedia: true, Limit: 3}
	_, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	for i := range 4 {
		f.AppendMsg(chatID, keepHistoryTestEvent(fmt.Sprintf("recent-%d", i), 300+i, now.Add(time.Duration(i-10)*time.Minute)))
	}
	for range 6 {
		_, err = imp.Import(t.Context(), opts)
		require.NoError(t, err)
	}
	require.Equal(t, want, archivedSourceMessageIDs(t, imp, want...))
}

// A keep-history walk leaves the chat Done, so a reply can wait for a parent
// that only the rest of the walk archives.
func TestFlushRepliesWaitsForKeepHistoryWalk(t *testing.T) {
	t.Parallel()
	imp, _, done := newTestImporter(t, beepertest.New(t))
	defer done()
	cs := &ChatState{Done: true, UnverifiedBackfillCursor: "200", PendingReplies: [][2]string{{"reply", "parent"}}}
	imp.flushReplies(t.Context(), &chatScope{cs: cs}, &ImportSummary{})
	assert.Len(t, cs.PendingReplies, 1)
}
