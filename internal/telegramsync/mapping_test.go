package telegramsync

import (
	"testing"

	"github.com/gotd/td/tg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/telegram"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestMapMessageUnnamedForward(t *testing.T) {
	for _, tt := range []struct {
		name string
		from tg.PeerClass
		want string
	}{
		{"unresolved channel", &tg.PeerChannel{ChannelID: 42}, "channel42"},
		{"no source", nil, "Unknown"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			msg := &tg.Message{ID: 1, PeerID: &tg.PeerUser{UserID: 2}}
			msg.SetFwdFrom(tg.MessageFwdHeader{Date: 1, FromID: tt.from})
			m, err := mapMessage(msg, Dialog{}, "user1", "", names{})
			require.NoError(t, err)
			assert.Equal(t, tt.want, m.ForwardedFrom)
		})
	}
}

func TestMapMessageImportedHistory(t *testing.T) {
	msg := &tg.Message{ID: 1, PeerID: &tg.PeerUser{UserID: 2}}
	msg.SetFwdFrom(tg.MessageFwdHeader{Date: 1, Imported: true, FromName: "Ann"})
	m, err := mapMessage(msg, Dialog{}, "user1", "", names{})
	require.NoError(t, err)
	assert.Empty(t, m.ForwardedFrom)
}

func TestMapMessageRichMessageText(t *testing.T) {
	msg := &tg.Message{ID: 10, Date: 1700000100, PeerID: &tg.PeerUser{UserID: 2}}
	msg.SetRichMessage(tg.RichMessage{
		Blocks: []tg.PageBlockClass{
			&tg.PageBlockHeader{Text: &tg.TextPlain{Text: "Booking Update"}},
			&tg.PageBlockParagraph{Text: &tg.TextConcat{Texts: []tg.RichTextClass{
				&tg.TextBold{Text: &tg.TextPlain{Text: "Your booking is confirmed"}},
				&tg.TextPlain{Text: " — "},
				&tg.TextURL{Text: &tg.TextPlain{Text: "View itinerary"}, URL: "https://example.org/trip"},
			}}},
			&tg.PageBlockList{Items: []tg.PageListItemClass{
				&tg.PageListItemText{Text: &tg.TextPlain{Text: "Flight 402"}},
				&tg.PageListItemText{Text: &tg.TextPlain{Text: "Seat 12A"}},
			}},
			&tg.PageBlockButtonRow{Buttons: []tg.PageButton{
				{Text: &tg.TextPlain{Text: "Manage booking"}, Type: &tg.InlineButtonTypeURL{URL: "https://example.org/manage"}},
			}},
		},
	})
	m, err := mapMessage(msg, Dialog{Key: "user2", Title: "TravelBot"}, "user1", "Owner", names{})
	require.NoError(t, err)
	assert.Contains(t, m.Text, "Booking Update")
	assert.Contains(t, m.Text, "Your booking is confirmed — View itinerary (https://example.org/trip)")
	assert.Contains(t, m.Text, "- Flight 402\n- Seat 12A")
	assert.Contains(t, m.Text, "Manage booking (https://example.org/manage)")
}

func TestAnonymousAdminAndOwnChannelPostsMarkedOutgoing(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSourceContext(t.Context(), telegram.SourceType, "user1")
	require.NoError(err)
	writer, err := telegram.NewWriter(t.Context(), st, src.ID, "user1", "Owner")
	require.NoError(err)

	groupPeer := &tg.PeerChannel{ChannelID: 99}
	n := names{channels: map[int64]string{99: "Ops Group"}}

	// Anonymous admin post: Out=true, FromID=group peer (not user1).
	anonPost := &tg.Message{
		ID:      1,
		Date:    1700000100,
		Out:     true,
		PeerID:  groupPeer,
		FromID:  groupPeer,
		Message: "Handled — deploying fix now.",
	}
	// Regular incoming message from another member.
	incoming := &tg.Message{
		ID:      2,
		Date:    1700000200,
		Out:     false,
		PeerID:  groupPeer,
		FromID:  &tg.PeerUser{UserID: 55},
		Message: "Thanks!",
	}
	m1, err := mapMessage(anonPost, Dialog{Key: "channel99", Title: "Ops Group"}, "user1", "Owner", n)
	require.NoError(err)
	m2, err := mapMessage(incoming, Dialog{Key: "channel99", Title: "Ops Group"}, "user1", "Owner", n)
	require.NoError(err)
	assert.True(m1.Out)
	assert.False(m2.Out)

	chat := &telegram.Chat{
		ID:       99,
		Type:     "private_supergroup",
		Name:     "Ops Group",
		Messages: []telegram.Message{m1, m2},
	}
	res, err := writer.WriteChat(t.Context(), chat, 0)
	require.NoError(err)
	require.EqualValues(2, res.Added)
	require.NoError(writer.Finish(t.Context()))

	var outFromMe, inFromMe bool
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT is_from_me FROM messages WHERE source_message_id = 'channel99:1'`).Scan(&outFromMe))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT is_from_me FROM messages WHERE source_message_id = 'channel99:2'`).Scan(&inFromMe))
	assert.True(outFromMe, "anonymous admin post with Telegram out=true must be stored as outgoing")
	assert.False(inFromMe)
}
