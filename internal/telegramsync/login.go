package telegramsync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"

	"github.com/gotd/td/session"
	"github.com/gotd/td/telegram/auth/qrlogin"
	"github.com/gotd/td/tg"
	"rsc.io/qr"
)

var ErrLoginExpired = errors.New("the login code expired before it was scanned; run add-telegram again")

type LoginOptions struct {
	APIID      int
	APIHash    string
	AppVersion string
	Out        io.Writer
	Password   func(context.Context) (string, error)
}

func Login(ctx context.Context, opts LoginOptions) (Credentials, *tg.User, error) {
	storage := new(session.StorageMemory)
	dispatcher := tg.NewUpdateDispatcher()
	loggedIn := qrlogin.OnLoginToken(dispatcher)
	client := NewClient(ClientOptions{
		APIID: opts.APIID, APIHash: opts.APIHash, AppVersion: opts.AppVersion,
		AllowLogin: true, Storage: storage, UpdateHandler: dispatcher,
	})
	var user *tg.User
	err := client.Run(ctx, func(ctx context.Context) error {
		var err error
		user, err = authorize(ctx, newLoginQR(client.API(), opts, client.MigrateTo), loggedIn, showToken(opts.Out))
		return err
	})
	if err != nil {
		return Credentials{}, nil, fmt.Errorf("telegram login: %w", err)
	}
	data, err := storage.LoadSession(ctx)
	if err != nil {
		return Credentials{}, nil, fmt.Errorf("read the new Telegram session: %w", err)
	}
	return Credentials{UserID: user.ID, APIID: opts.APIID, APIHash: opts.APIHash, Session: data}, user, nil
}

func newLoginQR(api *tg.Client, opts LoginOptions, migrate func(context.Context, int) error) qrlogin.QR {
	return qrlogin.NewQR(api, opts.APIID, opts.APIHash, qrlogin.Options{
		Migrate:  migrate,
		Password: opts.Password,
	})
}

func authorize(ctx context.Context, login qrlogin.QR, loggedIn qrlogin.LoggedIn, show func(context.Context, qrlogin.Token) error) (*tg.User, error) {
	shown := false
	result, err := login.Auth(ctx, loggedIn, func(ctx context.Context, token qrlogin.Token) error {
		if shown {
			return ErrLoginExpired
		}
		shown = true
		return show(ctx, token)
	})
	if err != nil {
		return nil, fmt.Errorf("telegram QR login: %w", err)
	}
	user, ok := result.User.(*tg.User)
	if !ok {
		return nil, fmt.Errorf("unexpected Telegram user %T", result.User)
	}
	if user.Bot {
		return nil, errors.New("a bot account cannot read a user's chats")
	}
	return user, nil
}

func showToken(out io.Writer) func(context.Context, qrlogin.Token) error {
	return func(_ context.Context, token qrlogin.Token) error {
		code, err := qr.Encode(token.URL(), qr.L)
		if err != nil {
			return fmt.Errorf("encode QR code: %w", err)
		}
		_, err = fmt.Fprintf(out, "Scan with Telegram on a signed-in device: Settings > Devices > Link Desktop Device.\n%s"+
			"Or open this link on that device:\n%s\nValid until %s.\n\n",
			renderQR(code), token.URL(), token.Expires().Local().Format("15:04:05"))
		if err != nil {
			return fmt.Errorf("print login code: %w", err)
		}
		return nil
	}
}

func renderQR(code *qr.Code) string {
	const quiet = 2
	light := func(x, y int) bool {
		if x < 0 || y < 0 || x >= code.Size || y >= code.Size {
			return true
		}
		return !code.Black(x, y)
	}
	var b strings.Builder
	for y := -quiet; y < code.Size+quiet; y += 2 {
		for x := -quiet; x < code.Size+quiet; x++ {
			top, bottom := light(x, y), light(x, y+1)
			switch {
			case top && bottom:
				b.WriteString("█")
			case top:
				b.WriteString("▀")
			case bottom:
				b.WriteString("▄")
			default:
				b.WriteString(" ")
			}
		}
		b.WriteString("\n")
	}
	return b.String()
}

func LogOut(ctx context.Context, creds Credentials, appVersion string) error {
	storage := new(session.StorageMemory)
	if err := storage.StoreSession(ctx, creds.Session); err != nil {
		return fmt.Errorf("load Telegram session: %w", err)
	}
	client := NewClient(ClientOptions{APIID: creds.APIID, APIHash: creds.APIHash, AppVersion: appVersion, Storage: storage})
	err := client.Run(ctx, func(ctx context.Context) error {
		if _, err := client.API().AuthLogOut(ctx); err != nil {
			return fmt.Errorf("auth.logOut: %w", err)
		}
		return nil
	})
	if err != nil && !IsSessionRevoked(err) {
		return fmt.Errorf("log out of Telegram: %w", err)
	}
	return nil
}
