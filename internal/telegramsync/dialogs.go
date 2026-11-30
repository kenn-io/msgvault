package telegramsync

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"github.com/gotd/td/telegram/query/dialogs"
	"github.com/gotd/td/tg"
)

const (
	DialogPrivate = "private"
	DialogGroup   = "group"
	DialogChannel = "channel"
)

type Dialog struct {
	Key   string
	Type  string
	Title string
}

func Run(ctx context.Context, tokensDir string, userID int64, appVersion string, fn func(context.Context, *tg.Client) error) error {
	return WithSessionLock(ctx, tokensDir, func() error {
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
	})
}

func ListDialogs(ctx context.Context, api *tg.Client) ([]Dialog, error) {
	var out []Dialog
	err := dialogs.NewQueryBuilder(api).GetDialogs().BatchSize(100).ForEach(ctx, func(_ context.Context, elem dialogs.Elem) error {
		if d, ok := describeDialog(elem); ok {
			out = append(out, d)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("list Telegram dialogs: %w", err)
	}
	return out, nil
}

func describeDialog(elem dialogs.Elem) (Dialog, bool) {
	dialog, ok := elem.Dialog.(*tg.Dialog)
	if !ok {
		return Dialog{}, false
	}
	switch p := dialog.Peer.(type) {
	case *tg.PeerUser:
		d := Dialog{Key: "user" + strconv.FormatInt(p.UserID, 10), Type: DialogPrivate}
		if u, ok := elem.Entities.Users()[p.UserID]; ok {
			d.Title = userTitle(u)
		}
		return d, true
	case *tg.PeerChat:
		d := Dialog{Key: "chat" + strconv.FormatInt(p.ChatID, 10), Type: DialogGroup}
		if c, ok := elem.Entities.Chats()[p.ChatID]; ok {
			d.Title = c.Title
		}
		return d, true
	case *tg.PeerChannel:
		d := Dialog{Key: "channel" + strconv.FormatInt(p.ChannelID, 10), Type: DialogGroup}
		if c, ok := elem.Entities.Channels()[p.ChannelID]; ok {
			d.Title = c.Title
			if c.Broadcast {
				d.Type = DialogChannel
			}
		}
		return d, true
	default:
		return Dialog{}, false
	}
}

func userTitle(u *tg.User) string {
	switch name := strings.TrimSpace(u.FirstName + " " + u.LastName); {
	case u.Self:
		return "Saved Messages"
	case name != "":
		return name
	case u.Username != "":
		return "@" + u.Username
	case u.Deleted:
		return "Deleted Account"
	default:
		return ""
	}
}
