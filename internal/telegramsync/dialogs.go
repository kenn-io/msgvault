package telegramsync

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"time"

	"github.com/gotd/td/telegram/query/dialogs"
	"github.com/gotd/td/tg"
)

const (
	DialogPrivate = "private"
	DialogBot     = "bot"
	DialogSaved   = "saved"
	DialogGroup   = "group"
	DialogChannel = "channel"
)

type Dialog struct {
	Key      string
	Type     string
	Title    string
	Username string

	id         int64
	top        int
	exportType string
	input      tg.InputPeerClass

	usernameKnown bool
}

// ErrSessionBusy reports that another operation, such as a sync, holds the
// session of the account.
var ErrSessionBusy = errors.New("another operation is using the Telegram session")

func WithSession(ctx context.Context, tokensDir string, userID int64, appVersion string, fn func(context.Context, *tg.Client) error) error {
	return WithSessionLock(ctx, tokensDir, userID, func() error {
		return withCooldown(tokensDir, userID, time.Now, func() error {
			return runSession(ctx, tokensDir, userID, appVersion, fn)
		})
	})
}

// WithSessionWithin is WithSession that waits at most wait for the session
// lock and then returns ErrSessionBusy.
func WithSessionWithin(ctx context.Context, wait time.Duration, tokensDir string, userID int64, appVersion string, fn func(context.Context, *tg.Client) error) error {
	lockCtx, cancel := context.WithTimeout(ctx, wait)
	defer cancel()
	entered := false
	err := WithSessionLock(lockCtx, tokensDir, userID, func() error {
		entered = true
		return withCooldown(tokensDir, userID, time.Now, func() error {
			return runSession(ctx, tokensDir, userID, appVersion, fn)
		})
	})
	if !entered && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded) {
		return ErrSessionBusy
	}
	return err
}

func runSession(ctx context.Context, tokensDir string, userID int64, appVersion string, fn func(context.Context, *tg.Client) error) error {
	creds, err := LoadCredentials(tokensDir, userID)
	if err != nil {
		return err
	}
	client := NewClient(ClientOptions{
		APIID: creds.APIID, APIHash: creds.APIHash, AppVersion: appVersion,
		Storage: &credentialStorage{tokensDir: tokensDir, creds: creds},
	})
	err = client.Run(ctx, func(ctx context.Context) error {
		return fn(ctx, client.API())
	})
	if IsSessionRevoked(err) {
		return fmt.Errorf("telegram no longer accepts the session of %s; run add-telegram again: %w", Identifier(userID), err)
	}
	return asFloodWait(err)
}

// ListDialogs lists the dialogs of the account, most recent first. On an
// error it also returns the dialogs listed before the error.
func ListDialogs(ctx context.Context, api *tg.Client) ([]Dialog, error) {
	var out []Dialog
	err := dialogs.NewQueryBuilder(api).GetDialogs().BatchSize(100).ForEach(ctx, func(_ context.Context, elem dialogs.Elem) error {
		if d, ok := describeDialog(elem); ok {
			out = append(out, d)
		}
		return nil
	})
	if err != nil {
		return out, fmt.Errorf("list Telegram dialogs: %w", asFloodWait(err))
	}
	return out, nil
}

func describeDialog(elem dialogs.Elem) (Dialog, bool) {
	dialog, ok := elem.Dialog.(*tg.Dialog)
	if !ok {
		return Dialog{}, false
	}
	d := Dialog{input: elem.Peer, top: dialog.TopMessage}
	switch p := dialog.Peer.(type) {
	case *tg.PeerUser:
		d.id, d.Key, d.Type, d.exportType = p.UserID, "user"+strconv.FormatInt(p.UserID, 10), DialogPrivate, "personal_chat"
		if u, ok := elem.Entities.Users()[p.UserID]; ok {
			d.Title = userTitle(u)
			d.Username, d.usernameKnown = userUsername(u)
			switch {
			case u.Self:
				d.Type, d.exportType = DialogSaved, "saved_messages"
			case u.Bot:
				d.Type, d.exportType = DialogBot, "bot_chat"
			}
		}
	case *tg.PeerChat:
		d.id, d.Key, d.Type, d.exportType = p.ChatID, "chat"+strconv.FormatInt(p.ChatID, 10), DialogGroup, "private_group"
		if c, ok := elem.Entities.Chats()[p.ChatID]; ok {
			d.Title, d.usernameKnown = c.Title, true
		}
	case *tg.PeerChannel:
		d.id, d.Key, d.Type, d.exportType = p.ChannelID, "channel"+strconv.FormatInt(p.ChannelID, 10), DialogGroup, "private_supergroup"
		if c, ok := elem.Entities.Channels()[p.ChannelID]; ok {
			d.Title = c.Title
			if !c.Min {
				d.Username, d.usernameKnown = primaryUsername(c.Username, c.Usernames), true
			}
			if c.Broadcast {
				d.Type, d.exportType = DialogChannel, "private_channel"
			}
		}
	default:
		return Dialog{}, false
	}
	return d, true
}

func userTitle(u *tg.User) string {
	switch name := personName(u); {
	case u.Self:
		return "Saved Messages"
	case name != "":
		return name
	case u.Deleted:
		return "Deleted Account"
	default:
		return ""
	}
}

func personName(u *tg.User) string {
	if name := strings.TrimSpace(u.FirstName + " " + u.LastName); name != "" {
		return name
	}
	if u.Username != "" {
		return "@" + u.Username
	}
	return ""
}

// userUsername returns the primary username of u. A min user may omit it, so
// its username is not known.
func userUsername(u *tg.User) (string, bool) {
	if u.Min {
		return "", false
	}
	return primaryUsername(u.Username, u.Usernames), true
}

// primaryUsername returns the main username, or the first active collectible
// one when the peer has only those.
func primaryUsername(username string, usernames []tg.Username) string {
	if username != "" {
		return username
	}
	for _, u := range usernames {
		if u.Active && u.Username != "" {
			return u.Username
		}
	}
	return ""
}

func selectDialogs(all []Dialog, chats, exclude []string, channels bool) []Dialog {
	include := make(map[string]bool, len(chats))
	for _, key := range chats {
		include[key] = true
	}
	skip := make(map[string]bool, len(exclude))
	for _, key := range exclude {
		skip[key] = true
	}
	var out []Dialog
	for _, d := range all {
		switch {
		case skip[d.Key]:
		case len(include) > 0 && !include[d.Key]:
		case d.Type == DialogChannel && !channels:
		default:
			out = append(out, d)
		}
	}
	return out
}
