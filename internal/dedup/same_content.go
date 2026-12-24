package dedup

import (
	"cmp"
	"context"
	"fmt"
	"strings"
	"time"
	"unicode"

	msgmime "go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
)

// messageContent is what copies of one email have in common, however they were
// transported and stored.
type messageContent struct {
	sentAt      time.Time
	text, html  string // the words, separated and enclosed by spaces
	attachments map[string]bool
}

// splitByContent divides messages with the same Message-ID into the copies of
// each email. The sender chooses the ID, and some scanners use one ID for
// every message, so different emails can share it.
func (e *Engine) splitByContent(ctx context.Context, messages []DuplicateMessage) ([][]DuplicateMessage, error) {
	contents := make(map[int64]messageContent)
	content := func(message DuplicateMessage) (messageContent, error) {
		if known, ok := contents[message.ID]; ok {
			return known, nil
		}
		var stored store.DuplicateContent
		for _, other := range messages {
			// The archive can lack parsed parts of a message. A message with the
			// same raw content shows what they are.
			if other.ID != message.ID && (message.normalizedHash == "" || other.normalizedHash != message.normalizedHash) {
				continue
			}
			parsed, err := e.store.DuplicateContentContext(ctx, other.ID)
			if err != nil {
				return messageContent{}, fmt.Errorf("load duplicate content: %w", err)
			}
			stored.Text, stored.HTML = cmp.Or(stored.Text, parsed.Text), cmp.Or(stored.HTML, parsed.HTML)
			stored.Attachments = append(stored.Attachments, parsed.Attachments...)
		}
		contents[message.ID] = newMessageContent(message.SentAt, stored)
		return contents[message.ID], nil
	}
	var emails [][]DuplicateMessage
next:
	for _, message := range messages {
		for i, copies := range emails {
			// An incomplete copy fits every email, so compare with all copies.
			fits := true
			for _, other := range copies {
				if message.normalizedHash != "" && message.normalizedHash == other.normalizedHash {
					continue
				}
				left, err := content(other)
				if err != nil {
					return nil, err
				}
				right, err := content(message)
				if err != nil {
					return nil, err
				}
				if differentEmails(left, right) {
					fits = false
					break
				}
			}
			if fits {
				emails[i] = append(copies, message)
				continue next
			}
		}
		emails = append(emails, []DuplicateMessage{message})
	}
	return emails, nil
}

func newMessageContent(sentAt time.Time, stored store.DuplicateContent) messageContent {
	if msgmime.IsRecoveryPlaceholder(stored.Text) {
		stored.Text = "" // an error message for an email that could not be read
	}
	content := messageContent{sentAt: sentAt, text: words(stored.Text), attachments: make(map[string]bool)}
	if stored.HTML != "" {
		content.html = words(msgmime.StripHTML(stored.HTML))
	}
	for _, attachment := range stored.Attachments {
		// Sources store text files with different line endings.
		if attachment.ContentHash != "" && !strings.HasPrefix(strings.ToLower(attachment.MimeType), "text/") {
			content.attachments[attachment.ContentHash] = true
		}
	}
	return content
}

// words reduces a text to its words, because sources differ in line breaks,
// quoting and punctuation. It returns "" for a text without words.
func words(text string) string {
	fields := strings.FieldsFunc(text, func(r rune) bool { return !unicode.IsLetter(r) && !unicode.IsDigit(r) })
	if len(fields) == 0 {
		return ""
	}
	return " " + strings.Join(fields, " ") + " "
}

// differentEmails reports whether the contents contradict each other. A copy can
// miss its text or attachments, and a mailing list or a mail filter can add
// text, so a copy may have more than another one but nothing instead of it.
func differentEmails(left, right messageContent) bool {
	if !contains(left.attachments, right.attachments) && !contains(right.attachments, left.attachments) {
		return true
	}
	type pair struct{ left, right string }
	var pairs []pair
	for _, p := range []pair{{left.text, right.text}, {left.html, right.html}} {
		if p.left != "" && p.right != "" {
			pairs = append(pairs, p)
		}
	}
	if len(pairs) == 0 {
		// One copy has only text and the other only HTML.
		p := pair{left.text + left.html, right.text + right.html}
		if p.left == "" || p.right == "" {
			return false
		}
		pairs = append(pairs, p)
	}
	// Every copy of an email has the same date, so another date needs equal text.
	otherDate := !left.sentAt.IsZero() && !right.sentAt.IsZero() &&
		!left.sentAt.Truncate(time.Second).Equal(right.sentAt.Truncate(time.Second))
	for _, p := range pairs {
		if p.left == p.right {
			continue
		}
		if otherDate || !strings.Contains(p.left, p.right) && !strings.Contains(p.right, p.left) {
			return true
		}
	}
	return false
}

// contains reports whether all has every item of some.
func contains(all, some map[string]bool) bool {
	for item := range some {
		if !all[item] {
			return false
		}
	}
	return true
}
