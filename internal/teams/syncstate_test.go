package teams

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSyncStateRoundTrip(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	s := NewSyncState()
	s.SetChatCursor("19:abc@thread.v2", "2026-01-01T00:00:00Z")
	s.SetChannelDelta("team1/chanA", "https://graph/delta?token=xyz")
	s.SetChannelReplyCursor("team1/chanA", "2025-01-02T00:00:00.123Z")

	blob, err := s.Marshal()
	require.NoError(err)

	got, err := LoadSyncState(blob)
	require.NoError(err)
	assert.Equal("2026-01-01T00:00:00Z", got.ChatCursor("19:abc@thread.v2"))
	assert.Equal("https://graph/delta?token=xyz", got.ChannelDelta("team1/chanA"))
	assert.Equal("2025-01-02T00:00:00.123Z", got.ChannelReplyCursor("team1/chanA"))
	assert.Empty(got.ChatCursor("unknown"))
}

func TestLoadSyncStateEmpty(t *testing.T) {
	got, err := LoadSyncState("")
	require.NoError(t, err)
	assert.Empty(t, got.ChatCursor("anything"))
	assert.Empty(t, got.ChannelDelta("anything"))
}

func TestLoadSyncStateInvalid(t *testing.T) {
	_, err := LoadSyncState("{not json")
	require.Error(t, err)
}

func TestLoadSyncStateBeforeChannelReplies(t *testing.T) {
	s, err := LoadSyncState(`{"channels":{"team/channel":"delta"}}`)
	require.NoError(t, err)
	assert.Empty(t, s.ChannelReplyCursor("team/channel"))
	s.SetChannelReplyCursor("team/channel", "2025-01-01T00:00:00Z")
	assert.Equal(t, "delta", s.ChannelDelta("team/channel"))
}
