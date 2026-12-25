package preprocess

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestStripReplyQuotes(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"wrapped attribution with reply below", "Thanks!\n\nOn Monday,\nAlex Example wrote:\n  > Can you send it?\n\nThe report is attached.", "Thanks!\n\n\nThe report is attached."},
		{"indented quotation", "Received.\n  > Can you send it?", "Received."},
		{"unmarked quoted tail", "Thanks!\n\n On Monday, Alex wrote:\nCan you send it?", "Thanks!"},
		{"three-line attribution only", "On Monday, October 12, 2026,\nat 9:00 AM,\nMe <test@example.com> wrote:\n> Can you approve the contract?\n", ""},
		{"approval below wrapped attribution with blank line", "On Monday, October 12, 2026 at 9:00 AM,\nAlex <alex@example.test> wrote:\n\n> Can you approve the contract?\n\nApproved, go ahead.", "Approved, go ahead."},
		{"bottom-posted answer after an indented quote", "On Monday, Me wrote:\n\n  > Can you send the contract?\n\nI sent it.", "I sent it."},
		{"quoted question", "All set.\n> Can you send it?", "All set."},
		{"authored request before an attributed quote", "On Monday, can you send the contract?\nOn Sunday, Alex wrote:\n> Earlier message", "On Monday, can you send the contract?"},
		{"authored request before a blank line and a name-only attribution", "On Monday, can you send the contract?\n\nAlex wrote:\n> The draft is ready.", "On Monday, can you send the contract?"},
		{"unmarked quote below a name-only attribution", "On Monday, I sent it.\n\nAlex wrote:\nCan you send it?", "On Monday, I sent it."},
		{"name and address attribution with reply below", "Alex Smith <alex@example.org> wrote:\n> Can you send it?\n\nSent.", "Sent."},
		{"prose naming a writer before a colon", "Note that Alex wrote:\nCan you send it?", "Note that Alex wrote:\nCan you send it?"},
		{"name attribution followed by text on the same line", "Alex wrote: can you review this?", "Alex wrote: can you review this?"},
		{"wrapped attribution after a request with no blank line", "On Monday, October 12, 2026 at 9:00 AM\nAlex wrote:\n> Can you send the contract?", ""},
		{"wrapped attribution", "All set.\nOn Monday, October 12, 2026 at 9:00 AM\nAlex <alex@example.test> wrote:\nCan you send it?", "All set."},
		{"quoted reply", "All set.\n\nOn Monday, Alex wrote:\n> Can you send it?\n> Thanks", "All set."},
		{"original message", "Done.\n\n-----Original Message-----\nFrom: Alex\nCan you send it?", "Done."},
		{"bold Outlook header pair", "Got it, thanks!\n\n*From:* Alex Example\n*Sent:* Monday, October 12\n*To:* Me\nCan you send it?", "Got it, thanks!"},
		{"outlook header pair", "Done.\n\nFrom: Alex Example\nSent: Monday, October 12\nTo: Me\nCan you send it?", "Done."},
		{"forwarded", "FYI\n---------- Forwarded message ---------\nFrom: Sam\nCan you send it?", "FYI"},
		{"forwarded body without an authored request", "FYI\n\nBegin forwarded message:\nFrom: Sam <sam@example.test>\nDate: Monday, October 19, 2026\n\nCan you send it?", "FYI"},
		{"from line alone", "From: the office\nCan you send it?", "From: the office\nCan you send it?"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := strings.TrimSpace(StripReplyQuotes(tc.body))
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestMaskReplyQuotes(t *testing.T) {
	for _, tc := range []struct{ name, body, want string }{
		{"bold Outlook headers", "Hi\r\n*From:* A\r\n*Sent:* B\r\nq", "Hi\r\n         \r\n         \r\n "},
		{"authored text", "Hello\nWorld", "Hello\nWorld"},
		{"quoted line", "Hi\n> q\nOK", "Hi\n   \nOK"},
		{"multibyte line with CRLF", "Hi\r\n> reçu\r\nOK", "Hi\r\n       \r\nOK"},
		{"answer below quote block", "On Monday, A wrote:\n> q\nOK", "                   \n   \nOK"},
		{"unmarked tail", "On Monday, A wrote:\nq\nOK", "                   \n \n  "},
		{"separated Outlook headers", "hello\nFrom: a\nOn Monday, A wrote:\n> q\nSent: b", "hello\nFrom: a\n                   \n   \nSent: b"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, MaskReplyQuotes(tc.body))
		})
	}
}

func TestMaskDraftReplyQuotes(t *testing.T) {
	for _, tc := range []struct{ body, present, absent string }{
		{"On Monday I wrote:\nFIRST_NAME", "FIRST_NAME", ""},
		{"Thanks\nOn Monday someone wrote:\n> Hello FIRST_NAME\n", "Thanks", "FIRST_NAME"},
		{"On Monday someone wrote:\n> Hello FIRST_NAME\n\nThanks LAST_NAME", "Thanks LAST_NAME", "FIRST_NAME"},
		{"Thanks\n*From:* Alex\n*Sent:* Monday\nFIRST_NAME", "Thanks", "FIRST_NAME"},
		{"Thanks\n--- Forwarded message ---\nFIRST_NAME", "Thanks", "FIRST_NAME"},
	} {
		got := MaskDraftReplyQuotes(tc.body)
		assert.Contains(t, got, tc.present)
		if tc.absent != "" {
			assert.NotContains(t, got, tc.absent)
		}
	}
}
