package loops

import (
	"regexp"
	"strings"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector/preprocess"
)

const reactionEmoji = `[^\p{L}\p{N}\s\x00-\x7f]+`

var (
	textURL = regexp.MustCompile(`(?i)(?:https?://|www\.)\S+|(?:[a-z0-9-]+\.)+[a-z]{2,}(?::\d+)?(?:[/?#]\S*)?`)
	// English only: a request is a question mark, "can you", "let me know",
	// or "please" plus an action verb.
	request = regexp.MustCompile(`(?i)\?|\b(?:(?:can|could|would|will)\s+you|let\s+(?:me|us)\s+know|lmk|please\s+(?:(?:kindly|just)\s+)?(?:send|confirm|review|reply|advise|share|check|call))\b`)

	chatReaction    = regexp.MustCompile(`^(?:Liked|Loved|Disliked|Laughed at|Emphasized|Questioned|(?:Reacted )?` + reactionEmoji + ` to|Removed (?:a heart|a like|a dislike|a laugh|an exclamation|a question mark|a ` + reactionEmoji + `) from) (?:“(?:[^“”]|“[^“”]*”)+”|"(?:[^"]| "[^" ][^"]*")+")$`)
	acknowledgement = regexp.MustCompile(`(?i)^(?:(?:thanks|thank you|thx|ty|many thanks|got it|noted|received|ack|ok|okay|cheers|perfect|great|(?:👍|🙏|👌|👏|🙌)(?:🏻|🏼|🏽|🏾|🏿)?|✅|❤|💯)[\s!.,]*)+$`)
)

// ownText removes loop-specific quotations while preserving replies above and below them.
// A leading newline lets signature stripping recognize a delimiter at the start.
// Each run of Unicode whitespace becomes one space last, because quote and
// signature removal need line breaks and \s in Go regular expressions is ASCII only.
func ownText(body string) string {
	text, _ := preprocess.Preprocess("", "\n"+preprocess.StripReplyQuotes(body), 0, preprocess.Config{StripSignatures: true})
	return strings.Join(strings.Fields(text), " ")
}

// asks reports whether the sender's own text asks a question or makes a request.
func asks(text string) bool {
	return request.MatchString(stripURLTokens(text))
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
	text = strings.ReplaceAll(text, "\ufe0f", "")
	return utf8.RuneCountInString(text) <= 60 && acknowledgement.MatchString(text)
}

// classify reduces a message's body and stored-original facts to the evidence
// Detect reads.
func classify(body string, signals mime.AutomationSignals, attachment, unreadable, chat, whatsapp bool) store.LoopMessageEvidence {
	reaction := signals.ReactionPart || chat && chatReaction.MatchString(strings.Join(strings.Fields(body), " "))
	text := ownText(body)
	if whatsapp {
		// WhatsApp exports can prefix a deletion notice with a left-to-right mark.
		switch strings.TrimSuffix(strings.TrimPrefix(text, "\u200e"), ".") {
		case "You deleted this message", "This message was deleted":
			text = ""
		}
	}
	return store.LoopMessageEvidence{
		Empty:           text == "",
		Acknowledgement: reaction || isAcknowledgementOnly(text),
		Asks:            !reaction && asks(text),
		Automated:       signals.AutoSubmitted || signals.CalendarPart || signals.ReadReceipt || signals.ReplyToNoReply || signals.PrecedenceBulk || signals.ListID || signals.ListUnsubscribe,
		Attachment:      attachment, Unreadable: unreadable,
	}
}
