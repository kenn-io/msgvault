package mailkind

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

func TestVocabulary(t *testing.T) {
	for _, word := range vocabulary {
		assert.Empty(t, strings.Trim(word, "abcdefghijklmnopqrstuvwxyz"), word)
		assert.False(t, hasSecretCue(word), word)
	}
}

func TestTokenize(t *testing.T) {
	for _, tc := range []struct{ input, want string }{
		{"Your order ships today", "[other] order ships today"},
		{"123 ...", ""},
		{"Alice 42 Bob order Eve", "[other] order [other]"},
		{"ＯＲＤＥＲ ships", "order ships"},
	} {
		got, _ := tokenize(tc.input, 1500)
		assert.Equal(t, tc.want, got)
	}
	got, matched := tokenize("private order", 7)
	assert.Equal(t, "[other]", got)
	assert.False(t, matched)
}

// Earlier bypass inputs retain useful words in either outbound field.
func TestEarlierBypassCases(t *testing.T) {
	for _, tc := range []struct {
		name, value, want string
		html              bool
	}{
		{"digits", "482913", "order ships today", false}, {"email", "alice@example.test", "order ships today [other]", false},
		{"link", "https://shop.example/path", "order ships today [other]", false}, {"HTML element", "<span>private</span>", "order ships today [other]", true},
		{"non-ASCII", "ご注文の商品", "order ships today [other]", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			for i, in := range []Input{
				{Subject: "order ships today " + tc.value},
				{Subject: "receipt", BodyText: "order ships today " + tc.value},
			} {
				if tc.html && i == 1 {
					in = Input{Subject: "receipt", BodyHTML: "<p>order ships today " + tc.value + "</p>"}
				}
				packet, ok := BuildPacket(in)
				require.True(t, ok)
				value := packet.Excerpt
				if in.BodyText == "" && in.BodyHTML == "" {
					value = packet.Subject
				}
				assert.Equal(t, tc.want, value)
			}
		})
	}
	for _, tc := range []struct {
		value string
		want  bool
	}{
		{"Your verification -- code: AB12CD", true}, {"Your code is ready", true},
		{"Keep your backup codes safe", true}, {"Your new API key is ready", true},
		{"Your card PIN was reset", true}, {"The access token expires soon", true},
		{"Votre code de vérification", true}, {"Your sign-in code follows", true},
		{"Your code is QXRTWM", true}, {"Steam Guard code: F7K2Q", true},
		{"Votre code « K7X3Q2P »", true}, {"confirmation code: QXR-TWM", true},
		{"Your code is X7K-2QP", true}, {"Your code is qxrtwm", true},
		{"Your code is Q X R T W M", true}, {"Your code: qxrt-wmpl-zkab", true},
		{"Your code is 48–29–13", true}, {"Your code: Q X R T W", true},
		{"Your code: QxRtWm", true}, {"code: K7XQ", true}, {"code — K7X3Q2P", true},
		{"Your temporary password is Xq7mPz2Lk9Wb", true}, {"API token ghp_aB1cD2eF", true},
		{"CVV 123", true}, {"Your recovery codes", true},
		{"Use promo code SAVE10", false},
		{"Enter your zip code", false}, {"Codex shipped your order", false},
	} {
		assert.Equal(t, tc.want, hasSecretCue(tc.value), tc.value)
	}
}

func TestTokenizeProperty(t *testing.T) {
	rapid.Check(t, func(t *rapid.T) {
		value := rapid.String().Draw(t, "text")
		out, _ := tokenize(value, 1500)
		for _, word := range strings.Fields(out) {
			assert.True(t, word == "[other]" || slices.Contains(vocabulary, word), "%q", word)
		}
	})
}
