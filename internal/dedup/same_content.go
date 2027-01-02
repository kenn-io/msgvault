package dedup

import (
	"cmp"
	"context"
	"fmt"
	"slices"
	"strconv"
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

// contentReader loads what the messages of one Message-ID contain. It reads each
// message, and each original email that several of them share, once.
type contentReader struct {
	store  *store.Store
	raw    map[string]store.DuplicateContent // by normalized hash
	stored map[int64]store.DuplicateContent
	shared map[string]messageContent // by normalized hash, or by message ID without one
}

func newContentReader(st *store.Store) *contentReader {
	return &contentReader{
		store: st, raw: make(map[string]store.DuplicateContent),
		stored: make(map[int64]store.DuplicateContent), shared: make(map[string]messageContent),
	}
}

// own returns what the archive has for this message alone. The original email
// comes first, because parts of it can be missing from the parsed data.
func (r *contentReader) own(ctx context.Context, message DuplicateMessage) (store.DuplicateContent, error) {
	stored, ok := r.stored[message.ID]
	if !ok {
		var err error
		if stored, err = r.store.DuplicateContentContext(ctx, message.ID); err != nil {
			return stored, fmt.Errorf("load duplicate content: %w", err)
		}
		r.stored[message.ID] = stored
	}
	if message.normalizedHash == "" {
		return stored, nil
	}
	original, ok := r.raw[message.normalizedHash]
	if !ok {
		raw, err := r.store.GetMessageRawContext(ctx, message.ID)
		if err != nil {
			return original, fmt.Errorf("load original of duplicate %d: %w", message.ID, err)
		}
		original, _ = originalContent(raw)
		r.raw[message.normalizedHash] = original
	}
	return combine(original, stored), nil
}

// originalContent parses an original email. The date is zero if it has none.
func originalContent(raw []byte) (store.DuplicateContent, time.Time) {
	var content store.DuplicateContent
	parsed, _ := msgmime.ParseWithRecovery(raw, "")
	if parsed == nil {
		return content, time.Time{}
	}
	content.Text, content.HTML = parsed.BodyText, parsed.BodyHTML
	for _, attachment := range parsed.Attachments {
		if attachment.Size > 0 {
			content.Attachments = append(content.Attachments,
				store.DuplicateAttachment{ContentHash: attachment.ContentHash, MimeType: attachment.ContentType})
		}
	}
	return content, parsed.Date
}

// DifferentOriginals reports whether two original emails with the same
// Message-ID are different emails instead of copies of one. It is the rule that
// the engine applies to archived messages.
func DifferentOriginals(left, right []byte) bool {
	leftContent, leftDate := originalContent(left)
	rightContent, rightDate := originalContent(right)
	return differentEmails(newMessageContent(leftDate, leftContent), newMessageContent(rightDate, rightContent))
}

// withCopies also uses what the archive has for the other messages that have the
// same original.
func (r *contentReader) withCopies(ctx context.Context, message DuplicateMessage, all []DuplicateMessage) (messageContent, error) {
	key := cmp.Or(message.normalizedHash, strconv.FormatInt(message.ID, 10))
	content, ok := r.shared[key]
	if !ok {
		known, err := r.own(ctx, message)
		if err != nil {
			return content, err
		}
		for _, other := range all {
			if other.ID == message.ID || !hasEquivalentContent(message, other) {
				continue
			}
			copied, err := r.own(ctx, other)
			if err != nil {
				return content, err
			}
			known = combine(known, copied)
		}
		content = newMessageContent(time.Time{}, known)
		r.shared[key] = content
	}
	content.sentAt = message.SentAt
	return content, nil
}

func combine(first, second store.DuplicateContent) store.DuplicateContent {
	for _, content := range []*store.DuplicateContent{&first, &second} {
		if msgmime.IsRecoveryPlaceholder(content.Text) {
			content.Text = "" // an error message for an email that could not be read
		}
	}
	return store.DuplicateContent{
		Text: cmp.Or(first.Text, second.Text), HTML: cmp.Or(first.HTML, second.HTML),
		Attachments: slices.Concat(first.Attachments, second.Attachments),
	}
}

// splitByContent divides messages with the same Message-ID into the copies of
// each email. The sender chooses the ID, and some scanners use one ID for
// every message, so different emails can share it.
func splitByContent(ctx context.Context, reader *contentReader, messages []DuplicateMessage) ([][]DuplicateMessage, error) {
	var emails [][]DuplicateMessage
next:
	for _, message := range messages {
		for i, copies := range emails {
			// An incomplete copy fits every email, so compare with all copies.
			fits := true
			for _, other := range copies {
				if hasEquivalentContent(message, other) {
					continue
				}
				left, err := reader.withCopies(ctx, other, messages)
				if err != nil {
					return nil, err
				}
				right, err := reader.withCopies(ctx, message, messages)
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

// sameContent groups the messages that the archive has with equal content. It
// is for a Message-ID that different emails use. There, a hidden copy must not
// be the only one that shows how two emails differ, or a later run would take
// them for copies. An equal copy leaves all of that with the survivor.
func sameContent(ctx context.Context, reader *contentReader, messages []DuplicateMessage) ([][]DuplicateMessage, error) {
	var groups [][]DuplicateMessage
	index := make(map[string]int)
	for _, message := range messages {
		own, err := reader.own(ctx, message)
		if err != nil {
			return nil, err
		}
		content := newMessageContent(message.SentAt, own)
		files := make([]string, 0, len(own.Attachments))
		for _, attachment := range own.Attachments {
			// A file can be stored as text in one copy and not in another, and
			// only one that is not text tells emails apart.
			files = append(files, fmt.Sprintf("%s %t", attachment.ContentHash, content.attachments[attachment.ContentHash]))
		}
		slices.Sort(files)
		key := fmt.Sprintf("%d\x00%s\x00%s\x00%s",
			message.SentAt.Unix(), content.text, content.html, strings.Join(slices.Compact(files), " "))
		i, ok := index[key]
		if !ok {
			i = len(groups)
			index[key] = i
			groups = append(groups, nil)
		}
		groups[i] = append(groups[i], message)
	}
	return groups, nil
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
