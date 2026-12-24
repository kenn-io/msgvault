package wire

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestParticipantDecodeKeepsIsAdminAndCapturesRawUser pins the promotion
// hazard: Participant embeds User, so a User.UnmarshalJSON is promoted to
// Participant and would decode only the User fields, silently dropping
// isAdmin. Participant must declare its own decoder.
func TestParticipantDecodeKeepsIsAdminAndCapturesRawUser(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	payload := "{\n  \"providerID\": \"alice-uuid\", \"isAdmin\": true,\n" +
		"  \"id\": \"@signal_alice-uuid:beeper.local\", \"fullName\": \"Alice Example\",\n" +
		"  \"username\": \"@Alice\", \"phoneNumber\": \"+12025550123\",\n" +
		"  \"email\": \"Alice@Example.com\", \"isSelf\": false\n}"

	var participant Participant
	require.NoError(json.Unmarshal([]byte(payload), &participant), "decode participant")
	assert.True(participant.IsAdmin, "isAdmin must survive the embedded User decoder")
	assert.Equal("@signal_alice-uuid:beeper.local", participant.ID)
	assert.Equal("+12025550123", participant.PhoneNumber)
	assert.Equal(payload, string(participant.Raw),
		"Raw must preserve the exact source bytes, including key order and whitespace")
}

func TestUserDecodeCapturesRawAndAccountUserStillDecodes(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	var account Account
	require.NoError(json.Unmarshal([]byte(
		`{"accountID":"signal","network":"Signal",`+
			`"user":{"id":"@me:beeper.local","isSelf":true,"providerID":"me-uuid"}}`,
	), &account), "decode account")
	assert.Equal("signal", account.AccountID)
	assert.Equal("@me:beeper.local", account.User.ID)
	assert.True(account.User.IsSelf)
	assert.Contains(string(account.User.Raw), `"providerID":"me-uuid"`)
}

func TestMediaTypeOf(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	cases := []struct {
		name string
		att  Attachment
		want string
	}{
		{"image", Attachment{Type: AttachmentTypeImage}, "image"},
		{"video", Attachment{Type: "video"}, "video"},
		{"audio", Attachment{Type: "audio"}, "audio"},
		{"unknown type", Attachment{Type: "something"}, "document"},
		// Flags outrank the base type: a sticker served as img is a sticker.
		{"sticker wins over img", Attachment{Type: AttachmentTypeImage, IsSticker: true}, "sticker"},
		{"gif wins over video", Attachment{Type: "video", IsGif: true}, "gif"},
		{"voice note wins over audio", Attachment{Type: "audio", IsVoiceNote: true}, "voice_note"},
	}
	for _, tc := range cases {
		assert.Equal(tc.want, MediaTypeOf(&tc.att), tc.name)
	}

	assert.Equal("mxc://x/1", AssetRef(&Attachment{ID: "mxc://x/1", SrcURL: "http://y"}))
	assert.Equal("http://y", AssetRef(&Attachment{SrcURL: "http://y"}), "srcURL is the fallback when the asset ID is empty")
	assert.Empty(AssetRef(&Attachment{}))
}
