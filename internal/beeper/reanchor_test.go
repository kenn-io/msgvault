package beeper

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

func TestReanchorPreservesHistoryAcrossReassignedIDsAndCollisions(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	now := time.Now().UTC().Truncate(time.Second)
	f := newFakeBeeper(t)
	f.addChat(&fakeChat{
		ID: "!c1:beeper.local", AccountID: "signal", Network: "Signal", Title: "Direct", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "fullName": "Me", "isSelf": true},
			{"id": "@signal_alice:beeper.local", "fullName": "Alice", "phoneNumber": "+15551234567"},
		},
		Msgs: []fakeMsg{
			{ID: "1", SortKey: 1, Timestamp: now.Add(-10 * 24 * time.Hour), Text: "ancient message", SenderID: "@signal_alice:beeper.local", SenderName: "Alice"},
			{ID: "2", SortKey: 2, Timestamp: now.Add(-2 * time.Hour), Text: "deleted upstream", SenderID: "@me:beeper.local", SenderName: "Me", IsSender: true},
			{ID: "3", SortKey: 3, Timestamp: now.Add(-1 * time.Hour), Text: "overlap one", SenderID: "@signal_alice:beeper.local", SenderName: "Alice"},
			{ID: "4", SortKey: 4, Timestamp: now.Add(-30 * time.Minute), Text: "overlap two", SenderID: "@me:beeper.local", SenderName: "Me", IsSender: true},
		},
		LastActivity: now.Add(-30 * time.Minute),
	})
	f.addChat(&fakeChat{
		ID: "!gone:beeper.local", AccountID: "signal", Network: "Signal", Title: "Gone Chat", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "fullName": "Me", "isSelf": true},
			{"id": "@signal_bob:beeper.local", "fullName": "Bob"},
		},
		Msgs: []fakeMsg{
			{ID: "5", SortKey: 5, Timestamp: now.Add(-48 * time.Hour), Text: "preserved from gone chat", SenderID: "@signal_bob:beeper.local", SenderName: "Bob"},
		},
		LastActivity: now.Add(-48 * time.Hour),
	})

	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	srcBefore, err := st.GetSourceByTypeAndIdentifier(ctx, sourceTypeBeeper, "signal")
	require.NoError(err)

	// Simulate Beeper Desktop reinstall:
	// - !gone chat disappears at the source.
	// - In !c1, message "2" ("deleted upstream") was deleted upstream.
	// - Remaining messages get reassigned IDs, AND a brand-new post-reinstall
	//   message reuses old ID "5" (which belonged to !gone!) and old ID "2"
	//   (which belonged to the deleted message!).
	// - Alice also changed her display name; matching must still succeed on
	//   stable SenderID.
	f.mu.Lock()
	f.chats = []*fakeChat{{
		ID: "!c1:beeper.local", AccountID: "signal", Network: "Signal", Title: "Renamed Direct", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "fullName": "Me", "isSelf": true},
			{"id": "@signal_alice:beeper.local", "fullName": "Alice Updated", "phoneNumber": "+15551234567"},
		},
		Msgs: []fakeMsg{
			{ID: "500", SortKey: 500, Timestamp: now.Add(-10 * 24 * time.Hour), Text: "ancient message", SenderID: "@signal_alice:beeper.local", SenderName: "Alice Updated"},
			{ID: "501", SortKey: 501, Timestamp: now.Add(-1 * time.Hour), Text: "overlap one", SenderID: "@signal_alice:beeper.local", SenderName: "Alice Updated"},
			{ID: "502", SortKey: 502, Timestamp: now.Add(-30 * time.Minute), Text: "overlap two", SenderID: "@me:beeper.local", SenderName: "Me", IsSender: true},
			{ID: "5", SortKey: 503, Timestamp: now.Add(-10 * time.Minute), Text: "new msg colliding with gone ID", SenderID: "@signal_alice:beeper.local", SenderName: "Alice Updated"},
			{ID: "2", SortKey: 504, Timestamp: now.Add(-5 * time.Minute), Text: "new msg colliding with deleted ID", SenderID: "@me:beeper.local", SenderName: "Me", IsSender: true},
		},
		LastActivity: now.Add(-5 * time.Minute),
	}}
	f.mu.Unlock()

	// First sync detects reassigned IDs and sets reanchor_required without
	// suggesting destructive account removal.
	_, err = imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.ErrorIs(err, ErrNeedsReanchor)
	assert.Contains(err.Error(), "sync-beeper reanchor")
	assert.NotContains(err.Error(), "remove and re-add")

	// Preview does not mutate the archive or clear the marker.
	preview, err := imp.Reanchor(ctx, ReanchorOptions{AccountID: "signal", Apply: false})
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
	applied, err := imp.Reanchor(ctx, ReanchorOptions{AccountID: "signal", Apply: true})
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
	srcAfter, err := st.GetSourceByTypeAndIdentifier(ctx, sourceTypeBeeper, "signal")
	require.NoError(err)
	assert.Equal(srcBefore.ID, srcAfter.ID)

	// Follow-up sync imports ONLY the 2 new messages (even though they reuse
	// old IDs "5" and "2" and live inside the 24h reconcile window!) with zero
	// duplicates and zero overwritten history.
	sum, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(2), sum.MessagesAdded)

	// Repeat sync is a clean no-op.
	sum2, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(0), sum2.MessagesAdded)
	assert.Equal(int64(0), sum2.MessagesUpdated)

	// Repeat reanchor is idempotent.
	reapply, err := imp.Reanchor(ctx, ReanchorOptions{AccountID: "signal", Apply: true})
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
	f := newFakeBeeper(t)
	msgs := make([]fakeMsg, 0, 8)
	for i := range 8 {
		msgs = append(msgs, fakeMsg{
			ID:         fmt.Sprintf("old-%d", i+1),
			SortKey:    i + 1,
			Timestamp:  base.Add(time.Duration(i) * time.Hour),
			Text:       fmt.Sprintf("message %d", i+1),
			SenderID:   "@signal_peer:beeper.local",
			SenderName: "Peer",
		})
	}
	f.addChat(&fakeChat{
		ID: "!c1:beeper.local", AccountID: "signal", Network: "Signal", Title: "Peer", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs:         msgs,
		LastActivity: msgs[len(msgs)-1].Timestamp,
	})

	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Reassign IDs AND delete the 5 newest archived messages upstream (old-4..old-8),
	// leaving old-1..old-3 plus one new message after reinstall.
	ch := f.chat("!c1:beeper.local")
	ch.Msgs = []fakeMsg{
		{ID: "new-1", SortKey: 101, Timestamp: msgs[0].Timestamp, Text: msgs[0].Text, SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-2", SortKey: 102, Timestamp: msgs[1].Timestamp, Text: msgs[1].Text, SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-3", SortKey: 103, Timestamp: msgs[2].Timestamp, Text: msgs[2].Text, SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-9", SortKey: 104, Timestamp: base.Add(10 * time.Hour), Text: "after reinstall", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	ch.LastActivity = base.Add(10 * time.Hour)

	// Sync fails with the exact "none of the 5 most recently archived messages
	// resolve" condition.
	_, err = imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.ErrorIs(err, ErrNeedsReanchor)
	assert.Contains(err.Error(), "none of the 5 most recently archived messages resolve")

	// Reanchor scans past the 5 deleted messages and anchors on message 3 ("new-3").
	applied, err := imp.Reanchor(ctx, ReanchorOptions{AccountID: "signal", Apply: true})
	require.NoError(err)
	assert.True(applied.Applied)
	assert.Equal(1, applied.MatchedChats)
	require.Len(applied.Chats, 1)
	require.NotNil(applied.Chats[0].Anchor)
	assert.Equal("new-3", applied.Chats[0].Anchor.LiveMessageID)

	// Next sync fetches only "after reinstall" and preserves all 5 deleted
	// messages (8 original + 1 new = 9).
	sum, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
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
	f := newFakeBeeper(t)
	f.addChat(&fakeChat{
		ID: "!ambig:beeper.local", AccountID: "signal", Network: "Signal", Title: "Ambig", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []fakeMsg{
			{ID: "old-1", SortKey: 1, Timestamp: ts.Add(-time.Minute), Text: "earlier", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "old-2", SortKey: 2, Timestamp: ts, Text: "ok", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: ts,
	})

	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Reinstall produces two identical live messages at the same timestamp.
	ch := f.chat("!ambig:beeper.local")
	ch.Msgs = []fakeMsg{
		{ID: "new-1", SortKey: 10, Timestamp: ts.Add(-time.Minute), Text: "earlier", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-2a", SortKey: 11, Timestamp: ts, Text: "ok", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-2b", SortKey: 12, Timestamp: ts, Text: "ok", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-3", SortKey: 13, Timestamp: ts.Add(time.Minute), Text: "after", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	ch.LastActivity = ts.Add(time.Minute)

	_, err = imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.ErrorIs(err, ErrNeedsReanchor)

	// Preview reports ambiguity with both candidates; Apply refuses without
	// writing anything.
	preview, err := imp.Reanchor(ctx, ReanchorOptions{AccountID: "signal", Apply: false})
	require.NoError(err)
	assert.False(preview.CanApply)
	assert.Equal(1, preview.AmbiguousChats)
	require.Len(preview.Chats, 1)
	assert.Equal(ReanchorChatAmbiguous, preview.Chats[0].Status)
	assert.Len(preview.Chats[0].Candidates, 2)

	_, err = imp.Reanchor(ctx, ReanchorOptions{AccountID: "signal", Apply: true})
	require.ErrorIs(err, ErrReanchorNeedsResolution)

	// Source is still marked and original source_message_ids are untouched.
	src, err := st.GetSourceByTypeAndIdentifier(ctx, sourceTypeBeeper, "signal")
	require.NoError(err)
	_, marked, err := st.GetArchiveMarker(ctx, store.BeeperReanchorMarkerKey(src.ID))
	require.NoError(err)
	assert.True(marked)

	// Operator resolves explicitly with --anchor '!ambig:beeper.local=new-2b'.
	chatID, res, err := ParseAnchorResolution("!ambig:beeper.local=new-2b")
	require.NoError(err)
	applied, err := imp.Reanchor(ctx, ReanchorOptions{
		AccountID:   "signal",
		Apply:       true,
		Resolutions: map[string]AnchorResolution{chatID: res},
	})
	require.NoError(err)
	assert.True(applied.Applied)
	assert.Equal(1, applied.ResolvedChats)

	sum, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(1), sum.MessagesAdded)
}

func TestReanchorNeverGuessesFromDisplayNameOrChatTitle(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	ts := time.Now().Add(-3 * time.Hour).UTC().Truncate(time.Second)
	f := newFakeBeeper(t)
	f.addChat(&fakeChat{
		ID: "!room1:beeper.local", AccountID: "signal", Network: "Signal", Title: "Shared Name", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_alice_1:beeper.local", "fullName": "Alice"},
		},
		Msgs: []fakeMsg{
			{ID: "old-1", SortKey: 1, Timestamp: ts, Text: "hello", SenderID: "@signal_alice_1:beeper.local", SenderName: "Alice"},
		},
		LastActivity: ts,
	})

	imp, _, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Live Beeper has the SAME chat title and SAME sender display name "Alice"
	// and SAME timestamp and text, but a DIFFERENT stable SenderID!
	ch := f.chat("!room1:beeper.local")
	ch.Msgs = []fakeMsg{
		{ID: "new-1", SortKey: 10, Timestamp: ts, Text: "hello", SenderID: "@signal_alice_2:beeper.local", SenderName: "Alice"},
	}
	// Also add another chat with the same Title "Shared Name" and same SenderID
	// but a DIFFERENT stable ChatID.
	f.addChat(&fakeChat{
		ID: "!room2:beeper.local", AccountID: "signal", Network: "Signal", Title: "Shared Name", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_alice_1:beeper.local", "fullName": "Alice"},
		},
		Msgs: []fakeMsg{
			{ID: "other-1", SortKey: 20, Timestamp: ts, Text: "hello", SenderID: "@signal_alice_1:beeper.local", SenderName: "Alice"},
		},
		LastActivity: ts,
	})

	preview, err := imp.Reanchor(ctx, ReanchorOptions{AccountID: "signal", Apply: false})
	require.NoError(err)
	assert.False(preview.CanApply)
	assert.Equal(0, preview.MatchedChats)
	assert.Equal(1, preview.UnresolvedChats)
	require.Len(preview.Chats, 1)
	assert.Equal("!room1:beeper.local", preview.Chats[0].ChatID)
	assert.Equal(ReanchorChatUnresolved, preview.Chats[0].Status)
}

func TestRepeatSyncWhileReanchorRequiredReportsPausedWithoutAddingFailedRuns(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	f := newFakeBeeper(t)
	f.addChat(e2eChat())
	imp, st, done := newTestImporter(t, f)
	defer done()

	sourceID := reassignFirstAnchor(t, f, imp, st)

	// First failing sync records the failure and sets the reanchor marker.
	_, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.ErrorIs(err, ErrNeedsReanchor)

	var failedRunsBefore int
	require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(
		`SELECT COUNT(*) FROM sync_runs WHERE source_id = ? AND status = 'failed'`), sourceID).Scan(&failedRunsBefore))
	assert.Equal(1, failedRunsBefore)

	// Repeat scheduled sync pauses immediately without calling Beeper or
	// creating another failed sync run.
	f.resetRequests()
	sumSched, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true, Scheduled: true})
	var pausedErr *ReanchorPausedError
	require.ErrorAs(err, &pausedErr)
	require.ErrorIs(err, ErrNeedsReanchor)
	assert.True(sumSched.ReanchorRequired)
	assert.Empty(f.requests(), "scheduled sync of a paused account must not call Beeper")

	// Repeat manual sync probes anchors read-only and reports paused without
	// creating another failed sync run.
	sumManual, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.ErrorAs(err, &pausedErr)
	require.ErrorIs(err, ErrNeedsReanchor)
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
	f := newFakeBeeper(t)
	f.pageSize = 2
	f.addChat(&fakeChat{
		ID: "!busy:beeper.local", AccountID: "signal", Network: "Signal", Title: "Busy", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []fakeMsg{
			{ID: "old-1", SortKey: 1, Timestamp: base, Text: "archived msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base,
	})

	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Reinstall + 6 newer messages (> MaxOverlapPages=2 * pageSize=2 = 4).
	ch := f.chat("!busy:beeper.local")
	ch.Msgs = []fakeMsg{
		{ID: "new-1", SortKey: 10, Timestamp: base, Text: "archived msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	for i := range 6 {
		ch.Msgs = append(ch.Msgs, fakeMsg{
			ID:         fmt.Sprintf("newer-%d", i+1),
			SortKey:    11 + i,
			Timestamp:  base.Add(time.Duration(i+1) * time.Hour),
			Text:       fmt.Sprintf("new %d", i+1),
			SenderID:   "@signal_peer:beeper.local",
			SenderName: "Peer",
		})
	}
	ch.LastActivity = base.Add(6 * time.Hour)

	preview, err := imp.Reanchor(ctx, ReanchorOptions{AccountID: "signal", MaxOverlapPages: 2})
	require.NoError(err)
	assert.False(preview.CanApply)
	require.Len(preview.Chats, 1)
	assert.Equal(ReanchorChatUnresolved, preview.Chats[0].Status)
	assert.True(preview.Chats[0].OverlapTruncated)

	// Operator can resolve with keep-history without deleting archived history.
	chatID, res, err := ParseAnchorResolution("!busy:beeper.local=keep-history")
	require.NoError(err)
	applied, err := imp.Reanchor(ctx, ReanchorOptions{
		AccountID:       "signal",
		Apply:           true,
		MaxOverlapPages: 2,
		Resolutions:     map[string]AnchorResolution{chatID: res},
	})
	require.NoError(err)
	assert.True(applied.Applied)

	// Next sync appends only messages newer than the head, preserving archived msg.
	f.appendMsg("!busy:beeper.local", fakeMsg{
		ID: "after-head", SortKey: 99, Timestamp: base.Add(8 * time.Hour),
		Text: "after keep-history", SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
	})
	sum, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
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
	f := newFakeBeeper(t)
	f.addChat(&fakeChat{
		ID: "!dup:beeper.local", AccountID: "signal", Network: "Signal", Title: "Dup", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []fakeMsg{
			{ID: "old-1", SortKey: 1, Timestamp: ts, Text: "ok", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "old-2", SortKey: 2, Timestamp: ts, Text: "ok", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: ts,
	})

	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// One of the two identical messages was deleted upstream and IDs reassigned.
	ch := f.chat("!dup:beeper.local")
	ch.Msgs = []fakeMsg{
		{ID: "live-1", SortKey: 20, Timestamp: ts, Text: "ok", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}

	preview, err := imp.Reanchor(ctx, ReanchorOptions{AccountID: "signal"})
	require.NoError(err)
	assert.False(preview.CanApply)
	assert.Equal(1, preview.AmbiguousChats)
	require.Len(preview.Chats[0].Candidates, 2)

	// Passing bare live ID without archived DB ID must still fail because two
	// archived messages match live-1.
	chatID, bareRes, err := ParseAnchorResolution("!dup:beeper.local=live-1")
	require.NoError(err)
	_, err = imp.Reanchor(ctx, ReanchorOptions{
		AccountID:   "signal",
		Apply:       true,
		Resolutions: map[string]AnchorResolution{chatID: bareRes},
	})
	require.ErrorContains(err, "<archivedID>:live-1")

	// Passing explicit <archivedID>:<liveID> succeeds and preserves both archived rows.
	chosen := preview.Chats[0].Candidates[0]
	chatID, pairRes, err := ParseAnchorResolution(fmt.Sprintf("!dup:beeper.local=%d:live-1", chosen.ArchivedMessageID))
	require.NoError(err)
	applied, err := imp.Reanchor(ctx, ReanchorOptions{
		AccountID:   "signal",
		Apply:       true,
		Resolutions: map[string]AnchorResolution{chatID: pairRes},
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
	f := newFakeBeeper(t)
	f.addChat(&fakeChat{
		ID: "!ephemeral:beeper.local", AccountID: "signal", Network: "Signal", Title: "Ephemeral", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []fakeMsg{
			{ID: "old-1", SortKey: 1, Timestamp: base, Text: "disappeared", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base,
	})

	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Upstream deleted old-1; live chat only has a strictly newer message.
	ch := f.chat("!ephemeral:beeper.local")
	ch.Msgs = []fakeMsg{
		{ID: "live-new", SortKey: 50, Timestamp: base.Add(10 * time.Hour), Text: "brand new", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	ch.LastActivity = base.Add(10 * time.Hour)

	// Zero matched anchors across the entire source blocks blind apply.
	preview, err := imp.Reanchor(ctx, ReanchorOptions{AccountID: "signal"})
	require.NoError(err)
	assert.False(preview.CanApply)
	assert.Equal(1, preview.NewerOnlyChats)
	assert.Contains(preview.BlockedReason, "no candidate anchor matched")

	// Explicit backfill confirmation preserves old-1 and syncs live-new.
	chatID, res, err := ParseAnchorResolution("!ephemeral:beeper.local=backfill")
	require.NoError(err)
	applied, err := imp.Reanchor(ctx, ReanchorOptions{
		AccountID:   "signal",
		Apply:       true,
		Resolutions: map[string]AnchorResolution{chatID: res},
	})
	require.NoError(err)
	assert.True(applied.Applied)

	sum, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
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
	f := newFakeBeeper(t)
	f.addChat(&fakeChat{
		ID: "!edit:beeper.local", AccountID: "signal", Network: "Signal", Title: "Edit", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []fakeMsg{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "older msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "2", SortKey: 2, Timestamp: base.Add(time.Minute), Text: "before edit", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base.Add(time.Minute),
	})

	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Reassign IDs and edit the newest archived message; an older message still
	// matches, plus a strictly newer message arrived. Auto-matching on the older
	// message would duplicate the edited newest message on the next sync.
	editAt := base.Add(2 * time.Minute)
	ch := f.chat("!edit:beeper.local")
	ch.Msgs = []fakeMsg{
		{ID: "new-1", SortKey: 101, Timestamp: base, Text: "older msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-2", SortKey: 102, Timestamp: base.Add(time.Minute), EditedTimestamp: &editAt, Text: "after edit", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-3", SortKey: 103, Timestamp: base.Add(5 * time.Minute), Text: "brand new", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	ch.LastActivity = base.Add(5 * time.Minute)

	preview, err := imp.Reanchor(ctx, ReanchorOptions{AccountID: "signal"})
	require.NoError(err)
	assert.False(preview.CanApply, "unmatched edited live message in overlap must require resolution")
	require.Len(preview.Chats, 1)
	assert.Equal(ReanchorChatUnresolved, preview.Chats[0].Status)
	assert.Contains(preview.Chats[0].Reason, "unmatched live")

	// Operator explicitly pairs archived #2 with live new-2; next sync imports
	// only new-3 without duplicating the edited message.
	var archID int64
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT id FROM messages WHERE source_message_id = '2'`).Scan(&archID))
	chatID, res, err := ParseAnchorResolution(fmt.Sprintf("!edit:beeper.local=%d:new-2", archID))
	require.NoError(err)
	applied, err := imp.Reanchor(ctx, ReanchorOptions{
		AccountID:   "signal",
		Apply:       true,
		Resolutions: map[string]AnchorResolution{chatID: res},
	})
	require.NoError(err)
	assert.True(applied.Applied)

	sum, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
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
	f := newFakeBeeper(t)
	f.addChat(&fakeChat{
		ID: "!img:beeper.local", AccountID: "signal", Network: "Signal", Title: "Img", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []fakeMsg{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "stable older", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{
				ID: "2", SortKey: 2, Timestamp: base.Add(time.Minute), Type: "IMAGE", Text: "",
				SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
				Attachments: []map[string]any{{"id": "mxc://beeper.local/photo1", "type": "img", "mimeType": "image/png", "fileName": "a.png", "fileSize": 100}},
			},
		},
		LastActivity: base.Add(time.Minute),
	})

	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Simulate missing beeper_json on the archived image row (whose body text is "[image]").
	_, err = st.DB().ExecContext(ctx, `DELETE FROM message_raw WHERE message_id = (SELECT id FROM messages WHERE source_message_id = '2')`)
	require.NoError(err)

	// Image disappeared upstream; an unrelated plain TEXT message "[image]"
	// from the same sender sits 1 second later.
	ch := f.chat("!img:beeper.local")
	ch.Msgs = []fakeMsg{
		{ID: "new-1", SortKey: 101, Timestamp: base, Text: "stable older", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-text", SortKey: 102, Timestamp: base.Add(time.Minute + time.Second), Type: "TEXT", Text: "[image]", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	ch.LastActivity = base.Add(time.Minute + time.Second)

	preview, err := imp.Reanchor(ctx, ReanchorOptions{AccountID: "signal"})
	require.NoError(err)
	assert.False(preview.CanApply, "missing beeper_json must block automatic binding")
	require.Len(preview.Chats, 1)
	assert.Equal(ReanchorChatUnresolved, preview.Chats[0].Status)
	assert.Nil(preview.Chats[0].Anchor)
}

func TestReanchorAllGoneChatsCanBeConfirmedWithKeepHistory(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-4 * time.Hour).UTC().Truncate(time.Second)
	f := newFakeBeeper(t)
	f.addChat(&fakeChat{
		ID: "!gone:beeper.local", AccountID: "signal", Network: "Signal", Title: "Gone", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []fakeMsg{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "archived only", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base,
	})

	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Remove the chat from Beeper entirely.
	f.mu.Lock()
	f.chats = nil
	f.mu.Unlock()

	// Unconfirmed plan stays blocked when zero chats matched.
	preview, err := imp.Reanchor(ctx, ReanchorOptions{AccountID: "signal"})
	require.NoError(err)
	assert.False(preview.CanApply)
	assert.Equal(1, preview.GoneChats)

	// Message binding and backfill against a missing chat are rejected.
	chatID, msgRes, err := ParseAnchorResolution("!gone:beeper.local=999")
	require.NoError(err)
	_, err = imp.Reanchor(ctx, ReanchorOptions{AccountID: "signal", Resolutions: map[string]AnchorResolution{chatID: msgRes}})
	require.ErrorContains(err, "no longer exists")

	chatID, bfRes, err := ParseAnchorResolution("!gone:beeper.local=backfill")
	require.NoError(err)
	_, err = imp.Reanchor(ctx, ReanchorOptions{AccountID: "signal", Resolutions: map[string]AnchorResolution{chatID: bfRes}})
	require.ErrorContains(err, "no longer exists")

	// Explicit keep-history resolves the missing chat and unblocks re-anchor.
	chatID, keepRes, err := ParseAnchorResolution("!gone:beeper.local=keep-history")
	require.NoError(err)
	applied, err := imp.Reanchor(ctx, ReanchorOptions{
		AccountID:   "signal",
		Apply:       true,
		Resolutions: map[string]AnchorResolution{chatID: keepRes},
	})
	require.NoError(err)
	assert.True(applied.Applied)
	assert.Equal(1, applied.ResolvedChats)

	src, err := st.GetSourceByTypeAndIdentifier(ctx, sourceTypeBeeper, "signal")
	require.NoError(err)
	state, err := imp.loadResumeState(ctx, src.ID, false)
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
	f := newFakeBeeper(t)
	f.pageSize = 1
	f.addChat(&fakeChat{
		ID: "!trunc:beeper.local", AccountID: "signal", Network: "Signal", Title: "Trunc", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []fakeMsg{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "ping", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base,
	})

	imp, _, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Page 1 (newest) holds a candidate match at base+1s; page 2 holds a second
	// candidate at base within the 2s tolerance window. With MaxOverlapPages=1,
	// scanning enters the interval on page 1 but stops before completing it.
	ch := f.chat("!trunc:beeper.local")
	ch.Msgs = []fakeMsg{
		{ID: "new-a", SortKey: 10, Timestamp: base, Text: "ping", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-b", SortKey: 11, Timestamp: base.Add(time.Second), Text: "ping", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	ch.LastActivity = base.Add(time.Second)

	preview, err := imp.Reanchor(ctx, ReanchorOptions{AccountID: "signal", MaxOverlapPages: 1})
	require.NoError(err)
	assert.False(preview.CanApply, "truncated overlap scan must not accept a partial match as unique")
	require.Len(preview.Chats, 1)
	assert.Equal(ReanchorChatUnresolved, preview.Chats[0].Status)
	assert.True(preview.Chats[0].OverlapTruncated)
}

func TestReanchorPreservesUnfinishedBackfillAndTailProbeBoundary(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-6 * time.Hour).UTC().Truncate(time.Second)
	f := newFakeBeeper(t)
	f.pageSize = 2
	f.addChat(&fakeChat{
		ID: "!unfin:beeper.local", AccountID: "signal", Network: "Signal", Title: "Unfinished", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []fakeMsg{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "msg 1", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "2", SortKey: 2, Timestamp: base.Add(time.Minute), Text: "msg 2", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "3", SortKey: 3, Timestamp: base.Add(2 * time.Minute), Text: "msg 3", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "4", SortKey: 4, Timestamp: base.Add(3 * time.Minute), Text: "msg 4", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base.Add(3 * time.Minute),
	})

	imp, st, done := newTestImporter(t, f)
	defer done()

	// Limited import archives only the newest 2 messages (3, 4), leaving Done=false.
	sum1, err := imp.Import(ctx, ImportOptions{AccountID: "signal", Limit: 2, NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(2), sum1.MessagesAdded)

	// Reassign IDs on all 4 messages.
	ch := f.chat("!unfin:beeper.local")
	ch.Msgs = []fakeMsg{
		{ID: "new-1", SortKey: 101, Timestamp: base, Text: "msg 1", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-2", SortKey: 102, Timestamp: base.Add(time.Minute), Text: "msg 2", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-3", SortKey: 103, Timestamp: base.Add(2 * time.Minute), Text: "msg 3", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-4", SortKey: 104, Timestamp: base.Add(3 * time.Minute), Text: "msg 4", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}

	// If archived window limit stops short of the chat's oldest archived message,
	// re-anchor refuses to silently mark the unfinished chat complete.
	shortPreview, err := imp.Reanchor(ctx, ReanchorOptions{AccountID: "signal", ArchivedWindowLimit: 1})
	require.NoError(err)
	assert.False(shortPreview.CanApply)
	assert.Equal(ReanchorChatUnresolved, shortPreview.Chats[0].Status)

	// With full overlap verified, re-anchor preserves Done=false and sets Oldest
	// to new-3's sortKey so the next sync resumes into msg 1 and msg 2.
	applied, err := imp.Reanchor(ctx, ReanchorOptions{AccountID: "signal", Apply: true})
	require.NoError(err)
	assert.True(applied.Applied)

	sum2, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(2), sum2.MessagesAdded, "resumed backfill must import only older unarchived messages")

	var count int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM messages WHERE message_type = 'beeper'`).Scan(&count))
	assert.Equal(4, count)
}

func TestReanchorReconnectsRetiredMessagesOnReactionAndFullSync(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()

	base := time.Now().Add(-10 * time.Hour).UTC().Truncate(time.Second)
	f := newFakeBeeper(t)
	f.addChat(&fakeChat{
		ID: "!large:beeper.local", AccountID: "signal", Network: "Signal", Title: "Large", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []fakeMsg{
			{ID: "1", SortKey: 1, Timestamp: base, Text: "oldest msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "2", SortKey: 2, Timestamp: base.Add(time.Minute), Text: "second msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "3", SortKey: 3, Timestamp: base.Add(2 * time.Minute), Text: "third msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
			{ID: "4", SortKey: 4, Timestamp: base.Add(3 * time.Minute), Text: "fourth msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base.Add(3 * time.Minute),
	})

	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Reassign IDs; reuse old ID "1" for a brand-new message at a later time.
	ch := f.chat("!large:beeper.local")
	ch.Msgs = []fakeMsg{
		{ID: "new-1", SortKey: 101, Timestamp: base, Text: "oldest msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-2", SortKey: 102, Timestamp: base.Add(time.Minute), Text: "second msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-3", SortKey: 103, Timestamp: base.Add(2 * time.Minute), Text: "third msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		{ID: "new-4", SortKey: 104, Timestamp: base.Add(3 * time.Minute), Text: "fourth msg", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}

	// Re-anchor with a 2-message overlap window so msgs 1 and 2 stay retired
	// (msgvault-invalidated:*) while msgs 3 and 4 are rekeyed immediately.
	applied, err := imp.Reanchor(ctx, ReanchorOptions{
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
	f.appendMsg("!large:beeper.local", fakeMsg{
		ID: "rx-event-1", SortKey: 105, Timestamp: base.Add(4 * time.Minute),
		Type: "REACTION", LinkedMessageID: "new-1", SenderID: "@me:beeper.local", IsSender: true,
	})
	// Also append a brand-new message reusing old pre-reanchor ID "1".
	f.appendMsg("!large:beeper.local", fakeMsg{
		ID: "1", SortKey: 106, Timestamp: base.Add(5 * time.Minute),
		Text: "reused old ID safely", SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
	})

	sumInc, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)
	assert.Equal(int64(1), sumInc.MessagesAdded, "only the brand-new message reusing ID 1 is added")
	assert.Equal(int64(1), sumInc.ReactionsRefreshed, "reaction target reconnected in place")

	// 2. Full sync re-walks every message including retired msg 2 ("new-2"):
	// must reconnect in place with zero duplicates.
	sumFull, err := imp.Import(ctx, ImportOptions{AccountID: "signal", Full: true, NoMedia: true})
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
	f := newFakeBeeper(t)
	f.setAsset("mxc://beeper.local/img1", []byte("png-bytes"))
	f.addChat(&fakeChat{
		ID: "!media:beeper.local", AccountID: "signal", Network: "Signal", Title: "Media", Type: "single",
		Participants: []map[string]any{
			{"id": "@me:beeper.local", "isSelf": true},
			{"id": "@signal_peer:beeper.local", "fullName": "Peer"},
		},
		Msgs: []fakeMsg{
			{
				ID: "1", SortKey: 1, Timestamp: base, Type: "IMAGE",
				SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
				Attachments: []map[string]any{{"id": "mxc://beeper.local/img1", "type": "img", "mimeType": "image/png", "fileName": "pic.png", "fileSize": 9}},
			},
			{ID: "2", SortKey: 2, Timestamp: base.Add(time.Minute), Text: "newer", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
		},
		LastActivity: base.Add(time.Minute),
	})

	imp, st, done := newTestImporter(t, f)
	defer done()

	// Initial sync with NoMedia leaves a pending media marker on msg 1.
	_, err := imp.Import(ctx, ImportOptions{AccountID: "signal", NoMedia: true})
	require.NoError(err)

	// Reassign IDs and re-anchor only msg 2 (ArchivedWindowLimit: 1) so msg 1
	// stays retired with source_message_id = msgvault-invalidated:<id>.
	ch := f.chat("!media:beeper.local")
	ch.Msgs = []fakeMsg{
		{
			ID: "new-1", SortKey: 101, Timestamp: base, Type: "IMAGE",
			SenderID: "@signal_peer:beeper.local", SenderName: "Peer",
			Attachments: []map[string]any{{"id": "mxc://beeper.local/img1", "type": "img", "mimeType": "image/png", "fileName": "pic.png", "fileSize": 9}},
		},
		{ID: "new-2", SortKey: 102, Timestamp: base.Add(time.Minute), Text: "newer", SenderID: "@signal_peer:beeper.local", SenderName: "Peer"},
	}
	_, err = imp.Reanchor(ctx, ReanchorOptions{AccountID: "signal", Apply: true, ArchivedWindowLimit: 1})
	require.NoError(err)

	// BackfillMedia must download the attachment from retained beeper_json refs
	// instead of calling GetMessage with msgvault-invalidated:<id> and wiping markers.
	attDir := t.TempDir()
	sum, err := imp.BackfillMedia(ctx, ImportOptions{AccountID: "signal", AttachmentsDir: attDir})
	require.NoError(err)
	assert.Equal(int64(1), sum.AttachmentsDownloaded)

	var storedCount int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM attachments WHERE content_hash IS NOT NULL AND content_hash <> ''`).Scan(&storedCount))
	assert.Equal(1, storedCount)
}
