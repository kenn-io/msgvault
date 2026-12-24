package telegramsync

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/gotd/contrib/middleware/floodwait"
	"github.com/gotd/contrib/middleware/ratelimit"
	"github.com/gotd/td/bin"
	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"golang.org/x/time/rate"
)

const (
	deviceModel         = "msgvault"
	maxFloodWait        = 5 * time.Minute
	maxReconnectRetries = 10
)

func reconnectBackoff() backoff.BackOff {
	b := backoff.NewExponentialBackOff()
	b.MaxElapsedTime = 0
	b.MaxInterval = 5 * time.Second
	return backoff.WithMaxRetries(b, maxReconnectRetries)
}

var syncReadOnlyMethods = map[uint32]string{
	tg.HelpGetConfigRequestTypeID:           "help.getConfig",
	tg.HelpGetNearestDCRequestTypeID:        "help.getNearestDc",
	tg.AuthExportAuthorizationRequestTypeID: "auth.exportAuthorization",
	tg.AuthImportAuthorizationRequestTypeID: "auth.importAuthorization",
	tg.AuthLogOutRequestTypeID:              "auth.logOut",
	tg.UsersGetUsersRequestTypeID:           "users.getUsers",
	tg.MessagesGetDialogsRequestTypeID:      "messages.getDialogs",
	tg.MessagesGetHistoryRequestTypeID:      "messages.getHistory",
	tg.UploadGetFileRequestTypeID:           "upload.getFile",
}

var loginReadOnlyMethods = map[uint32]string{
	tg.HelpGetConfigRequestTypeID:           "help.getConfig",
	tg.HelpGetNearestDCRequestTypeID:        "help.getNearestDc",
	tg.AuthExportLoginTokenRequestTypeID:    "auth.exportLoginToken",
	tg.AuthImportLoginTokenRequestTypeID:    "auth.importLoginToken",
	tg.AuthExportAuthorizationRequestTypeID: "auth.exportAuthorization",
	tg.AuthImportAuthorizationRequestTypeID: "auth.importAuthorization",
	tg.AccountGetPasswordRequestTypeID:      "account.getPassword",
	tg.AuthCheckPasswordRequestTypeID:       "auth.checkPassword",
	tg.AuthLogOutRequestTypeID:              "auth.logOut",
	tg.UsersGetUsersRequestTypeID:           "users.getUsers",
	tg.MessagesGetDialogsRequestTypeID:      "messages.getDialogs",
	tg.MessagesGetHistoryRequestTypeID:      "messages.getHistory",
}

var errBlockedMethod = errors.New("telegram: request blocked by the read-only guard")

type typed interface{ TypeID() uint32 }

func readOnly(allowed map[uint32]string) telegram.Middleware {
	return telegram.MiddlewareFunc(func(next tg.Invoker) telegram.InvokeFunc {
		return func(ctx context.Context, input bin.Encoder, output bin.Decoder) error {
			req, ok := input.(typed)
			if !ok {
				return fmt.Errorf("%w: %T", errBlockedMethod, input)
			}
			if _, ok := allowed[req.TypeID()]; !ok {
				return fmt.Errorf("%w: %T", errBlockedMethod, input)
			}
			return next.Invoke(ctx, input, output)
		}
	})
}

func middlewares(allowLogin bool) []telegram.Middleware {
	allowed := syncReadOnlyMethods
	if allowLogin {
		allowed = loginReadOnlyMethods
	}
	return []telegram.Middleware{
		readOnly(allowed),
		floodwait.NewSimpleWaiter().WithMaxWait(maxFloodWait).WithMaxRetries(5),
		ratelimit.New(rate.Every(time.Second), 1),
	}
}

type ClientOptions struct {
	APIID         int
	APIHash       string
	AppVersion    string
	AllowLogin    bool
	Storage       session.Storage
	UpdateHandler telegram.UpdateHandler
}

func NewClient(opts ClientOptions) *telegram.Client {
	appVersion := opts.AppVersion
	if appVersion == "" {
		appVersion = "dev"
	}
	return telegram.NewClient(opts.APIID, opts.APIHash, telegram.Options{
		SessionStorage:      opts.Storage,
		UpdateHandler:       opts.UpdateHandler,
		NoUpdates:           opts.UpdateHandler == nil,
		Middlewares:         middlewares(opts.AllowLogin),
		ReconnectionBackoff: reconnectBackoff,
		Device: telegram.DeviceConfig{
			DeviceModel:   deviceModel,
			SystemVersion: runtime.GOOS,
			AppVersion:    appVersion,
		},
	})
}

type FloodWaitError struct{ Wait time.Duration }

func (e *FloodWaitError) Error() string {
	return fmt.Sprintf("telegram asked to wait %s before the next request", e.Wait.Round(time.Second))
}

func asFloodWait(err error) error {
	if d, ok := tgerr.AsFloodWait(err); ok {
		return &FloodWaitError{Wait: d}
	}
	return err
}

func IsSessionRevoked(err error) bool {
	return tgerr.Is(err, "AUTH_KEY_UNREGISTERED", "AUTH_KEY_INVALID", "AUTH_KEY_DUPLICATED", "SESSION_REVOKED", "SESSION_EXPIRED", "USER_DEACTIVATED")
}
