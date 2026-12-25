package telegramsync

import (
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func chain(next tg.Invoker, mw ...telegram.Middleware) tg.Invoker {
	for _, m := range slices.Backward(mw) {
		next = m.Handle(next)
	}
	return next
}

func TestGuardAllowsReadMethod(t *testing.T) {
	mock := tgmock.New(t)
	mock.ExpectFunc(func(b bin.Encoder) {
		_, ok := b.(*tg.MessagesGetHistoryRequest)
		assert.True(t, ok)
	}).ThenResult(&tg.MessagesMessages{})
	api := tg.NewClient(chain(mock, readOnly(syncReadOnlyMethods)))

	_, err := api.MessagesGetHistory(t.Context(), &tg.MessagesGetHistoryRequest{Peer: &tg.InputPeerSelf{}})
	require.NoError(t, err)
	assert.True(t, mock.AllWereMet())
}

func TestGuardAllowsFileDownloadOnSyncClient(t *testing.T) {
	var sent []uint32
	next := tgmock.Invoker(func(b bin.Encoder) (bin.Encoder, error) {
		msg, ok := b.(typed)
		require.True(t, ok)
		sent = append(sent, msg.TypeID())
		return &tg.UploadFile{Type: &tg.StorageFileJpeg{}}, nil
	})
	api := tg.NewClient(chain(next, readOnly(syncReadOnlyMethods)))

	_, err := api.UploadGetFile(t.Context(), &tg.UploadGetFileRequest{Location: &tg.InputDocumentFileLocation{ID: 1}, Limit: 1024})
	require.NoError(t, err)
	assert.Equal(t, []uint32{tg.UploadGetFileRequestTypeID}, sent)
}

func TestGuardBlocksWriteAndLoginMethodsOnSyncClient(t *testing.T) {
	sent := false
	next := tgmock.Invoker(func(bin.Encoder) (bin.Encoder, error) {
		sent = true
		return &tg.BoolTrue{}, nil
	})
	api := tg.NewClient(chain(next, readOnly(syncReadOnlyMethods)))

	_, err := api.MessagesSendMessage(t.Context(), &tg.MessagesSendMessageRequest{Peer: &tg.InputPeerSelf{}, Message: "x"})
	require.ErrorIs(t, err, errBlockedMethod)
	_, err = api.MessagesReadHistory(t.Context(), &tg.MessagesReadHistoryRequest{Peer: &tg.InputPeerSelf{}})
	require.ErrorIs(t, err, errBlockedMethod)
	_, err = api.AccountUpdateProfile(t.Context(), &tg.AccountUpdateProfileRequest{})
	require.ErrorIs(t, err, errBlockedMethod)
	_, err = api.AuthExportLoginToken(t.Context(), &tg.AuthExportLoginTokenRequest{})
	require.ErrorIs(t, err, errBlockedMethod)
	_, err = api.AuthImportLoginToken(t.Context(), []byte("tok"))
	require.ErrorIs(t, err, errBlockedMethod)
	_, err = api.AccountGetPassword(t.Context())
	require.ErrorIs(t, err, errBlockedMethod)
	_, err = api.AuthCheckPassword(t.Context(), &tg.InputCheckPasswordEmpty{})
	require.ErrorIs(t, err, errBlockedMethod)
	assert.False(t, sent)
}

func TestGuardAllowsLoginMethodsOnLoginClient(t *testing.T) {
	mock := tgmock.New(t)
	mock.ExpectFunc(func(b bin.Encoder) {
		_, ok := b.(*tg.AuthExportLoginTokenRequest)
		assert.True(t, ok)
	}).ThenResult(&tg.AuthLoginToken{Token: []byte("tok"), Expires: 1})
	api := tg.NewClient(chain(mock, readOnly(loginReadOnlyMethods)))

	_, err := api.AuthExportLoginToken(t.Context(), &tg.AuthExportLoginTokenRequest{})
	require.NoError(t, err)
	assert.True(t, mock.AllWereMet())
}

func TestClientWaitsOutShortFloodWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		mock := tgmock.New(t)
		mock.Expect().ThenFlood(3)
		mock.Expect().ThenResult(&tg.MessagesMessages{})
		api := tg.NewClient(chain(mock, middlewares(false)...))

		start := time.Now()
		_, err := api.MessagesGetHistory(t.Context(), &tg.MessagesGetHistoryRequest{Peer: &tg.InputPeerSelf{}})
		require.NoError(t, err)
		assert.GreaterOrEqual(t, time.Since(start), 3*time.Second)
		assert.True(t, mock.AllWereMet())
	})
}

func TestReconnectBackoffCapsConsecutiveRetriesAndResets(t *testing.T) {
	b := reconnectBackoff()
	for range maxReconnectRetries {
		d := b.NextBackOff()
		require.NotEqual(t, backoff.Stop, d)
		assert.LessOrEqual(t, d, 5*time.Second+5*time.Second/2)
	}
	assert.Equal(t, backoff.Stop, b.NextBackOff())

	b.Reset()
	assert.NotEqual(t, backoff.Stop, b.NextBackOff())
}

func TestClientReturnsPauseForLongFloodWait(t *testing.T) {
	mock := tgmock.New(t)
	mock.Expect().ThenFlood(int((maxFloodWait + time.Minute) / time.Second))
	api := tg.NewClient(chain(mock, middlewares(false)...))

	_, err := api.MessagesGetHistory(t.Context(), &tg.MessagesGetHistoryRequest{Peer: &tg.InputPeerSelf{}})
	require.Error(t, err)
	var flood *FloodWaitError
	require.ErrorAs(t, asFloodWait(err), &flood)
	assert.Equal(t, maxFloodWait+time.Minute, flood.Wait)
}

func TestIsSessionRevoked(t *testing.T) {
	tests := []struct {
		code int
		typ  string
		want bool
	}{
		{401, "AUTH_KEY_UNREGISTERED", true},
		{401, "AUTH_KEY_INVALID", true},
		{406, "AUTH_KEY_DUPLICATED", true},
		{401, "SESSION_REVOKED", true},
		{401, "SESSION_EXPIRED", true},
		{401, "USER_DEACTIVATED", true},
		{401, "SESSION_PASSWORD_NEEDED", false},
		{401, "AUTH_KEY_PERM_EMPTY", false},
		{400, "PEER_ID_INVALID", false},
	}
	for _, tt := range tests {
		t.Run(tt.typ, func(t *testing.T) {
			assert.Equal(t, tt.want, IsSessionRevoked(tgerr.New(tt.code, tt.typ)))
		})
	}
}
