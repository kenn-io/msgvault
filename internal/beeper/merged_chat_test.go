package beeper

import (
	"database/sql"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeper/wire"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/beepertest"
)

type storedBeeperMessage struct {
	sourceIdentifier string
	sourceMessageID  string
	body             string
	deleted          bool
}

func queryStoredBeeperMessages(t *testing.T, st *store.Store) []storedBeeperMessage {
	t.Helper()
	rows, err := st.DB().QueryContext(t.Context(), `
		SELECT s.identifier, m.source_message_id, COALESCE(mb.body_text, ''), m.deleted_from_source_at IS NOT NULL
		FROM messages m
		JOIN sources s ON s.id = m.source_id
		LEFT JOIN message_bodies mb ON mb.message_id = m.id
		ORDER BY m.source_message_id, s.identifier`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	var got []storedBeeperMessage
	for rows.Next() {
		var r storedBeeperMessage
		require.NoError(t, rows.Scan(&r.sourceIdentifier, &r.sourceMessageID, &r.body, &r.deleted))
		got = append(got, r)
	}
	require.NoError(t, rows.Err())
	return got
}

// TestMergedChatMessagesArchivedOncePerAccount verifies that a Beeper merge
// container listed under the Beeper account and each member account archives
// each member message only under its owning account's source, leaves the
// Beeper account's container empty unless it has native Beeper messages, and
// omits messages from accounts that are excluded or not synced.
func TestMergedChatMessagesArchivedOncePerAccount(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)

	base := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID:               "!merged-container:example.test",
		AccountID:        "beeper",
		MemberAccountIDs: []string{"whatsapp", "signal", "telegram"},
		Merge: &wire.ChatMerge{
			ChatIDs:       []string{"!wa-member:example.test", "!sig-member:example.test", "!tg-member:example.test"},
			DefaultChatID: "!wa-member:example.test",
		},
		Network:      "Beeper",
		Title:        "Casey Example",
		Type:         "single",
		LastActivity: base.Add(4 * time.Minute),
		Participants: []map[string]any{
			{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
			{"id": "@peer:example.test", "fullName": "Casey Example", "phoneNumber": "+15550100123"},
		},
		Msgs: []beepertest.Message{
			{
				ID: "101", ChatID: "!wa-member:example.test", AccountID: "whatsapp",
				SortKey: 101, Timestamp: base,
				Text: "hello from whatsapp", SenderID: "@peer:example.test", SenderName: "Casey Example",
			},
			{
				ID: "102", ChatID: "!sig-member:example.test", AccountID: "signal",
				SortKey: 102, Timestamp: base.Add(time.Minute),
				Text: "hello from signal", SenderID: "@peer:example.test", SenderName: "Casey Example",
			},
			{
				ID: "103", ChatID: "!wa-member:example.test", AccountID: "whatsapp",
				SortKey: 103, Timestamp: base.Add(2 * time.Minute),
				Text: "reply on whatsapp", SenderID: "@self:example.test", SenderName: "Self Example", IsSender: true,
			},
			{
				ID: "104", ChatID: "!sig-member:example.test", AccountID: "signal",
				SortKey: 104, Timestamp: base.Add(3 * time.Minute),
				Text: "reply on signal", SenderID: "@self:example.test", SenderName: "Self Example", IsSender: true,
			},
			{
				ID: "105", ChatID: "!tg-member:example.test", AccountID: "telegram",
				SortKey: 105, Timestamp: base.Add(4 * time.Minute),
				Text: "excluded telegram message", SenderID: "@peer:example.test", SenderName: "Casey Example",
			},
		},
	})
	// Non-merged single-account chat must continue archiving every message.
	f.AddChat(&beepertest.Chat{
		ID:           "!plain-signal:example.test",
		AccountID:    "signal",
		Network:      "Signal",
		Title:        "Dana Example",
		Type:         "single",
		LastActivity: base.Add(5 * time.Minute),
		Participants: []map[string]any{
			{"id": "@self:example.test", "fullName": "Self Example", "isSelf": true},
			{"id": "@dana:example.test", "fullName": "Dana Example"},
		},
		Msgs: []beepertest.Message{
			{
				ID: "201", SortKey: 201, Timestamp: base.Add(5 * time.Minute),
				Text: "plain signal message", SenderID: "@dana:example.test", SenderName: "Dana Example",
			},
		},
	})

	imp, st, closeServer := newTestImporter(t, f)
	defer closeServer()

	// Sync whatsapp, signal, and beeper (telegram is excluded / not synced).
	waSum, err := imp.Import(t.Context(), ImportOptions{AccountID: "whatsapp", NoMedia: true})
	requirements.NoError(err)
	sigSum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	requirements.NoError(err)
	beeperSum, err := imp.Import(t.Context(), ImportOptions{AccountID: "beeper", NoMedia: true})
	requirements.NoError(err)

	assertions.EqualValues(2, waSum.MessagesAdded)
	assertions.EqualValues(3, sigSum.MessagesAdded) // 2 merged signal + 1 plain signal
	assertions.EqualValues(0, beeperSum.MessagesAdded)

	assertions.Equal([]storedBeeperMessage{
		{sourceIdentifier: "whatsapp", sourceMessageID: "101", body: "hello from whatsapp"},
		{sourceIdentifier: "signal", sourceMessageID: "102", body: "hello from signal"},
		{sourceIdentifier: "whatsapp", sourceMessageID: "103", body: "reply on whatsapp"},
		{sourceIdentifier: "signal", sourceMessageID: "104", body: "reply on signal"},
		{sourceIdentifier: "signal", sourceMessageID: "201", body: "plain signal message"},
	}, queryStoredBeeperMessages(t, st))

	// Anchors must only reference messages belonging to the synced account;
	// beeper archived zero messages and must remain re-syncable without error.
	waState, err := imp.loadResumeState(t.Context(), waSum.SourceID, false)
	requirements.NoError(err)
	requirements.Len(waState.Anchors, 1)
	assertions.Equal("103", waState.Anchors[0].MessageID)

	beeperState, err := imp.loadResumeState(t.Context(), beeperSum.SourceID, false)
	requirements.NoError(err)
	assertions.Empty(beeperState.Anchors)

	beeperSecond, err := imp.Import(t.Context(), ImportOptions{AccountID: "beeper", NoMedia: true})
	requirements.NoError(err)
	assertions.EqualValues(0, beeperSecond.MessagesAdded)
}

// TestMergedChatKeepsMessageWithoutAccountID verifies that a message returned
// through a merge container without an accountID is kept rather than dropped.
func TestMergedChatKeepsMessageWithoutAccountID(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)

	base := time.Now().Add(-48 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID:               "!merged-missing-acct:example.test",
		AccountID:        "beeper",
		MemberAccountIDs: []string{"whatsapp"},
		Merge: &wire.ChatMerge{
			ChatIDs: []string{"!wa-member:example.test"},
		},
		Network:      "Beeper",
		Title:        "Missing AccountID",
		Type:         "single",
		LastActivity: base.Add(time.Minute),
		Participants: []map[string]any{
			{"id": "@self:example.test", "isSelf": true},
			{"id": "@peer:example.test", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{
				ID: "301", ChatID: "!wa-member:example.test", OmitAccountID: true,
				SortKey: 301, Timestamp: base,
				Text: "message without accountID", SenderID: "@peer:example.test", SenderName: "Peer",
			},
			{
				ID: "302", ChatID: "!sig-member:example.test", AccountID: "signal",
				SortKey: 302, Timestamp: base.Add(time.Minute),
				Text: "signal only", SenderID: "@peer:example.test", SenderName: "Peer",
			},
		},
	})

	imp, st, closeServer := newTestImporter(t, f)
	defer closeServer()

	waSum, err := imp.Import(t.Context(), ImportOptions{AccountID: "whatsapp", NoMedia: true})
	requirements.NoError(err)
	assertions.EqualValues(1, waSum.MessagesAdded)
	assertions.Equal([]storedBeeperMessage{
		{sourceIdentifier: "whatsapp", sourceMessageID: "301", body: "message without accountID"},
	}, queryStoredBeeperMessages(t, st))
}

// TestMergedChatBackfillWalksPastOtherAccountPages verifies that backfill keeps
// paging past pages consisting solely of another member account's messages and
// still primes the incremental cursor at the container head.
func TestMergedChatBackfillWalksPastOtherAccountPages(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)

	base := time.Now().Add(-72 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	f.PageSize = 2
	f.AddChat(&beepertest.Chat{
		ID:               "!merged-paged:example.test",
		AccountID:        "beeper",
		MemberAccountIDs: []string{"whatsapp", "signal"},
		Merge: &wire.ChatMerge{
			ChatIDs: []string{"!wa-paged:example.test", "!sig-paged:example.test"},
		},
		Network:      "Beeper",
		Title:        "Paged Merge",
		Type:         "single",
		LastActivity: base.Add(5 * time.Minute),
		Participants: []map[string]any{
			{"id": "@self:example.test", "isSelf": true},
			{"id": "@peer:example.test", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "10", ChatID: "!wa-paged:example.test", AccountID: "whatsapp", SortKey: 10, Timestamp: base, Text: "wa oldest", SenderID: "@peer:example.test"},
			{ID: "11", ChatID: "!wa-paged:example.test", AccountID: "whatsapp", SortKey: 11, Timestamp: base.Add(time.Minute), Text: "wa older", SenderID: "@peer:example.test"},
			{ID: "12", ChatID: "!sig-paged:example.test", AccountID: "signal", SortKey: 12, Timestamp: base.Add(2 * time.Minute), Text: "sig 1", SenderID: "@peer:example.test"},
			{ID: "13", ChatID: "!sig-paged:example.test", AccountID: "signal", SortKey: 13, Timestamp: base.Add(3 * time.Minute), Text: "sig 2", SenderID: "@peer:example.test"},
			{ID: "14", ChatID: "!sig-paged:example.test", AccountID: "signal", SortKey: 14, Timestamp: base.Add(4 * time.Minute), Text: "sig 3", SenderID: "@peer:example.test"},
			{ID: "15", ChatID: "!sig-paged:example.test", AccountID: "signal", SortKey: 15, Timestamp: base.Add(5 * time.Minute), Text: "sig newest", SenderID: "@peer:example.test"},
		},
	})

	imp, st, closeServer := newTestImporter(t, f)
	defer closeServer()

	waSum, err := imp.Import(t.Context(), ImportOptions{AccountID: "whatsapp", NoMedia: true})
	requirements.NoError(err)
	assertions.EqualValues(2, waSum.MessagesAdded)
	assertions.Equal([]storedBeeperMessage{
		{sourceIdentifier: "whatsapp", sourceMessageID: "10", body: "wa oldest"},
		{sourceIdentifier: "whatsapp", sourceMessageID: "11", body: "wa older"},
	}, queryStoredBeeperMessages(t, st))

	waState, err := imp.loadResumeState(t.Context(), waSum.SourceID, false)
	requirements.NoError(err)
	cs := waState.Chats["!merged-paged:example.test"]
	requirements.NotNil(cs)
	assertions.True(cs.Done)
	assertions.Equal("15", cs.Newest, "head cursor should advance past other-account head pages")
	assertions.Equal("10", cs.Oldest)
}

// TestMergedChatIncrementalReconcileAndReactions verifies that incremental
// syncs, 24h reconciliation (edits/deletions), and reaction refreshes in a
// merge container stay scoped to each member account.
func TestMergedChatIncrementalReconcileAndReactions(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)

	now := time.Now().UTC().Truncate(time.Second)
	oldBase := now.Add(-48 * time.Hour)
	recentBase := now.Add(-2 * time.Hour)

	f := beepertest.New(t)
	chatID := "!merged-inc:example.test"
	f.AddChat(&beepertest.Chat{
		ID:               chatID,
		AccountID:        "beeper",
		MemberAccountIDs: []string{"whatsapp", "signal"},
		Merge: &wire.ChatMerge{
			ChatIDs: []string{"!wa-inc:example.test", "!sig-inc:example.test"},
		},
		Network:      "Beeper",
		Title:        "Incremental Merge",
		Type:         "single",
		LastActivity: recentBase.Add(time.Minute),
		Participants: []map[string]any{
			{"id": "@self:example.test", "isSelf": true},
			{"id": "@peer:example.test", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "400", ChatID: "!wa-inc:example.test", AccountID: "whatsapp", SortKey: 400, Timestamp: oldBase, Text: "old wa target", SenderID: "@peer:example.test"},
			{ID: "401", ChatID: "!wa-inc:example.test", AccountID: "whatsapp", SortKey: 401, Timestamp: recentBase, Text: "recent wa v1", SenderID: "@peer:example.test"},
			{ID: "402", ChatID: "!sig-inc:example.test", AccountID: "signal", SortKey: 402, Timestamp: recentBase.Add(time.Minute), Text: "recent sig v1", SenderID: "@peer:example.test"},
		},
	})

	imp, st, closeServer := newTestImporter(t, f)
	defer closeServer()

	wa1, err := imp.Import(t.Context(), ImportOptions{AccountID: "whatsapp", NoMedia: true})
	requirements.NoError(err)
	sig1, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	requirements.NoError(err)
	beeper1, err := imp.Import(t.Context(), ImportOptions{AccountID: "beeper", NoMedia: true})
	requirements.NoError(err)
	assertions.EqualValues(2, wa1.MessagesAdded)
	assertions.EqualValues(1, sig1.MessagesAdded)
	assertions.EqualValues(0, beeper1.MessagesAdded)

	// Append new messages for whatsapp, signal, and native beeper, edit 401,
	// delete 402, and add two REACTION events targeting 400 (one carrying
	// accountID="whatsapp", one omitting accountID).
	f.Mu.Lock()
	ch := f.Chats[0]
	editedAt := recentBase.Add(10 * time.Minute)
	ch.Msgs[0].Reactions = []map[string]any{
		{"id": "@self:example.test", "reactionKey": "👍", "participantID": "@self:example.test", "emoji": true},
	}
	ch.Msgs[1].Text = "recent wa v2"
	ch.Msgs[1].EditedTimestamp = &editedAt
	ch.Msgs[2].IsDeleted = true
	f.Mu.Unlock()

	f.AppendMsg(chatID, beepertest.Message{
		ID: "403", ChatID: "!wa-inc:example.test", AccountID: "whatsapp",
		SortKey: 403, Timestamp: recentBase.Add(2 * time.Minute),
		Text: "new wa message", SenderID: "@peer:example.test",
	})
	f.AppendMsg(chatID, beepertest.Message{
		ID: "404", ChatID: "!sig-inc:example.test", AccountID: "signal",
		SortKey: 404, Timestamp: recentBase.Add(3 * time.Minute),
		Text: "new sig message", SenderID: "@peer:example.test",
	})
	f.AppendMsg(chatID, beepertest.Message{
		ID: "405", ChatID: "!beeper-inc:example.test", AccountID: "beeper",
		SortKey: 405, Timestamp: recentBase.Add(4 * time.Minute),
		Text: "new native beeper message", SenderID: "@peer:example.test",
	})
	f.AppendMsg(chatID, beepertest.Message{
		ID: "406", ChatID: "!wa-inc:example.test", AccountID: "whatsapp",
		SortKey: 406, Timestamp: recentBase.Add(5 * time.Minute),
		Type: "REACTION", LinkedMessageID: "400", SenderID: "@self:example.test",
	})
	f.AppendMsg(chatID, beepertest.Message{
		ID: "407", ChatID: "!wa-inc:example.test", OmitAccountID: true,
		SortKey: 407, Timestamp: recentBase.Add(6 * time.Minute),
		Type: "REACTION", LinkedMessageID: "400", SenderID: "@self:example.test",
	})

	f.ResetRequests()
	sig2, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	requirements.NoError(err)
	assertions.EqualValues(1, sig2.MessagesAdded, "signal should add only 404")
	assertions.EqualValues(0, sig2.MessagesUpdated, "signal must not update whatsapp's edited 401")
	assertions.EqualValues(0, sig2.ReactionsRefreshed, "signal must not refresh whatsapp target 400")
	// Reaction 406 carried accountID="whatsapp" so signal must skip it; reaction
	// 407 omitted accountID so signal fetched 400 once and rejected it by target
	// accountID rather than archiving 400 under signal.
	sigReqs := f.Requests()
	get400Count := 0
	for _, req := range sigReqs {
		if strings.HasSuffix(req, "/messages/400") {
			get400Count++
		}
	}
	assertions.Equal(1, get400Count, "signal should skip whatsapp-owned reaction 406 and only probe 407's target")

	wa2, err := imp.Import(t.Context(), ImportOptions{AccountID: "whatsapp", NoMedia: true})
	requirements.NoError(err)
	assertions.EqualValues(1, wa2.MessagesAdded, "whatsapp should add only 403")
	assertions.EqualValues(3, wa2.MessagesUpdated, "whatsapp should update edited 401 and reaction-refreshed 400 (406 & 407)")
	assertions.EqualValues(2, wa2.ReactionsRefreshed)

	beeper2, err := imp.Import(t.Context(), ImportOptions{AccountID: "beeper", NoMedia: true})
	requirements.NoError(err)
	assertions.EqualValues(1, beeper2.MessagesAdded, "beeper should add native beeper message 405")

	assertions.Equal([]storedBeeperMessage{
		{sourceIdentifier: "whatsapp", sourceMessageID: "400", body: "old wa target"},
		{sourceIdentifier: "whatsapp", sourceMessageID: "401", body: "recent wa v2"},
		{sourceIdentifier: "signal", sourceMessageID: "402", body: "recent sig v1", deleted: true},
		{sourceIdentifier: "whatsapp", sourceMessageID: "403", body: "new wa message"},
		{sourceIdentifier: "signal", sourceMessageID: "404", body: "new sig message"},
		{sourceIdentifier: "beeper", sourceMessageID: "405", body: "new native beeper message"},
	}, queryStoredBeeperMessages(t, st))

	// Verify reaction landed on whatsapp's message 400.
	var reactionCount int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM reactions r
		JOIN messages m ON m.id = r.message_id
		WHERE m.source_id = ? AND m.source_message_id = '400'`), wa1.SourceID).Scan(&reactionCount))
	assertions.Equal(1, reactionCount)
}

// TestMergedChatTailScanIgnoresOtherAccountHistory verifies that tail scans on
// a completed merged chat do not reopen an account when older history belongs
// to another member account, and do reopen the owning account.
func TestMergedChatTailScanIgnoresOtherAccountHistory(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)

	base := time.Now().Add(-72 * time.Hour).UTC().Truncate(time.Second)
	f := beepertest.New(t)
	chatID := "!merged-tail:example.test"
	f.AddChat(&beepertest.Chat{
		ID:               chatID,
		AccountID:        "beeper",
		MemberAccountIDs: []string{"whatsapp", "signal"},
		Merge: &wire.ChatMerge{
			ChatIDs: []string{"!wa-tail:example.test", "!sig-tail:example.test"},
		},
		Network:       "Beeper",
		Title:         "Tail Scan Merge",
		Type:          "single",
		LastActivity:  base.Add(2 * time.Minute),
		TailCountdown: true,
		Participants: []map[string]any{
			{"id": "@self:example.test", "isSelf": true},
			{"id": "@peer:example.test", "fullName": "Peer"},
		},
		Msgs: []beepertest.Message{
			{ID: "502", ChatID: "!sig-tail:example.test", AccountID: "signal", SortKey: 502, Timestamp: base.Add(time.Minute), Text: "sig initial", SenderID: "@peer:example.test"},
			{ID: "503", ChatID: "!wa-tail:example.test", AccountID: "whatsapp", SortKey: 503, Timestamp: base.Add(2 * time.Minute), Text: "wa initial", SenderID: "@peer:example.test"},
		},
	})

	imp, st, closeServer := newTestImporter(t, f)
	defer closeServer()

	wa1, err := imp.Import(t.Context(), ImportOptions{AccountID: "whatsapp", NoMedia: true})
	requirements.NoError(err)
	sig1, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	requirements.NoError(err)

	// Beeper backfills an older Signal message behind both accounts' Oldest
	// cursor. Backdate LastTailScan so the next sync runs a tail scan.
	f.PrependMsgs(chatID, beepertest.Message{
		ID: "501", ChatID: "!sig-tail:example.test", AccountID: "signal",
		SortKey: 501, Timestamp: base, Text: "sig backfilled older", SenderID: "@peer:example.test",
	})
	oldScan := formatWatermark(time.Now().Add(-48 * time.Hour))
	for _, srcID := range []int64{wa1.SourceID, sig1.SourceID} {
		state, lerr := imp.loadResumeState(t.Context(), srcID, false)
		requirements.NoError(lerr)
		state.LastTailScan = oldScan
		blob, merr := state.Marshal()
		requirements.NoError(merr)
		var runID int64
		requirements.NoError(st.DB().QueryRowContext(t.Context(),
			st.Rebind(`SELECT id FROM sync_runs WHERE source_id = ? AND status = 'completed' ORDER BY id DESC LIMIT 1`), srcID).Scan(&runID))
		_, uerr := st.DB().ExecContext(t.Context(),
			st.Rebind(`UPDATE sync_runs SET cursor_after = ? WHERE id = ?`), blob, runID)
		requirements.NoError(uerr)
	}

	wa2, err := imp.Import(t.Context(), ImportOptions{AccountID: "whatsapp", NoMedia: true})
	requirements.NoError(err)
	assertions.EqualValues(0, wa2.ChatsReopened, "older signal history must not reopen whatsapp")
	assertions.EqualValues(0, wa2.MessagesAdded)

	sig2, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", NoMedia: true})
	requirements.NoError(err)
	assertions.EqualValues(1, sig2.ChatsReopened, "older signal history must reopen signal")
	assertions.EqualValues(1, sig2.MessagesAdded)

	assertions.Equal([]storedBeeperMessage{
		{sourceIdentifier: "signal", sourceMessageID: "501", body: "sig backfilled older"},
		{sourceIdentifier: "signal", sourceMessageID: "502", body: "sig initial"},
		{sourceIdentifier: "whatsapp", sourceMessageID: "503", body: "wa initial"},
	}, queryStoredBeeperMessages(t, st))
}

// TestMergedChatReanchorMatchesAccountMessagesOnly verifies that post-reinstall
// re-anchoring on a merged chat matches only the account's own messages and
// ignores other member accounts' messages interleaved in the overlap window.
func TestMergedChatReanchorMatchesAccountMessagesOnly(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)

	base := time.Now().Add(-72 * time.Hour).UTC().Truncate(time.Second)
	chatID := "!merged-reanchor:example.test"
	f := beepertest.New(t)
	f.AddChat(&beepertest.Chat{
		ID:               chatID,
		AccountID:        "beeper",
		MemberAccountIDs: []string{"whatsapp", "signal"},
		Merge: &wire.ChatMerge{
			ChatIDs: []string{"!wa-reanchor:example.test", "!sig-reanchor:example.test"},
		},
		Network:      "Beeper",
		Title:        "Reanchor Merge",
		Type:         "single",
		LastActivity: base.Add(3 * time.Minute),
		Participants: []map[string]any{
			{"id": "@self:example.test", "isSelf": true},
			{"id": "@peer:example.test", "fullName": "Peer", "phoneNumber": "+15550100999"},
		},
		Msgs: []beepertest.Message{
			{ID: "601", ChatID: "!wa-reanchor:example.test", AccountID: "whatsapp", SortKey: 601, Timestamp: base, Text: "wa one", SenderID: "@peer:example.test"},
			{ID: "602", ChatID: "!sig-reanchor:example.test", AccountID: "signal", SortKey: 602, Timestamp: base.Add(time.Minute), Text: "sig one", SenderID: "@peer:example.test"},
			{ID: "603", ChatID: "!wa-reanchor:example.test", AccountID: "whatsapp", SortKey: 603, Timestamp: base.Add(2 * time.Minute), Text: "wa two", SenderID: "@self:example.test", IsSender: true},
			{ID: "604", ChatID: "!sig-reanchor:example.test", AccountID: "signal", SortKey: 604, Timestamp: base.Add(3 * time.Minute), Text: "sig two", SenderID: "@self:example.test", IsSender: true},
		},
	})

	imp, st, closeServer := newTestImporter(t, f)
	defer closeServer()

	waSum, err := imp.Import(t.Context(), ImportOptions{AccountID: "whatsapp", NoMedia: true})
	requirements.NoError(err)
	requirements.EqualValues(2, waSum.MessagesAdded)

	// Simulate Beeper reinstall reassigning every message ID.
	f.Mu.Lock()
	ch := f.Chats[0]
	ch.Msgs = slices.Clone(ch.Msgs)
	ch.Msgs[0].ID, ch.Msgs[0].SortKey = "9001", 9001
	ch.Msgs[1].ID, ch.Msgs[1].SortKey = "9002", 9002
	ch.Msgs[2].ID, ch.Msgs[2].SortKey = "9003", 9003
	ch.Msgs[3].ID, ch.Msgs[3].SortKey = "9004", 9004
	f.Mu.Unlock()

	// Explicit anchor pointing at a Signal message must be rejected for whatsapp.
	_, err = imp.Reanchor(t.Context(), ReanchorOptions{
		AccountID: "whatsapp",
		Resolutions: map[string]AnchorResolution{
			chatID: {Kind: AnchorResolutionMessage, LiveMessageID: "9002"},
		},
	})
	requirements.Error(err)
	assertions.Contains(err.Error(), "belongs to account")

	// Automatic reanchor must match whatsapp's two messages cleanly despite the
	// interleaved Signal messages in the overlap window.
	report, err := imp.Reanchor(t.Context(), ReanchorOptions{AccountID: "whatsapp", Apply: true})
	requirements.NoError(err)
	assertions.True(report.Applied)
	assertions.Equal(1, report.MatchedChats)
	assertions.Equal(0, report.UnresolvedChats)
	assertions.EqualValues(2, report.MessagesRekeyed)

	// Verify a follow-up sync adds only a newly arriving whatsapp message.
	f.AppendMsg(chatID, beepertest.Message{
		ID: "9005", ChatID: "!sig-reanchor:example.test", AccountID: "signal",
		SortKey: 9005, Timestamp: base.Add(4 * time.Minute), Text: "sig three", SenderID: "@peer:example.test",
	})
	f.AppendMsg(chatID, beepertest.Message{
		ID: "9006", ChatID: "!wa-reanchor:example.test", AccountID: "whatsapp",
		SortKey: 9006, Timestamp: base.Add(5 * time.Minute), Text: "wa three", SenderID: "@peer:example.test",
	})
	waAfter, err := imp.Import(t.Context(), ImportOptions{AccountID: "whatsapp", NoMedia: true})
	requirements.NoError(err)
	assertions.EqualValues(1, waAfter.MessagesAdded)

	var ids []string
	rows, err := st.DB().QueryContext(t.Context(),
		st.Rebind(`SELECT source_message_id FROM messages WHERE source_id = ? ORDER BY source_message_id`), waSum.SourceID)
	requirements.NoError(err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id sql.NullString
		requirements.NoError(rows.Scan(&id))
		ids = append(ids, id.String)
	}
	requirements.NoError(rows.Err())
	assertions.Equal([]string{"9001", "9003", "9006"}, ids)
}

// TestMergedChatQuietRunDoesNotArmOtherAccountAnchor verifies that when a
// Beeper account holds only merge containers and a later incremental run (or
// media backfill) does not list an older quiet container, rearmAnchors still
// remembers the chat is merged and does not arm an anchor on another account's
// message — avoiding a false ErrNeedsReanchor if that message is later deleted.
func TestMergedChatQuietRunDoesNotArmOtherAccountAnchor(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)

	now := time.Now().UTC().Truncate(time.Second)
	f := beepertest.New(t)
	quietChatID := "!merged-quiet:example.test"
	activeChatID := "!merged-active:example.test"
	f.AddChat(&beepertest.Chat{
		ID:               quietChatID,
		AccountID:        "beeper",
		MemberAccountIDs: []string{"whatsapp"},
		Merge:            &wire.ChatMerge{ChatIDs: []string{"!wa-quiet:example.test"}},
		Network:          "Beeper",
		Title:            "Quiet Merge",
		Type:             "single",
		LastActivity:     now.Add(-48 * time.Hour),
		Participants: []map[string]any{
			{"id": "@self:example.test", "isSelf": true},
			{"id": "@peer-a:example.test", "fullName": "Peer A"},
		},
		Msgs: []beepertest.Message{
			{
				ID: "701", ChatID: "!wa-quiet:example.test", AccountID: "whatsapp",
				SortKey: 701, Timestamp: now.Add(-48 * time.Hour),
				Text: "whatsapp only", SenderID: "@peer-a:example.test",
			},
		},
	})
	f.AddChat(&beepertest.Chat{
		ID:               activeChatID,
		AccountID:        "beeper",
		MemberAccountIDs: []string{"signal"},
		Merge:            &wire.ChatMerge{ChatIDs: []string{"!sig-active:example.test"}},
		Network:          "Beeper",
		Title:            "Active Merge",
		Type:             "single",
		LastActivity:     now.Add(-time.Hour),
		Participants: []map[string]any{
			{"id": "@self:example.test", "isSelf": true},
			{"id": "@peer-b:example.test", "fullName": "Peer B"},
		},
		Msgs: []beepertest.Message{
			{
				ID: "702", ChatID: "!sig-active:example.test", AccountID: "signal",
				SortKey: 702, Timestamp: now.Add(-time.Hour),
				Text: "signal only", SenderID: "@peer-b:example.test",
			},
		},
	})

	imp, _, closeServer := newTestImporter(t, f)
	defer closeServer()

	// Run 1: full listing visits both containers, archives 0 messages on
	// beeper, records Merged=true in ChatState, and arms no anchors.
	sum1, err := imp.Import(t.Context(), ImportOptions{AccountID: "beeper", NoMedia: true})
	requirements.NoError(err)
	assertions.EqualValues(0, sum1.MessagesAdded)
	state1, err := imp.loadResumeState(t.Context(), sum1.SourceID, false)
	requirements.NoError(err)
	assertions.Empty(state1.Anchors)
	requirements.NotNil(state1.Chats[quietChatID])
	assertions.True(state1.Chats[quietChatID].Merged)

	// Run 2: incremental listing returns only the recently active container;
	// quietChatID enters rearmAnchors only through saved SyncState.
	sum2, err := imp.Import(t.Context(), ImportOptions{AccountID: "beeper", NoMedia: true})
	requirements.NoError(err)
	assertions.EqualValues(0, sum2.MessagesAdded)
	state2, err := imp.loadResumeState(t.Context(), sum2.SourceID, false)
	requirements.NoError(err)
	assertions.Empty(state2.Anchors, "quiet merged container must not arm an anchor from another account's message")

	// BackfillMedia calls rearmAnchors with chats=nil; it must also skip
	// other-account messages in saved merged containers.
	_, err = imp.BackfillMedia(t.Context(), ImportOptions{AccountID: "beeper", AttachmentsDir: t.TempDir()})
	requirements.NoError(err)
	stateAfterMedia, err := imp.loadResumeState(t.Context(), sum2.SourceID, false)
	requirements.NoError(err)
	assertions.Empty(stateAfterMedia.Anchors, "BackfillMedia must not arm an anchor from another account's message")

	// An interrupted --full sync writes a checkpoint before visiting chats; it
	// must preserve Merged so a subsequent BackfillMedia still refuses foreign
	// messages as anchors.
	f.SetChatSearchFailure(true)
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "beeper", Full: true, NoMedia: true})
	requirements.Error(err)
	f.SetChatSearchFailure(false)

	_, err = imp.BackfillMedia(t.Context(), ImportOptions{AccountID: "beeper", AttachmentsDir: t.TempDir()})
	requirements.NoError(err)
	stateAfterFullMedia, err := imp.loadResumeState(t.Context(), sum2.SourceID, false)
	requirements.NoError(err)
	assertions.Empty(stateAfterFullMedia.Anchors, "BackfillMedia after failed --full must not arm a foreign anchor")

	// Remove the quiet container's WhatsApp message (ordinary account churn).
	// Run 3 must still succeed without a false ErrNeedsReanchor pause.
	f.Mu.Lock()
	f.Chats[0].Msgs = nil
	f.Mu.Unlock()

	sum3, err := imp.Import(t.Context(), ImportOptions{AccountID: "beeper", NoMedia: true})
	requirements.NoError(err)
	assertions.False(sum3.ReanchorRequired)
	assertions.EqualValues(0, sum3.MessagesAdded)
}

func TestMergedMemberStaysEmpty(t *testing.T) {
	ctx := t.Context()
	f := beepertest.New(t)
	old := e2eChat()
	old.Msgs = old.Msgs[:2]
	f.AddChat(old)
	imp, st, done := newTestImporter(t, f)
	defer done()
	opts := ImportOptions{AccountID: "signal"}
	sum, err := imp.Import(ctx, opts)
	require.NoError(t, err)
	merged := *old
	merged.ID = "!merged:example.test"
	merged.Merge = &wire.ChatMerge{ChatIDs: []string{old.ID}, DefaultChatID: old.ID}
	merged.LastActivity = time.Now().UTC()
	old.SearchAccountID = "hidden"
	old.MergedIntoChatID = merged.ID
	f.AddChat(&merged)
	counts := map[string]int{old.ID: 0, merged.ID: 2}
	for _, mode := range []string{"merge", "daily", "full", "remerge"} {
		if mode == "remerge" {
			next := merged
			next.ID = "!next:example.test"
			next.LastActivity = time.Now().UTC()
			merged.SearchAccountID = "hidden"
			merged.MergedIntoChatID = next.ID
			old.MergedIntoChatID = next.ID
			f.AddChat(&next)
			counts[merged.ID], counts[next.ID] = 0, 2
		}
		if mode == "daily" {
			state, err := imp.loadResumeState(ctx, sum.SourceID, false)
			require.NoError(t, err)
			state.LastTailScan = formatWatermark(time.Now().Add(-48 * time.Hour))
			blob, err := state.Marshal()
			require.NoError(t, err)
			_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE sync_runs SET cursor_after=? WHERE id=(SELECT MAX(id) FROM sync_runs)"), blob)
			require.NoError(t, err)
		}
		opts.Full = mode == "full"
		_, err = imp.Import(ctx, opts)
		require.NoError(t, err)
		for id, want := range counts {
			var count, actual int
			require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind("SELECT message_count,(SELECT COUNT(*) FROM messages WHERE conversation_id=c.id) FROM conversations c WHERE source_conversation_id=?"), id).Scan(&count, &actual))
			assert.Equal(t, want, count, mode)
			assert.Equal(t, want, actual, mode)
		}
	}
}

func TestMergedChatQuietSyncSkipsRecount(t *testing.T) {
	ctx := t.Context()
	f := beepertest.New(t)
	chat := e2eChat()
	chat.Merge = &wire.ChatMerge{ChatIDs: []string{"!member:example.test"}}
	f.AddChat(chat)
	imp, st, done := newTestImporter(t, f)
	defer done()
	opts := ImportOptions{AccountID: "signal", NoMedia: true}
	sum, err := imp.Import(ctx, opts)
	require.NoError(t, err)
	require.Positive(t, sum.MessagesAdded)

	// A recount only writes changed counts, so use a sentinel to detect it.
	_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE conversations SET message_count=99 WHERE source_id=?"), sum.SourceID)
	require.NoError(t, err)
	chat.SearchAccountID = "hidden"
	_, err = imp.Import(ctx, opts)
	require.NoError(t, err)
	var count int
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind("SELECT message_count FROM conversations WHERE source_id=?"), sum.SourceID).Scan(&count))
	assert.Equal(t, 99, count)
}

func TestMergedChatDoesNotRepeatInitialBackfill(t *testing.T) {
	f := beepertest.New(t)
	member := e2eChat()
	member.Msgs = member.Msgs[:1]
	merged := *member
	merged.ID = "!merged:example.test"
	merged.Merge = &wire.ChatMerge{ChatIDs: []string{member.ID}}
	merged.LastActivity = member.LastActivity.Add(time.Hour)
	member.MergedIntoChatID = merged.ID
	f.AddChat(&merged)
	f.AddChat(member)
	imp, _, done := newTestImporter(t, f)
	defer done()
	opts := ImportOptions{AccountID: "signal", NoMedia: true}
	first, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	require.EqualValues(t, 1, first.MessagesAdded)

	second, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Zero(t, second.MessagesProcessed)
}

func TestMergedChatBackfillsUnfinishedMember(t *testing.T) {
	for _, mode := range []string{"new", "partial"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			f := beepertest.New(t)
			f.PageSize = 1
			member := e2eChat()
			member.Msgs = member.Msgs[:4]
			merged := *member
			merged.ID = "!merged:example.test"
			merged.Merge = &wire.ChatMerge{ChatIDs: []string{"!other:example.test"}}
			merged.Msgs = member.Msgs[3:]
			member.Msgs = member.Msgs[:3]
			f.AddChat(&merged)
			imp, st, done := newTestImporter(t, f)
			defer done()
			opts := ImportOptions{AccountID: "signal", NoMedia: true}
			sum, err := imp.Import(ctx, opts)
			require.NoError(t, err)
			state, err := imp.loadResumeState(ctx, sum.SourceID, false)
			require.NoError(t, err)
			require.True(t, state.Chats[merged.ID].Done)
			f.AddChat(member)
			syncOne := func(id string, limit int) {
				t.Helper()
				detail, err := imp.client.GetChat(ctx, id)
				require.NoError(t, err)
				opts.Limit = limit
				_, _, err = imp.syncChat(ctx, 0, sum.SourceID, detail, opts, state, time.Now().Add(-time.Hour), false, false, &ImportSummary{})
				require.NoError(t, err)
			}
			if mode == "partial" {
				syncOne(member.ID, 1)
				require.False(t, state.Chats[member.ID].Done)
				require.Len(t, queryStoredBeeperMessages(t, st), 2)
			}
			member.MergedIntoChatID = merged.ID
			merged.Merge.ChatIDs = append(merged.Merge.ChatIDs, member.ID)
			f.PrependMsgs(merged.ID, member.Msgs...)
			syncOne(member.ID, 0)
			// Resume from a checkpoint taken before the container's next turn.
			base, err := imp.loadResumeState(ctx, sum.SourceID, false)
			require.NoError(t, err)
			base.Merge(state)
			state = base
			syncOne(merged.ID, 0)
			assert.Len(t, queryStoredBeeperMessages(t, st), 4)
			assert.True(t, state.Chats[merged.ID].Done)
		})
	}
}

// serial: changes tailScanInterval.
func TestMergedMemberLinksPendingReply(t *testing.T) {
	oldInterval := tailScanInterval
	tailScanInterval = 0
	t.Cleanup(func() { tailScanInterval = oldInterval })

	require := require.New(t)
	base := time.Now().Add(-96 * time.Hour).UTC().Truncate(time.Second)
	msg := func(id string, sortKey int) beepertest.Message {
		return beepertest.Message{
			ID: id, SortKey: sortKey, Timestamp: base.Add(time.Duration(sortKey) * time.Hour),
			Text: id, SenderID: "@15550100010:beeper.local", SenderName: "Alice",
		}
	}
	f := beepertest.New(t)
	f.PageSize = 1
	member := e2eChat()
	member.Msgs = []beepertest.Message{msg("parent", 1)}
	member.LastActivity = member.Msgs[0].Timestamp
	merged := *member
	merged.ID = "!merged:example.test"
	merged.Merge = &wire.ChatMerge{ChatIDs: []string{"!other:example.test"}}
	merged.Msgs = []beepertest.Message{msg("first", 0), msg("last", 10)}
	// The combined chat's daily reads stop well short of the reply.
	merged.Msgs[1].Timestamp = time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	merged.LastActivity = merged.Msgs[1].Timestamp
	f.AddChat(member)
	f.AddChat(&merged)
	imp, st, done := newTestImporter(t, f)
	defer done()
	opts := ImportOptions{AccountID: "signal", NoMedia: true}
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	reply := msg("reply", 2)
	reply.LinkedMessageID = "parent"
	f.Mu.Lock()
	member.Msgs = append(member.Msgs, reply)
	member.LastActivity = time.Now().UTC()
	f.Mu.Unlock()
	release := failWritesWhen(t, st, "messages", "UPDATE", "NEW.reply_to_message_id IS NOT NULL")
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	require.Equal([][2]string{{"reply", "parent"}}, latestBeeperState(t, imp).Chats[member.ID].PendingReplies)
	release()

	f.Mu.Lock()
	member.MergedIntoChatID = merged.ID
	merged.Merge.ChatIDs = append(merged.Merge.ChatIDs, member.ID)
	merged.Msgs = []beepertest.Message{merged.Msgs[0], member.Msgs[0], reply, merged.Msgs[1]}
	f.Mu.Unlock()
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)

	var parent sql.NullString
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT p.source_message_id FROM messages m LEFT JOIN messages p ON p.id = m.reply_to_message_id WHERE m.source_message_id = ?`),
		"reply").Scan(&parent))
	assert.Equal(t, sql.NullString{String: "parent", Valid: true}, parent)
	assert.Empty(t, latestBeeperState(t, imp).Chats[member.ID].PendingReplies)
}

// finishedContainerID is a merge container that finishes its own history before
// the chat that a limited sync left unfinished joins it.
const finishedContainerID = "!container:example.test"

func finishedContainer(msgs ...beepertest.Message) *beepertest.Chat {
	container := budgetTestChat(finishedContainerID, 1, msgs[len(msgs)-1].Timestamp)
	container.Merge = &wire.ChatMerge{ChatIDs: []string{"!other:example.test"}}
	container.Msgs = msgs
	return container
}

// joinFinishedContainer merges the chat keptChatID into finishedContainerID,
// which then lists the messages of both, each with the chat it came from.
func joinFinishedContainer(t *testing.T, f *beepertest.Server, imp *Importer) {
	t.Helper()
	before := latestBeeperState(t, imp).Chats
	require.True(t, before[finishedContainerID].Done)
	require.True(t, before[keptChatID].Done, "the limited sync must leave only its marker or cursor behind")
	member, container := f.Chat(keptChatID), f.Chat(finishedContainerID)
	f.Mu.Lock()
	defer f.Mu.Unlock()
	member.MergedIntoChatID = container.ID
	container.Merge.ChatIDs = append(container.Merge.ChatIDs, member.ID)
	msgs := slices.Clone(container.Msgs)
	for _, m := range member.Msgs {
		m.ChatID = member.ID
		msgs = append(msgs, m)
	}
	slices.SortFunc(msgs, func(a, b beepertest.Message) int { return a.SortKey - b.SortKey })
	container.Msgs = msgs
}

// A limited sync leaves messages behind in a chat that stays Done. When that
// chat joins a finished container, the missing messages lie between the
// container's own cursors, so only another walk of the container finds them.
func TestFinishedContainerFetchesWhatLimitedMemberLeftBehind(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		keepHistory bool // the member's keep-history walk is unfinished
		limit       int  // applies to the syncs after the merge
		syncs       int
	}{
		"newer messages":                 {syncs: 1},
		"keep-history walk":              {keepHistory: true, syncs: 1},
		"keep-history walk under limits": {keepHistory: true, limit: 2, syncs: 12},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			now := time.Now().UTC().Truncate(time.Second)
			base := now.Add(-12 * 24 * time.Hour)
			opts := ImportOptions{AccountID: "signal", NoMedia: true}
			var f *beepertest.Server
			var imp *Importer
			if tc.keepHistory {
				f, imp = newCursorlessKeepHistoryChat(t, base, []beepertest.Message{
					keepHistoryTestMsg("skipped", 100, base.Add(time.Minute)),
					keepHistoryTestEvent("event-0", 101, base.Add(2*time.Minute)),
					keepHistoryTestEvent("event-1", 102, base.Add(3*time.Minute)),
				})
			} else {
				f = beepertest.New(t)
				f.PageSize = 1
				f.AddChat(budgetTestChat(keptChatID, 1, base))
				var done func()
				imp, _, done = newTestImporter(t, f)
				t.Cleanup(done)
				_, err := imp.Import(t.Context(), opts)
				require.NoError(err)
			}
			want := make([]string, 0, 6)
			for i := range 6 {
				m := keepHistoryTestMsg(fmt.Sprintf("new-%d", i), 200+i, base.Add(time.Duration(10+i)*time.Minute))
				f.AppendMsg(keptChatID, m)
				want = append(want, m.ID)
			}
			f.AddChat(finishedContainer(
				keepHistoryTestMsg("first", -1, base.Add(-24*time.Hour)),
				keepHistoryTestMsg("last", 400, now.Add(-time.Hour)),
			))
			limited := opts
			limited.Limit = 2
			for range 2 {
				_, err := imp.Import(t.Context(), limited)
				require.NoError(err)
			}
			require.Len(archivedSourceMessageIDs(t, imp, want...), 4)

			joinFinishedContainer(t, f, imp)
			f.AppendMsg(finishedContainerID, beepertest.Message{
				ID: "reaction", ChatID: keptChatID, SortKey: 500, Timestamp: now,
				Type: "REACTION", LinkedMessageID: "skipped", SenderID: "@signal_ann:beeper.local",
			})
			opts.Limit = tc.limit
			for range tc.syncs {
				_, err := imp.Import(t.Context(), opts)
				require.NoError(err)
			}
			require.Equal(want, archivedSourceMessageIDs(t, imp, append(want, "skipped")...))
			requireChatNotVisited(t, f, imp)
		})
	}
}

// The container's own keep-history boundary must survive the extra walk, and
// must not hide the member's messages that are older than it.
func TestKeepHistoryContainerFetchesWhatLimitedMemberLeftBehind(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	now := time.Now().UTC().Truncate(time.Second)
	base := now.Add(-12 * 24 * time.Hour)
	f := beepertest.New(t)
	f.PageSize = 1
	f.AddChat(budgetTestChat(keptChatID, 1, base))
	f.AddChat(finishedContainer(keepHistoryTestMsg("before-reinstall", 1, base)))
	f.AddChat(budgetTestChat("!gone:example.test", 1, base))
	imp, _, done := newTestImporter(t, f)
	defer done()
	opts := ImportOptions{AccountID: "signal", NoMedia: true}
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)

	f.Mu.Lock()
	f.Chats = f.Chats[:2]
	f.Chats[1].Msgs = []beepertest.Message{
		keepHistoryTestMsg("skipped-0", 150, base.Add(5*time.Minute)),
		keepHistoryTestMsg("skipped-1", 160, base.Add(6*time.Minute)),
		keepHistoryTestMsg("skipped-2", 300, now.Add(-48*time.Hour)),
	}
	f.Chats[1].Msgs[0].ChatID = "!gone:example.test"
	f.Mu.Unlock()
	_, err = imp.Reanchor(t.Context(), ReanchorOptions{
		AccountID: "signal", Apply: true,
		Resolutions: map[string]AnchorResolution{finishedContainerID: {Kind: AnchorResolutionKeepHistory}},
	})
	require.NoError(err)

	want := make([]string, 0, 4)
	for i := range 4 {
		m := keepHistoryTestMsg(fmt.Sprintf("new-%d", i), 200+i, base.Add(time.Duration(10+i)*time.Minute))
		f.AppendMsg(keptChatID, m)
		want = append(want, m.ID)
	}
	limited := opts
	limited.Limit = 2
	_, err = imp.Import(t.Context(), limited)
	require.NoError(err)
	require.Equal(want[:2], archivedSourceMessageIDs(t, imp, want...))

	joinFinishedContainer(t, f, imp)
	// The container is too quiet to be listed, so the sync that hands the
	// messages over can leave them to the next one.
	for range 2 {
		_, err = imp.Import(t.Context(), opts)
		require.NoError(err)
	}
	require.Equal(want, archivedSourceMessageIDs(t, imp, append(want, "skipped-0", "skipped-1", "skipped-2")...))
	requireChatNotVisited(t, f, imp)
}

// The daily history probe looks past a container's oldest message, where a
// member's skipped history can lie. It must not reopen the container for it.
// serial: changes tailScanInterval.
func TestContainerTailProbeIgnoresMembersSkippedHistory(t *testing.T) {
	oldInterval := tailScanInterval
	t.Cleanup(func() { tailScanInterval = oldInterval })
	base := time.Now().Add(-12 * 24 * time.Hour).UTC().Truncate(time.Second)
	f, imp := newCursorlessKeepHistoryChat(t, base, []beepertest.Message{
		keepHistoryTestMsg("skipped", 100, base.Add(time.Minute)),
		keepHistoryTestEvent("event-0", 101, base.Add(2*time.Minute)),
		keepHistoryTestEvent("event-1", 102, base.Add(3*time.Minute)),
	})
	container := finishedContainer(keepHistoryTestMsg("last", 400, base.Add(time.Hour)))
	container.TailCountdown = true
	f.AddChat(container)
	opts := ImportOptions{AccountID: "signal", NoMedia: true}
	_, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	joinFinishedContainer(t, f, imp)
	tailScanInterval = 0
	for range 2 {
		sum, err := imp.Import(t.Context(), opts)
		require.NoError(t, err)
		assert.Zero(t, sum.ChatsReopened)
	}
	assert.Empty(t, archivedSourceMessageIDs(t, imp, "skipped"))
}
