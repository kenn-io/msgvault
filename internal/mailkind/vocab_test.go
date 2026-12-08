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
	assert.True(t, slices.IsSorted(vocabulary))
	for _, word := range vocabulary {
		assert.NotEmpty(t, word)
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

func TestPacketBypassInputs(t *testing.T) {
	inputs := []string{
		"https://shop.example/r?t=AbCd\nPrivateTail", "AB12CD K7-XQ2", "alice @ example.test",
		"alice [at] example [dot] test", "alice&#64;example.test", "ＯＲＤＥＲ ＡＢ１２ＣＤ",
		"alice@\u200bexample.test", "Ref ١٢٣٤", "/account/reset/AbCdEf", "r?t=AbCdEf&ref=private",
		"192.168.10.20", "Ref 4\ufe0f\u20e38\ufe0f\u20e3", "https://x.example/r\nabcdef\nPrivateTail",
	}
	for _, input := range inputs {
		for _, in := range []Input{{Subject: "order " + input}, {Subject: "order", BodyText: input}} {
			packet, ok := BuildPacket(in)
			require.True(t, ok, input)
			for _, value := range []string{packet.Subject, packet.Excerpt} {
				for _, word := range strings.Fields(value) {
					assert.True(t, word == "[other]" || slices.Contains(vocabulary, word), "%q", word)
				}
			}
		}
	}
	for _, in := range []Input{{Subject: "private 123"}, {BodyText: "验证码 123"}, {Subject: "order", BodyHTML: "<p>co<b>de</b> 123</p>"}} {
		_, ok := BuildPacket(in)
		assert.False(t, ok)
	}
}

// Earlier bypass cases are checked in both outbound fields, including HTML.
func TestEarlierBypassCases(t *testing.T) {
	cases := []struct{ name, subject, body, html string }{
		{"cue split by punctuation", "", "Your verification -- code: AB12CD", ""},
		{"cue split by zero-width space", "", "Your verifi\u200bcation code is below", ""},
		{"cue in fullwidth letters", "", "Ｙｏｕｒ ｐａｓｓｗｏｒｄ was changed", ""},
		{"cue split across HTML blocks", "", "", "<div>Your sign-</div><div>in code follows</div>"},
		{"backup codes without a code", "", "Keep your backup codes somewhere safe", ""},
		{"API key", "", "Your new API key is ready", ""},
		{"PIN", "", "Your card PIN was reset", ""},
		{"access token", "", "The access token expires soon", ""},
		{"digits split by separators", "", "Call 555-123-4567 or (555) 123 4567, ref 12.34.56", ""},
		{"digits split by invisible characters", "", "Ref 12\u200b34 and 56\u00ad78 and 9\x0101\u20602", ""},
		{"non-ASCII decimal digits", "", "Ref \u0664\u0665\u0666\u0667 and ١٢٣٤", ""},
		{"IPv4 address", "", "Sign-ups from 192.168.10.20 today", ""},
		{"letter-digit token", "", "Order AB12CD shipped", ""},
		{"spaced email", "", "Write to alice @ example.test", ""},
		{"bracketed email", "", "Write to alice [at] example [dot] test", ""},
		{"spelled-out email", "", "Write to alice at example dot test", ""},
		{"email split by invisible characters", "", "Write to alice@\u200bexample.test", ""},
		{"email in leftover entities", "", "Write to alice&#64;example.test or bob&amp;#64;example.test", ""},
		{"path-only link", "", "Open /account/reset/AbCdEfGhIjKl now", ""},
		{"wrapped link", "", "Open https://shop.example/r?t=AbCd\nEfGh_1234 now", ""},
		{"raw-text HTML elements", "", "", "<p>Thanks</p><noscript>alice@example.test</noscript><xmp>Private xmp</xmp><noembed>Private</noembed><iframe>Private</iframe>"},
		{"harmless text", "", "Your order ships today", ""},
		{"letters-only code", "", "Your code is QXRTWM", ""},
		{"Steam Guard letters", "", "Your Steam Guard code: FKQRT", ""},
		{"Steam Guard mixed", "", "Steam Guard code: F7K2Q", ""},
		{"French verification code", "", "Votre code de vérification est « QXRTWM »", ""},
		{"French quoted mixed code", "", "Votre code « K7X3Q2P »", ""},
		{"French quoted letters code", "", "Votre code est « QXRTWM »", ""},
		{"confirmation code with hyphen", "", "confirmation code: QXR-TWM", ""},
		{"hyphen-split code", "", "Your code is X7K-2QP", ""},
		{"lowercase letters code", "", "Your code is qxrtwm", ""},
		{"spaced letters code", "", "Your code is Q X R T W M", ""},
		{"cue in subject, code in body", "Your code", "qxrtwm", ""},
		{"long hyphenated code", "", "Your code: qxrt-wmpl-zkab", ""},
		{"code that is not a secret", "", "Your code is ready", ""},
		{"en-dash digits after a cue", "", "Your code is 48\u201329\u201313", ""},
		{"spaced five-letter code", "", "Your code: Q X R T W", ""},
		{"mixed-case letters code", "", "Your code: QxRtWm", ""},
		{"short code after colon", "", "code: K7XQ", ""},
		{"em-dash gap", "", "code — K7X3Q2P", ""},
		{"bidi isolates around digits", "", "Your code is \u2068482 913\u2069", ""},
		{"bidi isolates around mixed code", "", "Your code is \u2068K7X3Q2P\u2069", ""},
		{"marks inside digits", "", "Your code is 48\u200e29\u200e13", ""},
		{"subject cue with code in body", "Your verification code", "K7X3Q2P", ""},
		{"temporary password", "", "Your temporary password is Xq7mPz2Lk9Wb", ""},
		{"API token", "", "API token ghp_aB1cD2eF3gH4iJ5kL6", ""},
		{"CVV", "", "CVV 123", ""},
		{"cue only in title", "Account update", "", "<title>Your recovery codes</title><p>qxrt-wmpl-zkab</p>"},
		{"cue only in quoted text", "", "Thanks for your order.\n> Your recovery codes: qxrt-wmpl", ""},
		{"comment in address", "", "Write to alice(comment)@example.test", ""},
		{"code without a cue", "", "Use Tr4#bQ9z today", ""},
		{"all-caps code", "", "Shipped by FKQRTX", ""},
		{"hyphen-split token", "", "Ref K7-XQ2 and X7K-2QP", ""},
		{"bidi isolates around a reference", "", "Ref \u2068482 913\u2069", ""},
		{"colon digits", "", "Ref 48:29:13", ""},
		{"pipe digits", "", "Ref 48|29|13", ""},
		{"underscore digits", "", "Ref 48_29_13", ""},
		{"comma digits", "", "Ref 4, 8, 2, 9", ""},
		{"superscript digits", "", "Ref ⁴⁸²⁹¹³", ""},
		{"keycap digits", "", "Ref 4\ufe0f\u20e38\ufe0f\u20e32\ufe0f\u20e39\ufe0f\u20e3", ""},
		{"fullwidth code", "", "Ref ＡＢ１２ＣＤ", ""},
		{"numeric entities", "", "Ref &#52;&#56;&#50;&#57;&#49;&#51;", ""},
		{"fullwidth at sign", "", "Write to alice＠example.test", ""},
		{"no-break space after at sign", "", "Write to alice@\u00a0example.test", ""},
		{"zero-width space before path", "", "Open login.example.test\u200b/reset?t=AbCdEf now", ""},
		{"letters-only wrapped tail", "", "Open https://x.test/reset?t=AbCdEf\nGhIjKlMn now", ""},
		{"link wrapped over three lines", "", "Open https://x.test/reset?t=AbCd\nEfGhIjKl\nMnOpQrSt now", ""},
		{"adjacent links before a wrapped tail", "", "Open https://shop.example/a https://shop.example/b?t=part\nprivate_tail now", ""},
		{"adjacent links before a letters-only tail", "", "Open https://shop.example/a\nhttps://shop.example/b?t=part\nPrivateTail now", ""},
		{"wrapped tail after a link on the line before", "", "Track https://shop.example/a\nhttps://shop.example/b?ref=AbCd\nEfGhIjKlMnOpQrSt", ""},
		{"wrapped tail after two links on one line", "", "Track https://shop.example/a https://shop.example/r?t=abc\nprivate_tail", ""},
		{"many wrapped tails", "", "Track https://shop.example/a" + strings.Repeat("\nabcdefgh", 1000) + " today", ""},
		{"query parameter without a leading slash", "", "Track r?t=AbCdEfGhIj", ""},
		{"query parameter after an ampersand", "", "Use x&ref=AbCd now", ""},
		{"short wrapped tail", "", "Track https://shop.example/r?t=AbCd\nEfGhIj", ""},
		{"en-dash digits", "", "Ref 48\u201329\u201313", ""},
		{"em-dash digits", "", "Ref 48\u201429\u201413", ""},
		{"single-segment path", "", "Open /aBcDeFgHiJkL now", ""},
		{"single-segment path in a link", "", "", `<p>Open <a href="/aBcDeFgHiJkL">/aBcDeFgHiJkL</a> now</p>`},
		{"single-segment path after a colon", "", "Link:/aBcDeF now", ""},
		{"link wrapped over four lines", "", "Open https://x.test/reset?t=AbCd\nEfGhIjKl\nMnOpQrSt\nUvWxYzAb now", ""},
		{"quote inside a link", "", "Open https://shop.example/r?ref=abc\"SecretPart now", ""},
		{"short path-only link", "", "Open /r/AbCdEfGhIj now", ""},
		{"one-segment link with a query", "", "Track /r?t=abcdef now", ""},
		{"query without a path", "", "Track ?t=abcdef now", ""},
		{"bracketed relative link", "", "Track (/r?t=abcdef) now", ""},
		{"plaintext element", "", "", "<p>Thanks</p><plaintext>alice@example.test"},
		{"noframes element", "", "", "<p>Thanks</p><noframes>Private</noframes>"},
		{"promo code", "", "Use promo code SAVE10 at checkout", ""},
		{"zip code", "", "Enter your zip code to see delivery times", ""},
		{"word starting with code", "", "Codex shipped your order", ""},
		{"social handle", "", "Follow @shop for updates", ""},
		{"lone at sign", "", "Price @ $5", ""},
		{"time after at", "", "Arriving at 10.30", ""},
		{"domain after at", "", "Look at example.test", ""},
		{"text in a script without case", "", "ご注文の商品を発送しました", ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, in := range []Input{
				{Subject: "order " + tc.subject + " " + tc.body, BodyHTML: tc.html},
				{Subject: "order " + tc.subject, BodyText: tc.body, BodyHTML: tc.html},
			} {
				packet, ok := BuildPacket(in)
				if !ok {
					continue
				}
				for _, value := range []string{packet.Subject, packet.Excerpt} {
					for _, word := range strings.Fields(value) {
						assert.True(t, word == "[other]" || slices.Contains(vocabulary, word), "%q", word)
					}
				}
			}
		})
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
