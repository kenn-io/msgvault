package telegramsync

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/gotd/td/telegram/auth/qrlogin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"rsc.io/qr"
)

func newTestQR(mock *tgmock.Mock) qrlogin.QR {
	return newTestQRWithPassword(mock, nil)
}

func newTestQRWithPassword(mock *tgmock.Mock, password func(context.Context) (string, error)) qrlogin.QR {
	return newLoginQR(tg.NewClient(mock), LoginOptions{
		APIID:    1001,
		APIHash:  "hash",
		Password: password,
	}, nil)
}

func noShow(context.Context, qrlogin.Token) error { return nil }

func TestLoginQRCompletesWithScannedToken(t *testing.T) {
	mock := tgmock.New(t)
	mock.Expect().ThenResult(&tg.AuthLoginToken{Token: []byte("token"), Expires: int(time.Now().Add(time.Minute).Unix())})
	mock.Expect().ThenResult(&tg.AuthLoginTokenSuccess{
		Authorization: &tg.AuthAuthorization{User: &tg.User{ID: 42, FirstName: "Ada"}},
	})
	scanned := make(chan struct{}, 1)

	user, err := authorize(t.Context(), newTestQR(mock), scanned, func(context.Context, qrlogin.Token) error {
		scanned <- struct{}{}
		return nil
	})
	require.NoError(t, err)
	assert.Equal(t, int64(42), user.ID)
	assert.True(t, mock.AllWereMet())
}

func TestLoginShowsOneCodeAndStopsWhenItExpires(t *testing.T) {
	mock := tgmock.New(t)
	mock.Expect().ThenResult(&tg.AuthLoginToken{Token: []byte("first"), Expires: int(time.Now().Unix())})
	mock.Expect().ThenResult(&tg.AuthLoginToken{Token: []byte("second"), Expires: int(time.Now().Add(time.Minute).Unix())})
	shown := 0

	_, err := authorize(t.Context(), newTestQR(mock), make(chan struct{}), func(context.Context, qrlogin.Token) error {
		shown++
		return nil
	})
	require.ErrorIs(t, err, ErrLoginExpired)
	assert.Equal(t, 1, shown)
}

func TestLoginShowsQRCodeAndLink(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, showToken(&out)(t.Context(), qrlogin.NewToken([]byte("token"), int(time.Now().Unix()))))
	assert.Contains(t, out.String(), "Link Desktop Device")
	assert.Contains(t, out.String(), "█")
	assert.Contains(t, out.String(), "tg://login?token=dG9rZW4=")
}

func TestLoginAsksForCloudPasswordAfterScan(t *testing.T) {
	mock := tgmock.New(t)
	mock.Expect().ThenRPCErr(tgerr.New(401, "SESSION_PASSWORD_NEEDED"))
	errNoTerminal := errors.New("no terminal")
	asked := 0

	_, err := authorize(t.Context(), newTestQRWithPassword(mock, func(context.Context) (string, error) {
		asked++
		return "", errNoTerminal
	}), make(chan struct{}), noShow)
	require.ErrorIs(t, err, errNoTerminal)
	assert.Equal(t, 1, asked)
}

func TestLoginRejectsBotAccount(t *testing.T) {
	mock := tgmock.New(t)
	mock.Expect().ThenResult(&tg.AuthLoginTokenSuccess{
		Authorization: &tg.AuthAuthorization{User: &tg.User{ID: 7, Bot: true}},
	})
	_, err := authorize(t.Context(), newTestQR(mock), make(chan struct{}), noShow)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "bot")
}

func TestRenderQRDrawsEveryModule(t *testing.T) {
	code, err := qr.Encode("tg://login?token=x", qr.L)
	require.NoError(t, err)
	lines := strings.Split(strings.TrimSuffix(renderQR(code), "\n"), "\n")
	assert.Len(t, lines, (code.Size+4+1)/2)
	for _, line := range lines {
		assert.Len(t, []rune(line), code.Size+4)
	}
}
