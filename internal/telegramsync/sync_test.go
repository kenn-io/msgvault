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
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/jobctx"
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

func expectSelfAndTwoChats(mock *tgmock.Mock) {
	mock.Expect().ThenResult(&tg.UserClassVector{Elems: []tg.UserClass{&tg.User{ID: 42, Self: true, FirstName: "Me"}}})
	mock.Expect().ThenResult(&tg.MessagesDialogs{
		Dialogs: []tg.DialogClass{
			&tg.Dialog{Peer: &tg.PeerUser{UserID: 11}, TopMessage: 1000},
			&tg.Dialog{Peer: &tg.PeerUser{UserID: 12}, TopMessage: 1},
		},
		Messages: []tg.MessageClass{
			&tg.Message{ID: 1000, PeerID: &tg.PeerUser{UserID: 11}},
			&tg.Message{ID: 1, PeerID: &tg.PeerUser{UserID: 12}},
		},
		Users: []tg.UserClass{&tg.User{ID: 11, FirstName: "Ada"}, &tg.User{ID: 12, FirstName: "Bob"}},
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
		assert.Equal(t, -defaultPageSize, req.AddOffset)
		assert.Equal(t, defaultPageSize, req.Limit)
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
	expectSelfAndTwoChats(mock)
	expectHistory(t, mock, 0, history(1, 2, 3))

	summary, err := Sync(t.Context(), tg.NewClient(mock), st, sourceID, SyncOptions{Limit: 2})
	require.NoError(t, err)
	assert.True(t, summary.LimitReached)
	assert.Equal(t, int64(2), summary.MessagesAdded)

	state, err := previousState(t.Context(), st, sourceID)
	require.NoError(t, err)
	assert.Equal(t, 2, state.Peers["user11"])
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT message_count FROM conversations WHERE source_id = ?"), sourceID).Scan(&count))
	assert.Equal(t, 2, count)
}

func TestSyncPanicRecordsFailedRun(t *testing.T) {
	for _, tt := range []struct {
		name  string
		limit int // reached before the panic when set
	}{{name: "between chats"}, {name: "at the limit", limit: 2}} {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st, sourceID := newSyncStore(t)
			mock := tgmock.New(t)
			expectSelfAndTwoChats(mock)
			expectHistory(t, mock, 0, history(1, 2, 3))
			if tt.limit == 0 {
				expectHistory(t, mock, 103, &tg.MessagesMessages{})
			}
			stored := 0
			require.PanicsWithValue("synthetic panic", func() {
				_, _ = Sync(t.Context(), tg.NewClient(mock), st, sourceID, SyncOptions{Limit: tt.limit, Progress: func(string) {
					require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&stored))
					if stored > 0 {
						panic("synthetic panic")
					}
				}})
			})

			run, err := st.GetLatestSync(sourceID)
			require.NoError(err)
			assert.Equal(store.SyncStatusFailed, run.Status)
			assert.Contains(run.ErrorMessage.String, store.ErrSyncPanicked.Error())
			_, err = st.GetLastSuccessfulSync(sourceID)
			require.ErrorIs(err, store.ErrSyncRunNotFound)
			state, err := previousState(t.Context(), st, sourceID)
			require.NoError(err)
			assert.Positive(state.Peers["user11"], "the next sync continues after the stored messages")
			next, err := st.StartSync(sourceID, SyncType)
			require.NoError(err, "the account is free to sync again")
			require.NoError(st.FailSync(next, "test done"))
		})
	}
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
			if tt.wantFailures > 0 {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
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
	assert.Equal(t, []string{"chat2", "channel3"}, keys(selectDialogs(all, []string{"chat2", "channel3"}, nil, false)), "a chosen channel syncs without channels")
	assert.Equal(t, []string{"chat2"}, keys(selectDialogs(all, []string{"chat2"}, nil, false)))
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
	files    map[int64][]byte
	fileErr  map[int64]error
	getFiles int
	onFile   func(id int64)

	documentRef []byte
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
		case *tg.UploadGetFileRequest:
			return f.getFile(t, req)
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

func TestSyncPaginatesMultiplePagesAscending(t *testing.T) {
	st, sourceID := newSyncStore(t)
	srv := &fakeHistoryServer{
		messages: makeFakeMessages(9, map[int]bool{3: true, 7: true}),
		topID:    9,
	}

	summary, err := Sync(t.Context(), tg.NewClient(srv.invoker(t)), st, sourceID, SyncOptions{PageSize: 3})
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
	summary, err = Sync(t.Context(), tg.NewClient(srv.invoker(t)), st, sourceID, SyncOptions{PageSize: 3})
	require.NoError(t, err)
	assert.Equal(t, int64(2), summary.MessagesAdded)
	count, err := st.CountMessagesForSourceContext(t.Context(), sourceID)
	require.NoError(t, err)
	assert.Equal(t, int64(9), count)
}

func TestSyncLimitTruncatesMidPageAndResumesWithoutDuplicates(t *testing.T) {
	st, sourceID := newSyncStore(t)
	// IDs 1..9 with service messages at 2 and 5 -> 7 real messages: 1, 3, 4, 6, 7, 8, 9.
	srv := &fakeHistoryServer{
		messages: makeFakeMessages(9, map[int]bool{2: true, 5: true}),
		topID:    9,
	}

	summary, err := Sync(t.Context(), tg.NewClient(srv.invoker(t)), st, sourceID, SyncOptions{Limit: 4, PageSize: 3})
	require.NoError(t, err)
	assert.True(t, summary.LimitReached)
	assert.Equal(t, int64(4), summary.MessagesAdded)
	state, err := previousState(t.Context(), st, sourceID)
	require.NoError(t, err)
	assert.Equal(t, 6, state.Peers["user11"])

	summary, err = Sync(t.Context(), tg.NewClient(srv.invoker(t)), st, sourceID, SyncOptions{PageSize: 3})
	require.NoError(t, err)
	assert.False(t, summary.LimitReached)
	assert.Equal(t, int64(3), summary.MessagesAdded)
	count, err := st.CountMessagesForSourceContext(t.Context(), sourceID)
	require.NoError(t, err)
	assert.Equal(t, int64(7), count)
}

func TestSyncLimitCountsOnlyNewlyInsertedMessages(t *testing.T) {
	st, sourceID := newSyncStore(t)
	srv := &fakeHistoryServer{
		messages: makeFakeMessages(5, nil),
		topID:    5,
	}

	// Pre-populate IDs 1 and 2, simulating a crash after a batch commit before cursor checkpoint.
	seed := &fakeHistoryServer{messages: makeFakeMessages(2, nil), topID: 2}
	_, err := Sync(t.Context(), tg.NewClient(seed.invoker(t)), st, sourceID, SyncOptions{})
	require.NoError(t, err)
	// Reset cursor to empty so the next run re-reads from ID 1 with duplicates already in the DB.
	syncID, err := st.StartSyncContext(t.Context(), sourceID, SyncType)
	require.NoError(t, err)
	require.NoError(t, st.CompleteSyncAndUpdateSourceCursorContext(t.Context(), syncID, sourceID, `{"version":1,"peers":{}}`))

	summary, err := Sync(t.Context(), tg.NewClient(srv.invoker(t)), st, sourceID, SyncOptions{Limit: 2, PageSize: 5})
	require.NoError(t, err)
	assert.True(t, summary.LimitReached)
	assert.Equal(t, int64(2), summary.MessagesAdded)
	state, err := previousState(t.Context(), st, sourceID)
	require.NoError(t, err)
	assert.Equal(t, 4, state.Peers["user11"])

	summary, err = Sync(t.Context(), tg.NewClient(srv.invoker(t)), st, sourceID, SyncOptions{PageSize: 5})
	require.NoError(t, err)
	assert.False(t, summary.LimitReached)
	assert.Equal(t, int64(1), summary.MessagesAdded)
	count, err := st.CountMessagesForSourceContext(t.Context(), sourceID)
	require.NoError(t, err)
	assert.Equal(t, int64(5), count)
}

func TestSyncAfterTransitionsToIDCursorAcrossPages(t *testing.T) {
	st, sourceID := newSyncStore(t)
	srv := &fakeHistoryServer{
		messages: makeFakeMessages(6, nil),
		topID:    6,
	}

	// After t+2m should skip IDs 1 and 2, then fetch [3, 4] on page 1 (offset_date)
	// and [5, 6] on page 2 (offset_id=5, min_id=4).
	summary, err := Sync(t.Context(), tg.NewClient(srv.invoker(t)), st, sourceID, SyncOptions{After: syncStart.Add(2 * time.Minute), PageSize: 2})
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

			summary, err := Sync(ctx, tg.NewClient(srv.invoker(t)), st, sourceID, SyncOptions{PageSize: 3})
			require.Error(t, err)
			assert.Equal(t, int64(3), summary.MessagesAdded)

			state, err := previousState(t.Context(), st, sourceID)
			require.NoError(t, err)
			assert.Equal(t, 3, state.Peers["user11"])

			// Resuming after recovery fetches only the remaining 3 messages.
			srv.onCall = nil
			summary, err = Sync(t.Context(), tg.NewClient(srv.invoker(t)), st, sourceID, SyncOptions{PageSize: 3})
			require.NoError(t, err)
			assert.Equal(t, int64(3), summary.MessagesAdded)
			count, err := st.CountMessagesForSourceContext(t.Context(), sourceID)
			require.NoError(t, err)
			assert.Equal(t, int64(6), count)
		})
	}
}

func TestSyncRejectsMismatchedSessionUser(t *testing.T) {
	st, sourceID := newSyncStore(t)
	mock := tgmock.New(t)
	mock.Expect().ThenResult(&tg.UserClassVector{Elems: []tg.UserClass{&tg.User{ID: 99, Self: true, FirstName: "Other"}}})

	_, err := Sync(t.Context(), tg.NewClient(mock), st, sourceID, SyncOptions{})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "user99")
	assert.Contains(t, err.Error(), "user42")
	assert.True(t, mock.AllWereMet())
}

func TestSyncPreservesRawPayloadAndSkippedMediaSlots(t *testing.T) {
	st, sourceID := newSyncStore(t)
	ts := func(id int) int { return int(syncStart.Add(time.Duration(id) * time.Minute).Unix()) }
	msgs := []tg.MessageClass{
		&tg.Message{
			ID: 5, PeerID: &tg.PeerUser{UserID: 11}, Date: ts(5), Message: "plain text",
			Media: &tg.MessageMediaWebPage{Webpage: &tg.WebPageEmpty{ID: 1}},
		},
		&tg.Message{
			ID: 4, PeerID: &tg.PeerUser{UserID: 11}, Date: ts(4), Message: "",
			Media: &tg.MessageMediaContact{FirstName: "Bob", PhoneNumber: "+15550100"},
		},
		&tg.Message{
			ID: 3, PeerID: &tg.PeerUser{UserID: 11}, Date: ts(3), Message: "",
			Media: &tg.MessageMediaDocument{
				Document: &tg.Document{
					ID: 300, MimeType: "image/webp",
					Attributes: []tg.DocumentAttributeClass{
						&tg.DocumentAttributeSticker{Alt: "wave", Stickerset: &tg.InputStickerSetEmpty{}},
						&tg.DocumentAttributeFilename{FileName: "sticker.webp"},
					},
				},
			},
		},
		&tg.Message{
			ID: 2, PeerID: &tg.PeerUser{UserID: 11}, Date: ts(2), Message: "quarterly report",
			Media: &tg.MessageMediaDocument{
				Document: &tg.Document{
					ID: 200, MimeType: "application/pdf",
					Attributes: []tg.DocumentAttributeClass{
						&tg.DocumentAttributeFilename{FileName: "report.pdf"},
					},
				},
			},
		},
		&tg.Message{
			ID: 1, PeerID: &tg.PeerUser{UserID: 11}, Date: ts(1), Message: "sunset caption",
			Media: &tg.MessageMediaPhoto{Photo: &tg.PhotoEmpty{ID: 100}},
		},
	}
	srv := &fakeHistoryServer{messages: msgs, topID: 5}

	summary, err := Sync(t.Context(), tg.NewClient(srv.invoker(t)), st, sourceID, SyncOptions{})
	require.NoError(t, err)
	assert.Equal(t, int64(5), summary.MessagesAdded)

	ids, err := st.MessageExistsBatchContext(t.Context(), sourceID, []string{"user11:1", "user11:2", "user11:3", "user11:4", "user11:5"})
	require.NoError(t, err)
	require.Len(t, ids, 5)

	// Verify captioned photo kept both its raw TL payload (tagged with TL layer) and its skipped photo slot.
	archivedRaws, err := st.ScanArchivedRawMessagesContext(t.Context(), sourceID, rawPayloadFormat, 0, 10)
	require.NoError(t, err)
	require.Len(t, archivedRaws, 5)
	rawBytes, err := st.GetMessageRawContext(t.Context(), ids["user11:1"])
	require.NoError(t, err)
	var decoded tg.Message
	require.NoError(t, decoded.Decode(&bin.Buffer{Buf: rawBytes}))
	assert.Equal(t, 1, decoded.ID)
	assert.Equal(t, "sunset caption", decoded.Message)
	_, hasPhoto := decoded.Media.(*tg.MessageMediaPhoto)
	assert.True(t, hasPhoto)

	photoRefs, err := st.MessageMIMEAttachmentsContext(t.Context(), ids["user11:1"])
	require.NoError(t, err)
	require.Len(t, photoRefs, 1)
	assert.Equal(t, "photo", photoRefs[0].SourcePartKey)
	assert.Equal(t, "photo", photoRefs[0].MediaType)
	assert.Empty(t, photoRefs[0].ContentHash)
	assert.Equal(t, attachmentpolicy.StateSkipped, photoRefs[0].State)
	assert.Equal(t, attachmentpolicy.SkipAccountPolicy, photoRefs[0].SkipReason)

	docRefs, err := st.MessageMIMEAttachmentsContext(t.Context(), ids["user11:2"])
	require.NoError(t, err)
	require.Len(t, docRefs, 1)
	assert.Equal(t, "file", docRefs[0].SourcePartKey)
	assert.Equal(t, "document", docRefs[0].MediaType)
	assert.Equal(t, "report.pdf", docRefs[0].Filename)
	assert.Equal(t, "application/pdf", docRefs[0].MimeType)
	assert.Empty(t, docRefs[0].ContentHash)

	stickerRefs, err := st.MessageMIMEAttachmentsContext(t.Context(), ids["user11:3"])
	require.NoError(t, err)
	require.Len(t, stickerRefs, 1)
	assert.Equal(t, "file", stickerRefs[0].SourcePartKey)
	assert.Equal(t, "sticker", stickerRefs[0].MediaType)
	assert.Equal(t, store.AttachmentRoleSticker, stickerRefs[0].Role)

	contactRefs, err := st.MessageMIMEAttachmentsContext(t.Context(), ids["user11:4"])
	require.NoError(t, err)
	require.Len(t, contactRefs, 1)
	assert.Equal(t, "contact_vcard", contactRefs[0].SourcePartKey)

	// Web page preview is not a downloadable file attachment, though raw TL still records it.
	webRefs, err := st.MessageMIMEAttachmentsContext(t.Context(), ids["user11:5"])
	require.NoError(t, err)
	assert.Empty(t, webRefs)
	webRaw, err := st.GetMessageRawContext(t.Context(), ids["user11:5"])
	require.NoError(t, err)
	assert.NotEmpty(t, webRaw)
}

func TestSyncYieldKeepsCheckpointUnlessAChatFailed(t *testing.T) {
	tests := []struct {
		name       string
		failFirst  bool
		wantStatus string
	}{
		{name: "clean yield", wantStatus: store.SyncStatusCancelled},
		{name: "yield after chat failure", failFirst: true, wantStatus: store.SyncStatusFailed},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, sourceID := newSyncStore(t)
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			mock := tgmock.New(t)
			expectSelfAndTwoChats(mock)
			if tt.failFirst {
				mock.Expect().ThenRPCErr(tgerr.New(400, "PEER_ID_INVALID"))
			}
			mock.ExpectFunc(func(bin.Encoder) { cancel(jobctx.ErrYieldedToWaiter) }).ThenErr(context.Canceled)

			_, err := Sync(ctx, tg.NewClient(mock), st, sourceID, SyncOptions{})
			require.ErrorIs(t, err, context.Canceled)
			run, runErr := st.GetLatestSyncContext(t.Context(), sourceID, 0)
			require.NoError(t, runErr)
			assert.Equal(t, tt.wantStatus, run.Status)
			if tt.failFirst {
				require.Error(t, jobctx.ErrorAfterYield(ctx, err))
				assert.ErrorContains(t, err, "PEER_ID_INVALID")
			} else {
				assert.NoError(t, jobctx.ErrorAfterYield(ctx, err))
			}
		})
	}
}

// The next run can be hours away after a pause, and needs a new login after a
// revoked session, so messages stored before the stop must not wait for it.
func TestSyncFinishesStoredMessagesBeforeStopping(t *testing.T) {
	for _, tt := range []struct {
		name string
		stop *tgerr.Error
	}{
		{"flood wait", tgerr.New(420, "FLOOD_WAIT_600")},
		{"session revoked", tgerr.New(401, "AUTH_KEY_UNREGISTERED")},
	} {
		t.Run(tt.name, func(t *testing.T) {
			st, sourceID := newSyncStore(t)
			mock := tgmock.New(t)
			expectSelfAndTwoChats(mock)
			expectHistory(t, mock, 0, history(1, 2, 3))
			expectHistory(t, mock, 103, &tg.MessagesMessages{})
			mock.Expect().ThenRPCErr(tt.stop)

			summary, err := Sync(t.Context(), tg.NewClient(mock), st, sourceID, SyncOptions{})

			assert.Equal(t, IsSessionRevoked(tt.stop), IsSessionRevoked(err), "error: %v", err)
			assert.Equal(t, int64(3), summary.MessagesAdded)
			var count int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COALESCE(MAX(message_count), 0) FROM conversations WHERE source_id = ?"), sourceID).Scan(&count))
			assert.Equal(t, 3, count)
		})
	}
}

func TestSyncYieldLeavesSourceWideFinishToTheNextRun(t *testing.T) {
	st, sourceID := newSyncStore(t)
	countWithStats := func() int {
		var n int
		require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT count(*) FROM conversations WHERE source_id = ? AND message_count > 0"), sourceID).Scan(&n))
		return n
	}
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	mock := tgmock.New(t)
	expectSelfAndTwoChats(mock)
	expectHistory(t, mock, 0, history(1, 2, 3))
	expectHistory(t, mock, 103, &tg.MessagesMessages{})
	mock.ExpectFunc(func(bin.Encoder) { cancel(jobctx.ErrYieldedToWaiter) }).ThenErr(context.Canceled)

	summary, err := Sync(ctx, tg.NewClient(mock), st, sourceID, SyncOptions{})
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, int64(3), summary.MessagesAdded)
	assert.Zero(t, countWithStats())

	mock = tgmock.New(t)
	expectSelfAndTwoChats(mock)
	expectHistory(t, mock, 103, &tg.MessagesMessages{})
	expectHistory(t, mock, 0, &tg.MessagesMessages{})
	_, err = Sync(t.Context(), tg.NewClient(mock), st, sourceID, SyncOptions{})
	require.NoError(t, err)
	assert.Equal(t, 1, countWithStats())
}

func TestSyncRecordsEarlyStopsAsRunsAndKeepsCursor(t *testing.T) {
	self := &tg.UserClassVector{Elems: []tg.UserClass{&tg.User{ID: 42, Self: true, FirstName: "Me"}}}
	tests := []struct {
		name       string
		expect     func(mock *tgmock.Mock, cancel context.CancelCauseFunc)
		wantStatus string
	}{
		{
			name: "flood wait on the signed-in user",
			expect: func(mock *tgmock.Mock, _ context.CancelCauseFunc) {
				mock.Expect().ThenRPCErr(tgerr.New(420, "FLOOD_WAIT_600"))
			},
			wantStatus: store.SyncStatusPaused,
		},
		{
			name: "flood wait on the chat list",
			expect: func(mock *tgmock.Mock, _ context.CancelCauseFunc) {
				mock.Expect().ThenResult(self)
				mock.Expect().ThenRPCErr(tgerr.New(420, "FLOOD_WAIT_600"))
			},
			wantStatus: store.SyncStatusPaused,
		},
		{
			name: "yield before the writer starts",
			expect: func(mock *tgmock.Mock, cancel context.CancelCauseFunc) {
				mock.Expect().ThenResult(self)
				mock.ExpectFunc(func(bin.Encoder) { cancel(jobctx.ErrYieldedToWaiter) }).ThenErr(context.Canceled)
			},
			wantStatus: store.SyncStatusCancelled,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			st, sourceID := newSyncStore(t)
			mock := tgmock.New(t)
			expectSelfAndDialogs(mock)
			expectHistory(t, mock, 0, history(1, 2, 3))
			expectHistory(t, mock, 103, &tg.MessagesMessages{})
			_, err := Sync(t.Context(), tg.NewClient(mock), st, sourceID, SyncOptions{})
			require.NoError(t, err)

			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			mock = tgmock.New(t)
			tt.expect(mock, cancel)
			_, err = Sync(ctx, tg.NewClient(mock), st, sourceID, SyncOptions{})
			require.NoError(t, jobctx.ErrorAfterYield(ctx, err))

			run, err := st.GetLatestSyncContext(t.Context(), sourceID, 0)
			require.NoError(t, err)
			assert.Equal(t, tt.wantStatus, run.Status)
			state, err := previousState(t.Context(), st, sourceID)
			require.NoError(t, err)
			assert.Equal(t, 103, state.Peers["user11"])
		})
	}
}
