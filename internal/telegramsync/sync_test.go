package telegramsync

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

var syncStart = time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC)

func expectSelfAndDialogs(mock *tgmock.Mock) {
	mock.Expect().ThenResult(&tg.UserClassVector{Elems: []tg.UserClass{&tg.User{ID: 42, Self: true, FirstName: "Me"}}})
	mock.Expect().ThenResult(&tg.MessagesDialogs{
		Dialogs: []tg.DialogClass{
			&tg.Dialog{Peer: &tg.PeerUser{UserID: 11}, TopMessage: 1000},
			&tg.Dialog{Peer: &tg.PeerChannel{ChannelID: 44}, TopMessage: 1},
		},
		Messages: []tg.MessageClass{
			&tg.Message{ID: 1000, PeerID: &tg.PeerUser{UserID: 11}},
			&tg.Message{ID: 1, PeerID: &tg.PeerChannel{ChannelID: 44}},
		},
		Users: []tg.UserClass{&tg.User{ID: 11, FirstName: "Ada"}},
		Chats: []tg.ChatClass{&tg.Channel{ID: 44, Title: "News feed", Broadcast: true, Photo: &tg.ChatPhotoEmpty{}}},
	})
}

func history(ids ...int) *tg.MessagesMessages {
	res := &tg.MessagesMessages{Users: []tg.UserClass{&tg.User{ID: 11, FirstName: "Ada"}}}
	for _, id := range slices.Backward(ids) {
		msg := &tg.Message{ID: id, PeerID: &tg.PeerUser{UserID: 11}, Date: int(syncStart.Add(time.Duration(id) * time.Minute).Unix()), Message: "message"}
		if id%2 == 0 {
			msg.Out = true
		}
		res.Messages = append(res.Messages, msg)
	}
	res.Messages = append(res.Messages, &tg.MessageService{ID: 100 + len(ids), PeerID: &tg.PeerUser{UserID: 11}, Action: &tg.MessageActionHistoryClear{}})
	return res
}

func expectHistory(t *testing.T, mock *tgmock.Mock, minID int, res tg.MessagesMessagesClass) {
	t.Helper()
	mock.ExpectFunc(func(b bin.Encoder) {
		req, ok := b.(*tg.MessagesGetHistoryRequest)
		require.True(t, ok)
		assert.Equal(t, minID, req.MinID)
		assert.Equal(t, max(minID+1, 1), req.OffsetID)
		assert.Equal(t, -pageSize, req.AddOffset)
		assert.Equal(t, pageSize, req.Limit)
		assert.Zero(t, req.OffsetDate)
	}).ThenResult(res)
}

func newSyncStore(t *testing.T) (*store.Store, int64) {
	t.Helper()
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "user42")
	require.NoError(t, err)
	return st, source.ID
}

func TestSyncReadsNewMessagesAndMovesCursor(t *testing.T) {
	st, sourceID := newSyncStore(t)
	mock := tgmock.New(t)
	expectSelfAndDialogs(mock)
	expectHistory(t, mock, 0, history(1, 2, 3))
	expectHistory(t, mock, 103, &tg.MessagesMessages{})

	var progress []string
	summary, err := Sync(t.Context(), tg.NewClient(mock), st, sourceID, SyncOptions{Progress: func(line string) { progress = append(progress, line) }})
	require.NoError(t, err)
	assert.Equal(t, int64(3), summary.MessagesAdded)
	assert.Equal(t, 1, summary.Chats)
	assert.Equal(t, []string{"chat 1/1 (Ada, user11): 3 new messages"}, progress)
	count, err := st.CountMessagesForSourceContext(t.Context(), sourceID)
	require.NoError(t, err)
	assert.Equal(t, int64(3), count)

	mock = tgmock.New(t)
	expectSelfAndDialogs(mock)
	expectHistory(t, mock, 103, history(104))
	expectHistory(t, mock, 104, &tg.MessagesMessages{})
	summary, err = Sync(t.Context(), tg.NewClient(mock), st, sourceID, SyncOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(1), summary.MessagesAdded)
	assert.True(t, mock.AllWereMet())
}

func TestSyncLimitPausesWithCursor(t *testing.T) {
	st, sourceID := newSyncStore(t)
	mock := tgmock.New(t)
	expectSelfAndDialogs(mock)
	expectHistory(t, mock, 0, history(1, 2, 3))

	summary, err := Sync(t.Context(), tg.NewClient(mock), st, sourceID, SyncOptions{Limit: 2})
	require.NoError(t, err)
	assert.True(t, summary.LimitReached)
	assert.Equal(t, int64(2), summary.MessagesAdded)

	state, err := previousState(t.Context(), st, sourceID)
	require.NoError(t, err)
	assert.Equal(t, 2, state.Peers["user11"])
}

func TestSyncAfterSkipsOlderMessagesOfNewChats(t *testing.T) {
	st, sourceID := newSyncStore(t)
	mock := tgmock.New(t)
	expectSelfAndDialogs(mock)
	mock.ExpectFunc(func(b bin.Encoder) {
		req, ok := b.(*tg.MessagesGetHistoryRequest)
		require.True(t, ok)
		assert.Equal(t, int(syncStart.Add(2*time.Minute).Unix()), req.OffsetDate)
	}).ThenResult(history(2, 3))
	expectHistory(t, mock, 102, &tg.MessagesMessages{})

	summary, err := Sync(t.Context(), tg.NewClient(mock), st, sourceID, SyncOptions{After: syncStart.Add(2 * time.Minute)})
	require.NoError(t, err)
	assert.Equal(t, int64(1), summary.MessagesAdded)
}

func TestSyncAfterKeepsQuietChatsFromOlderHistory(t *testing.T) {
	st, sourceID := newSyncStore(t)
	mock := tgmock.New(t)
	expectSelfAndDialogs(mock)
	mock.Expect().ThenResult(&tg.MessagesMessages{})

	summary, err := Sync(t.Context(), tg.NewClient(mock), st, sourceID, SyncOptions{After: syncStart.Add(time.Hour)})
	require.NoError(t, err)
	assert.Equal(t, int64(0), summary.MessagesAdded)

	mock = tgmock.New(t)
	expectSelfAndDialogs(mock)
	_, err = Sync(t.Context(), tg.NewClient(mock), st, sourceID, SyncOptions{})
	require.NoError(t, err)
	assert.True(t, mock.AllWereMet())
}

func TestSyncFloodWaitPausesWithCursor(t *testing.T) {
	st, sourceID := newSyncStore(t)
	mock := tgmock.New(t)
	expectSelfAndDialogs(mock)
	mock.Expect().ThenRPCErr(tgerr.New(420, "FLOOD_WAIT_600"))

	summary, err := Sync(t.Context(), tg.NewClient(mock), st, sourceID, SyncOptions{})
	require.NoError(t, err)
	require.NotNil(t, summary.Paused)
	assert.Equal(t, 10*time.Minute, summary.Paused.Wait)
}

func TestSyncContinuesAfterOneChatFails(t *testing.T) {
	tests := []struct {
		name         string
		rpcErr       string
		wantNoAccess []string
		wantFailures int
	}{
		{name: "no access", rpcErr: "CHANNEL_PRIVATE", wantNoAccess: []string{"user11"}},
		{name: "other error", rpcErr: "PEER_ID_INVALID", wantFailures: 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, sourceID := newSyncStore(t)
			mock := tgmock.New(t)
			expectSelfAndDialogs(mock)
			mock.Expect().ThenRPCErr(tgerr.New(400, tt.rpcErr))
			expectHistory(t, mock, 0, &tg.MessagesMessages{})

			summary, err := Sync(t.Context(), tg.NewClient(mock), st, sourceID, SyncOptions{Channels: true})
			require.NoError(t, err)
			assert.Equal(t, tt.wantNoAccess, summary.NoAccess)
			require.Len(t, summary.Failures, tt.wantFailures)
			if tt.wantFailures > 0 {
				assert.Contains(t, summary.Failures[0], "user11")
			}
			assert.Equal(t, 1, summary.Chats)
		})
	}
}

func TestSelectDialogsAppliesChatsExcludeAndChannels(t *testing.T) {
	all := []Dialog{{Key: "user1", Type: DialogPrivate}, {Key: "chat2", Type: DialogGroup}, {Key: "channel3", Type: DialogChannel}}
	keys := func(ds []Dialog) []string {
		out := []string{}
		for _, d := range ds {
			out = append(out, d.Key)
		}
		return out
	}
	assert.Equal(t, []string{"user1", "chat2"}, keys(selectDialogs(all, nil, nil, false)))
	assert.Equal(t, []string{"user1", "chat2", "channel3"}, keys(selectDialogs(all, nil, nil, true)))
	assert.Equal(t, []string{"chat2"}, keys(selectDialogs(all, []string{"chat2", "channel3"}, nil, false)))
	assert.Equal(t, []string{"user1"}, keys(selectDialogs(all, []string{"user1", "chat2"}, []string{"chat2"}, true)))
}

func TestLoadStateRejectsUnknownVersion(t *testing.T) {
	_, err := loadState(`{"version":2,"peers":{}}`)
	require.Error(t, err)
}

func TestMessageTextAddsLinkTargets(t *testing.T) {
	text := "👋 see site and docs"
	got := messageText(text, []tg.MessageEntityClass{
		&tg.MessageEntityTextURL{Offset: 7, Length: 4, URL: "https://example.org"},
		&tg.MessageEntityTextURL{Offset: 16, Length: 4, URL: "docs"},
		&tg.MessageEntityTextURL{Offset: 2, Length: -1, URL: "https://invalid.example"},
		&tg.MessageEntityTextURL{Offset: 2, Length: 0, URL: "https://empty.example"},
	})
	assert.Equal(t, "👋 see site (https://example.org) and docs", got)
}

type fakeHistoryServer struct {
	messages []tg.MessageClass // descending by ID, matching Telegram's history order
	topID    int
	onCall   func(call int, req *tg.MessagesGetHistoryRequest) error
	calls    int
}

func (f *fakeHistoryServer) invoker(t *testing.T) tg.Invoker {
	t.Helper()
	return tgmock.Invoker(func(input bin.Encoder) (bin.Encoder, error) {
		switch req := input.(type) {
		case *tg.UsersGetUsersRequest:
			return &tg.UserClassVector{Elems: []tg.UserClass{&tg.User{ID: 42, Self: true, FirstName: "Me"}}}, nil
		case *tg.MessagesGetDialogsRequest:
			return &tg.MessagesDialogs{
				Dialogs:  []tg.DialogClass{&tg.Dialog{Peer: &tg.PeerUser{UserID: 11}, TopMessage: f.topID}},
				Messages: []tg.MessageClass{&tg.Message{ID: f.topID, PeerID: &tg.PeerUser{UserID: 11}}},
				Users:    []tg.UserClass{&tg.User{ID: 11, FirstName: "Ada"}},
			}, nil
		case *tg.MessagesGetHistoryRequest:
			f.calls++
			if f.onCall != nil {
				if err := f.onCall(f.calls, req); err != nil {
					return nil, err
				}
			}
			return f.getHistory(req), nil
		default:
			t.Fatalf("unexpected Telegram RPC %T", input)
			return nil, nil
		}
	})
}

func (f *fakeHistoryServer) getHistory(req *tg.MessagesGetHistoryRequest) *tg.MessagesMessages {
	anchor := len(f.messages)
	switch {
	case req.OffsetID > 0:
		for i, m := range f.messages {
			if m.GetID() < req.OffsetID {
				anchor = i
				break
			}
		}
	case req.OffsetDate > 0:
		for i, m := range f.messages {
			if msgDate(m) <= req.OffsetDate {
				anchor = i
				break
			}
		}
	default:
		anchor = 0
	}
	start := anchor + req.AddOffset
	end := start + req.Limit
	if start < 0 {
		start = 0
	}
	if end < start {
		end = start
	}
	if start > len(f.messages) {
		start = len(f.messages)
	}
	if end > len(f.messages) {
		end = len(f.messages)
	}
	res := &tg.MessagesMessages{Users: []tg.UserClass{&tg.User{ID: 11, FirstName: "Ada"}}}
	for _, m := range f.messages[start:end] {
		if req.MinID > 0 && m.GetID() <= req.MinID {
			continue
		}
		if req.MaxID > 0 && m.GetID() >= req.MaxID {
			continue
		}
		res.Messages = append(res.Messages, m)
	}
	return res
}

func msgDate(m tg.MessageClass) int {
	switch msg := m.(type) {
	case *tg.Message:
		return msg.Date
	case *tg.MessageService:
		return msg.Date
	default:
		return 0
	}
}

func makeFakeMessages(total int, serviceIDs map[int]bool) []tg.MessageClass {
	var desc []tg.MessageClass
	for id := total; id >= 1; id-- {
		ts := int(syncStart.Add(time.Duration(id) * time.Minute).Unix())
		if serviceIDs[id] {
			desc = append(desc, &tg.MessageService{ID: id, PeerID: &tg.PeerUser{UserID: 11}, Date: ts, Action: &tg.MessageActionHistoryClear{}})
			continue
		}
		desc = append(desc, &tg.Message{ID: id, PeerID: &tg.PeerUser{UserID: 11}, Date: ts, Out: id%2 == 0, Message: "msg"})
	}
	return desc
}

func withPageSize(t *testing.T, n int) {
	t.Helper()
	prev := pageSize
	pageSize = n
	t.Cleanup(func() { pageSize = prev })
}

func TestSyncPaginatesMultiplePagesAscending(t *testing.T) {
	withPageSize(t, 3)
	st, sourceID := newSyncStore(t)
	srv := &fakeHistoryServer{
		messages: makeFakeMessages(9, map[int]bool{3: true, 7: true}),
		topID:    9,
	}

	summary, err := Sync(t.Context(), tg.NewClient(srv.invoker(t)), st, sourceID, SyncOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(7), summary.MessagesAdded)
	assert.Equal(t, 1, summary.Chats)
	assert.GreaterOrEqual(t, srv.calls, 3)
	state, err := previousState(t.Context(), st, sourceID)
	require.NoError(t, err)
	assert.Equal(t, 9, state.Peers["user11"])

	// Add two newer messages and verify incremental sync reads only them.
	srv.messages = append([]tg.MessageClass{
		&tg.Message{ID: 11, PeerID: &tg.PeerUser{UserID: 11}, Date: int(syncStart.Add(11 * time.Minute).Unix()), Message: "new2"},
		&tg.Message{ID: 10, PeerID: &tg.PeerUser{UserID: 11}, Date: int(syncStart.Add(10 * time.Minute).Unix()), Message: "new1"},
	}, srv.messages...)
	srv.topID = 11
	summary, err = Sync(t.Context(), tg.NewClient(srv.invoker(t)), st, sourceID, SyncOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(2), summary.MessagesAdded)
	count, err := st.CountMessagesForSourceContext(t.Context(), sourceID)
	require.NoError(t, err)
	assert.Equal(t, int64(9), count)
}

func TestSyncLimitTruncatesMidPageAndResumesWithoutDuplicates(t *testing.T) {
	withPageSize(t, 3)
	st, sourceID := newSyncStore(t)
	// IDs 1..9 with service messages at 2 and 5 -> 7 real messages: 1, 3, 4, 6, 7, 8, 9.
	srv := &fakeHistoryServer{
		messages: makeFakeMessages(9, map[int]bool{2: true, 5: true}),
		topID:    9,
	}

	summary, err := Sync(t.Context(), tg.NewClient(srv.invoker(t)), st, sourceID, SyncOptions{Limit: 4})
	require.NoError(t, err)
	assert.True(t, summary.LimitReached)
	assert.Equal(t, int64(4), summary.MessagesAdded)
	state, err := previousState(t.Context(), st, sourceID)
	require.NoError(t, err)
	assert.Equal(t, 6, state.Peers["user11"])

	summary, err = Sync(t.Context(), tg.NewClient(srv.invoker(t)), st, sourceID, SyncOptions{})
	require.NoError(t, err)
	assert.False(t, summary.LimitReached)
	assert.Equal(t, int64(3), summary.MessagesAdded)
	count, err := st.CountMessagesForSourceContext(t.Context(), sourceID)
	require.NoError(t, err)
	assert.Equal(t, int64(7), count)
}

func TestSyncAfterTransitionsToIDCursorAcrossPages(t *testing.T) {
	withPageSize(t, 2)
	st, sourceID := newSyncStore(t)
	srv := &fakeHistoryServer{
		messages: makeFakeMessages(6, nil),
		topID:    6,
	}

	// After t+2m should skip IDs 1 and 2, then fetch [3, 4] on page 1 (offset_date)
	// and [5, 6] on page 2 (offset_id=5, min_id=4).
	summary, err := Sync(t.Context(), tg.NewClient(srv.invoker(t)), st, sourceID, SyncOptions{After: syncStart.Add(2 * time.Minute)})
	require.NoError(t, err)
	assert.Equal(t, int64(4), summary.MessagesAdded)
	state, err := previousState(t.Context(), st, sourceID)
	require.NoError(t, err)
	assert.Equal(t, 6, state.Peers["user11"])
}

func TestSyncRevokedAndCanceledPreserveEarlierPageCheckpoint(t *testing.T) {
	tests := []struct {
		name      string
		failPage2 func(cancel context.CancelFunc) error
	}{
		{
			name: "session revoked",
			failPage2: func(context.CancelFunc) error {
				return tgerr.New(401, "AUTH_KEY_UNREGISTERED")
			},
		},
		{
			name: "context canceled",
			failPage2: func(cancel context.CancelFunc) error {
				cancel()
				return context.Canceled
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			withPageSize(t, 3)
			st, sourceID := newSyncStore(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			srv := &fakeHistoryServer{
				messages: makeFakeMessages(6, nil),
				topID:    6,
				onCall: func(call int, _ *tg.MessagesGetHistoryRequest) error {
					if call == 2 {
						return tt.failPage2(cancel)
					}
					return nil
				},
			}

			summary, err := Sync(ctx, tg.NewClient(srv.invoker(t)), st, sourceID, SyncOptions{})
			require.Error(t, err)
			assert.Equal(t, int64(3), summary.MessagesAdded)

			state, err := previousState(t.Context(), st, sourceID)
			require.NoError(t, err)
			assert.Equal(t, 3, state.Peers["user11"])

			// Resuming after recovery fetches only the remaining 3 messages.
			srv.onCall = nil
			summary, err = Sync(t.Context(), tg.NewClient(srv.invoker(t)), st, sourceID, SyncOptions{})
			require.NoError(t, err)
			assert.Equal(t, int64(3), summary.MessagesAdded)
			count, err := st.CountMessagesForSourceContext(t.Context(), sourceID)
			require.NoError(t, err)
			assert.Equal(t, int64(6), count)
		})
	}
}
