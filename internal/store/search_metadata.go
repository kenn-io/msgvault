package store

import (
	"context"
	"fmt"
	"regexp"
	"slices"
	"strings"

	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sqldialect"
	"go.kenn.io/msgvault/internal/store/sqltrace"
	"go.kenn.io/msgvault/internal/textutil"
)

// SearchMetadata enriches a bounded result page without reading message bodies.
type SearchMetadata struct {
	AttachmentNames []string
	AttachmentCount int
	MatchSnippet    string
}

// The + keeps the ID list from becoming one MATCH per ID.
// The rowid range limits that MATCH to the span between the page's smallest and largest id.
// Use FTS5’s largest bounded window so a link and nearby prose can compete
// without a second MATCH or a full-body read. The display limit stays at 160 runes.
const searchMetadataSnippetSQL = `SELECT rowid, snippet(messages_fts, -1, char(1), char(2), '…', 64)
		FROM messages_fts WHERE messages_fts MATCH ? AND rowid BETWEEN ? AND ? AND +rowid IN (%s)`

func (s *Store) GetSearchMetadata(ctx context.Context, ids []int64, q *search.Query, includeSnippet bool) (map[int64]SearchMetadata, error) {
	result := make(map[int64]SearchMetadata, len(ids))
	// The caller's search already chose these IDs, so hydrate them exactly.
	// Semantic hits are not filtered by room policy here; re-filtering would
	// leave a returned hit without its attachments.
	// Attachment rows can lag the authoritative stored count while sync is writing them.
	var db chunkQuerier = s.db
	if snapshot, ok := ctx.Value(readSnapshotKey{}).(*readSnapshot); ok && snapshot.db == s.DB() && snapshot.tx != nil {
		// Explore binds a caller-owned transaction without a dialect.
		db = &loggedTx{Tx: snapshot.tx.Tx, manualConn: snapshot.tx.manualConn, rebind: s.Rebind, postgres: s.IsPostgreSQL()}
	}
	err := queryInChunksContext(ctx, db, ids, nil, `SELECT m.id, COALESCE(m.attachment_count, 0), a.id IS NOT NULL, COALESCE(a.filename, '')
		FROM messages m LEFT JOIN attachments a ON a.message_id = m.id
		WHERE m.id IN (%s) ORDER BY m.id, a.id`, func(rows *sqltrace.Rows) error {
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
	if len(ids) == 0 || !includeSnippet || !q.HasTextTerms() || s.IsPostgreSQL() || !s.ftsSearchReadyContext(ctx) {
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
	err = queryInChunksContext(ctx, db, ids, []any{expression, minID, maxID}, searchMetadataSnippetSQL, func(rows *sqltrace.Rows) error {
		var id int64
		var excerpt string
		if err := rows.Scan(&id, &excerpt); err != nil {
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
	text = sqldialect.StripSQLiteFTSSeparator(text)
	text = preferSnippetProse(text)
	start := 0
	for i, r := range []rune(text) {
		if r == 1 {
			if i > 80 {
				start = max(0, i-4)
			}
			break
		}
	}
	if start > 0 {
		// Forward, so a long character can't push the match out of the excerpt.
		from, _, _ := textutil.RuneByteRange(text, start, start+1)
		text = "…" + text[textutil.NextCharStart(text, from):]
	}
	cleaned := strings.Map(func(r rune) rune {
		if r == 1 || r == 2 {
			return -1
		}
		return r
	}, text)
	if short := textcut.PrefixRunes(cleaned, 160); short != cleaned {
		return short + "…"
	}
	return cleaned
}
