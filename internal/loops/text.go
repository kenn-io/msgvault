package loops

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector/preprocess"
)

var (
	textURL = regexp.MustCompile(`(?i)(?:https?://|www\.)\S+|(?:[a-z0-9-]+\.)+[a-z]{2,}(?::\d+)?(?:[/?#]\S*)?`)
	// English only: a request is a question mark, "can you", "let me know",
	// or "please" plus an action verb.
	request = regexp.MustCompile(`(?i)\?|\b(?:(?:can|could|would|will)\s+you|let\s+(?:me|us)\s+know|lmk|please\s+(?:(?:kindly|just)\s+)?(?:send|confirm|review|reply|advise|share|check|call))\b`)

	acknowledgement = regexp.MustCompile(`(?i)^(?:(?:thanks|thank you|thx|ty|many thanks|got it|noted|received|ack|ok|okay|cheers|perfect|great|(?:👍|🙏|👌|👏|🙌)(?:🏻|🏼|🏽|🏾|🏿)?|✅|❤|💯)[\s!.,]*)+$`)
)

// ownText removes loop-specific quotations while preserving replies above and below them.
// A leading newline lets signature stripping recognize a delimiter at the start.
func ownText(body string) string {
	text, _ := preprocess.Preprocess("", "\n"+preprocess.StripReplyQuotes(body), 0, preprocess.Config{StripSignatures: true})
	return text
}

// asks reports whether the sender's own text asks a question or makes a request.
func asks(text string) bool {
	return request.MatchString(stripURLTokens(collapseWhitespace(text)))
}

// collapseWhitespace turns each run of Unicode whitespace into one space,
// because \s and \S in Go regular expressions recognize only ASCII whitespace.
func collapseWhitespace(text string) string {
	return strings.Join(strings.Fields(text), " ")
}

// stripURLTokens drops a URL's own characters but keeps trailing punctuation,
// so "?" inside a link is not a question.
func stripURLTokens(text string) string {
	return textURL.ReplaceAllStringFunc(text, func(raw string) string {
		trimmed := strings.TrimRight(raw, "!?.,;:)]}\"'")
		return raw[len(trimmed):]
	})
}

func isAcknowledgementOnly(text string) bool {
	text = strings.ReplaceAll(collapseWhitespace(text), "\ufe0f", "")
	return utf8.RuneCountInString(text) <= 60 && acknowledgement.MatchString(text)
}

// classify reduces a message's body and stored-original facts to the evidence
// Detect reads.
func classify(body string, signals mime.AutomationSignals, attachment, unreadable bool) store.LoopMessageEvidence {
	text := ownText(body)
	return store.LoopMessageEvidence{
		Empty: strings.TrimSpace(text) == "", Acknowledgement: isAcknowledgementOnly(text), Asks: asks(text),
		Automated:  signals.AutoSubmitted || signals.CalendarPart || signals.ReplyToNoReply || signals.PrecedenceBulk || signals.ListID || signals.ListUnsubscribe,
		Attachment: attachment, Unreadable: unreadable,
	}
}
