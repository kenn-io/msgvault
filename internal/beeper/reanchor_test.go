package beeper_test

import (
	"database/sql"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeper"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/beepertest"
)

func TestReanchorPreservesHistoryAcrossReassignedIDsAndCollisions(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	now := time.Now().UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!c1:beeper.local", AccountID: "signal", Network: "Signal", Title: "Direct", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "fullName": "Me", "isSelf": true},
			{"id": "@signal_alice:beeper.local", "fullName": "Alice", "phoneNumber": "+15551234567"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: now.Add(-10 * 24 * time.Hour), Text: "ancient message", SenderID: "@signal_alice:beeper.local", SenderName: "Alice"},
			{ID: "2", SortKey: 2, Timestamp: now.Add(-2 * time.Hour), Text: "deleted upstream", SenderID: "@me:beeper.local", SenderName: "Me", IsSender: true},
			{ID: "3", SortKey: 3, Timestamp: now.Add(-1 * time.Hour), Text: "overlap one", SenderID: "@signal_alice:beeper.local", SenderName: "Alice"},
			{ID: "4", SortKey: 4, Timestamp: now.Add(-30 * time.Minute), Text: "overlap two", SenderID: "@me:beeper.local", SenderName: "Me", IsSender: true},
		},
		LastActivity: now.Add(-30 * time.Minute),
	})
	f.AddChat(&beepertest.Chat{
		ID: "!gone:beeper.local", AccountID: "signal", Network: "Signal", Title: "Gone Chat", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "fullName": "Me", "isSelf": true},
			{"id": "@signal_bob:beeper.local", "fullName": "Bob"},
		},
		Msgs: []beepertest.Message{
			{ID: "5", SortKey: 5, Timestamp: now.Add(-48 * time.Hour), Text: "preserved from gone chat", SenderID: "@signal_bob:beeper.local", SenderName: "Bob"},
		},
		LastActivity: now.Add(-48 * time.Hour),
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	srcBefore, err := st.GetSourceByTypeAndIdentifier(ctx, beeper.SourceTypeBeeper, "signal")
	require.NoError(err)

	// Simulate Beeper Desktop reinstall:
	// - !gone chat disappears at the source.
	// - In !c1, message "2" ("deleted upstream") was deleted upstream.
	// - Remaining messages get reassigned IDs, AND a brand-new post-reinstall
	//   message reuses old ID "5" (which belonged to !gone!) and old ID "2"
	//   (which belonged to the deleted message!).
	// - Alice also changed her display name; matching must still succeed on
	//   stable SenderID.
	f.Mu.Lock()
	f.Chats = []*beepertest.Chat{{
		ID: "!c1:beeper.local", AccountID: "signal", Network: "Signal", Title: "Renamed Direct", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "fullName": "Me", "isSelf": true},
			{"id": "@signal_alice:beeper.local", "fullName": "Alice Updated", "phoneNumber": "+15551234567"},
		},
		Msgs: []beepertest.Message{
			{ID: "500", SortKey: 500, Timestamp: now.Add(-10 * 24 * time.Hour), Text: "ancient message", SenderID: "@signal_alice:beeper.local", SenderName: "Alice Updated"},
			{ID: "501", SortKey: 501, Timestamp: now.Add(-1 * time.Hour), Text: "overlap one", SenderID: "@signal_alice:beeper.local", SenderName: "Alice Updated"},
			{ID: "502", SortKey: 502, Timestamp: now.Add(-30 * time.Minute), Text: "overlap two", SenderID: "@me:beeper.local", SenderName: "Me", IsSender: true},
			{ID: "5", SortKey: 503, Timestamp: now.Add(-10 * time.Minute), Text: "new msg colliding with gone ID", SenderID: "@signal_alice:beeper.local", SenderName: "Alice Updated"},
			{ID: "2", SortKey: 504, Timestamp: now.Add(-5 * time.Minute), Text: "new msg colliding with deleted ID", SenderID: "@me:beeper.local", SenderName: "Me", IsSender: true},
		},
		LastActivity: now.Add(-5 * time.Minute),
	}}
	f.Mu.Unlock()

	// First sync detects reassigned IDs and sets reanchor_required without
	// suggesting destructive account removal.
	_, err = imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.ErrorIs(err, beeper.ErrNeedsReanchor)
	assert.Contains(err.Error(), "sync-beeper reanchor")
	assert.NotContains(err.Error(), "remove and re-add")

	// Preview does not mutate the archive or clear the marker.
	preview, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: false})
	require.NoError(err)
	assert.False(preview.Applied)
	assert.True(preview.CanApply)
	assert.True(preview.ReanchorRequired)
	assert.Equal(1, preview.MatchedChats)
	assert.Equal(1, preview.GoneChats)
	assert.Equal(1, preview.AnchorsArmed)
	_, marked, err := st.GetArchiveMarker(ctx, store.BeeperReanchorMarkerKey(srcBefore.ID))
	require.NoError(err)
	assert.True(marked, "preview must not clear reanchor marker")

	// Apply commits atomically and clears the marker.
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: true})
	require.NoError(err)
	assert.True(applied.Applied)
	assert.False(applied.ReanchorRequired)
	assert.Equal(int64(5), applied.MessagesRetired)
	assert.Equal(int64(3), applied.MessagesRekeyed)
	assert.Positive(applied.SyncRunID)

	_, marked, err = st.GetArchiveMarker(ctx, store.BeeperReanchorMarkerKey(srcBefore.ID))
	require.NoError(err)
	assert.False(marked, "apply must clear reanchor marker")

	// Source identity is preserved.
	srcAfter, err := st.GetSourceByTypeAndIdentifier(ctx, beeper.SourceTypeBeeper, "signal")
	require.NoError(err)
	assert.Equal(srcBefore.ID, srcAfter.ID)

	// Follow-up sync imports ONLY the 2 new messages (even though they reuse
	// old IDs "5" and "2" and live inside the 24h reconcile window!) with zero
	// duplicates and zero overwritten history.
	sum, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(2), sum.MessagesAdded)

	// Repeat sync is a clean no-op.
	sum2, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(0), sum2.MessagesAdded)
	assert.Equal(int64(0), sum2.MessagesUpdated)

	// Repeat reanchor is idempotent.
	reapply, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: true})
	require.NoError(err)
	assert.True(reapply.Applied)

	// Verify every single archived message survived (5 original + 2 new = 7),
	// with zero duplicates and zero overwrites.
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`
		SELECT b.body_text
		FROM messages m
		JOIN message_bodies b ON b.message_id = m.id
		WHERE m.source_id = ?
		ORDER BY m.sent_at ASC, m.id ASC
	`), srcBefore.ID)
	require.NoError(err)
	defer func() { _ = rows.Close() }()
	var bodies []string
	for rows.Next() {
		var body string
		require.NoError(rows.Scan(&body))
		bodies = append(bodies, body)
	}
	require.NoError(rows.Err())
	assert.Equal([]string{
		"ancient message",
		"preserved from gone chat",
		"deleted upstream",
		"overlap one",
		"overlap two",
		"new msg colliding with gone ID",
		"new msg colliding with deleted ID",
	}, bodies)
}

func TestReanchorRecoversWhenFiveMostRecentMessagesWereDeletedUpstream(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-72 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	msgs := make([]beepertest.Message, 0, 8)
	for i := range 8 {
		msgs = append(msgs, beepertest.Message{
			ID:         fmt.Sprintf("old-%d", i+1),
			SortKey:    i + 1,
			Timestamp:  base.Add(time.Duration(i) * time.Hour),
			Text:       fmt.Sprintf("message %d", i+1),
			SenderID:   "@signal_peer:beeper.local",
			SenderName: "Peer",
		})
	}
	f.AddChat(&beepertest.Chat{
		ID: "!c1:beeper.local", AccountID: "signal", Network: "Signal", Title: "Peer", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs:         msgs,
		LastActivity: msgs[len(msgs)-1].Timestamp,
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Reassign IDs AND delete the 5 newest archived messages upstream (old-4..old-8),
	// leaving old-1..old-3 plus one new message after reinstall.
	ch := f.Chat("!c1:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "new-1", SortKey: 101, Timestamp: msgs[0].Timestamp, Text: msgs[0].Text, SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-2", SortKey: 102, Timestamp: msgs[1].Timestamp, Text: msgs[1].Text, SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-3", SortKey: 103, Timestamp: msgs[2].Timestamp, Text: msgs[2].Text, SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-9", SortKey: 104, Timestamp: base.Add(10 * time.Hour), Text: "after reinstall", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	ch.LastActivity = base.Add(10 * time.Hour)

	// Sync fails with the exact "none of the 5 most recently archived messages
	// resolve" condition.
	_, err = imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.ErrorIs(err, beeper.ErrNeedsReanchor)
	assert.Contains(err.Error(), "none of the 5 most recently archived messages resolve")

	// Reanchor scans past the 5 deleted messages and anchors on message 3 ("new-3").
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: true})
	require.NoError(err)
	assert.True(applied.Applied)
	assert.Equal(1, applied.MatchedChats)
	require.Len(applied.Chats, 1)
	require.NotNil(applied.Chats[0].Anchor)
	assert.Equal("new-3", applied.Chats[0].Anchor.LiveMessageID)

	// Next sync fetches only "after reinstall" and preserves all 5 deleted
	// messages (8 original + 1 new = 9).
	sum, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(1), sum.MessagesAdded)

	var count int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE message_type = 'beeper'`).Scan(&count))
	assert.Equal(9, count)
}

func TestReanchorRequiresOperatorResolutionOnAmbiguousMatches(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	ts := time.Now().Add(-2 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!ambig:beeper.local", AccountID: "signal", Network: "Signal", Title: "Ambig", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "old-1", SortKey: 1, Timestamp: ts.Add(-time.Minute), Text: "earlier", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "old-2", SortKey: 2, Timestamp: ts, Text: "ok", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: ts,
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Reinstall produces two identical live messages at the same timestamp.
	ch := f.Chat("!ambig:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "new-1", SortKey: 10, Timestamp: ts.Add(-time.Minute), Text: "earlier", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-2a", SortKey: 11, Timestamp: ts, Text: "ok", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-2b", SortKey: 12, Timestamp: ts, Text: "ok", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-3", SortKey: 13, Timestamp: ts.Add(time.Minute), Text: "after", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	ch.LastActivity = ts.Add(time.Minute)

	_, err = imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.ErrorIs(err, beeper.ErrNeedsReanchor)

	// Preview reports ambiguity with both candidates; Apply refuses without
	// writing anything.
	preview, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: false})
	require.NoError(err)
	assert.False(preview.CanApply)
	assert.Equal(1, preview.AmbiguousChats)
	require.Len(preview.Chats, 1)
	assert.Equal(beeper.ReanchorChatAmbiguous, preview.Chats[0].Status)
	assert.Len(preview.Chats[0].Candidates, 2)

	_, err = imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: true})
	require.ErrorIs(err, beeper.ErrReanchorNeedsResolution)

	// Source is still marked and original source_message_ids are untouched.
	src, err := st.GetSourceByTypeAndIdentifier(ctx, beeper.SourceTypeBeeper, "signal")
	require.NoError(err)
	_, marked, err := st.GetArchiveMarker(ctx, store.BeeperReanchorMarkerKey(src.ID))
	require.NoError(err)
	assert.True(marked)

	// Operator resolves explicitly with --anchor '!ambig:beeper.local=new-2b'.
	chatID, res, err := beeper.ParseAnchorResolution("!ambig:beeper.local=new-2b")
	require.NoError(err)
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID:   "signal",
		Apply:       true,
		Resolutions: map[string]beeper.AnchorResolution{chatID: res},
	})
	require.NoError(err)
	assert.True(applied.Applied)
	assert.Equal(1, applied.ResolvedChats)

	sum, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(1), sum.MessagesAdded)
}

func TestReanchorNeverGuessesFromDisplayNameOrChatTitle(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	ts := time.Now().Add(-3 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!room1:beeper.local", AccountID: "signal", Network: "Signal", Title: "Shared Name", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_alice_1:beeper.local", "fullName": "Alice"},
		},
		Msgs: []beepertest.Message{
			{ID: "old-1", SortKey: 1, Timestamp: ts, Text: "hello", SenderID: "@signal_alice_1:beeper.local", SenderName: "Alice"},
		},
		LastActivity: ts,
	})

	imp, _, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Live Beeper has the SAME chat title and SAME sender display name "Alice"
	// and SAME timestamp and text, but a DIFFERENT stable SenderID!
	ch := f.Chat("!room1:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "new-1", SortKey: 10, Timestamp: ts, Text: "hello", SenderID: "@signal_alice_2:beeper.local", SenderName: "Alice"},
	}
	// Also add another chat with the same Title "Shared Name" and same SenderID
	// but a DIFFERENT stable ChatID.
	f.AddChat(&beepertest.Chat{
		ID: "!room2:beeper.local", AccountID: "signal", Network: "Signal", Title: "Shared Name", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_alice_1:beeper.local", "fullName": "Alice"},
		},
		Msgs: []beepertest.Message{
			{ID: "other-1", SortKey: 20, Timestamp: ts, Text: "hello", SenderID: "@signal_alice_1:beeper.local", SenderName: "Alice"},
		},
		LastActivity: ts,
	})

	preview, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: false})
	require.NoError(err)
	assert.False(preview.CanApply)
	assert.Equal(0, preview.MatchedChats)
	assert.Equal(1, preview.UnresolvedChats)
	require.Len(preview.Chats, 1)
	assert.Equal("!room1:beeper.local", preview.Chats[0].ChatID)
	assert.Equal(beeper.ReanchorChatUnresolved, preview.Chats[0].Status)
}

func TestRepeatSyncWhileReanchorRequiredReportsPausedWithoutAddingFailedRuns(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	f := beepertest.New(t)
	f.AddChat(beeper.E2eChat())
	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	sourceID := beeper.ReassignFirstAnchor(t, f, imp, st)

	// First failing sync records the failure and sets the reanchor marker.
	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.ErrorIs(err, beeper.ErrNeedsReanchor)

	var failedRunsBefore int
	require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(
		`SELECT COUNT(*) FROM sync_runs WHERE source_id = ? AND status = 'failed'`), sourceID).Scan(&failedRunsBefore))
	assert.Equal(1, failedRunsBefore)

	// Repeat scheduled sync pauses immediately without calling Beeper or
	// creating another failed sync run.
	f.ResetRequests()
	sumSched, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true, Scheduled: true})
	var pausedErr *beeper.ReanchorPausedError
	require.ErrorAs(err, &pausedErr)
	require.ErrorIs(err, beeper.ErrNeedsReanchor)
	assert.True(sumSched.ReanchorRequired)
	assert.Empty(f.Requests(), "scheduled sync of a paused account must not call Beeper")

	// Repeat manual sync probes anchors read-only and reports paused without
	// creating another failed sync run.
	sumManual, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.ErrorAs(err, &pausedErr)
	require.ErrorIs(err, beeper.ErrNeedsReanchor)
	assert.True(sumManual.ReanchorRequired)

	var failedRunsAfter int
	require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(
		`SELECT COUNT(*) FROM sync_runs WHERE source_id = ? AND status = 'failed'`), sourceID).Scan(&failedRunsAfter))
	assert.Equal(failedRunsBefore, failedRunsAfter, "repeat syncs must not accumulate failed sync runs")
}

func TestReanchorBoundedOverlapWindowTruncationRequiresResolution(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-12 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.PageSize = 2
	f.AddChat(&beepertest.Chat{
		ID: "!busy:beeper.local", AccountID: "signal", Network: "Signal", Title: "Busy", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "old-1", SortKey: 1, Timestamp: base, Text: "archived msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base,
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Reinstall + 6 newer messages (> MaxOverlapPages=2 * pageSize=2 = 4).
	ch := f.Chat("!busy:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "new-1", SortKey: 10, Timestamp: base, Text: "archived msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	for i := range 6 {
		ch.Msgs = append(ch.Msgs, beepertest.Message{
			ID:         fmt.Sprintf("newer-%d", i+1),
			SortKey:    11 + i,
			Timestamp:  base.Add(time.Duration(i+1) * time.Hour),
			Text:       fmt.Sprintf("new %d", i+1),
			SenderID:   "@signal_peer:beeper.local",
			SenderName: "Peer",
		})
	}
	ch.LastActivity = base.Add(6 * time.Hour)

	preview, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", MaxOverlapPages: 2})
	require.NoError(err)
	assert.False(preview.CanApply)
	require.Len(preview.Chats, 1)
	assert.Equal(beeper.ReanchorChatUnresolved, preview.Chats[0].Status)
	assert.True(preview.Chats[0].OverlapTruncated)

	// Operator can resolve with keep-history without deleting archived history.
	chatID, res, err := beeper.ParseAnchorResolution("!busy:beeper.local=keep-history")
	require.NoError(err)
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID:       "signal",
		Apply:           true,
		MaxOverlapPages: 2,
		Resolutions:     map[string]beeper.AnchorResolution{chatID: res},
	})
	require.NoError(err)
	assert.True(applied.Applied)

	// Next sync appends only messages newer than the head, preserving archived msg.
	f.AppendMsg("!busy:beeper.local", beepertest.Message{
		ID: "after-head", SortKey: 99, Timestamp: base.Add(8 * time.Hour),
		Text: "after keep-history", SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
	})
	sum, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(1), sum.MessagesAdded)

	var count int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE message_type = 'beeper'`).Scan(&count))
	assert.Equal(2, count)
}

func TestReanchorManyArchivedToOneLiveRequiresExplicitPair(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	ts := time.Now().Add(-3 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!dup:beeper.local", AccountID: "signal", Network: "Signal", Title: "Dup", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "old-1", SortKey: 1, Timestamp: ts, Text: "ok", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "old-2", SortKey: 2, Timestamp: ts, Text: "ok", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: ts,
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// One of the two identical messages was deleted upstream and IDs reassigned.
	ch := f.Chat("!dup:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "live-1", SortKey: 20, Timestamp: ts, Text: "ok", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}

	preview, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal"})
	require.NoError(err)
	assert.False(preview.CanApply)
	assert.Equal(1, preview.AmbiguousChats)
	require.Len(preview.Chats[0].Candidates, 2)

	// Passing bare live ID without archived DB ID must still fail because two
	// archived messages match live-1.
	chatID, bareRes, err := beeper.ParseAnchorResolution("!dup:beeper.local=live-1")
	require.NoError(err)
	_, err = imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID:   "signal",
		Apply:       true,
		Resolutions: map[string]beeper.AnchorResolution{chatID: bareRes},
	})
	require.ErrorContains(err, "<archivedID>:live-1")

	// Passing explicit <archivedID>:<liveID> succeeds and preserves both archived rows.
	chosen := preview.Chats[0].Candidates[0]
	chatID, pairRes, err := beeper.ParseAnchorResolution(fmt.Sprintf("!dup:beeper.local=%d:live-1", chosen.ArchivedMessageID))
	require.NoError(err)
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID:   "signal",
		Apply:       true,
		Resolutions: map[string]beeper.AnchorResolution{chatID: pairRes},
	})
	require.NoError(err)
	assert.True(applied.Applied)

	var count int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE message_type = 'beeper'`).Scan(&count))
	assert.Equal(2, count, "both historical archived messages must stay preserved")
}

func TestReanchorAllArchivedDeletedUpstreamRequiresExplicitConfirmationWhenZeroMatches(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-12 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!ephemeral:beeper.local", AccountID: "signal", Network: "Signal", Title: "Ephemeral", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "old-1", SortKey: 1, Timestamp: base, Text: "disappeared", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base,
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Upstream deleted old-1; live chat only has a strictly newer message.
	ch := f.Chat("!ephemeral:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "live-new", SortKey: 50, Timestamp: base.Add(10 * time.Hour), Text: "brand new", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	ch.LastActivity = base.Add(10 * time.Hour)

	// Zero matched anchors across the entire source blocks blind apply.
	preview, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal"})
	require.NoError(err)
	assert.False(preview.CanApply)
	assert.Equal(1, preview.NewerOnlyChats)
	assert.Contains(preview.BlockedReason, "no candidate anchor matched")

	// Explicit backfill confirmation preserves old-1 and syncs live-new.
	chatID, res, err := beeper.ParseAnchorResolution("!ephemeral:beeper.local=backfill")
	require.NoError(err)
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID:   "signal",
		Apply:       true,
		Resolutions: map[string]beeper.AnchorResolution{chatID: res},
	})
	require.NoError(err)
	assert.True(applied.Applied)

	sum, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(1), sum.MessagesAdded)

	var count int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE message_type = 'beeper'`).Scan(&count))
	assert.Equal(2, count, "deleted upstream message plus new message both preserved")
}

func TestReanchorEditedNewestArchivedRequiresResolution(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-6 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!edit:beeper.local", AccountID: "signal", Network: "Signal", Title: "Edit", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "older msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "2", SortKey: 2, Timestamp: base.Add(time.Minute), Text: "before edit", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base.Add(time.Minute),
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Reassign IDs and edit the newest archived message; an older message still
	// matches, plus a strictly newer message arrived. Auto-matching on the older
	// message would duplicate the edited newest message on the next sync.
	editAt := base.Add(2 * time.Minute)
	ch := f.Chat("!edit:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "new-1", SortKey: 101, Timestamp: base, Text: "older msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-2", SortKey: 102, Timestamp: base.Add(time.Minute), EditedTimestamp: &editAt, Text: "after edit", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-3", SortKey: 103, Timestamp: base.Add(5 * time.Minute), Text: "brand new", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	ch.LastActivity = base.Add(5 * time.Minute)

	preview, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal"})
	require.NoError(err)
	assert.False(preview.CanApply, "unmatched edited live message in overlap must require resolution")
	require.Len(preview.Chats, 1)
	assert.Equal(beeper.ReanchorChatUnresolved, preview.Chats[0].Status)
	assert.Contains(preview.Chats[0].Reason, "unmatched live")

	// Operator explicitly pairs archived #2 with live new-2; next sync imports
	// only new-3 without duplicating the edited message.
	var archID int64
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT id FROM messages WHERE source_message_id = '2'`).Scan(&archID))
	chatID, res, err := beeper.ParseAnchorResolution(fmt.Sprintf("!edit:beeper.local=%d:new-2", archID))
	require.NoError(err)
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID:   "signal",
		Apply:       true,
		Resolutions: map[string]beeper.AnchorResolution{chatID: res},
	})
	require.NoError(err)
	assert.True(applied.Applied)

	sum, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(1), sum.MessagesAdded)

	var count int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE message_type = 'beeper'`).Scan(&count))
	assert.Equal(3, count)
}

func TestReanchorMissingRawImageCannotMatchUnrelatedTextPlaceholder(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-3 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!img:beeper.local", AccountID: "signal", Network: "Signal", Title: "Img", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "stable older", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{
				ID: "2", SortKey: 2, Timestamp: base.Add(time.Minute), Type: "IMAGE", Text: "",
				SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
				Attachments: []map[string]any{{"id": "mxc://beeper.local/photo1", "type": "img", "mimeType": "image/png", "fileName": "a.png", "fileSize": 100}},
			},
		},
		LastActivity: base.Add(time.Minute),
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Simulate missing beeper_json on the archived image row (whose body text is "[image]").
	_, err = st.DB().ExecContext(ctx, `DELETE FROM message_raw WHERE message_id = (SELECT id FROM messages WHERE source_message_id = '2')`)
	require.NoError(err)

	// Image disappeared upstream; an unrelated plain TEXT message "[image]"
	// from the same sender sits 1 second later.
	ch := f.Chat("!img:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "new-1", SortKey: 101, Timestamp: base, Text: "stable older", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-text", SortKey: 102, Timestamp: base.Add(time.Minute + time.Second), Type: "TEXT", Text: "[image]", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	ch.LastActivity = base.Add(time.Minute + time.Second)

	preview, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal"})
	require.NoError(err)
	assert.False(preview.CanApply, "missing beeper_json must block automatic binding")
	require.Len(preview.Chats, 1)
	assert.Equal(beeper.ReanchorChatUnresolved, preview.Chats[0].Status)
	assert.Nil(preview.Chats[0].Anchor)
}

func TestReanchorAllGoneChatsCanBeConfirmedWithKeepHistory(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-4 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!gone:beeper.local", AccountID: "signal", Network: "Signal", Title: "Gone", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "archived only", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base,
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Remove the chat from Beeper entirely.
	f.Mu.Lock()
	f.Chats = nil
	f.Mu.Unlock()

	// Unconfirmed plan stays blocked when zero chats matched.
	preview, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal"})
	require.NoError(err)
	assert.False(preview.CanApply)
	assert.Equal(1, preview.GoneChats)

	// Message binding and backfill against a missing chat are rejected.
	chatID, msgRes, err := beeper.ParseAnchorResolution("!gone:beeper.local=999")
	require.NoError(err)
	_, err = imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Resolutions: map[string]beeper.AnchorResolution{chatID: msgRes}})
	require.ErrorContains(err, "no longer exists")

	chatID, bfRes, err := beeper.ParseAnchorResolution("!gone:beeper.local=backfill")
	require.NoError(err)
	_, err = imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Resolutions: map[string]beeper.AnchorResolution{chatID: bfRes}})
	require.ErrorContains(err, "no longer exists")

	// Explicit keep-history resolves the missing chat and unblocks re-anchor.
	chatID, keepRes, err := beeper.ParseAnchorResolution("!gone:beeper.local=keep-history")
	require.NoError(err)
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID:   "signal",
		Apply:       true,
		Resolutions: map[string]beeper.AnchorResolution{chatID: keepRes},
	})
	require.NoError(err)
	assert.True(applied.Applied)
	assert.Equal(1, applied.ResolvedChats)

	src, err := st.GetSourceByTypeAndIdentifier(ctx, beeper.SourceTypeBeeper, "signal")
	require.NoError(err)
	state, err := imp.LoadResumeState(ctx, src.ID, false)
	require.NoError(err)
	require.NotNil(state.Chats["!gone:beeper.local"])
	assert.True(state.Chats["!gone:beeper.local"].Done)
	assert.True(state.Chats["!gone:beeper.local"].Gone)

	var count int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE message_type = 'beeper'`).Scan(&count))
	assert.Equal(1, count)
}

func TestReanchorOverlapTruncationAfterMatchRequiresResolution(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-5 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.PageSize = 1
	f.AddChat(&beepertest.Chat{
		ID: "!trunc:beeper.local", AccountID: "signal", Network: "Signal", Title: "Trunc", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "ping", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base,
	})

	imp, _, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Page 1 (newest) holds a candidate match at base+1s; page 2 holds a second
	// candidate at base within the 2s tolerance window. With MaxOverlapPages=1,
	// scanning enters the interval on page 1 but stops before completing it.
	ch := f.Chat("!trunc:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "new-a", SortKey: 10, Timestamp: base, Text: "ping", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-b", SortKey: 11, Timestamp: base.Add(time.Second), Text: "ping", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	ch.LastActivity = base.Add(time.Second)

	preview, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", MaxOverlapPages: 1})
	require.NoError(err)
	assert.False(preview.CanApply, "truncated overlap scan must not accept a partial match as unique")
	require.Len(preview.Chats, 1)
	assert.Equal(beeper.ReanchorChatUnresolved, preview.Chats[0].Status)
	assert.True(preview.Chats[0].OverlapTruncated)
}

func TestReanchorPreservesUnfinishedBackfillAndTailProbeBoundary(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-6 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.PageSize = 2
	f.AddChat(&beepertest.Chat{
		ID: "!unfin:beeper.local", AccountID: "signal", Network: "Signal", Title: "Unfinished", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "msg 1", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "2", SortKey: 2, Timestamp: base.Add(time.Minute), Text: "msg 2", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "3", SortKey: 3, Timestamp: base.Add(2 * time.Minute), Text: "msg 3", LinkedMessageID: "1", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "4", SortKey: 4, Timestamp: base.Add(3 * time.Minute), Text: "msg 4", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base.Add(3 * time.Minute),
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	// Limited import archives only the newest 2 messages (3, 4), leaving Done=false.
	sum1, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", Limit: 2, NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(2), sum1.MessagesAdded)

	// Reassign IDs on all 4 messages.
	ch := f.Chat("!unfin:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "new-1", SortKey: 101, Timestamp: base, Text: "msg 1", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-2", SortKey: 102, Timestamp: base.Add(time.Minute), Text: "msg 2", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-3", SortKey: 103, Timestamp: base.Add(2 * time.Minute), Text: "msg 3", LinkedMessageID: "new-1", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-4", SortKey: 104, Timestamp: base.Add(3 * time.Minute), Text: "msg 4", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}

	// If archived window limit stops short of the chat's oldest archived message,
	// re-anchor refuses to silently mark the unfinished chat complete.
	shortPreview, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", ArchivedWindowLimit: 1})
	require.NoError(err)
	assert.False(shortPreview.CanApply)
	assert.Equal(beeper.ReanchorChatUnresolved, shortPreview.Chats[0].Status)

	// With full overlap verified, re-anchor preserves Done=false and sets Oldest
	// to new-3's sortKey so the next sync resumes into msg 1 and msg 2.
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: true})
	require.NoError(err)
	assert.True(applied.Applied)

	sum2, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(2), sum2.MessagesAdded, "resumed backfill must import only older unarchived messages")

	var count int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE message_type = 'beeper'`).Scan(&count))
	assert.Equal(4, count)

	// Rebuilt PendingReplies must link msg 3 ("new-3") to msg 1 ("new-1") once
	// the resumed backfill finishes.
	var parentID, childReplyTo int64
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT id FROM messages WHERE source_message_id = 'new-1'`).Scan(&parentID))
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COALESCE(reply_to_message_id, 0) FROM messages WHERE source_message_id = 'new-3'`).Scan(&childReplyTo))
	assert.Equal(parentID, childReplyTo, "pending reply buffered before re-anchor must resolve when resumed backfill archives its parent")
}

func TestReanchorReconnectsRetiredMessagesOnReactionAndFullSync(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-10 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!large:beeper.local", AccountID: "signal", Network: "Signal", Title: "Large", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "oldest msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "2", SortKey: 2, Timestamp: base.Add(time.Minute), Text: "second msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "3", SortKey: 3, Timestamp: base.Add(2 * time.Minute), Text: "third msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "4", SortKey: 4, Timestamp: base.Add(3 * time.Minute), Text: "fourth msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base.Add(3 * time.Minute),
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	var origMsg1ID int64
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT id FROM messages WHERE source_message_id = '1'`).Scan(&origMsg1ID))

	// Reassign IDs; reuse old ID "1" for a brand-new message at a later time.
	ch := f.Chat("!large:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "new-1", SortKey: 101, Timestamp: base, Text: "oldest msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-2", SortKey: 102, Timestamp: base.Add(time.Minute), Text: "second msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-3", SortKey: 103, Timestamp: base.Add(2 * time.Minute), Text: "third msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-4", SortKey: 104, Timestamp: base.Add(3 * time.Minute), Text: "fourth msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}

	// Re-anchor with a 2-message overlap window so msgs 1 and 2 stay retired
	// (msgvault-invalidated:*) while msgs 3 and 4 are rekeyed immediately.
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID:           "signal",
		Apply:               true,
		ArchivedWindowLimit: 2,
	})
	require.NoError(err)
	assert.True(applied.Applied)
	assert.Equal(int64(2), applied.MessagesRekeyed)

	// 1. Reaction arrives targeting retired msg 1 (now live ID "new-1").
	ch.Msgs[0].Reactions = []map[string]any{
		{"id": "r1", "participantID": "@me:beeper.local", "reactionKey": "👍", "emoji": true},
	}
	f.AppendMsg("!large:beeper.local", beepertest.Message{
		ID: "rx-event-1", SortKey: 105, Timestamp: base.Add(4 * time.Minute),
		Type: "REACTION", LinkedMessageID: "new-1", SenderID: "@me:beeper.local", IsSender: true,
	})
	// Also append a brand-new message reusing old pre-reanchor ID "1".
	f.AppendMsg("!large:beeper.local", beepertest.Message{
		ID: "1", SortKey: 106, Timestamp: base.Add(5 * time.Minute),
		Text: "reused old ID safely", SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
	})

	sumInc, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(1), sumInc.MessagesAdded, "only the brand-new message reusing ID 1 is added")
	assert.Equal(int64(1), sumInc.ReactionsRefreshed, "reaction target reconnected in place")

	// Verify BEFORE --full runs that the reaction refresh itself relinked the
	// original archived row to "new-1" and stored its reaction.
	var relinkedSourceID string
	require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT source_message_id FROM messages WHERE id = ?`), origMsg1ID).Scan(&relinkedSourceID))
	assert.Equal("new-1", relinkedSourceID, "reaction refresh must relink the retired archived row in place")
	var rxCount int
	require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT COUNT(*) FROM reactions WHERE message_id = ?`), origMsg1ID).Scan(&rxCount))
	assert.Equal(1, rxCount, "reaction must attach to the relinked archived row")

	// 2. Full sync re-walks every message including retired msg 2 ("new-2"):
	// must reconnect in place with zero duplicates.
	sumFull, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", Full: true, NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(0), sumFull.MessagesAdded, "full sync must reconnect retired messages without duplicating")

	var count int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE message_type = 'beeper'`).Scan(&count))
	assert.Equal(5, count, "4 original messages plus 1 brand-new message, zero duplicates")
}

func TestBackfillMediaHandlesRetiredSourceIDsWithoutDiscardingMarkers(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-10 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.SetAsset("mxc://beeper.local/img1", []byte("png-bytes"))
	f.AddChat(&beepertest.Chat{
		ID: "!media:beeper.local", AccountID: "signal", Network: "Signal", Title: "Media", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{
				ID: "1", SortKey: 1, Timestamp: base, Type: "IMAGE",
				SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
				Attachments: []map[string]any{{"id": "mxc://beeper.local/img1", "type": "img", "mimeType": "image/png", "fileName": "pic.png", "fileSize": 9}},
			},
			{ID: "2", SortKey: 2, Timestamp: base.Add(time.Minute), Text: "newer", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base.Add(time.Minute),
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	// Initial sync with NoMedia leaves a pending media marker on msg 1.
	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Reassign IDs and re-anchor only msg 2 (ArchivedWindowLimit: 1) so msg 1
	// stays retired with source_message_id = msgvault-invalidated:<id>.
	ch := f.Chat("!media:beeper.local")
	ch.Msgs = []beepertest.Message{
		{
			ID: "new-1", SortKey: 101, Timestamp: base, Type: "IMAGE",
			SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
			Attachments: []map[string]any{{"id": "mxc://beeper.local/img1", "type": "img", "mimeType": "image/png", "fileName": "pic.png", "fileSize": 9}},
		},
		{ID: "new-2", SortKey: 102, Timestamp: base.Add(time.Minute), Text: "newer", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	_, err = imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: true, ArchivedWindowLimit: 1})
	require.NoError(err)

	// BackfillMedia must download the attachment from retained beeper_json refs
	// instead of calling GetMessage with msgvault-invalidated:<id> and wiping markers.
	attDir := t.TempDir()
	sum, err := imp.BackfillMedia(ctx, beeper.ImportOptions{AccountID: "signal", AttachmentsDir: attDir})
	require.NoError(err)
	assert.Equal(int64(1), sum.AttachmentsDownloaded)

	var storedCount int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments WHERE content_hash IS NOT NULL AND content_hash <> ''`).Scan(&storedCount))
	assert.Equal(1, storedCount)
}

func TestReanchorFullSyncRejectsTwoLiveMatchingOneRetired(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-10 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.PageSize = 2
	f.AddChat(&beepertest.Chat{
		ID: "!bidir:beeper.local", AccountID: "signal", Network: "Signal", Title: "Bidir", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "ok", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "2", SortKey: 2, Timestamp: base.Add(time.Minute), Text: "recent", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base.Add(time.Minute),
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Re-anchor only msg 2 (ArchivedWindowLimit: 1), leaving msg 1 retired.
	// In live Beeper, TWO messages ("new-1a" and "new-1b") both match retired
	// msg 1 (even across a pageSize=2 page boundary!).
	ch := f.Chat("!bidir:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "new-1a", SortKey: 100, Timestamp: base, Text: "ok", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-1b", SortKey: 101, Timestamp: base, Text: "ok", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-2", SortKey: 102, Timestamp: base.Add(time.Minute), Text: "recent", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	_, err = imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: true, ArchivedWindowLimit: 1})
	require.NoError(err)

	// Full sync must not let whichever live message arrives first claim msg 1.
	sum, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", Full: true, NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(0), sum.MessagesAdded)
	assert.Equal(int64(0), sum.Errors, "ambiguous retired skips must not flag the sync run as failing")

	var skippedUncertain int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM sync_run_items WHERE status = 'skipped' AND error_kind = 'beeper_retired_match_uncertain'`).Scan(&skippedUncertain))
	assert.Equal(2, skippedUncertain, "both ambiguous live candidates must record a skipped sync run item instead of stealing the retired row")
	assert.Len(sum.SkippedRetiredMatches, 2, "summary must surface nonfatal skipped retired-match warnings")

	var retiredStillPresent int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE source_message_id LIKE 'msgvault-invalidated:%'`).Scan(&retiredStillPresent))
	assert.Equal(1, retiredStillPresent, "retired archived row must remain untouched until operator resolves ambiguity")
}

func TestReanchorCompletedChatOverWindowStillDiscoversOlderHistoryOnTailScan(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-12 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!tail:beeper.local", AccountID: "signal", Network: "Signal", Title: "Tail", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "msg 1", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "2", SortKey: 2, Timestamp: base.Add(time.Minute), Text: "msg 2", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "3", SortKey: 3, Timestamp: base.Add(2 * time.Minute), Text: "msg 3", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "4", SortKey: 4, Timestamp: base.Add(3 * time.Minute), Text: "msg 4", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base.Add(3 * time.Minute),
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Reassign IDs and add newly backfilled older history ("new-0") before msg 1.
	ch := f.Chat("!tail:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "new-0", SortKey: 100, Timestamp: base.Add(-time.Hour), Text: "newly added older msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-1", SortKey: 101, Timestamp: base, Text: "msg 1", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-2", SortKey: 102, Timestamp: base.Add(time.Minute), Text: "msg 2", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-3", SortKey: 103, Timestamp: base.Add(2 * time.Minute), Text: "msg 3", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-4", SortKey: 104, Timestamp: base.Add(3 * time.Minute), Text: "msg 4", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}

	// Re-anchor with ArchivedWindowLimit=2 (< 4 archived messages).
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: true, ArchivedWindowLimit: 2})
	require.NoError(err)
	assert.True(applied.Applied)

	// Verify cs.Oldest is preserved so tail scans still have a starting boundary.
	src, err := st.GetSourceByTypeAndIdentifier(ctx, beeper.SourceTypeBeeper, "signal")
	require.NoError(err)
	state, err := imp.LoadResumeState(ctx, src.ID, false)
	require.NoError(err)
	require.NotNil(state.Chats["!tail:beeper.local"])
	assert.NotEmpty(state.Chats["!tail:beeper.local"].Oldest)

	// Age LastTailScan past tailScanInterval to trigger a regular scheduled tail scan.
	state.LastTailScan = beeper.FormatWatermark(time.Now().Add(-48 * time.Hour))
	blob, err := state.Marshal()
	require.NoError(err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE sync_runs SET cursor_after = ? WHERE id = ?`), blob, applied.SyncRunID)
	require.NoError(err)

	sum, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(1), sum.ChatsReopened, "daily tail scan must reopen beyond the re-anchor window")
	assert.Equal(int64(1), sum.MessagesAdded, "only newly added older message is inserted; retired messages reconnect in place")

	var count int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE message_type = 'beeper'`).Scan(&count))
	assert.Equal(5, count)
}

func TestReanchorExplicitBackfillImportsEditedAndReconnectsUnchanged(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-6 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!bf:beeper.local", AccountID: "signal", Network: "Signal", Title: "Backfill", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "unchanged", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "2", SortKey: 2, Timestamp: base.Add(time.Minute), Text: "original text", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base.Add(time.Minute),
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Reassign IDs and edit msg 2 while keeping its original timestamp.
	editAt := base.Add(2 * time.Minute)
	ch := f.Chat("!bf:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "new-1", SortKey: 101, Timestamp: base, Text: "unchanged", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-2", SortKey: 102, Timestamp: base.Add(time.Minute), EditedTimestamp: &editAt, Text: "edited text", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}

	chatID, res, err := beeper.ParseAnchorResolution("!bf:beeper.local=backfill")
	require.NoError(err)
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID:   "signal",
		Apply:       true,
		Resolutions: map[string]beeper.AnchorResolution{chatID: res},
	})
	require.NoError(err)
	assert.True(applied.Applied)

	// Even if the operator runs --full after choosing --anchor <chat>=backfill,
	// the explicit backfill flag survives until backfill finishes: unchanged msg 1
	// reconnects in place AND edited live msg 2 imports separately.
	sum, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", Full: true, NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(0), sum.Errors)
	assert.Equal(int64(1), sum.MessagesUpdated, "unchanged retired msg 1 reconnected in place")
	assert.Equal(int64(1), sum.MessagesAdded, "edited live msg 2 imported separately under explicit backfill")

	var count int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE message_type = 'beeper'`).Scan(&count))
	assert.Equal(3, count)

	// ReanchorBackfill flag clears once backfill finishes.
	src, err := st.GetSourceByTypeAndIdentifier(ctx, beeper.SourceTypeBeeper, "signal")
	require.NoError(err)
	state, err := imp.LoadResumeState(ctx, src.ID, false)
	require.NoError(err)
	assert.True(state.Chats["!bf:beeper.local"].Done)
	assert.False(state.Chats["!bf:beeper.local"].ReanchorBackfill)
}

func TestReanchorUnreadableSavedProgressRequiresExplicitResolution(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-5 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!corrupt:beeper.local", AccountID: "signal", Network: "Signal", Title: "Corrupt", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "hello", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base,
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Corrupt the saved sync state JSON so completion status is unknown.
	src, err := st.GetSourceByTypeAndIdentifier(ctx, beeper.SourceTypeBeeper, "signal")
	require.NoError(err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE sync_runs SET cursor_after = '{not-json' WHERE source_id = ?`), src.ID)
	require.NoError(err)

	ch := f.Chat("!corrupt:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "new-1", SortKey: 101, Timestamp: base, Text: "hello", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}

	preview, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal"})
	require.NoError(err)
	assert.False(preview.CanApply, "unreadable saved progress must not silently assume completed backfill")
	require.Len(preview.Chats, 1)
	assert.Equal(beeper.ReanchorChatUnresolved, preview.Chats[0].Status)
	assert.Contains(preview.Chats[0].Reason, "could not be read")
}

func TestReanchorRejectsIndistinguishableMessagesAcrossArchivedCutoff(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-6 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!cutoff:beeper.local", AccountID: "signal", Network: "Signal", Title: "Cutoff", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "ok", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "2", SortKey: 2, Timestamp: base, Text: "ok", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "3", SortKey: 3, Timestamp: base.Add(5 * time.Minute), Text: "latest", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base.Add(5 * time.Minute),
	})

	imp, _, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Reassign IDs and delete one of the two identical messages straddling the
	// ArchivedWindowLimit=2 cutoff (rows #2 and #1). Re-anchor must inspect the
	// boundary neighborhood and report ambiguity instead of misbinding.
	ch := f.Chat("!cutoff:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "new-ok", SortKey: 101, Timestamp: base, Text: "ok", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-3", SortKey: 103, Timestamp: base.Add(5 * time.Minute), Text: "latest", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}

	preview, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", ArchivedWindowLimit: 2})
	require.NoError(err)
	assert.False(preview.CanApply, "indistinguishable messages across the archived cutoff must require explicit resolution")
	require.Len(preview.Chats, 1)
	assert.Equal(beeper.ReanchorChatAmbiguous, preview.Chats[0].Status)
}

func TestReanchorExplicitAnchorMatchingBoundaryRow(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-6 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!banchor:beeper.local", AccountID: "signal", Network: "Signal", Title: "BoundaryAnchor", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "boundary-msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "2", SortKey: 2, Timestamp: base.Add(500 * time.Millisecond), Text: "core-older", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "3", SortKey: 3, Timestamp: base.Add(5 * time.Minute), Text: "core-newer", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base.Add(5 * time.Minute),
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Reassign IDs and make the boundary archived row (msg 1, outside
	// ArchivedWindowLimit=2) match two live messages so preview recommends
	// `--anchor !banchor:beeper.local=<liveID>` where <liveID> uniquely matches
	// index 2 (beyond coreCount=2).
	ch := f.Chat("!banchor:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "new-b1", SortKey: 101, Timestamp: base, Text: "boundary-msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-b2", SortKey: 102, Timestamp: base, Text: "boundary-msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-2", SortKey: 103, Timestamp: base.Add(500 * time.Millisecond), Text: "core-older", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-3", SortKey: 104, Timestamp: base.Add(5 * time.Minute), Text: "core-newer", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}

	preview, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", ArchivedWindowLimit: 2})
	require.NoError(err)
	assert.False(preview.CanApply)
	require.Len(preview.Chats, 1)
	assert.Equal(beeper.ReanchorChatAmbiguous, preview.Chats[0].Status)
	require.True(strings.HasPrefix(preview.Chats[0].ResolutionHint, "--anchor "))

	anchorSpec := strings.TrimPrefix(preview.Chats[0].ResolutionHint, "--anchor ")
	chatID, res, err := beeper.ParseAnchorResolution(anchorSpec)
	require.NoError(err)
	assert.Equal(int64(0), res.ArchivedMessageID, "preview recommends live-ID-only resolution when live message uniquely matches one archived row")

	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID:           "signal",
		Apply:               true,
		ArchivedWindowLimit: 2,
		Resolutions:         map[string]beeper.AnchorResolution{chatID: res},
	})
	require.NoError(err)
	assert.True(applied.CanApply)
	assert.True(applied.Applied)
	require.Len(applied.Chats, 1)
	assert.Equal(beeper.ReanchorChatResolved, applied.Chats[0].Status)
	assert.Equal(3, applied.Chats[0].OverlapMatched, "boundary anchor plus both core overlap rows rekeyed")

	var boundarySourceID string
	require.NoError(st.DB().QueryRowContext(ctx, `
		SELECT m.source_message_id
		FROM messages m
		JOIN message_bodies mb ON mb.message_id = m.id
		WHERE mb.body_text = 'boundary-msg'
	`).Scan(&boundarySourceID))
	assert.Equal(res.LiveMessageID, boundarySourceID)
}

func TestReanchorExplicitPairOnTruncatedScanDoesNotAutoRekeyOtherRows(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-6 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.PageSize = 2
	f.AddChat(&beepertest.Chat{
		ID: "!trunc:beeper.local", AccountID: "signal", Network: "Signal", Title: "Truncated", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "dup-text", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "2", SortKey: 2, Timestamp: base.Add(5 * time.Minute), Text: "anchor-msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base.Add(5 * time.Minute),
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	var arch2ID int64
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT id FROM messages WHERE source_message_id = '2'`).Scan(&arch2ID))

	// Reassign IDs with an unscanned duplicate of "dup-text" on page 2 while
	// MaxLivePages=1 only scans page 1 ("new-2" and "new-1b").
	ch := f.Chat("!trunc:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "new-1a", SortKey: 101, Timestamp: base, Text: "dup-text", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-1b", SortKey: 102, Timestamp: base, Text: "dup-text", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-2", SortKey: 103, Timestamp: base.Add(5 * time.Minute), Text: "anchor-msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}

	chatID, res, err := beeper.ParseAnchorResolution(fmt.Sprintf("!trunc:beeper.local=%d:new-2", arch2ID))
	require.NoError(err)

	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID:       "signal",
		Apply:           true,
		MaxOverlapPages: 1,
		Resolutions:     map[string]beeper.AnchorResolution{chatID: res},
	})
	require.NoError(err)
	assert.True(applied.Applied)
	require.Len(applied.Chats, 1)
	assert.Equal(1, applied.Chats[0].OverlapMatched, "truncated scan must bind only the explicitly resolved pair")

	var msg1SourceID, msg2SourceID string
	require.NoError(st.DB().QueryRowContext(ctx, `
		SELECT m.source_message_id FROM messages m
		JOIN message_bodies mb ON mb.message_id = m.id WHERE mb.body_text = 'dup-text'
	`).Scan(&msg1SourceID))
	require.NoError(st.DB().QueryRowContext(ctx, `
		SELECT m.source_message_id FROM messages m
		JOIN message_bodies mb ON mb.message_id = m.id WHERE mb.body_text = 'anchor-msg'
	`).Scan(&msg2SourceID))
	assert.Equal("new-2", msg2SourceID)
	assert.True(strings.HasPrefix(msg1SourceID, "msgvault-invalidated:"), "unverified pair on truncated scan must stay retired, got %q", msg1SourceID)
}

func TestReanchorPreservesProviderOrderAcrossTiedNumericIDsForTailProbe(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-10 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.PageSize = 1
	f.AddChat(&beepertest.Chat{
		ID: "!tied:beeper.local", AccountID: "signal", Network: "Signal", Title: "TiedIDs", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "old-99", SortKey: 1, Timestamp: base, Text: "msg 99", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "old-100", SortKey: 2, Timestamp: base, Text: "msg 100", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "old-101", SortKey: 3, Timestamp: base.Add(time.Minute), Text: "msg 101", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base.Add(time.Minute),
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Reassign live IDs across a numeric string-length boundary ("99" vs "100")
	// sharing the exact same timestamp. Text sorting ("100" < "99") would pick
	// cursor 100 instead of 99, causing probeChatTail with pageSize=1 to see
	// only already-archived "99" and never discover older history.
	ch := f.Chat("!tied:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "99", SortKey: 99, Timestamp: base, Text: "msg 99", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "100", SortKey: 100, Timestamp: base, Text: "msg 100", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "101", SortKey: 101, Timestamp: base.Add(time.Minute), Text: "msg 101", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}

	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: true})
	require.NoError(err)
	assert.True(applied.Applied)

	src, err := st.GetSourceByTypeAndIdentifier(ctx, beeper.SourceTypeBeeper, "signal")
	require.NoError(err)
	state, err := imp.LoadResumeState(ctx, src.ID, false)
	require.NoError(err)
	assert.Equal("99", state.Chats["!tied:beeper.local"].Oldest, "oldest matched cursor must follow provider pagination order, not string ID sort")

	// Prepend older history behind "99" and trigger a scheduled tail scan.
	f.PrependMsgs("!tied:beeper.local", beepertest.Message{
		ID: "98", SortKey: 98, Timestamp: base.Add(-time.Hour), Text: "older 98", SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
	})
	state.LastTailScan = ""
	stateJSON, err := state.Marshal()
	require.NoError(err)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE sync_runs SET cursor_after = ? WHERE source_id = ?`), stateJSON, src.ID)
	require.NoError(err)

	sum, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(1), sum.MessagesAdded, "tail probe must discover older message 98 behind tied cursor 99")

	var count int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE message_type = 'beeper'`).Scan(&count))
	assert.Equal(4, count)
}

func TestReanchorUnfinishedChatFetchesBothOlderAndNewerWithActiveSecondChat(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	now := time.Now().UTC().Truncate(time.Second)
	oldBase := now.Add(-48 * time.Hour)
	f := beepertest.New(t)
	f.PageSize = 2
	f.AddChat(&beepertest.Chat{
		ID: "!unfin-gap:beeper.local", AccountID: "signal", Network: "Signal", Title: "UnfinishedGap", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: oldBase, Text: "old 1", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "2", SortKey: 2, Timestamp: oldBase.Add(time.Minute), Text: "old 2", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "3", SortKey: 3, Timestamp: oldBase.Add(2 * time.Minute), Text: "mid 3", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "4", SortKey: 4, Timestamp: oldBase.Add(3 * time.Minute), Text: "mid 4", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: oldBase.Add(3 * time.Minute),
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	// Limited import leaves !unfin-gap unfinished (Done=false) with only 3 and 4.
	sum1, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", Limit: 2, NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(2), sum1.MessagesAdded)

	// Reassign IDs, add a newer message to !unfin-gap whose timestamp is still
	// outside a recently active second chat's activity window, and add an active
	// second chat that advances ListWatermark to now.
	ch := f.Chat("!unfin-gap:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "new-1", SortKey: 101, Timestamp: oldBase, Text: "old 1", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-2", SortKey: 102, Timestamp: oldBase.Add(time.Minute), Text: "old 2", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-3", SortKey: 103, Timestamp: oldBase.Add(2 * time.Minute), Text: "mid 3", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-4", SortKey: 104, Timestamp: oldBase.Add(3 * time.Minute), Text: "mid 4", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-5", SortKey: 105, Timestamp: oldBase.Add(4 * time.Minute), Text: "newer 5", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	ch.LastActivity = oldBase.Add(4 * time.Minute)
	f.AddChat(&beepertest.Chat{
		ID: "!active-other:beeper.local", AccountID: "signal", Network: "Signal", Title: "ActiveOther", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_bob:beeper.local", "fullName": "Bob"},
		},
		Msgs: []beepertest.Message{
			{ID: "other-1", SortKey: 201, Timestamp: now.Add(-5 * time.Minute), Text: "recent", SenderID: "@signal_bob:beeper.local", SenderName: "Bob"},
		},
		LastActivity: now.Add(-5 * time.Minute),
	})

	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: true})
	require.NoError(err)
	assert.True(applied.Applied)

	// One regular sync must archive BOTH older (new-1, new-2) and newer (new-5)
	// messages on !unfin-gap before !active-other advances ListWatermark.
	sum2, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(4), sum2.MessagesAdded, "must import older (2) + newer (1) on unfinished chat plus active second chat (1)")

	var gapCount int
	require.NoError(st.DB().QueryRowContext(ctx, `
		SELECT COUNT(*)
		FROM messages m
		JOIN conversations c ON c.id = m.conversation_id
		WHERE c.source_conversation_id = '!unfin-gap:beeper.local'
	`).Scan(&gapCount))
	assert.Equal(5, gapCount)

	var newerExists int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE source_message_id = 'new-5'`).Scan(&newerExists))
	assert.Equal(1, newerExists, "newer message on recovered unfinished chat must not be stranded behind ListWatermark")
}

func TestReanchorKeepHistoryHonoredOnEmptyArchivedChat(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-4 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!matched:beeper.local", AccountID: "signal", Network: "Signal", Title: "Matched", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "hello", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base,
	})
	f.AddChat(&beepertest.Chat{
		ID: "!empty-arch:beeper.local", AccountID: "signal", Network: "Signal", Title: "EmptyArch", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_bob:beeper.local", "fullName": "Bob"},
		},
		Msgs:         nil,
		LastActivity: base,
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Reassign IDs and add a live message to the empty-archive chat.
	f.Chat("!matched:beeper.local").Msgs = []beepertest.Message{
		{ID: "new-1", SortKey: 101, Timestamp: base, Text: "hello", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	f.Chat("!empty-arch:beeper.local").Msgs = []beepertest.Message{
		{ID: "live-skip", SortKey: 201, Timestamp: base.Add(time.Minute), Text: "skip me", SenderID: "@signal_bob:beeper.local", SenderName: "Bob"},
	}
	f.Chat("!empty-arch:beeper.local").LastActivity = base.Add(time.Minute)

	chatID, res, err := beeper.ParseAnchorResolution("!empty-arch:beeper.local=keep-history")
	require.NoError(err)
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID:   "signal",
		Apply:       true,
		Resolutions: map[string]beeper.AnchorResolution{chatID: res},
	})
	require.NoError(err)
	assert.True(applied.Applied)

	// Follow-up normal sync must respect keep-history and NOT backfill live-skip.
	sum, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(0), sum.MessagesAdded)

	var skippedCount int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE source_message_id = 'live-skip'`).Scan(&skippedCount))
	assert.Equal(0, skippedCount, "explicit keep-history on an empty-archive chat must skip existing live messages")
}

func TestReanchorPreservesExistingReplyLinkWhenParentOutsideWindow(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-3 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!reply-far:beeper.local", AccountID: "signal", Network: "Signal", Title: "ReplyFar", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "old parent", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "2", SortKey: 2, Timestamp: base.Add(time.Minute), Text: "middle", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "3", SortKey: 3, Timestamp: base.Add(2 * time.Minute), Text: "recent reply", LinkedMessageID: "1", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base.Add(2 * time.Minute),
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	var parentDBID, replyToBefore int64
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT id FROM messages WHERE source_message_id = '1'`).Scan(&parentDBID))
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COALESCE(reply_to_message_id, 0) FROM messages WHERE source_message_id = '3'`).Scan(&replyToBefore))
	require.Equal(parentDBID, replyToBefore)

	// Reassign IDs and re-anchor only msg 3 (ArchivedWindowLimit=1) so parent
	// msg 1 remains retired under msgvault-invalidated:*.
	ch := f.Chat("!reply-far:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "new-1", SortKey: 101, Timestamp: base, Text: "old parent", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-2", SortKey: 102, Timestamp: base.Add(time.Minute), Text: "middle", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-3", SortKey: 103, Timestamp: base.Add(2 * time.Minute), Text: "recent reply", LinkedMessageID: "new-1", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: true, ArchivedWindowLimit: 1})
	require.NoError(err)
	assert.True(applied.Applied)

	// Edit new-3 in the reconciliation window (same timestamp +1s or new reaction
	// event referencing new-3) so persistMessage + flushReplies re-runs on new-3
	// while new-1 is still retired.
	ch.Msgs[2].Text = "recent reply (edited)"
	ch.Msgs = append(ch.Msgs, beepertest.Message{
		ID: "react-3", SortKey: 104, Timestamp: base.Add(3 * time.Minute), Type: "REACTION",
		LinkedMessageID: "new-3", SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
	})
	ch.LastActivity = base.Add(3 * time.Minute)

	_, err = imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	var replyToAfter int64
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COALESCE(reply_to_message_id, 0) FROM messages WHERE source_message_id = 'new-3'`).Scan(&replyToAfter))
	assert.Equal(parentDBID, replyToAfter, "re-syncing a reply whose parent is still retired must preserve its existing reply_to_message_id")
}

func TestReanchorReconnectsOldestMessageUnderTailCountdown(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-5 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.PageSize = 1
	f.AddChat(&beepertest.Chat{
		ID: "!countdown:beeper.local", AccountID: "signal", Network: "Signal", Title: "Countdown", Type: "single",
		TailCountdown: true,
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "oldest msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "2", SortKey: 2, Timestamp: base.Add(5 * time.Minute), Text: "newest msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base.Add(5 * time.Minute),
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Reassign IDs and re-anchor only msg 2 so oldest msg 1 is retired.
	ch := f.Chat("!countdown:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "new-1", SortKey: 101, Timestamp: base, Text: "oldest msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-2", SortKey: 102, Timestamp: base.Add(5 * time.Minute), Text: "newest msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: true, ArchivedWindowLimit: 1})
	require.NoError(err)
	assert.True(applied.Applied)

	// Under TailCountdown, direction=before past new-1 re-serves the oldest
	// messages with decrementing synthetic cursors; --full must still recognize
	// end-of-history and reconnect msg 1 in place.
	sum, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", Full: true, NoMedia: true})
	require.NoError(err)
	assert.Empty(sum.SkippedRetiredMatches, "TailCountdown repeated oldest pages must not block reconnection")
	assert.Equal(int64(0), sum.MessagesAdded)

	var count int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE message_type = 'beeper'`).Scan(&count))
	assert.Equal(2, count)

	var reconnected int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE source_message_id = 'new-1'`).Scan(&reconnected))
	assert.Equal(1, reconnected, "oldest message must reconnect to new-1 despite TailCountdown")
}

func TestReanchorFullSyncDetectsIndistinguishableCandidateSeveralPagesApart(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-5 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.PageSize = 1
	f.AddChat(&beepertest.Chat{
		ID: "!multi-page:beeper.local", AccountID: "signal", Network: "Signal", Title: "MultiPage", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "same", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "4", SortKey: 4, Timestamp: base.Add(5 * time.Minute), Text: "anchor", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base.Add(5 * time.Minute),
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Reassign IDs and place an indistinguishable candidate ("new-dup") two
	// pages newer than "new-1" (separated by cached prevPage "new-mid").
	// Re-anchor only "4" so "1" stays retired.
	ch := f.Chat("!multi-page:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "new-1", SortKey: 101, Timestamp: base, Text: "same", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-mid", SortKey: 102, Timestamp: base, Text: "middle", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-dup", SortKey: 103, Timestamp: base, Text: "same", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-4", SortKey: 104, Timestamp: base.Add(5 * time.Minute), Text: "anchor", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: true, ArchivedWindowLimit: 1})
	require.NoError(err)
	assert.True(applied.Applied)

	// During --full, scanning "after" from new-1 must advance past cached
	// prevPage (new-mid) to see new-dup and reject ambiguous reconnection.
	sum, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", Full: true, NoMedia: true})
	require.NoError(err)
	assert.NotEmpty(sum.SkippedRetiredMatches, "indistinguishable live candidates several pages apart must be skipped, not misbound")

	var stillRetired int
	require.NoError(st.DB().QueryRowContext(ctx, `
		SELECT COUNT(*) FROM messages WHERE source_message_id LIKE 'msgvault-invalidated:%'
	`).Scan(&stillRetired))
	assert.Equal(1, stillRetired, "retired message must not be bound to one of two indistinguishable multi-page candidates")
}

func TestReanchorRequiresExplicitResolutionForTimestamplessArchivedChat(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-4 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!ok:beeper.local", AccountID: "signal", Network: "Signal", Title: "OK", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "hello", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base,
	})
	f.AddChat(&beepertest.Chat{
		ID: "!no-ts:beeper.local", AccountID: "signal", Network: "Signal", Title: "NoTS", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_bob:beeper.local", "fullName": "Bob"},
		},
		Msgs: []beepertest.Message{
			{ID: "2", SortKey: 1, Timestamp: base, Text: "legacy row", SenderID: "@signal_bob:beeper.local", SenderName: "Bob"},
		},
		LastActivity: base,
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	_, err = st.DB().ExecContext(ctx, `UPDATE messages SET sent_at = NULL WHERE source_message_id = '2'`)
	require.NoError(err)

	f.Chat("!ok:beeper.local").Msgs = []beepertest.Message{
		{ID: "new-1", SortKey: 101, Timestamp: base, Text: "hello", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	f.Chat("!no-ts:beeper.local").Msgs = []beepertest.Message{
		{ID: "new-2", SortKey: 102, Timestamp: base, Text: "legacy row", SenderID: "@signal_bob:beeper.local", SenderName: "Bob"},
	}

	preview, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal"})
	require.NoError(err)
	assert.False(preview.CanApply, "chat with archived rows missing timestamps must require explicit resolution")
	var noTSReport *beeper.ReanchorChatReport
	for i := range preview.Chats {
		if preview.Chats[i].ChatID == "!no-ts:beeper.local" {
			noTSReport = &preview.Chats[i]
		}
	}
	require.NotNil(noTSReport)
	assert.Equal(beeper.ReanchorChatUnresolved, noTSReport.Status)

	chatID, res, err := beeper.ParseAnchorResolution("!no-ts:beeper.local=keep-history")
	require.NoError(err)
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID:   "signal",
		Apply:       true,
		Resolutions: map[string]beeper.AnchorResolution{chatID: res},
	})
	require.NoError(err)
	assert.True(applied.Applied)
}

func TestReanchorReconcileRefreshesEditsOnMatchedOlderMessagesIn24hWindow(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	now := time.Now().UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!edit24h:beeper.local", AccountID: "signal", Network: "Signal", Title: "Edit24h", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: now.Add(-3 * time.Hour), Text: "before edit", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "2", SortKey: 2, Timestamp: now.Add(-1 * time.Hour), Text: "anchor msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: now.Add(-1 * time.Hour),
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	ch := f.Chat("!edit24h:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "new-1", SortKey: 101, Timestamp: now.Add(-3 * time.Hour), Text: "before edit", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-2", SortKey: 102, Timestamp: now.Add(-1 * time.Hour), Text: "anchor msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: true})
	require.NoError(err)
	assert.True(applied.Applied)

	// Edit the older matched message (new-1, predating anchor new-2's
	// ReconcileAfter timestamp but inside the 24h reconciliation window).
	ch.Msgs[0].Text = "after edit"
	_, err = imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	var body string
	require.NoError(st.DB().QueryRowContext(ctx, `
		SELECT mb.body_text
		FROM messages m
		JOIN message_bodies mb ON mb.message_id = m.id
		WHERE m.source_message_id = 'new-1'
	`).Scan(&body))
	assert.Equal("after edit", body, "reconcileChat must refresh edits on already-matched messages across the 24h window")
}

func TestReanchorKeepHistoryPreservesCursorWhenFirstPageHasOnlyReactions(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-3 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.PageSize = 1
	f.AddChat(&beepertest.Chat{
		ID: "!matched-kh:beeper.local", AccountID: "signal", Network: "Signal", Title: "MatchedKH", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "hello", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base,
	})
	f.AddChat(&beepertest.Chat{
		ID: "!empty-react:beeper.local", AccountID: "signal", Network: "Signal", Title: "EmptyReact", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_bob:beeper.local", "fullName": "Bob"},
		},
		Msgs:         nil,
		LastActivity: base,
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	f.Chat("!matched-kh:beeper.local").Msgs = []beepertest.Message{
		{ID: "new-1", SortKey: 101, Timestamp: base, Text: "hello", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	// With pageSize=1, the first page of !empty-react contains only a REACTION
	// event while the older message sits on page 2.
	reactChat := f.Chat("!empty-react:beeper.local")
	reactChat.Msgs = []beepertest.Message{
		{ID: "live-skip", SortKey: 201, Timestamp: base, Text: "skip me", SenderID: "@signal_bob:beeper.local", SenderName: "Bob"},
		{ID: "react-head", SortKey: 202, Timestamp: base.Add(time.Minute), Type: "REACTION", LinkedMessageID: "live-skip", SenderID: "@signal_bob:beeper.local", SenderName: "Bob"},
	}
	reactChat.LastActivity = base.Add(time.Minute)

	chatID, res, err := beeper.ParseAnchorResolution("!empty-react:beeper.local=keep-history")
	require.NoError(err)
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID:   "signal",
		Apply:       true,
		Resolutions: map[string]beeper.AnchorResolution{chatID: res},
	})
	require.NoError(err)
	assert.True(applied.Applied)

	// Append a genuinely newer message after re-anchor: normal sync must skip
	// live-skip and import only the new message.
	f.AppendMsg("!empty-react:beeper.local", beepertest.Message{
		ID: "live-new", SortKey: 203, Timestamp: base.Add(2 * time.Minute), Text: "after keep-history", SenderID: "@signal_bob:beeper.local", SenderName: "Bob",
	})

	sum, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(1), sum.MessagesAdded)

	var skipped, imported int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE source_message_id = 'live-skip'`).Scan(&skipped))
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE source_message_id = 'live-new'`).Scan(&imported))
	assert.Equal(0, skipped, "existing older message must stay skipped even when first page had only a reaction")
	assert.Equal(1, imported, "newer message after keep-history must sync normally")
}

func TestVerifyAnchorsRequiresReanchorAfterKeepHistoryWhenProbesDisappear(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-4 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!kh-reinstall:beeper.local", AccountID: "signal", Network: "Signal", Title: "KHReinstall", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "orig-1", SortKey: 1, Timestamp: base, Text: "old archived", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base,
	})

	imp, _, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Reassign IDs and recover via keep-history (all archived rows retired, head
	// cursor saved, anchor probe armed on "live-1").
	ch := f.Chat("!kh-reinstall:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "live-1", SortKey: 101, Timestamp: base.Add(time.Minute), Text: "different text", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	ch.LastActivity = base.Add(time.Minute)

	chatID, res, err := beeper.ParseAnchorResolution("!kh-reinstall:beeper.local=keep-history")
	require.NoError(err)
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID:   "signal",
		Apply:       true,
		Resolutions: map[string]beeper.AnchorResolution{chatID: res},
	})
	require.NoError(err)
	assert.True(applied.Applied)

	// Second reinstall: armed probe "live-1" disappears (404) and no active
	// non-retired archived IDs exist to verify the saved cursor. Sync must
	// require re-anchor instead of trusting unverified saved cursors.
	ch.Msgs = []beepertest.Message{
		{ID: "reinstall-1", SortKey: 1, Timestamp: base.Add(2 * time.Minute), Text: "post reinstall", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	ch.LastActivity = base.Add(2 * time.Minute)

	_, err = imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.ErrorIs(err, beeper.ErrNeedsReanchor)
}

func TestReanchorRejectsChangedAttachmentRefWithIdenticalMetadata(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-4 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.SetAsset("mxc://beeper.local/img-vanished", []byte("vanished-bytes"))
	f.SetAsset("mxc://beeper.local/img-other", []byte("different-bytes"))
	f.AddChat(&beepertest.Chat{
		ID: "!img-ref:beeper.local", AccountID: "signal", Network: "Signal", Title: "ImgRef", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{
				ID: "1", SortKey: 1, Timestamp: base, Type: "IMAGE",
				SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
				Attachments: []map[string]any{{
					"id": "mxc://beeper.local/img-vanished", "type": "img",
					"mimeType": "image/png", "fileName": "photo.png", "fileSize": 14,
				}},
			},
			{ID: "2", SortKey: 2, Timestamp: base.Add(time.Minute), Text: "anchor", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base.Add(time.Minute),
	})

	imp, _, done := beeper.NewTestImporter(t, f)
	defer done()

	attDir := t.TempDir()
	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", AttachmentsDir: attDir})
	require.NoError(err)

	// Vanished image is replaced at the same timestamp with a different media
	// reference that happens to share type, MIME type, filename, size, and flags.
	ch := f.Chat("!img-ref:beeper.local")
	ch.Msgs = []beepertest.Message{
		{
			ID: "new-1", SortKey: 101, Timestamp: base, Type: "IMAGE",
			SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
			Attachments: []map[string]any{{
				"id": "mxc://beeper.local/img-other", "type": "img",
				"mimeType": "image/png", "fileName": "photo.png", "fileSize": 14,
			}},
		},
		{ID: "new-2", SortKey: 102, Timestamp: base.Add(time.Minute), Text: "anchor", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}

	preview, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal"})
	require.NoError(err)
	assert.False(preview.CanApply, "changed attachment reference must require explicit operator resolution instead of silently rebinding")
	require.Len(preview.Chats, 1)
	assert.Equal(beeper.ReanchorChatUnresolved, preview.Chats[0].Status)
}

func TestReanchorKeepHistoryReactionDoesNotImportSkippedMessage(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	now := time.Now().UTC().Truncate(time.Second)
	oldTS := now.Add(-48 * time.Hour)
	headTS := now.Add(-30 * time.Hour)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!kh-react:beeper.local", AccountID: "signal", Network: "Signal", Title: "KHReact", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "orig-1", SortKey: 1, Timestamp: oldTS.Add(-time.Hour), Text: "archived original", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: oldTS.Add(-time.Hour),
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Reassign IDs with an unarchived skipped message and an older head (>24h
	// ago so reconcileChat's cutoff is newer than ReconcileAfter).
	ch := f.Chat("!kh-react:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "live-orig", SortKey: 100, Timestamp: oldTS.Add(-time.Hour), Text: "archived original", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "live-skipped", SortKey: 101, Timestamp: oldTS, Text: "skipped by keep-history", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "live-head", SortKey: 102, Timestamp: headTS, Text: "head at recovery", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	ch.LastActivity = headTS

	chatID, res, err := beeper.ParseAnchorResolution("!kh-react:beeper.local=keep-history")
	require.NoError(err)
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID:   "signal",
		Apply:       true,
		Resolutions: map[string]beeper.AnchorResolution{chatID: res},
	})
	require.NoError(err)
	assert.True(applied.Applied)

	// Run a normal sync first so reconcileChat runs with cutoff > ReconcileAfter
	// and must preserve ReconcileAfter rather than discarding it.
	_, err = imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// A new reaction targets both the skipped message (must NOT be imported)
	// and the retired archived message (MUST reconnect and update in place).
	ch.Msgs[0].Reactions = []map[string]any{{"id": "r-orig", "reactionKey": "👍", "participantID": "@signal_peer:beeper.local", "emoji": true}}
	ch.Msgs[1].Reactions = []map[string]any{{"id": "r-skip", "reactionKey": "❤️", "participantID": "@signal_peer:beeper.local", "emoji": true}}
	f.AppendMsg("!kh-react:beeper.local", beepertest.Message{
		ID: "react-evt-1", SortKey: 103, Timestamp: now.Add(-2 * time.Minute), Type: "REACTION",
		LinkedMessageID: "live-skipped", SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
	})
	f.AppendMsg("!kh-react:beeper.local", beepertest.Message{
		ID: "react-evt-2", SortKey: 104, Timestamp: now.Add(-time.Minute), Type: "REACTION",
		LinkedMessageID: "live-orig", SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
	})

	sum, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(0), sum.MessagesAdded, "reaction to a keep-history skipped message must not insert it")

	var skippedCount, reconnectedCount int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE source_message_id = 'live-skipped'`).Scan(&skippedCount))
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE source_message_id = 'live-orig'`).Scan(&reconnectedCount))
	assert.Equal(0, skippedCount, "keep-history skipped message must stay unarchived after reaction event")
	assert.Equal(1, reconnectedCount, "reaction to retired archived message must still reconnect and update in place")

	// Explicit --full sync still imports the skipped message when requested.
	_, err = imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", Full: true, NoMedia: true})
	require.NoError(err)
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE source_message_id = 'live-skipped'`).Scan(&skippedCount))
	assert.Equal(1, skippedCount, "explicit --full sync must import skipped messages")
}

func TestReanchorPreservesReplyLinkToDeletedRetiredParent(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	now := time.Now().UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!del-parent:beeper.local", AccountID: "signal", Network: "Signal", Title: "DelParent", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: now.Add(-3 * time.Hour), Text: "parent msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "2", SortKey: 2, Timestamp: now.Add(-2 * time.Hour), Text: "reply msg", LinkedMessageID: "1", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: now.Add(-2 * time.Hour),
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	var parentDBID int64
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT id FROM messages WHERE source_message_id = '1'`).Scan(&parentDBID))

	// Delete parent msg 1 in Beeper and sync so deleted_from_source_at is set.
	ch := f.Chat("!del-parent:beeper.local")
	ch.Msgs[0].IsDeleted = true
	_, err = imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Reassign live IDs: active msg 2 becomes live-2 (still pointing to missing
	// live-1), while deleted parent msg 1 is absent from live history. Re-anchor
	// rebounds ALL active messages (only deleted parent stays invalidated).
	ch.Msgs = []beepertest.Message{
		{ID: "live-2", SortKey: 102, Timestamp: now.Add(-2 * time.Hour), Text: "reply msg", LinkedMessageID: "live-1", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: true})
	require.NoError(err)
	assert.True(applied.Applied)

	// Edit live-2 in the reconcile window so persistMessage + flushReplies runs
	// even though zero active non-deleted messages remain invalidated.
	ch.Msgs[0].Text = "reply msg (edited)"
	_, err = imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	var replyToAfter int64
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COALESCE(reply_to_message_id, 0) FROM messages WHERE source_message_id = 'live-2'`).Scan(&replyToAfter))
	assert.Equal(parentDBID, replyToAfter, "refreshing a reply must preserve its link to a retired parent deleted upstream")
}

func TestReanchorInvalidatesRouteEvidenceForGoneChatsOnApplyOnly(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	now := time.Now().UTC().Truncate(time.Second)
	chatID := "!gone-route:example.test"
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: chatID, AccountID: "account-a", Type: "single", Title: "Avery Example", LastActivity: now,
		Participants: []map[string]any{
			{"id": "@self:example.test", "isSelf": true},
			{"id": "@avery:example.test", "fullName": "Avery Example"},
		},
		Msgs: []beepertest.Message{{
			ID: "route-1", SortKey: 1, Timestamp: now.Add(-time.Minute), Text: "one",
			SenderID: "@avery:example.test", SenderName: "Avery Example",
		}},
	})
	provider := f.Handler()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/accounts/account-a" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"accountID":"account-a","bridge":{"type":"whatsapp"},"status":"connected"}`))
			return
		}
		provider(w, r)
	}))
	t.Cleanup(srv.Close)

	_, st, done := beeper.NewTestImporter(t, f)
	defer done()
	imp := beeper.NewImporter(st, desktop.NewClient(srv.URL, beepertest.Token, 10000))

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "account-a", NoMedia: true})
	require.NoError(err)

	var peer int64
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT id FROM participants WHERE display_name = 'Avery Example'`).Scan(&peer))
	person, _, err := st.CreatePersonFromParticipant(peer)
	require.NoError(err)

	query := store.PersonMessagingRouteQuery{PersonUID: person.VCardUID}
	verified, err := st.GetPersonMessagingRoutesContext(ctx, query)
	require.NoError(err)
	require.Len(verified.Routes.Items, 1)
	require.Equal("archive_verified", verified.Routes.Items[0].Status)

	// Chat disappears upstream -> sync triggers reanchor_required.
	f.Mu.Lock()
	f.Chats = nil
	f.Mu.Unlock()
	require.ErrorIs(func() error {
		_, rerr := imp.Import(ctx, beeper.ImportOptions{AccountID: "account-a", NoMedia: true})
		return rerr
	}(), beeper.ErrNeedsReanchor)

	resChatID, res, err := beeper.ParseAnchorResolution(chatID + "=keep-history")
	require.NoError(err)

	// Preview must stay read-only and leave stored conversation metadata untouched.
	var metaBefore string
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COALESCE(CAST(metadata AS TEXT), '') FROM conversations WHERE source_conversation_id = '!gone-route:example.test'`).Scan(&metaBefore))
	preview, err := imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID:   "account-a",
		Apply:       false,
		Resolutions: map[string]beeper.AnchorResolution{resChatID: res},
	})
	require.NoError(err)
	assert.True(preview.CanApply)
	assert.False(preview.Applied)
	var metaAfterPreview string
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COALESCE(CAST(metadata AS TEXT), '') FROM conversations WHERE source_conversation_id = '!gone-route:example.test'`).Scan(&metaAfterPreview))
	assert.Equal(metaBefore, metaAfterPreview, "preview must not mutate stored conversation route metadata")

	// Apply clears reanchor_required AND invalidates route evidence for the gone
	// chat atomically so contact lookup never reports it as archive_verified again.
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID:   "account-a",
		Apply:       true,
		Resolutions: map[string]beeper.AnchorResolution{resChatID: res},
	})
	require.NoError(err)
	assert.True(applied.Applied)

	afterApply, err := st.GetPersonMessagingRoutesContext(ctx, query)
	require.NoError(err)
	require.Len(afterApply.Routes.Items, 1)
	assert.Equal("unresolved", afterApply.Routes.Items[0].Status, "gone chat must not return archive_verified after re-anchor clears warning")
	assert.Contains(afterApply.Routes.Items[0].Reasons, "chat_gone")
	assert.NotContains(afterApply.Routes.Items[0].Reasons, "source_reanchor_required")
}

func TestReanchorDenseChatImportsProvenNonMatchWhileSkippingPossibleMatch(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-5 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.PageSize = 1
	f.AddChat(&beepertest.Chat{
		ID: "!dense:beeper.local", AccountID: "signal", Network: "Signal", Title: "Dense", Type: "group",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
			{"id": "@signal_bob:beeper.local", "fullName": "Bob"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "peer old", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "2", SortKey: 2, Timestamp: base.Add(5 * time.Minute), Text: "anchor", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base.Add(5 * time.Minute),
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Re-anchor only msg 2 so msg 1 stays retired. Then create >5 pages within
	// ±2s of base: new-peer-1 is a possible match to retired msg 1 whose live
	// neighborhood exceeds maxReconnectNeighborPages, while new-bob-1..7 are
	// proven non-matches from a different sender and non-identical instant.
	ch := f.Chat("!dense:beeper.local")
	denseMsgs := []beepertest.Message{
		{ID: "new-peer-1", SortKey: 100, Timestamp: base, Text: "peer old", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	for i := 1; i <= 7; i++ {
		denseMsgs = append(denseMsgs, beepertest.Message{
			ID:         fmt.Sprintf("new-bob-%d", i),
			SortKey:    100 + i,
			Timestamp:  base.Add(time.Duration(i) * 100 * time.Millisecond),
			Text:       fmt.Sprintf("bob msg %d", i),
			SenderID:   "@signal_bob:beeper.local",
			SenderName: "Bob",
		})
	}
	denseMsgs = append(denseMsgs, beepertest.Message{
		ID: "new-2", SortKey: 200, Timestamp: base.Add(5 * time.Minute), Text: "anchor",
		SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
	})
	ch.Msgs = denseMsgs

	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: true, ArchivedWindowLimit: 1})
	require.NoError(err)
	assert.True(applied.Applied)

	sum, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", Full: true, NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(7), sum.MessagesAdded, "proven non-match messages from another sender must import even when dense neighborhood exceeds 5 pages")
	require.Len(sum.SkippedRetiredMatches, 1, "possible match with incomplete live neighborhood must still be skipped")
	assert.Equal("new-peer-1", sum.SkippedRetiredMatches[0].LiveMessageID)

	var bobCount int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE source_message_id LIKE 'new-bob-%'`).Scan(&bobCount))
	assert.Equal(7, bobCount)
}

func TestReanchorTailScanAdvancesPastReactionReconnectedOlderPage(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-12 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.PageSize = 2
	f.AddChat(&beepertest.Chat{
		ID: "!tail-react:beeper.local", AccountID: "signal", Network: "Signal", Title: "TailReact", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "msg 1", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "2", SortKey: 2, Timestamp: base.Add(time.Minute), Text: "msg 2", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "3", SortKey: 3, Timestamp: base.Add(2 * time.Minute), Text: "msg 3", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "4", SortKey: 4, Timestamp: base.Add(3 * time.Minute), Text: "msg 4", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base.Add(3 * time.Minute),
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	origIDs := make(map[string]int64, 4)
	for _, oldID := range []string{"1", "2", "3", "4"} {
		var id int64
		require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT id FROM messages WHERE source_message_id = ?`), oldID).Scan(&id))
		origIDs[oldID] = id
	}

	// Reassign IDs and add newly backfilled older history ("new-0") on page 2
	// behind the first older page ([new-2, new-1]).
	ch := f.Chat("!tail-react:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "new-0", SortKey: 100, Timestamp: base.Add(-time.Hour), Text: "newly added older msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-1", SortKey: 101, Timestamp: base, Text: "msg 1", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-2", SortKey: 102, Timestamp: base.Add(time.Minute), Text: "msg 2", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-3", SortKey: 103, Timestamp: base.Add(2 * time.Minute), Text: "msg 3", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-4", SortKey: 104, Timestamp: base.Add(3 * time.Minute), Text: "msg 4", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}

	// Re-anchor with ArchivedWindowLimit=2 (< 4 archived messages), leaving
	// new-3 as an uncertain Oldest boundary.
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: true, ArchivedWindowLimit: 2})
	require.NoError(err)
	assert.True(applied.Applied)

	src, err := st.GetSourceByTypeAndIdentifier(ctx, beeper.SourceTypeBeeper, "signal")
	require.NoError(err)
	state, err := imp.LoadResumeState(ctx, src.ID, false)
	require.NoError(err)
	require.NotNil(state.Chats["!tail-react:beeper.local"])
	assert.Equal("103", state.Chats["!tail-react:beeper.local"].Oldest)
	assert.True(state.Chats["!tail-react:beeper.local"].OldestUncertain)

	// Reaction events arrive for every message on the first older page (new-2
	// and new-1), so incremental sync reconnects the entire first older page in
	// place before the tail scan runs.
	ch.Msgs[1].Reactions = []map[string]any{{"id": "r1", "participantID": "@me:beeper.local", "reactionKey": "👍"}}
	ch.Msgs[2].Reactions = []map[string]any{{"id": "r2", "participantID": "@me:beeper.local", "reactionKey": "🔥"}}
	ch.Msgs = append(ch.Msgs,
		beepertest.Message{ID: "rx-1", SortKey: 105, Timestamp: base.Add(4 * time.Minute), Type: "REACTION", LinkedMessageID: "new-1", SenderID: "@me:beeper.local"},
		beepertest.Message{ID: "rx-2", SortKey: 106, Timestamp: base.Add(5 * time.Minute), Type: "REACTION", LinkedMessageID: "new-2", SenderID: "@me:beeper.local"},
	)
	ch.LastActivity = base.Add(5 * time.Minute)

	sum, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(0), sum.MessagesAdded, "reactions must reconnect archived messages in place without inserting duplicates")
	assert.Equal(int64(2), sum.ReactionsRefreshed)

	for _, pair := range [][2]string{{"1", "new-1"}, {"2", "new-2"}} {
		var id int64
		require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT id FROM messages WHERE source_message_id = ?`), pair[1]).Scan(&id))
		assert.Equal(origIDs[pair[0]], id, "reaction must reconnect archived row %s -> %s in place", pair[0], pair[1])
	}

	// Age LastTailScan past tailScanInterval so the next sync probes the tail.
	state, err = imp.LoadResumeState(ctx, src.ID, false)
	require.NoError(err)
	state.LastTailScan = beeper.FormatWatermark(time.Now().Add(-48 * time.Hour))
	blob, err := state.Marshal()
	require.NoError(err)
	var latestRunID int64
	require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT id FROM sync_runs WHERE source_id = ? ORDER BY id DESC LIMIT 1`), src.ID).Scan(&latestRunID))
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE sync_runs SET cursor_after = ? WHERE id = ?`), blob, latestRunID)
	require.NoError(err)

	sum, err = imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(1), sum.ChatsReopened, "tail scan must advance past the reaction-reconnected page to discover new-0")
	assert.Equal(int64(1), sum.MessagesAdded, "only newly backfilled new-0 should be added")

	var totalCount, retiredCount int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE message_type = 'beeper'`).Scan(&totalCount))
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE source_message_id LIKE 'msgvault-invalidated:%'`).Scan(&retiredCount))
	assert.Equal(5, totalCount)
	assert.Equal(0, retiredCount)

	for _, pair := range [][2]string{{"1", "new-1"}, {"2", "new-2"}, {"3", "new-3"}, {"4", "new-4"}} {
		var id int64
		require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT id FROM messages WHERE source_message_id = ?`), pair[1]).Scan(&id))
		assert.Equal(origIDs[pair[0]], id, "archived row %s must keep its original DB id", pair[1])
	}

	finalState, err := imp.LoadResumeState(ctx, src.ID, false)
	require.NoError(err)
	require.NotNil(finalState.Chats["!tail-react:beeper.local"])
	assert.False(finalState.Chats["!tail-react:beeper.local"].OldestUncertain, "completing backfill must clear OldestUncertain")
}

func TestReanchorTailScanClearsUncertainBoundaryWhenHistoryExhausted(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-12 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.PageSize = 2
	f.AddChat(&beepertest.Chat{
		ID: "!tail-end:beeper.local", AccountID: "signal", Network: "Signal", Title: "TailEnd", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "msg 1", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "2", SortKey: 2, Timestamp: base.Add(time.Minute), Text: "msg 2", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "3", SortKey: 3, Timestamp: base.Add(2 * time.Minute), Text: "msg 3", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "4", SortKey: 4, Timestamp: base.Add(3 * time.Minute), Text: "msg 4", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base.Add(3 * time.Minute),
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	ch := f.Chat("!tail-end:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "new-1", SortKey: 101, Timestamp: base, Text: "msg 1", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-2", SortKey: 102, Timestamp: base.Add(time.Minute), Text: "msg 2", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-3", SortKey: 103, Timestamp: base.Add(2 * time.Minute), Text: "msg 3", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-4", SortKey: 104, Timestamp: base.Add(3 * time.Minute), Text: "msg 4", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}

	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: true, ArchivedWindowLimit: 2})
	require.NoError(err)
	assert.True(applied.Applied)

	// Reconnect new-1 and new-2 via reactions so no unarchived history remains.
	ch.Msgs[0].Reactions = []map[string]any{{"id": "r1", "participantID": "@me:beeper.local", "reactionKey": "👍"}}
	ch.Msgs[1].Reactions = []map[string]any{{"id": "r2", "participantID": "@me:beeper.local", "reactionKey": "🔥"}}
	ch.Msgs = append(ch.Msgs,
		beepertest.Message{ID: "rx-1", SortKey: 105, Timestamp: base.Add(4 * time.Minute), Type: "REACTION", LinkedMessageID: "new-1", SenderID: "@me:beeper.local"},
		beepertest.Message{ID: "rx-2", SortKey: 106, Timestamp: base.Add(5 * time.Minute), Type: "REACTION", LinkedMessageID: "new-2", SenderID: "@me:beeper.local"},
	)
	ch.LastActivity = base.Add(5 * time.Minute)

	_, err = imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	src, err := st.GetSourceByTypeAndIdentifier(ctx, beeper.SourceTypeBeeper, "signal")
	require.NoError(err)
	state, err := imp.LoadResumeState(ctx, src.ID, false)
	require.NoError(err)
	state.LastTailScan = beeper.FormatWatermark(time.Now().Add(-48 * time.Hour))
	blob, err := state.Marshal()
	require.NoError(err)
	var latestRunID int64
	require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`SELECT id FROM sync_runs WHERE source_id = ? ORDER BY id DESC LIMIT 1`), src.ID).Scan(&latestRunID))
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE sync_runs SET cursor_after = ? WHERE id = ?`), blob, latestRunID)
	require.NoError(err)

	sum, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(0), sum.ChatsReopened, "exhausting already-archived history must not reopen the chat")
	assert.Equal(int64(0), sum.MessagesAdded)

	finalState, err := imp.LoadResumeState(ctx, src.ID, false)
	require.NoError(err)
	require.NotNil(finalState.Chats["!tail-end:beeper.local"])
	assert.Equal("101", finalState.Chats["!tail-end:beeper.local"].Oldest, "tail probe must advance Oldest to the true oldest message")
	assert.False(finalState.Chats["!tail-end:beeper.local"].OldestUncertain, "reaching end of history must clear OldestUncertain")
}

func TestReanchorKeepHistoryEventOnlyChatResumesSyncAndDetectsLaterReinstall(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-6 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!events-only:beeper.local", AccountID: "signal", Network: "Signal", Title: "EventsOnly", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "orig-1", SortKey: 1, Timestamp: base, Text: "archived message", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base,
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// After reinstall, only non-persisted events remain upstream (a reaction,
	// hidden event, and deletion marker), with no other chat to arm an anchor.
	ch := f.Chat("!events-only:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "del-1", SortKey: 101, Timestamp: base.Add(time.Minute), Text: "", IsDeleted: true, SenderID: "@signal_peer:beeper.local"},
		{ID: "hid-1", SortKey: 102, Timestamp: base.Add(2 * time.Minute), Text: "hidden", IsHidden: true, SenderID: "@signal_peer:beeper.local"},
		{ID: "rx-1", SortKey: 103, Timestamp: base.Add(3 * time.Minute), Type: "REACTION", LinkedMessageID: "del-1", SenderID: "@me:beeper.local"},
	}
	ch.LastActivity = base.Add(3 * time.Minute)

	chatID, res, err := beeper.ParseAnchorResolution("!events-only:beeper.local=keep-history")
	require.NoError(err)
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID:   "signal",
		Apply:       true,
		Resolutions: map[string]beeper.AnchorResolution{chatID: res},
	})
	require.NoError(err)
	assert.True(applied.Applied)
	assert.Equal(0, applied.AnchorsArmed)

	// Two consecutive normal syncs while only non-persisted events remain must
	// both succeed instead of pausing again on an unverifiable saved cursor.
	for i := range 2 {
		sum, serr := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
		require.NoError(serr, "follow-up sync %d must not pause on event-only keep-history chat", i+1)
		assert.Equal(int64(0), sum.MessagesAdded)
	}

	var archivedCount int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE message_type = 'beeper'`).Scan(&archivedCount))
	assert.Equal(1, archivedCount, "retired archived message must remain preserved")

	// Once a real persisted message arrives, normal sync imports it and arms
	// installation verification.
	f.AppendMsg("!events-only:beeper.local", beepertest.Message{
		ID: "live-new", SortKey: 104, Timestamp: base.Add(4 * time.Minute), Text: "fresh message", SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
	})
	sum, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(1), sum.MessagesAdded)

	// A subsequent reinstall that wipes live-new must still trip ErrNeedsReanchor.
	ch.Msgs = []beepertest.Message{
		{ID: "reinstall-1", SortKey: 1, Timestamp: base.Add(5 * time.Minute), Text: "after second reinstall", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	ch.LastActivity = base.Add(5 * time.Minute)
	_, err = imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.ErrorIs(err, beeper.ErrNeedsReanchor)
}

func TestReanchorKeepHistoryAllArchivedDeletedAndEventOnlyLiveResumesConsecutiveSyncs(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-6 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!deleted-events:beeper.local", AccountID: "signal", Network: "Signal", Title: "DeletedEvents", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "orig-1", SortKey: 1, Timestamp: base, Text: "deleted later", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base,
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Mark the only archived message deleted upstream before reinstall so
	// HasInvalidatedBeeperMessages is false while HasAnyInvalidatedBeeperMessages
	// is true after re-anchor retires it.
	src, err := st.GetSourceByTypeAndIdentifier(ctx, beeper.SourceTypeBeeper, "signal")
	require.NoError(err)
	require.NoError(st.MarkMessageDeletedContext(ctx, src.ID, "orig-1"))

	ch := f.Chat("!deleted-events:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "del-1", SortKey: 101, Timestamp: base.Add(time.Minute), IsDeleted: true, SenderID: "@signal_peer:beeper.local"},
		{ID: "rx-1", SortKey: 102, Timestamp: base.Add(2 * time.Minute), Type: "REACTION", LinkedMessageID: "del-1", SenderID: "@me:beeper.local"},
	}
	ch.LastActivity = base.Add(2 * time.Minute)

	chatID, res, err := beeper.ParseAnchorResolution("!deleted-events:beeper.local=keep-history")
	require.NoError(err)
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID:   "signal",
		Apply:       true,
		Resolutions: map[string]beeper.AnchorResolution{chatID: res},
	})
	require.NoError(err)
	assert.True(applied.Applied)
	assert.Equal(0, applied.AnchorsArmed)

	for i := range 2 {
		sum, serr := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
		require.NoError(serr, "consecutive sync %d must not pause when all retired rows are deleted upstream and live has only events", i+1)
		assert.Equal(int64(0), sum.MessagesAdded)
	}

	// Once a persisted message arrives, sync imports it and arms verification.
	f.AppendMsg("!deleted-events:beeper.local", beepertest.Message{
		ID: "live-new", SortKey: 103, Timestamp: base.Add(3 * time.Minute), Text: "fresh after deleted", SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
	})
	sum, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(1), sum.MessagesAdded)

	ch.Msgs = []beepertest.Message{
		{ID: "reinstall-1", SortKey: 1, Timestamp: base.Add(4 * time.Minute), Text: "reinstalled", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	ch.LastActivity = base.Add(4 * time.Minute)
	_, err = imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.ErrorIs(err, beeper.ErrNeedsReanchor)
}

func TestReanchorKeepHistorySkipsOlderMessagesBehindDeepEventOnlyHead(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-12 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.PageSize = 1
	f.AddChat(&beepertest.Chat{
		ID: "!deep-kh:beeper.local", AccountID: "signal", Network: "Signal", Title: "DeepKH", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "orig-1", SortKey: 1, Timestamp: base, Text: "archived orig", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base,
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// After reinstall, live chat has >25 pages of non-persisted events at the
	// head (exceeding defaultMaxOverlapPages=25 with pageSize=1), sitting ahead
	// of an older unarchived message ("old-skip") and a matching archived row
	// ("live-orig-1").
	msgs := []beepertest.Message{
		{ID: "live-orig-1", SortKey: 100, Timestamp: base, Text: "archived orig", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "old-skip", SortKey: 101, Timestamp: base.Add(time.Minute), Text: "should stay skipped", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	for i := 1; i <= 27; i++ {
		msgs = append(msgs, beepertest.Message{
			ID:              fmt.Sprintf("rx-%d", i),
			SortKey:         101 + i,
			Timestamp:       base.Add(time.Duration(i+1) * time.Minute),
			Type:            "REACTION",
			LinkedMessageID: "old-skip",
			SenderID:        "@me:beeper.local",
		})
	}
	ch := f.Chat("!deep-kh:beeper.local")
	ch.Msgs = msgs
	ch.LastActivity = base.Add(30 * time.Minute)

	chatID, res, err := beeper.ParseAnchorResolution("!deep-kh:beeper.local=keep-history")
	require.NoError(err)
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID:   "signal",
		Apply:       true,
		Resolutions: map[string]beeper.AnchorResolution{chatID: res},
	})
	require.NoError(err)
	assert.True(applied.Applied)
	assert.Equal(0, applied.AnchorsArmed)

	// Append a genuinely newer message after keep-history recovery.
	f.AppendMsg("!deep-kh:beeper.local", beepertest.Message{
		ID: "live-new", SortKey: 200, Timestamp: base.Add(35 * time.Minute), Text: "after recovery", SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
	})

	sum, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(1), sum.MessagesAdded, "only the genuinely newer message after keep-history should be imported")
	sum, err = imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(0), sum.MessagesAdded, "later syncs must keep skipping the older history")

	var skippedCount, newCount int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE source_message_id = 'old-skip'`).Scan(&skippedCount))
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE source_message_id = 'live-new'`).Scan(&newCount))
	assert.Equal(0, skippedCount, "older unarchived message behind >25 event pages must stay skipped after keep-history")
	assert.Equal(1, newCount, "newer message after keep-history must be imported")
}

// newCursorlessKeepHistoryChat archives one message, replaces the live history
// with msgs as a reinstall does, and re-anchors with keep-history. msgs must
// end in two events: the overlap scan reads only those, so recovery saves
// neither an anchor nor a cursor.
func newCursorlessKeepHistoryChat(t *testing.T, chatID string, base time.Time, msgs []fakeMsg) (*fakeBeeper, *Importer) {
	t.Helper()
	f := newFakeBeeper(t)
	f.pageSize = 1
	f.addChat(budgetTestChat(chatID, 1, base))
	imp, _, done := newTestImporter(t, f)
	t.Cleanup(done)
	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(t, err)

	ch := f.chat(chatID)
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

func keepHistoryTestMsg(id string, sortKey int, at time.Time) fakeMsg {
	return fakeMsg{ID: id, SortKey: sortKey, Timestamp: at, Text: id, SenderID: "@signal_ann:beeper.local", SenderName: "Ann"}
}

func keepHistoryTestEvent(id string, sortKey int, at time.Time) fakeMsg {
	return fakeMsg{ID: id, SortKey: sortKey, Timestamp: at, IsHidden: true, SenderID: "@signal_ann:beeper.local"}
}

// addBusyEventChat adds a chat holding only an event from today, so a run that
// visits it moves the discovery watermark without saving an anchor.
func addBusyEventChat(f *fakeBeeper) {
	busy := budgetTestChat("!busy:example.test", 1, time.Now().UTC().Truncate(time.Second))
	busy.Msgs[0].IsHidden = true
	f.addChat(busy)
}

func archivedSourceMessageIDs(t *testing.T, imp *Importer, ids ...string) []string {
	t.Helper()
	src, err := imp.store.GetOrCreateSource(sourceTypeBeeper, "signal")
	require.NoError(t, err)
	archived, err := imp.store.ArchivedSourceMessageIDs(t.Context(), src.ID, ids)
	require.NoError(t, err)
	return slices.Sorted(maps.Keys(archived))
}

func requireChatNotVisited(t *testing.T, f *fakeBeeper, imp *Importer, chatID string) {
	t.Helper()
	f.resetRequests()
	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(t, err)
	for _, req := range f.requests() {
		path, _, _ := strings.Cut(req, "?")
		require.NotEqual(t, "/v1/chats/"+chatID, path, "a caught-up quiet chat must not be visited again")
	}
}

func TestReanchorKeepHistoryInterruptedWalkArchivesEveryNewerMessage(t *testing.T) {
	t.Parallel()
	const chatID = "!kept:example.test"
	for name, interrupt := range map[string]func(*testing.T, *fakeBeeper, *Importer, ImportOptions){
		"limit": func(t *testing.T, _ *fakeBeeper, imp *Importer, opts ImportOptions) {
			t.Helper()
			opts.Limit = 2
			_, err := imp.Import(t.Context(), opts)
			require.NoError(t, err)
		},
		"stop": func(t *testing.T, f *fakeBeeper, imp *Importer, opts ImportOptions) {
			t.Helper()
			f.mu.Lock()
			f.pagesServed = 0
			f.mu.Unlock()
			opts.ShouldStop = stopAfterMessagePages(f, 2)
			sum, err := imp.Import(t.Context(), opts)
			require.NoError(t, err)
			require.True(t, sum.Stopped)
		},
		"fetch failure": func(t *testing.T, f *fakeBeeper, imp *Importer, opts ImportOptions) {
			t.Helper()
			f.mu.Lock()
			f.failMessageListCursor[chatID] = "202"
			f.mu.Unlock()
			_, err := imp.Import(t.Context(), opts)
			var partial *PartialSyncError
			require.ErrorAs(t, err, &partial)
			f.mu.Lock()
			delete(f.failMessageListCursor, chatID)
			f.mu.Unlock()
		},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			assert := assert.New(t)
			base := time.Now().Add(-12 * 24 * time.Hour).UTC().Truncate(time.Second)
			f, imp := newCursorlessKeepHistoryChat(t, chatID, base, []fakeMsg{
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
				f.appendMsg(chatID, m)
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
			f, imp := newCursorlessKeepHistoryChat(t, chatID, base, []fakeMsg{
				keepHistoryTestEvent("event-0", 101, base.Add(2*time.Minute)),
				keepHistoryTestEvent("event-1", 102, base.Add(3*time.Minute)),
			})
			for i, id := range behindEvents {
				f.appendMsg(chatID, keepHistoryTestMsg(id, 200+i, base.Add(time.Duration(10+i)*time.Minute)))
			}
			for i := range 3 {
				f.appendMsg(chatID, keepHistoryTestEvent(fmt.Sprintf("later-event-%d", i), 300+i, base.Add(time.Duration(20+i)*time.Minute)))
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
			f.appendMsg(chatID, keepHistoryTestMsg("late", 400, base.Add(30*time.Minute)))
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
	f, imp := newCursorlessKeepHistoryChat(t, chatID, base, []fakeMsg{
		keepHistoryTestEvent("event-0", 101, base.Add(2*time.Minute)),
		keepHistoryTestEvent("event-1", 102, base.Add(3*time.Minute)),
	})
	for i := range 4 {
		f.appendMsg(chatID, keepHistoryTestMsg(fmt.Sprintf("new-%d", i), 200+i, base.Add(time.Duration(10+i)*time.Minute)))
	}
	f.addChat(budgetTestChat(other, 1, time.Now().UTC().Truncate(time.Second)))
	opts := ImportOptions{AccountID: "signal", NoMedia: true}
	limited := opts
	limited.Limit = 2
	_, err := imp.Import(t.Context(), limited)
	require.NoError(err)

	f.mu.Lock()
	all := f.chats
	f.chats = all[1:]
	f.mu.Unlock()
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	require.True(latestBeeperState(t, imp).Chats[chatID].Gone)

	f.mu.Lock()
	f.chats = all
	f.mu.Unlock()
	f.appendMsg(chatID, keepHistoryTestEvent("return", 300, time.Now().UTC().Truncate(time.Second)))
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	require.Equal([]string{"new-0", "new-1", "new-2", "new-3"},
		archivedSourceMessageIDs(t, imp, "new-0", "new-1", "new-2", "new-3"))
}

func TestReanchorBackfillWithLimitAdvancesPastDeepEventOnlyHead(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-12 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.PageSize = 1
	f.AddChat(&beepertest.Chat{
		ID: "!deep-bf:beeper.local", AccountID: "signal", Network: "Signal", Title: "DeepBF", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "orig-1", SortKey: 1, Timestamp: base, Text: "archived orig", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base,
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// 27 event-only pages ahead of an older persisted message.
	msgs := []beepertest.Message{
		{ID: "live-older", SortKey: 100, Timestamp: base.Add(time.Minute), Text: "older persisted", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	for i := 1; i <= 27; i++ {
		msgs = append(msgs, beepertest.Message{
			ID:              fmt.Sprintf("rx-%d", i),
			SortKey:         100 + i,
			Timestamp:       base.Add(time.Duration(i+1) * time.Minute),
			Type:            "REACTION",
			LinkedMessageID: "live-older",
			SenderID:        "@me:beeper.local",
		})
	}
	ch := f.Chat("!deep-bf:beeper.local")
	ch.Msgs = msgs
	ch.LastActivity = base.Add(30 * time.Minute)

	chatID, res, err := beeper.ParseAnchorResolution("!deep-bf:beeper.local=backfill")
	require.NoError(err)
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID:   "signal",
		Apply:       true,
		Resolutions: map[string]beeper.AnchorResolution{chatID: res},
	})
	require.NoError(err)
	assert.True(applied.Applied)

	// Bounded --limit 10 runs must advance through all 27 event pages via
	// UnverifiedBackfillCursor instead of restarting from page 1.
	var totalAdded int64
	for range 4 {
		sum, serr := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true, Limit: 10})
		require.NoError(serr)
		totalAdded += sum.MessagesAdded
	}
	assert.Equal(int64(1), totalAdded, "bounded backfill must reach and import live-older behind 27 event pages")

	var importedCount int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE source_message_id = 'live-older'`).Scan(&importedCount))
	assert.Equal(1, importedCount)

	src, err := st.GetSourceByTypeAndIdentifier(ctx, beeper.SourceTypeBeeper, "signal")
	require.NoError(err)
	state, err := imp.LoadResumeState(ctx, src.ID, false)
	require.NoError(err)
	require.NotNil(state.Chats["!deep-bf:beeper.local"])
	assert.Empty(state.Chats["!deep-bf:beeper.local"].UnverifiedBackfillCursor, "completed backfill must clear UnverifiedBackfillCursor")
	assert.NotEmpty(state.Anchors, "finding live-older must arm installation verification")

	// Subsequent reinstall must still trigger ErrNeedsReanchor.
	ch.Msgs = []beepertest.Message{
		{ID: "reinstall-1", SortKey: 1, Timestamp: base.Add(40 * time.Minute), Text: "reinstalled", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	ch.LastActivity = base.Add(40 * time.Minute)
	_, err = imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.ErrorIs(err, beeper.ErrNeedsReanchor)
}

func TestReanchorKeepHistoryReconnectRetryDoesNotFailOrSkipLaterChats(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-12 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.PageSize = 1
	f.AddChat(&beepertest.Chat{
		ID: "!a-retry:beeper.local", AccountID: "signal", Network: "Signal", Title: "RetryChat", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "orig-1", SortKey: 1, Timestamp: base, Text: "archived orig", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base.Add(time.Hour),
	})
	f.AddChat(&beepertest.Chat{
		ID: "!b-later:beeper.local", AccountID: "signal", Network: "Signal", Title: "LaterChat", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_bob:beeper.local", "fullName": "Bob"},
		},
		Msgs:         nil,
		LastActivity: base,
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Put 27 event-only pages ahead of live-orig-1 in !a-retry so keep-history
	// leaves its cursor unset and runs a keep-history backfill walk. Add a
	// second older message so nearbyLiveMessagesForReconnect fetches the next
	// page while reconnecting live-orig-1.
	retryMsgs := []beepertest.Message{
		{ID: "live-older-neighbor", SortKey: 99, Timestamp: base.Add(-time.Second), Text: "neighbor", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "live-orig-1", SortKey: 100, Timestamp: base, Text: "archived orig", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	for i := 1; i <= 27; i++ {
		retryMsgs = append(retryMsgs, beepertest.Message{
			ID:              fmt.Sprintf("rx-%d", i),
			SortKey:         100 + i,
			Timestamp:       base.Add(time.Duration(i) * time.Minute),
			Type:            "REACTION",
			LinkedMessageID: "live-orig-1",
			SenderID:        "@me:beeper.local",
		})
	}
	f.Chat("!a-retry:beeper.local").Msgs = retryMsgs
	f.Chat("!a-retry:beeper.local").LastActivity = base.Add(35 * time.Minute)

	chatA, resA, err := beeper.ParseAnchorResolution("!a-retry:beeper.local=keep-history")
	require.NoError(err)
	chatB, resB, err := beeper.ParseAnchorResolution("!b-later:beeper.local=keep-history")
	require.NoError(err)
	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID: "signal",
		Apply:     true,
		Resolutions: map[string]beeper.AnchorResolution{
			chatA: resA,
			chatB: resB,
		},
	})
	require.NoError(err)
	assert.True(applied.Applied)

	// Add a new message to !b-later, and fail the neighbor-page fetch
	// (cursor=100, direction=before) triggered while reconnecting live-orig-1.
	f.Chat("!b-later:beeper.local").Msgs = []beepertest.Message{
		{ID: "later-msg", SortKey: 10, Timestamp: base.Add(30 * time.Minute), Text: "later chat message", SenderID: "@signal_bob:beeper.local", SenderName: "Bob"},
	}
	f.Chat("!b-later:beeper.local").LastActivity = base.Add(30 * time.Minute)
	f.Mu.Lock()
	f.FailMessageListCursor["!a-retry:beeper.local"] = "100"
	f.Mu.Unlock()

	sum, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.ErrorContains(err, "partial Beeper sync: 1 fetch error(s)")
	assert.False(sum.Stopped)
	assert.Equal(int64(1), sum.FetchErrors, "neighbor-page fetch failure must be recorded")
	assert.Equal(int64(1), sum.MessagesAdded, "later chat message must still be imported in the same sync run")

	var laterCount int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE source_message_id = 'later-msg'`).Scan(&laterCount))
	assert.Equal(1, laterCount)
}

func TestReanchorFullSyncSkipsTimestamplessLiveWhenRetiredTimestamplessExists(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-6 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!mixed-ts:beeper.local", AccountID: "signal", Network: "Signal", Title: "MixedTS", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "old-nots", SortKey: 1, Timestamp: time.Time{}, Text: "no timestamp", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "old-ts", SortKey: 2, Timestamp: base, Text: "has timestamp", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base,
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Ensure old-nots has sent_at = NULL in storage while old-ts has a timestamp.
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE messages SET sent_at = NULL WHERE source_message_id = ?`), "old-nots")
	require.NoError(err)

	// Reassign both IDs; automatic re-anchor matches old-ts -> live-ts and
	// leaves old-nots retired with sent_at IS NULL.
	ch := f.Chat("!mixed-ts:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "live-nots", SortKey: 101, Timestamp: time.Time{}, Text: "no timestamp", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "live-ts", SortKey: 102, Timestamp: base, Text: "has timestamp", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}

	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: true})
	require.NoError(err)
	assert.True(applied.Applied)
	assert.Equal(1, applied.MatchedChats)

	// --full must NOT silently duplicate live-nots while retired old-nots exists.
	sum, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", Full: true, NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(0), sum.MessagesAdded, "timestampless live message must not duplicate retired timestampless row")
	require.Len(sum.SkippedRetiredMatches, 1)
	assert.Equal("live-nots", sum.SkippedRetiredMatches[0].LiveMessageID)

	var totalCount int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE message_type = 'beeper'`).Scan(&totalCount))
	assert.Equal(2, totalCount)

	// Explicit --anchor <chat>=backfill allows importing live-nots separately.
	chatID, bfRes, err := beeper.ParseAnchorResolution("!mixed-ts:beeper.local=backfill")
	require.NoError(err)
	appliedBF, err := imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID:   "signal",
		Apply:       true,
		Resolutions: map[string]beeper.AnchorResolution{chatID: bfRes},
	})
	require.NoError(err)
	assert.True(appliedBF.Applied)

	sumBF, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.GreaterOrEqual(sumBF.MessagesAdded, int64(1), "explicit backfill must allow importing timestampless message")
	var liveNoTSCount int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE source_message_id = 'live-nots'`).Scan(&liveNoTSCount))
	assert.Equal(1, liveNoTSCount)
}

func TestReanchorFullSyncSkipsSenderlessMessageOutsideOverlapWindow(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-8 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID: "!senderless:beeper.local", AccountID: "signal", Network: "Signal", Title: "Senderless", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "old-system", SortKey: 1, Timestamp: base, Text: "system notice", SenderID: "", SenderName: ""},
			{ID: "old-anchor", SortKey: 2, Timestamp: base.Add(10 * time.Minute), Text: "anchor msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base.Add(10 * time.Minute),
	})

	imp, st, done := beeper.NewTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Reassign IDs; re-anchor with ArchivedWindowLimit=1 matches old-anchor
	// while retiring old-system (which has no senderID) outside the overlap.
	ch := f.Chat("!senderless:beeper.local")
	ch.Msgs = []beepertest.Message{
		{ID: "live-system", SortKey: 101, Timestamp: base, Text: "system notice", SenderID: "", SenderName: ""},
		{ID: "live-anchor", SortKey: 102, Timestamp: base.Add(10 * time.Minute), Text: "anchor msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}

	applied, err := imp.Reanchor(ctx, beeper.ReanchorOptions{AccountID: "signal", Apply: true, ArchivedWindowLimit: 1})
	require.NoError(err)
	assert.True(applied.Applied)
	assert.Equal(1, applied.MatchedChats)

	// --full must treat the senderless message as uncertain and skip it rather
	// than silently duplicating the retired senderless row.
	sum, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", Full: true, NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(0), sum.MessagesAdded, "senderless live message must not duplicate retired senderless row")
	require.Len(sum.SkippedRetiredMatches, 1)
	assert.Equal("live-system", sum.SkippedRetiredMatches[0].LiveMessageID)

	var totalCount int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE message_type = 'beeper'`).Scan(&totalCount))
	assert.Equal(2, totalCount)

	// Explicit --anchor <chat>=backfill allows importing live-system separately.
	chatID, bfRes, err := beeper.ParseAnchorResolution("!senderless:beeper.local=backfill")
	require.NoError(err)
	appliedBF, err := imp.Reanchor(ctx, beeper.ReanchorOptions{
		AccountID:   "signal",
		Apply:       true,
		Resolutions: map[string]beeper.AnchorResolution{chatID: bfRes},
	})
	require.NoError(err)
	assert.True(appliedBF.Applied)

	sumBF, err := imp.Import(ctx, beeper.ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.GreaterOrEqual(sumBF.MessagesAdded, int64(1), "explicit backfill must allow importing senderless message")
	var liveSystemCount int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE source_message_id = 'live-system'`).Scan(&liveSystemCount))
	assert.Equal(1, liveSystemCount)
}
