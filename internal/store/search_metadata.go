package store

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/textutil"
)

// SearchMetadata enriches a bounded result page without reading message bodies.
type SearchMetadata struct {
	AttachmentNames []string
	AttachmentCount int
	MatchSnippet    string
}

// SearchSnippetMode selects which indexed fields can supply an excerpt.
type SearchSnippetMode uint8

const (
	NoSearchSnippet SearchSnippetMode = iota
	MessageSearchSnippet
	ConversationSearchSnippet
)

// The + keeps the ID list from becoming one MATCH per ID.
// The rowid range limits that MATCH to the span between the page's smallest and largest id.
// Use FTS5’s largest bounded window so a link and nearby prose can compete
// without a second MATCH or a full-body read. The display limit stays at 160 runes.
const searchMetadataMatchSQL = `
		FROM messages_fts WHERE messages_fts MATCH ? AND rowid BETWEEN ? AND ? AND +rowid IN (%s)`
const searchMetadataSnippetSQL = `SELECT rowid, snippet(messages_fts, -1, char(1), char(2), '…', 64)` + searchMetadataMatchSQL

// Rebuilt envelope fields can contain merged Bcc aliases. Keep the full
// MATCH so a query spanning an address and prose still highlights the prose,
// but only extract text from the body (2) and subject (1).
const conversationSnippetSQL = `SELECT rowid,
		snippet(messages_fts, 2, char(1), char(2), '…', 64),
		snippet(messages_fts, 1, char(1), char(2), '…', 64)` + searchMetadataMatchSQL

func (s *Store) GetSearchMetadata(ctx context.Context, ids []int64, q *search.Query, snippet SearchSnippetMode) (map[int64]SearchMetadata, error) {
	result := make(map[int64]SearchMetadata, len(ids))
	// The caller's search already chose these IDs, so hydrate them exactly.
	// Semantic hits are not filtered by room policy here; re-filtering would
	// leave a returned hit without its attachments.
	// Attachment rows can lag the authoritative stored count while sync is writing them.
	err := queryInChunksContext(ctx, s.db, ids, nil, `SELECT m.id, COALESCE(m.attachment_count, 0), a.id IS NOT NULL, COALESCE(a.filename, '')
		FROM messages m LEFT JOIN attachments a ON a.message_id = m.id
		WHERE m.id IN (%s) ORDER BY m.id, a.id`, func(rows *loggedRows) error {
		var id int64
		var count int
		var hasRow bool
		var name string
		if err := rows.Scan(&id, &count, &hasRow, &name); err != nil {
			return err
		}
		item, ok := result[id]
		if !ok {
			item.AttachmentNames = []string{}
		}
		item.AttachmentCount = count
		if hasRow && name != "" {
			item.AttachmentNames = append(item.AttachmentNames, name)
		}
		result[id] = item
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("search attachment metadata: %w", err)
	}
	if len(ids) == 0 || snippet == NoSearchSnippet || !q.HasTextTerms() || s.IsPostgreSQL() || !s.ftsSearchReadyContext(ctx) {
		return result, nil
	}
	expression := s.dialect.BuildFTSArg(q.TextTerms)
	if q.HasOR() {
		var alternatives []string
		for _, alternative := range q.Alternatives {
			if branch := s.dialect.BuildFTSArg(slices.Concat(q.TextTerms, alternative.TextTerms)); branch != "" {
				alternatives = append(alternatives, "("+branch+")")
			}
		}
		expression = strings.Join(alternatives, " OR ")
	}
	if expression == "" {
		return result, nil
	}
	minID, maxID := slices.Min(ids), slices.Max(ids)
	snippetSQL := searchMetadataSnippetSQL
	if snippet == ConversationSearchSnippet {
		snippetSQL = conversationSnippetSQL
	}
	err = queryInChunksContext(ctx, s.db, ids, []any{expression, minID, maxID}, snippetSQL, func(rows *loggedRows) error {
		var id int64
		var excerpt, subject string
		if snippet == ConversationSearchSnippet {
			if err := rows.Scan(&id, &excerpt, &subject); err != nil {
				return err
			}
			// A fixed column without a match returns unmarked preview text.
			if !strings.ContainsRune(excerpt, 1) {
				excerpt = subject
			}
			if !strings.ContainsRune(excerpt, 1) {
				return nil
			}
		} else if err := rows.Scan(&id, &excerpt); err != nil {
			return err
		}
		if item, ok := result[id]; ok {
			item.MatchSnippet = boundedMatchSnippet(excerpt)
			result[id] = item
		}
		return nil
	})
	if err != nil && ctx.Err() != nil {
		return nil, fmt.Errorf("search match context: %w", ctx.Err())
	}
	// Optional excerpts can fall back to previews without losing attachment metadata.
	return result, nil
}

var snippetURL = regexp.MustCompile(`(?i)\x01?https?\x02?://[^\s\p{Z}<>"'()]+`)

// Work on marked text: only FTS knows which tokens matched a phrase or prefix.
func preferSnippetProse(text string) string {
	if !strings.Contains(text, "://") {
		return text
	}
	prose := snippetURL.ReplaceAllString(text, "…")
	if strings.ContainsRune(prose, 1) {
		return prose
	}

	// A URL may be the only evidence. Keep the host and, for a path or
	// query match, the highlighted token rather than the tracking string.
	return snippetURL.ReplaceAllStringFunc(text, func(link string) string {
		scheme, rest, _ := strings.Cut(link, "://")
		i := strings.IndexAny(rest, "/?#")
		if i < 0 {
			return link
		}
		host := scheme + "://" + rest[:i]
		if strings.ContainsRune(host, 1) {
			return host + "/…"
		}
		_, after, matched := strings.Cut(rest[i:], "\x01")
		if !matched {
			return "…"
		}
		token, _, _ := strings.Cut(after, "\x02")
		return host + "/…\x01" + token + "\x02…"
	})
}

func boundedMatchSnippet(text string) string {
	runes := []rune(preferSnippetProse(text))
	start := 0
	for i, r := range runes {
		if r == 1 {
			if i > 80 {
				start = max(0, i-4)
			}
			break
		}
	}
	if start > 0 {
		runes = append([]rune{'…'}, runes[start:]...)
	}
	cleaned := strings.Map(func(r rune) rune {
		if r == 1 || r == 2 {
			return -1
		}
		return r
	}, string(runes))
	if short := textutil.PrefixRunes(cleaned, 160); short != cleaned {
		return short + "…"
	}
	return cleaned
}
