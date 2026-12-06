package telegramsync

import (
	"testing"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListDialogsKeysTypesAndTitles(t *testing.T) {
	mock := tgmock.New(t)
	mock.Expect().ThenResult(&tg.MessagesDialogs{
		Dialogs: []tg.DialogClass{
			&tg.Dialog{Peer: &tg.PeerUser{UserID: 11}, TopMessage: 4},
			&tg.Dialog{Peer: &tg.PeerUser{UserID: 42}, TopMessage: 3},
			&tg.Dialog{Peer: &tg.PeerChat{ChatID: 22}, TopMessage: 2},
			&tg.Dialog{Peer: &tg.PeerChannel{ChannelID: 33}, TopMessage: 1},
			&tg.Dialog{Peer: &tg.PeerChannel{ChannelID: 44}, TopMessage: 1},
			&tg.Dialog{Peer: &tg.PeerUser{UserID: 55}, TopMessage: 1},
			&tg.DialogFolder{Folder: tg.Folder{ID: 1, Title: "Archive"}, Peer: &tg.PeerUser{UserID: 11}},
		},
		Messages: []tg.MessageClass{
			&tg.Message{ID: 4, PeerID: &tg.PeerUser{UserID: 11}},
			&tg.Message{ID: 3, PeerID: &tg.PeerUser{UserID: 42}},
			&tg.Message{ID: 2, PeerID: &tg.PeerChat{ChatID: 22}},
			&tg.Message{ID: 1, PeerID: &tg.PeerChannel{ChannelID: 33}},
			&tg.Message{ID: 1, PeerID: &tg.PeerChannel{ChannelID: 44}},
			&tg.Message{ID: 1, PeerID: &tg.PeerUser{UserID: 55}},
		},
		Users: []tg.UserClass{
			&tg.User{ID: 11, FirstName: "Ada", LastName: "Example"},
			&tg.User{ID: 42, Self: true, FirstName: "Me"},
			&tg.User{ID: 55, Bot: true, FirstName: "Wishlist"},
		},
		Chats: []tg.ChatClass{
			&tg.Chat{ID: 22, Title: "Family", Photo: &tg.ChatPhotoEmpty{}},
			&tg.Channel{ID: 33, Title: "Work chat", Megagroup: true, Photo: &tg.ChatPhotoEmpty{}},
			&tg.Channel{ID: 44, Title: "News feed", Broadcast: true, Photo: &tg.ChatPhotoEmpty{}},
		},
	})

	dialogs, err := ListDialogs(t.Context(), tg.NewClient(mock))
	got := make([]Dialog, len(dialogs))
	for i, d := range dialogs {
		got[i] = Dialog{Key: d.Key, Type: d.Type, Title: d.Title}
	}
	require.NoError(t, err)
	assert.Equal(t, []Dialog{
		{Key: "user11", Type: DialogPrivate, Title: "Ada Example"},
		{Key: "user42", Type: DialogSaved, Title: "Saved Messages"},
		{Key: "chat22", Type: DialogGroup, Title: "Family"},
		{Key: "channel33", Type: DialogGroup, Title: "Work chat"},
		{Key: "channel44", Type: DialogChannel, Title: "News feed"},
		{Key: "user55", Type: DialogBot, Title: "Wishlist"},
	}, got)
}
