package loops

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAsks(t *testing.T) {
	for _, tt := range []struct {
		name string
		body string
		want bool
	}{
		{"question", "Can you send it?", true},
		{"forwarded question", "fyi\n---------- Forwarded message ----------\nCan you send it?", false},
		{"question above forward", "Can you send it?\n---------- Forwarded message ----------\nAll set.", true},
		{"request word in a link", "Notes at https://example.test/lmk", false},
		{"signature", "All set.\r\n-- \r\nQuestions?", false},
		{"question mark in a link", "See https://example.test/?q=one and www.example.test/?two", false},
		{"question after a link", "See https://example.test/proposal?", true},
		{"query string only", "See https://example.test/proposal?version=2", false},
		{"bare domain query", "See example.test/help?topic=1", false},
		{"bare domain port query", "See example.test:8443/report?version=2", false},
		{"scheme port query", "See https://example.test:8443/report?version=2", false},
		{"bare domain port query then question", "See example.test:8443/report?version=2 Ready?", true},
		{"question after a bare domain port", "Is it example.test:8443?", true},
		{"colon after a bare domain", "Notes at example.test: all set.", false},
		{"question after a colon", "See example.test: Ready?", true},
		{"link then question", "See https://example.test/?q=one\nCan you check?", true},
		{"empty", "", false},
		{"question above signature", "Can you send it?\n-- \nAlex Example", true},
		{"can you", "Can you send the contract", true},
		{"could you", "Could you look at this when free.", true},
		{"will you", "Will you be there", true},
		{"let me know", "Let me know when it ships.", true},
		{"lmk", "lmk", true},
		{"let us know", "Please let us know.", true},
		{"please send", "Please send the deck.", true},
		{"please kindly confirm", "Please kindly confirm receipt.", true},
		{"please alone", "Please enjoy the weekend.", false},
		{"statement", "See you Saturday!", false},
		{"question before a separate attribution", "On Monday, can you send the contract?\n\nAlex wrote:\n> The draft is ready.", true},
		{"quoted question below a name-only attribution", "Thanks.\n\nAlex wrote:\n> Can you send the contract?", false},
		{"unmarked question below a name-only attribution", "On Monday, I sent it.\n\nAlex wrote:\nCan you send it?", false},
		{"question after prose naming a writer", "Here is what Alex wrote:\nCan you send it?", true},
	} {
		t.Run(tt.name, func(t *testing.T) { assert.Equal(t, tt.want, asks(ownText(tt.body))) })
	}
}

func TestPhrasesAcceptAnyWhitespace(t *testing.T) {
	for _, tt := range []struct{ name, space string }{
		{"regular space", " "},
		{"CRLF", "\r\n"},
		{"vertical tab", "\v"},
		{"next line", "\u0085"},
		{"nonbreaking space", "\u00a0"},
		{"thin space", "\u2009"},
		{"line separator", "\u2028"},
		{"narrow nonbreaking space", "\u202f"},
		{"ideographic space", "\u3000"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, words := range []string{
				"Please confirm the booking.",
				"Please kindly confirm the booking.",
				"Could you look at this.",
				"Let me know when it ships.",
				"See https://example.test/booking Please confirm.",
			} {
				body := strings.ReplaceAll(words, " ", tt.space)
				assert.True(t, asks(ownText(body)), "%q", body)
			}
			assert.False(t, asks(ownText(strings.ReplaceAll("Please enjoy the weekend.", " ", tt.space))))
			assert.True(t, isAcknowledgementOnly(ownText(strings.ReplaceAll("Thank you", " ", tt.space))))
		})
	}
}

func TestAcknowledgementOnly(t *testing.T) {
	for _, tt := range []struct {
		body string
		want bool
	}{
		{"THANK YOU!", true},
		{"Thank you. Got it!", true},
		{"👍", true},
		{"👍🏽", true},
		{"🙏", true},
		{"Thanks 👍", true},
		{"Got it ✅", true},
		{"  OK\n  thanks! ", true},
		{"Thanks!\n-- \nAlex Example", true},
		{"Thanks! https://example.test/report.pdf", false},
		{"Thanks, sent!", false},
		{"Thanks, I sent it 👍", false},
		{"Will do", false},
		{"Thanks, I will send it tomorrow", false},
		{"Thanks?", false},
		{"", false},
		{strings.Repeat("thanks ", 10), false},
	} {
		t.Run(tt.body, func(t *testing.T) { assert.Equal(t, tt.want, isAcknowledgementOnly(ownText(tt.body))) })
	}
}

func FuzzAsksIgnoresQuotedSuffix(f *testing.F) {
	f.Add("Can you send it?", "Any news?")
	f.Add("All set", "Any news?")
	f.Fuzz(func(t *testing.T, body, quote string) {
		if len(body)+len(quote) > 4096 {
			t.Skip()
		}
		quoted := "> " + strings.ReplaceAll(strings.ReplaceAll(quote, "\r", "\n"), "\n", "\n> ")
		assert.Equal(t, asks(ownText(body)), asks(ownText(body+"\n"+quoted)))
	})
}
