package telegramsync

import (
	"encoding/json/v2"
	"testing"

	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telegram"
)

func expectUsernameDialogs(mock *tgmock.Mock, ada *tg.User, club string) {
	mock.Expect().ThenResult(&tg.UserClassVector{Elems: []tg.UserClass{&tg.User{ID: 42, Self: true, FirstName: "Me", Username: "me_user"}}})
	mock.Expect().ThenResult(&tg.MessagesDialogs{
		Dialogs: []tg.DialogClass{
			&tg.Dialog{Peer: &tg.PeerUser{UserID: 11}, TopMessage: 1},
			&tg.Dialog{Peer: &tg.PeerChannel{ChannelID: 55}, TopMessage: 1},
		},
		Messages: []tg.MessageClass{
			&tg.Message{ID: 1, PeerID: &tg.PeerUser{UserID: 11}},
			&tg.Message{ID: 1, PeerID: &tg.PeerChannel{ChannelID: 55}},
		},
		Users: []tg.UserClass{ada},
		Chats: []tg.ChatClass{&tg.Channel{ID: 55, Title: "Club", Megagroup: true, Username: club, Photo: &tg.ChatPhotoEmpty{}}},
	})
}

func usernamePage(peer tg.PeerClass, from tg.PeerClass, users ...tg.UserClass) *tg.MessagesMessages {
	return &tg.MessagesMessages{
		Messages: []tg.MessageClass{&tg.Message{ID: 1, PeerID: peer, FromID: from, Date: int(syncStart.Unix()), Message: "hi"}},
		Users:    users,
	}
}

func currentUsernames(t *testing.T, st *store.Store, key string) []string {
	t.Helper()
	pid, _, err := st.ParticipantByIdentifierContext(t.Context(), telegram.SourceType, key)
	require.NoError(t, err)
	require.NotZero(t, pid)
	observations, err := st.ListParticipantObservationsContext(t.Context(), pid, true)
	require.NoError(t, err)
	var names []string
	var identity *string
	for _, o := range observations {
		if o.AddressKind == store.ContactAddressProviderIdentity {
			identity = o.ProviderUserID
		}
	}
	require.NotNil(t, identity)
	for _, o := range observations {
		if o.AddressKind == store.ContactAddressUsername {
			require.NotNil(t, o.ServiceSlug)
			assert.Equal(t, "telegram", *o.ServiceSlug)
			assert.Equal(t, identity, o.ProviderUserID)
			names = append(names, o.OriginalValue)
		}
	}
	return names
}

func chatUsername(t *testing.T, st *store.Store, sourceID int64, key string) (string, bool) {
	t.Helper()
	metadata, err := st.ConversationMetadataBatchContext(t.Context(), sourceID, []string{key})
	require.NoError(t, err)
	stored, ok := metadata[key]
	require.True(t, ok)
	if !stored.Valid {
		return "", false
	}
	var decoded map[string]any
	require.NoError(t, json.Unmarshal([]byte(stored.String), &decoded))
	username, ok := decoded["username"].(string)
	return username, ok
}

func TestSyncRecordsUsernamesAndRenames(t *testing.T) {
	st, sourceID := newSyncStore(t)
	mock := tgmock.New(t)
	expectUsernameDialogs(mock, &tg.User{ID: 11, FirstName: "Ada", Username: "ada_old"}, "club")
	expectHistory(t, mock, 0, usernamePage(&tg.PeerUser{UserID: 11}, nil, &tg.User{ID: 11, FirstName: "Ada", Username: "ada_old"}))
	expectHistory(t, mock, 1, &tg.MessagesMessages{})
	expectHistory(t, mock, 0, usernamePage(&tg.PeerChannel{ChannelID: 55}, &tg.PeerUser{UserID: 12},
		&tg.User{ID: 12, FirstName: "Bob", Usernames: []tg.Username{{Username: "bob_sold"}, {Username: "bob", Active: true}}}))
	expectHistory(t, mock, 1, &tg.MessagesMessages{})
	_, err := Sync(t.Context(), tg.NewClient(mock), st, sourceID, SyncOptions{})
	require.NoError(t, err)
	assert.Equal(t, []string{"ada_old"}, currentUsernames(t, st, "user11"))
	assert.Equal(t, []string{"bob"}, currentUsernames(t, st, "user12"))
	assert.Equal(t, []string{"me_user"}, currentUsernames(t, st, "user42"))
	username, ok := chatUsername(t, st, sourceID, "channel55")
	assert.True(t, ok)
	assert.Equal(t, "club", username)

	mock = tgmock.New(t)
	expectUsernameDialogs(mock, &tg.User{ID: 11, FirstName: "Ada", Username: "ada_new"}, "")
	_, err = Sync(t.Context(), tg.NewClient(mock), st, sourceID, SyncOptions{})
	require.NoError(t, err)
	assert.Equal(t, []string{"ada_new"}, currentUsernames(t, st, "user11"))
	assert.Equal(t, []string{"bob"}, currentUsernames(t, st, "user12"))
	_, ok = chatUsername(t, st, sourceID, "channel55")
	assert.False(t, ok)
	pid, _, err := st.ParticipantByIdentifierContext(t.Context(), telegram.SourceType, "user11")
	require.NoError(t, err)
	all, err := st.ListParticipantObservationsContext(t.Context(), pid, false)
	require.NoError(t, err)
	var history []string
	for _, o := range all {
		if o.AddressKind == store.ContactAddressUsername {
			history = append(history, o.OriginalValue)
		}
	}
	assert.ElementsMatch(t, []string{"ada_old", "ada_new"}, history)

	mock = tgmock.New(t)
	expectUsernameDialogs(mock, &tg.User{ID: 11, FirstName: "Ada", Min: true}, "")
	_, err = Sync(t.Context(), tg.NewClient(mock), st, sourceID, SyncOptions{})
	require.NoError(t, err)
	assert.Equal(t, []string{"ada_new"}, currentUsernames(t, st, "user11"))

	mock = tgmock.New(t)
	expectUsernameDialogs(mock, &tg.User{ID: 11, FirstName: "Ada"}, "")
	_, err = Sync(t.Context(), tg.NewClient(mock), st, sourceID, SyncOptions{})
	require.NoError(t, err)
	assert.Empty(t, currentUsernames(t, st, "user11"))
	assert.True(t, mock.AllWereMet())
}

func TestSyncKeepsPageUsernamesWhenFloodWaitStopsTheRun(t *testing.T) {
	st, sourceID := newSyncStore(t)
	mock := tgmock.New(t)
	expectUsernameDialogs(mock, &tg.User{ID: 11, FirstName: "Ada"}, "")
	expectHistory(t, mock, 0, usernamePage(&tg.PeerUser{UserID: 11}, &tg.PeerUser{UserID: 12},
		&tg.User{ID: 12, FirstName: "Bob", Username: "bob"}))
	mock.Expect().ThenRPCErr(tgerr.New(420, "FLOOD_WAIT_600"))

	summary, err := Sync(t.Context(), tg.NewClient(mock), st, sourceID, SyncOptions{})
	require.NoError(t, err)
	require.NotNil(t, summary.Paused)
	assert.Equal(t, []string{"bob"}, currentUsernames(t, st, "user12"))
}
