package googlechat

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"path/filepath"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store"
)

type quoteCandidate struct {
	sourceMessageID string
	dbID            int64
	email           string
	name            string
	text            string
	files           []attachedFile
	sent            time.Time
	inExport        bool
	order           int
}

type quoteIndex struct {
	byID map[string]*quoteCandidate
}

func hasQuotedContent(q *quotedMessage) bool {
	if q == nil {
		return false
	}
	return strings.TrimSpace(q.Text) != "" || len(q.Files) > 0
}

func buildQuoteIndex(ctx context.Context, st *store.Store, sourceID, conversationID int64, records []jsontext.Value) (*quoteIndex, error) {
	needQuotes := false
	for _, record := range records {
		var m message
		if json.Unmarshal(record, &m) == nil && hasQuotedContent(m.Quoted) {
			needQuotes = true
			break
		}
	}
	if !needQuotes {
		return nil, nil
	}
	archivedRows, err := st.ListConversationArchivedMessagesRawContext(ctx, sourceID, conversationID, "google_chat_json")
	if err != nil {
		return nil, err
	}
	idx := &quoteIndex{byID: make(map[string]*quoteCandidate, len(archivedRows)+len(records))}
	for _, row := range archivedRows {
		if len(row.Raw) == 0 {
			continue
		}
		var m message
		if json.Unmarshal(row.Raw, &m) != nil || m.ID == "" {
			continue
		}
		email, _ := NormalizeOwner(m.Creator.Email)
		sent, _ := m.resolvedDate()
		idx.byID[m.ID] = &quoteCandidate{
			sourceMessageID: m.ID,
			dbID:            row.MessageID,
			email:           email,
			name:            strings.TrimSpace(m.Creator.Name),
			text:            m.Text,
			files:           m.Files,
			sent:            sent,
		}
	}
	for order, record := range records {
		var m message
		if json.Unmarshal(record, &m) != nil || m.ID == "" {
			continue
		}
		if existing, ok := idx.byID[m.ID]; ok {
			if !existing.inExport {
				existing.inExport = true
				existing.order = order
			}
			continue
		}
		email, _ := NormalizeOwner(m.Creator.Email)
		sent, _ := m.resolvedDate()
		idx.byID[m.ID] = &quoteCandidate{
			sourceMessageID: m.ID,
			email:           email,
			name:            strings.TrimSpace(m.Creator.Name),
			text:            m.Text,
			files:           m.Files,
			sent:            sent,
			inExport:        true,
			order:           order,
		}
	}
	return idx, nil
}

func (idx *quoteIndex) recordPersisted(sourceMessageID string, dbID int64) {
	if idx == nil {
		return
	}
	if c, ok := idx.byID[sourceMessageID]; ok {
		c.dbID = dbID
	}
}

func (idx *quoteIndex) dbID(sourceMessageID string) int64 {
	if idx == nil {
		return 0
	}
	if c, ok := idx.byID[sourceMessageID]; ok {
		return c.dbID
	}
	return 0
}

// matchUnique returns the source_message_id and optional dbID of the single
// earlier message in the conversation matching q. Returns ok=false when zero or
// multiple earlier messages match.
func (idx *quoteIndex) matchUnique(sourceMessageID string, q *quotedMessage) (string, int64, bool) {
	if idx == nil || !hasQuotedContent(q) {
		return "", 0, false
	}
	cur, ok := idx.byID[sourceMessageID]
	if !ok {
		return "", 0, false
	}
	qEmail, _ := NormalizeOwner(q.Creator.Email)
	qName := strings.TrimSpace(q.Creator.Name)
	if qEmail == "" && qName == "" {
		return "", 0, false
	}
	var matched *quoteCandidate
	for _, cand := range idx.byID {
		if cand.sourceMessageID == sourceMessageID {
			continue
		}
		if !isEarlierCandidate(cand, cur) {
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
		} else {
			if cand.text != "" || !sameQuotedFiles(cand.files, q.Files) {
				continue
			}
		}
		if matched != nil {
			return "", 0, false
		}
		matched = cand
	}
	if matched == nil {
		return "", 0, false
	}
	return matched.sourceMessageID, matched.dbID, true
}

func isEarlierCandidate(cand, cur *quoteCandidate) bool {
	if !cand.sent.IsZero() && !cur.sent.IsZero() {
		if cand.sent.Before(cur.sent) {
			return true
		}
		if cand.sent.Equal(cur.sent) {
			return cand.inExport && cur.inExport && cand.order < cur.order
		}
		return false
	}
	return cand.inExport && cur.inExport && cand.order < cur.order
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
