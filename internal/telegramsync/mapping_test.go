package telegramsync

import (
	"testing"

	"github.com/gotd/td/tg"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
