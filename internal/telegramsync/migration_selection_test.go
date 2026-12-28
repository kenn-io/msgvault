package telegramsync

import (
	"testing"
	"time"

	"github.com/gotd/td/bin"
	"github.com/gotd/td/tg"
	"github.com/gotd/td/tgerr"
	"github.com/gotd/td/tgmock"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type migrationServer struct {
	dialogs         *tg.MessagesDialogs
	histories       map[string][]tg.MessageClass
	getChatsHandler func(ids []int64) (tg.MessagesChatsClass, error)
	getFullHandler  func(channelID int64) (*tg.MessagesChatFull, error)
	getChatsCalls   int
	getFullCalls    int
	historyPeers    []string
}

func (s *migrationServer) invoker(t *testing.T) tg.Invoker {
	t.Helper()
	return tgmock.Invoker(func(input bin.Encoder) (bin.Encoder, error) {
		switch req := input.(type) {
		case *tg.UsersGetUsersRequest:
			return &tg.UserClassVector{Elems: []tg.UserClass{&tg.User{ID: 42, Self: true, FirstName: "Me"}}}, nil
		case *tg.MessagesGetDialogsRequest:
			return s.dialogs, nil
		case *tg.MessagesGetChatsRequest:
			s.getChatsCalls++
			if s.getChatsHandler != nil {
				return s.getChatsHandler(req.ID)
			}
			return &tg.MessagesChats{}, nil
		case *tg.ChannelsGetFullChannelRequest:
			s.getFullCalls++
			ic, ok := req.Channel.(*tg.InputChannel)
			require.True(t, ok)
			if s.getFullHandler != nil {
				return s.getFullHandler(ic.ChannelID)
			}
			return &tg.MessagesChatFull{FullChat: &tg.ChannelFull{ID: ic.ChannelID, ChatPhoto: &tg.PhotoEmpty{}}}, nil
		case *tg.MessagesGetHistoryRequest:
			key := inputPeerKey(t, req.Peer)
			s.historyPeers = append(s.historyPeers, key)
			var out []tg.MessageClass
			for _, m := range s.histories[key] {
				if m.GetID() > req.MinID {
					out = append(out, m)
				}
			}
			return &tg.MessagesMessages{
				Messages: out,
				Users:    []tg.UserClass{&tg.User{ID: 11, FirstName: "Ada"}},
			}, nil
		default:
			t.Fatalf("unexpected Telegram RPC %T", input)
			return nil, nil
		}
	})
}

func inputPeerKey(t *testing.T, peer tg.InputPeerClass) string {
	t.Helper()
	switch p := peer.(type) {
	case *tg.InputPeerUser:
		return "user" + itoa64(p.UserID)
	case *tg.InputPeerChat:
		return chatKey(p.ChatID)
	case *tg.InputPeerChannel:
		return channelKey(p.ChannelID)
	default:
		t.Fatalf("unexpected peer %T", peer)
		return ""
	}
}

func itoa64(v int64) string {
	return chatKey(v)[len("chat"):]
}

func tgTextMsg(id int, peer tg.PeerClass, body string) *tg.Message {
	return &tg.Message{
		ID:      id,
		PeerID:  peer,
		FromID:  &tg.PeerUser{UserID: 11},
		Date:    int(syncStart.Add(time.Duration(id) * time.Minute).Unix()),
		Message: body,
	}
}

func TestExcludedTelegramGroupStaysExcludedAfterSupergroupMigration(t *testing.T) {
	t.Parallel()
	for _, mode := range []string{"get_chats_migrated_to", "get_full_channel", "dialogs_entity_migrated_to", "dialogs_service_action"} {
		t.Run(mode, func(t *testing.T) {
			t.Parallel()
			req, check := require.New(t), assert.New(t)
			st, sourceID := newSyncStore(t)

			srv := &migrationServer{
				dialogs: &tg.MessagesDialogs{
					Dialogs: []tg.DialogClass{
						&tg.Dialog{Peer: &tg.PeerUser{UserID: 11}, TopMessage: 1},
						&tg.Dialog{Peer: &tg.PeerChat{ChatID: 5}, TopMessage: 1},
					},
					Messages: []tg.MessageClass{
						tgTextMsg(1, &tg.PeerUser{UserID: 11}, "hi ada"),
						tgTextMsg(1, &tg.PeerChat{ChatID: 5}, "private group msg"),
					},
					Users: []tg.UserClass{&tg.User{ID: 11, FirstName: "Ada"}},
					Chats: []tg.ChatClass{&tg.Chat{ID: 5, Title: "Private Group", Photo: &tg.ChatPhotoEmpty{}}},
				},
				histories: map[string][]tg.MessageClass{
					"user11":    {tgTextMsg(1, &tg.PeerUser{UserID: 11}, "hi ada")},
					"chat5":     {tgTextMsg(1, &tg.PeerChat{ChatID: 5}, "private group msg")},
					"channel99": {tgTextMsg(2, &tg.PeerChannel{ChannelID: 99}, "migrated supergroup secret")},
				},
			}

			opts := SyncOptions{ExcludeChats: []string{"chat5"}}
			_, err := Sync(t.Context(), tg.NewClient(srv.invoker(t)), st, sourceID, opts)
			req.NoError(err)

			// chat5 upgrades to supergroup channel99.
			supergroupLast := tg.MessageClass(tgTextMsg(2, &tg.PeerChannel{ChannelID: 99}, "migrated supergroup secret"))
			chats := []tg.ChatClass{&tg.Channel{ID: 99, AccessHash: 777, Title: "Private Group", Megagroup: true, Photo: &tg.ChatPhotoEmpty{}}}
			switch mode {
			case "get_chats_migrated_to":
				srv.getChatsHandler = func(ids []int64) (tg.MessagesChatsClass, error) {
					check.Equal([]int64{5}, ids)
					migrated := &tg.Chat{ID: 5, Title: "Private Group", Deactivated: true, Photo: &tg.ChatPhotoEmpty{}}
					migrated.SetMigratedTo(&tg.InputChannel{ChannelID: 99, AccessHash: 777})
					return &tg.MessagesChats{Chats: []tg.ChatClass{migrated}}, nil
				}
			case "get_full_channel":
				srv.getChatsHandler = func([]int64) (tg.MessagesChatsClass, error) {
					return &tg.MessagesChats{}, nil
				}
				srv.getFullHandler = func(channelID int64) (*tg.MessagesChatFull, error) {
					check.Equal(int64(99), channelID)
					cf := &tg.ChannelFull{ID: 99, ChatPhoto: &tg.PhotoEmpty{}}
					cf.SetMigratedFromChatID(5)
					return &tg.MessagesChatFull{FullChat: cf}, nil
				}
			case "dialogs_entity_migrated_to":
				migrated := &tg.Chat{ID: 5, Title: "Private Group", Deactivated: true, Photo: &tg.ChatPhotoEmpty{}}
				migrated.SetMigratedTo(&tg.InputChannel{ChannelID: 99, AccessHash: 777})
				chats = append(chats, migrated)
			case "dialogs_service_action":
				supergroupLast = &tg.MessageService{
					ID:     2,
					PeerID: &tg.PeerChannel{ChannelID: 99},
					Action: &tg.MessageActionChannelMigrateFrom{Title: "Private Group", ChatID: 5},
				}
			}

			srv.dialogs = &tg.MessagesDialogs{
				Dialogs: []tg.DialogClass{
					&tg.Dialog{Peer: &tg.PeerUser{UserID: 11}, TopMessage: 2},
					&tg.Dialog{Peer: &tg.PeerChannel{ChannelID: 99}, TopMessage: 2},
				},
				Messages: []tg.MessageClass{
					tgTextMsg(2, &tg.PeerUser{UserID: 11}, "hi ada 2"),
					supergroupLast,
				},
				Users: []tg.UserClass{&tg.User{ID: 11, FirstName: "Ada"}},
				Chats: chats,
			}
			srv.histories["user11"] = append(srv.histories["user11"], tgTextMsg(2, &tg.PeerUser{UserID: 11}, "hi ada 2"))

			_, err = Sync(t.Context(), tg.NewClient(srv.invoker(t)), st, sourceID, opts)
			req.NoError(err)

			check.NotContains(srv.historyPeers, "chat5")
			check.NotContains(srv.historyPeers, "channel99", "supergroup migrated from excluded basic group must not be archived")
			count, err := st.CountMessagesForSourceContext(t.Context(), sourceID)
			req.NoError(err)
			check.Equal(int64(2), count)

			// Subsequent sync reuses persisted migration without extra lookup RPCs.
			beforeChats, beforeFull := srv.getChatsCalls, srv.getFullCalls
			_, err = Sync(t.Context(), tg.NewClient(srv.invoker(t)), st, sourceID, opts)
			req.NoError(err)
			check.Equal(beforeChats, srv.getChatsCalls)
			check.Equal(beforeFull, srv.getFullCalls)
		})
	}
}

func TestSelectedTelegramGroupKeepsSyncingAfterSupergroupMigration(t *testing.T) {
	t.Parallel()
	req, check := require.New(t), assert.New(t)
	st, sourceID := newSyncStore(t)

	srv := &migrationServer{
		dialogs: &tg.MessagesDialogs{
			Dialogs: []tg.DialogClass{
				&tg.Dialog{Peer: &tg.PeerUser{UserID: 11}, TopMessage: 1},
				&tg.Dialog{Peer: &tg.PeerChat{ChatID: 5}, TopMessage: 1},
			},
			Messages: []tg.MessageClass{
				tgTextMsg(1, &tg.PeerUser{UserID: 11}, "unselected dm"),
				tgTextMsg(1, &tg.PeerChat{ChatID: 5}, "before upgrade"),
			},
			Users: []tg.UserClass{&tg.User{ID: 11, FirstName: "Ada"}},
			Chats: []tg.ChatClass{&tg.Chat{ID: 5, Title: "Team Group", Photo: &tg.ChatPhotoEmpty{}}},
		},
		histories: map[string][]tg.MessageClass{
			"user11":    {tgTextMsg(1, &tg.PeerUser{UserID: 11}, "unselected dm")},
			"chat5":     {tgTextMsg(1, &tg.PeerChat{ChatID: 5}, "before upgrade")},
			"channel99": {tgTextMsg(2, &tg.PeerChannel{ChannelID: 99}, "after upgrade")},
		},
	}

	opts := SyncOptions{Chats: []string{"chat5"}}
	summary, err := Sync(t.Context(), tg.NewClient(srv.invoker(t)), st, sourceID, opts)
	req.NoError(err)
	check.Equal(int64(1), summary.MessagesAdded)

	// Migrate chat5 -> channel99.
	srv.dialogs = &tg.MessagesDialogs{
		Dialogs: []tg.DialogClass{
			&tg.Dialog{Peer: &tg.PeerUser{UserID: 11}, TopMessage: 2},
			&tg.Dialog{Peer: &tg.PeerChannel{ChannelID: 99}, TopMessage: 2},
		},
		Messages: []tg.MessageClass{
			tgTextMsg(2, &tg.PeerUser{UserID: 11}, "unselected dm 2"),
			tgTextMsg(2, &tg.PeerChannel{ChannelID: 99}, "after upgrade"),
		},
		Users: []tg.UserClass{&tg.User{ID: 11, FirstName: "Ada"}},
		Chats: []tg.ChatClass{&tg.Channel{ID: 99, AccessHash: 777, Title: "Team Group", Megagroup: true, Photo: &tg.ChatPhotoEmpty{}}},
	}
	srv.getChatsHandler = func(ids []int64) (tg.MessagesChatsClass, error) {
		migrated := &tg.Chat{ID: 5, Title: "Team Group", Deactivated: true, Photo: &tg.ChatPhotoEmpty{}}
		migrated.SetMigratedTo(&tg.InputChannel{ChannelID: 99, AccessHash: 777})
		return &tg.MessagesChats{Chats: []tg.ChatClass{migrated}}, nil
	}

	summary, err = Sync(t.Context(), tg.NewClient(srv.invoker(t)), st, sourceID, opts)
	req.NoError(err)
	check.Equal(int64(1), summary.MessagesAdded)
	check.NotContains(srv.historyPeers, "user11")
	check.Contains(srv.historyPeers, "channel99")

	count, err := st.CountMessagesForSourceContext(t.Context(), sourceID)
	req.NoError(err)
	check.Equal(int64(2), count)
}

func TestUnknownTelegramChatsFailBeforeArchiving(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		chats        []string
		excludeChats []string
		wantContains []string
	}{
		{
			name:         "typo in exclude_chats suggests close key",
			excludeChats: []string{"chnnel33"},
			wantContains: []string{"exclude_chats", `"chnnel33"`, `did you mean "channel33"?`},
		},
		{
			name:         "typo in chats",
			chats:        []string{"user999"},
			wantContains: []string{"chats", `"user999"`},
		},
		{
			name:         "unknown basic group key after invalid chat lookup",
			excludeChats: []string{"chat999"},
			wantContains: []string{"exclude_chats", `"chat999"`},
		},
		{
			name:         "multiple unknown entries across both lists",
			chats:        []string{"user999"},
			excludeChats: []string{"chnnel33", "chat999"},
			wantContains: []string{`"user999"`, `"chnnel33"`, `"chat999"`},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req, check := require.New(t), assert.New(t)
			st, sourceID := newSyncStore(t)
			srv := &migrationServer{
				dialogs: &tg.MessagesDialogs{
					Dialogs: []tg.DialogClass{
						&tg.Dialog{Peer: &tg.PeerUser{UserID: 11}, TopMessage: 1},
						&tg.Dialog{Peer: &tg.PeerChannel{ChannelID: 33}, TopMessage: 1},
					},
					Messages: []tg.MessageClass{
						tgTextMsg(1, &tg.PeerUser{UserID: 11}, "hi ada"),
						tgTextMsg(1, &tg.PeerChannel{ChannelID: 33}, "supergroup msg"),
					},
					Users: []tg.UserClass{&tg.User{ID: 11, FirstName: "Ada"}},
					Chats: []tg.ChatClass{&tg.Channel{ID: 33, AccessHash: 111, Title: "Team", Megagroup: true, Photo: &tg.ChatPhotoEmpty{}}},
				},
				histories: map[string][]tg.MessageClass{
					"user11":    {tgTextMsg(1, &tg.PeerUser{UserID: 11}, "hi ada")},
					"channel33": {tgTextMsg(1, &tg.PeerChannel{ChannelID: 33}, "supergroup msg")},
				},
				getChatsHandler: func([]int64) (tg.MessagesChatsClass, error) {
					return nil, tgerr.New(400, "CHAT_ID_INVALID")
				},
			}

			_, err := Sync(t.Context(), tg.NewClient(srv.invoker(t)), st, sourceID, SyncOptions{
				Chats:        tc.chats,
				ExcludeChats: tc.excludeChats,
			})
			req.Error(err)
			for _, want := range tc.wantContains {
				check.Contains(err.Error(), want)
			}
			check.Empty(srv.historyPeers, "no chat history may be fetched when selection has unknown chat keys")
			count, err := st.CountMessagesForSourceContext(t.Context(), sourceID)
			req.NoError(err)
			check.Zero(count)
		})
	}
}

// All accounts share the chat lists. A key of another account must neither stop
// this one nor leave its selection empty, which would mean every chat.
func TestTelegramChatOfAnotherAccountDoesNotStopSync(t *testing.T) {
	t.Parallel()
	for name, tc := range map[string]struct {
		chats []string
		want  int64
	}{
		"one chat is here":  {[]string{"user11", "user999"}, 1},
		"no chat is here":   {[]string{"user999"}, 0},
		"only an exclusion": {nil, 1},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			st, sourceID := newSyncStore(t)
			_, err := st.GetOrCreateSource(SourceType, "user43")
			require.NoError(t, err)
			srv := &migrationServer{
				dialogs: &tg.MessagesDialogs{
					Dialogs:  []tg.DialogClass{&tg.Dialog{Peer: &tg.PeerUser{UserID: 11}, TopMessage: 1}},
					Messages: []tg.MessageClass{tgTextMsg(1, &tg.PeerUser{UserID: 11}, "hi ada")},
					Users:    []tg.UserClass{&tg.User{ID: 11, FirstName: "Ada"}},
				},
				histories: map[string][]tg.MessageClass{"user11": {tgTextMsg(1, &tg.PeerUser{UserID: 11}, "hi ada")}},
			}

			_, err = Sync(t.Context(), tg.NewClient(srv.invoker(t)), st, sourceID, SyncOptions{
				Chats: tc.chats, ExcludeChats: []string{"channel998"},
			})

			require.NoError(t, err)
			count, err := st.CountMessagesForSourceContext(t.Context(), sourceID)
			require.NoError(t, err)
			assert.Equal(t, tc.want, count)
		})
	}
}

func TestLeftExcludedTelegramGroupWithoutMigrationDoesNotBreakSync(t *testing.T) {
	t.Parallel()
	req, check := require.New(t), assert.New(t)
	st, sourceID := newSyncStore(t)

	srv := &migrationServer{
		dialogs: &tg.MessagesDialogs{
			Dialogs: []tg.DialogClass{
				&tg.Dialog{Peer: &tg.PeerUser{UserID: 11}, TopMessage: 1},
				&tg.Dialog{Peer: &tg.PeerChat{ChatID: 5}, TopMessage: 1},
			},
			Messages: []tg.MessageClass{
				tgTextMsg(1, &tg.PeerUser{UserID: 11}, "hi 1"),
				tgTextMsg(1, &tg.PeerChat{ChatID: 5}, "excluded"),
			},
			Users: []tg.UserClass{&tg.User{ID: 11, FirstName: "Ada"}},
			Chats: []tg.ChatClass{&tg.Chat{ID: 5, Title: "Old Group", Photo: &tg.ChatPhotoEmpty{}}},
		},
		histories: map[string][]tg.MessageClass{
			"user11": {tgTextMsg(1, &tg.PeerUser{UserID: 11}, "hi 1")},
		},
	}

	opts := SyncOptions{ExcludeChats: []string{"chat5"}}
	_, err := Sync(t.Context(), tg.NewClient(srv.invoker(t)), st, sourceID, opts)
	req.NoError(err)

	// User leaves chat5 (no supergroup migration).
	srv.dialogs = &tg.MessagesDialogs{
		Dialogs:  []tg.DialogClass{&tg.Dialog{Peer: &tg.PeerUser{UserID: 11}, TopMessage: 2}},
		Messages: []tg.MessageClass{tgTextMsg(2, &tg.PeerUser{UserID: 11}, "hi 2")},
		Users:    []tg.UserClass{&tg.User{ID: 11, FirstName: "Ada"}},
	}
	srv.histories["user11"] = append(srv.histories["user11"], tgTextMsg(2, &tg.PeerUser{UserID: 11}, "hi 2"))
	srv.getChatsHandler = func([]int64) (tg.MessagesChatsClass, error) {
		return &tg.MessagesChats{Chats: []tg.ChatClass{&tg.Chat{ID: 5, Title: "Old Group", Left: true, Photo: &tg.ChatPhotoEmpty{}}}}, nil
	}

	_, err = Sync(t.Context(), tg.NewClient(srv.invoker(t)), st, sourceID, opts)
	req.NoError(err)
	count, err := st.CountMessagesForSourceContext(t.Context(), sourceID)
	req.NoError(err)
	check.Equal(int64(2), count)
}
