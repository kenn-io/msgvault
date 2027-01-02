package googlechat

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/store"
)

type quoteCandidate struct {
	sourceMessageID string
	dbID            int64
	replyTo         sql.NullInt64
	email           string
	name            string
	text            string
	files           []attachedFile
	quoted          *quotedMessage
	sent            time.Time
	inExport        bool
	order           int
}

type quoteIndex struct {
	byID    map[string]*quoteCandidate
	ordered []*quoteCandidate
}

func hasQuotedContent(q *quotedMessage) bool {
	if q == nil {
		return false
	}
	return strings.TrimSpace(q.Text) != "" || len(q.Files) > 0
}

// reconcileConversationQuotes computes heuristic quote links and inline quote
// fallbacks across unlinked archived messages in conversationID while keeping
// any reply links already saved. When no archived message in the conversation
// carries quoted metadata, it skips decoding archived payloads altogether.
func reconcileConversationQuotes(
	ctx context.Context,
	st *store.Store,
	sourceID, conversationID int64,
	records []jsontext.Value,
) error {
	archivedRows, err := st.ListConversationArchivedMessagesRawContext(ctx, sourceID, conversationID, "google_chat_json")
	if err != nil {
		return err
	}
	if len(archivedRows) == 0 {
		return nil
	}
	hasRawQuote := false
	for _, row := range archivedRows {
		if bytes.Contains(row.Raw, []byte(`"quoted_message_metadata"`)) {
			hasRawQuote = true
			break
		}
	}
	if !hasRawQuote {
		return nil
	}
	exportOrder := map[string]int{}
	for order, record := range records {
		var header struct {
			ID string `json:"message_id"`
		}
		if json.Unmarshal(record, &header) == nil && header.ID != "" {
			if _, ok := exportOrder[header.ID]; !ok {
				exportOrder[header.ID] = order
			}
		}
	}
	idx := &quoteIndex{byID: make(map[string]*quoteCandidate, len(archivedRows))}
	anyQuoted := false
	for _, row := range archivedRows {
		if len(row.Raw) == 0 {
			continue
		}
		var m message
		if json.Unmarshal(row.Raw, &m) != nil || m.ID == "" {
			continue
		}
		if hasQuotedContent(m.Quoted) {
			anyQuoted = true
		}
		email, _ := NormalizeOwner(m.Creator.Email)
		sent, _ := m.resolvedDate()
		if row.SentAt.Valid {
			sent = row.SentAt.Time.UTC()
		}
		order, inExport := exportOrder[m.ID]
		c := &quoteCandidate{
			sourceMessageID: m.ID,
			dbID:            row.MessageID,
			replyTo:         row.ReplyToMessageID,
			email:           email,
			name:            strings.TrimSpace(m.Creator.Name),
			text:            m.Text,
			files:           m.Files,
			quoted:          m.Quoted,
			sent:            sent,
			inExport:        inExport,
			order:           order,
		}
		idx.byID[m.ID] = c
		idx.ordered = append(idx.ordered, c)
	}
	if !anyQuoted {
		return nil
	}

	for _, c := range idx.ordered {
		if !hasQuotedContent(c.quoted) {
			continue
		}
		if err := ctx.Err(); err != nil {
			return err
		}
		targetDBID, matched, ambiguous := idx.matchUnique(c.sourceMessageID, c.quoted)
		// Keep saved reply links unless archived messages prove two earlier
		// candidates match, so a partial export omitting a same-second parent
		// never erases an already-saved link.
		if c.replyTo.Valid && !ambiguous {
			continue
		}
		formatted := formatQuotedBody(c.quoted, c.text)
		if matched && targetDBID != 0 {
			body, err := st.GetMessageBodyText(ctx, c.dbID)
			if err != nil {
				return err
			}
			needCleanBody := formatted != c.text && body == formatted
			if err := st.WithSourceWriteTxContext(ctx, sourceID, func(ctx context.Context) error {
				if err := st.SetMessageReplyContext(ctx, c.dbID, targetDBID); err != nil {
					return err
				}
				if needCleanBody {
					snippet := textcut.PrefixRunes(strings.TrimSpace(c.text), 200)
					if err := st.RepairMessageBodyContext(ctx, c.dbID, sql.NullString{String: c.text, Valid: c.text != ""}, sql.NullString{String: snippet, Valid: snippet != ""}); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return err
			}
		} else {
			needClearLink := c.replyTo.Valid
			body, err := st.GetMessageBodyText(ctx, c.dbID)
			if err != nil {
				return err
			}
			needInlineBody := formatted != c.text && body == c.text
			if !needClearLink && !needInlineBody {
				continue
			}
			if err := st.WithSourceWriteTxContext(ctx, sourceID, func(ctx context.Context) error {
				if needClearLink {
					if err := st.ClearMessageRepliesContext(ctx, sourceID, []int64{c.dbID}); err != nil {
						return err
					}
				}
				if needInlineBody {
					snippet := textcut.PrefixRunes(strings.TrimSpace(formatted), 200)
					if err := st.RepairMessageBodyContext(ctx, c.dbID, sql.NullString{String: formatted, Valid: formatted != ""}, sql.NullString{String: snippet, Valid: snippet != ""}); err != nil {
						return err
					}
				}
				return nil
			}); err != nil {
				return err
			}
		}
	}
	return nil
}

// matchUnique returns the dbID of the single earlier message in the
// conversation matching q, whether a unique match was found, and whether at
// least two definitely earlier messages matched (proving the quote ambiguous).
func (idx *quoteIndex) matchUnique(sourceMessageID string, q *quotedMessage) (int64, bool, bool) {
	if idx == nil || !hasQuotedContent(q) {
		return 0, false, false
	}
	cur, ok := idx.byID[sourceMessageID]
	if !ok {
		return 0, false, false
	}
	qEmail, _ := NormalizeOwner(q.Creator.Email)
	qName := strings.TrimSpace(q.Creator.Name)
	if qEmail == "" && qName == "" {
		return 0, false, false
	}
	var definite *quoteCandidate
	definiteCount := 0
	possibleCount := 0
	for _, cand := range idx.ordered {
		if cand.sourceMessageID == sourceMessageID {
			continue
		}
		defEarlier, posEarlier := candidateOrder(cand, cur)
		if !posEarlier {
			continue
		}
		if qEmail != "" {
			if cand.email != qEmail {
				continue
			}
		} else if cand.email != "" || cand.name != qName {
			continue
		}
		if q.Text != "" {
			if cand.text != q.Text {
				continue
			}
			if len(q.Files) > 0 && !sameQuotedFiles(cand.files, q.Files) {
				continue
			}
		} else if cand.text != "" || !sameQuotedFiles(cand.files, q.Files) {
			continue
		}
		possibleCount++
		if defEarlier {
			definite = cand
			definiteCount++
			if definiteCount > 1 {
				return 0, false, true
			}
		}
	}
	if definite == nil || definiteCount != 1 || possibleCount != 1 {
		return 0, false, false
	}
	return definite.dbID, true, false
}

// candidateOrder reports whether cand is definitely earlier than cur, and
// whether cand could possibly be earlier than cur (so same-second or undated
// messages from another export cannot be silently ruled out to create a false
// unique link).
func candidateOrder(cand, cur *quoteCandidate) (definiteEarlier, possibleEarlier bool) {
	if !cand.sent.IsZero() && !cur.sent.IsZero() {
		if cand.sent.Before(cur.sent) {
			return true, true
		}
		if cand.sent.After(cur.sent) {
			return false, false
		}
		if cand.inExport && cur.inExport {
			earlier := cand.order < cur.order
			return earlier, earlier
		}
		// Same second across different exports: order is unknown, so cand
		// cannot be uniquely linked on its own but still blocks ambiguity.
		return false, true
	}
	if cand.inExport && cur.inExport {
		earlier := cand.order < cur.order
		return earlier, earlier
	}
	return false, true
}

func quotedFileLabel(f attachedFile) string {
	if strings.TrimSpace(f.Original) != "" {
		return strings.TrimSpace(f.Original)
	}
	if strings.TrimSpace(f.Export) != "" {
		return filepath.Base(strings.TrimSpace(f.Export))
	}
	return ""
}

func sameQuotedFiles(candFiles, quotedFiles []attachedFile) bool {
	if len(candFiles) != len(quotedFiles) {
		return false
	}
	for i := range candFiles {
		if quotedFileLabel(candFiles[i]) != quotedFileLabel(quotedFiles[i]) {
			return false
		}
	}
	return true
}

func formatQuotedBody(q *quotedMessage, replyText string) string {
	if !hasQuotedContent(q) {
		return replyText
	}
	author := strings.TrimSpace(q.Creator.Name)
	if author == "" {
		author = strings.TrimSpace(q.Creator.Email)
	}
	content := strings.TrimSpace(q.Text)
	if content == "" && len(q.Files) > 0 {
		names := make([]string, 0, len(q.Files))
		for _, f := range q.Files {
			if label := quotedFileLabel(f); label != "" {
				names = append(names, "["+label+"]")
			}
		}
		content = strings.Join(names, ", ")
	}
	if content == "" {
		return replyText
	}
	lines := strings.Split(content, "\n")
	var b strings.Builder
	if author != "" && len(lines) == 1 {
		b.WriteString("> ")
		b.WriteString(author)
		b.WriteString(": ")
		b.WriteString(lines[0])
	} else {
		if author != "" {
			b.WriteString("> ")
			b.WriteString(author)
			b.WriteString(":\n")
		}
		for i, line := range lines {
			if i > 0 {
				b.WriteByte('\n')
			}
			b.WriteString("> ")
			b.WriteString(line)
		}
	}
	if replyText != "" {
		b.WriteString("\n\n")
		b.WriteString(replyText)
	}
	return b.String()
}
