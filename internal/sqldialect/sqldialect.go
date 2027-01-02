// Package sqldialect carries the small SQL primitives that both the
// store and query packages have to keep in lockstep so a query routed
// through one package matches a query routed through the other.
//
// Add things here only when divergence between the two packages would
// silently produce different results for the same input (e.g., a `?`
// rebind that doesn't respect quoted strings, or a tsquery escape that
// strips a different set of metacharacters). Dialect features that
// only one package needs (DDL, lifecycle, error classification) stay
// in that package's own Dialect interface.
package sqldialect

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/kit/search/textmatch"
	"golang.org/x/text/unicode/norm"
)

// RebindPostgreSQL converts `?` placeholders in query to PostgreSQL
// `$1, $2, ...` numbered placeholders. `?` inside single-quoted string
// literals is left alone so prepared SQL fragments containing literal
// question marks survive the rewrite intact.
func RebindPostgreSQL(query string) string {
	var b strings.Builder
	b.Grow(len(query) + 16)
	n := 1
	inQuote := false
	for i := range len(query) {
		ch := query[i]
		if ch == '\'' {
			inQuote = !inQuote
			b.WriteByte(ch)
		} else if ch == '?' && !inQuote {
			fmt.Fprintf(&b, "$%d", n)
			n++
		} else {
			b.WriteByte(ch)
		}
	}
	return b.String()
}

// CanonicalFTSText prepares text for accent- and collation-independent phrase matching.
func CanonicalFTSText(s string) string {
	return strings.Join(EscapeTSQueryTerm(s), " ")
}

// PostgreSQLSearchPredicate narrows unordered candidates to ordered phrases.
func PostgreSQLSearchPredicate(arg string, terms []string) string {
	clauses := []string{"m.search_fts @@ to_tsquery('simple', " + arg + ")"}
	for _, term := range terms {
		if len(EscapeTSQueryTerm(term)) < 2 {
			continue
		}
		phrase := TSQuery([]string{term}, "", " <-> ")
		canonical := CanonicalFTSText(term)
		clauses = append(clauses, "((m.search_fts_fields IS NULL AND m.search_fts @@ to_tsquery('simple', '"+phrase+"')) OR (m.search_fts_fields IS NOT NULL AND EXISTS (SELECT 1 FROM unnest(m.search_fts_fields) AS f(value) WHERE strpos(' ' || f.value, ' "+canonical+"') > 0)))")
	}
	return strings.Join(clauses, " AND ")
}

// PostgreSQLBodyPredicate confirms every term against the body field.
func PostgreSQLBodyPredicate(arg string, terms []string) string {
	checks := []string{}
	for _, term := range terms {
		canonical := CanonicalFTSText(term)
		if canonical != "" {
			checks = append(checks, "strpos(' ' || m.search_fts_fields[5], ' "+canonical+"') > 0")
		}
	}
	return "(m.search_fts @@ to_tsquery('simple', " + arg + ") AND ((m.search_fts_fields IS NULL AND m.search_fts @@ to_tsquery('simple', '" + TSQuery(terms, "D", " <-> ") + "')) OR (m.search_fts_fields IS NOT NULL AND " + strings.Join(checks, " AND ") + ")))"
}

// PostgreSQLSubjectBodyPredicate confirms every term against the subject (A) or body (D) field.
func PostgreSQLSubjectBodyPredicate(arg string, terms []string) string {
	checks := []string{}
	for _, term := range terms {
		canonical := CanonicalFTSText(term)
		if canonical != "" {
			checks = append(checks, "(strpos(' ' || m.search_fts_fields[1], ' "+canonical+"') > 0 OR strpos(' ' || m.search_fts_fields[5], ' "+canonical+"') > 0)")
		}
	}
	return "(m.search_fts @@ to_tsquery('simple', " + arg + ") AND ((m.search_fts_fields IS NULL AND m.search_fts @@ to_tsquery('simple', '" + TSQuery(terms, "AD", " <-> ") + "')) OR (m.search_fts_fields IS NOT NULL AND " + strings.Join(checks, " AND ") + ")))"
}

func ftsTokenRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// HasFTSToken reports whether s contains at least one Unicode letter or digit.
// Positive FTS queries and no-FTS LIKE fallbacks skip terms without a token
// (including ASCII punctuation and non-indexed symbols such as ©) so both
// paths agree on required search terms.
func HasFTSToken(s string) bool {
	for _, r := range s {
		if ftsTokenRune(r) {
			return true
		}
	}
	return false
}

// hasSQLiteExcludeCandidate reports whether s may produce a token under
// SQLite's unicode61 FTS5 tokenizer. Under unicode61, ASCII (< 128) tokens use
// strictly [0-9A-Za-z], while non-ASCII code points outside its frozen Unicode
// 6.1 separator table (including post-6.1 emoji such as U+1FAE8) are indexed
// as tokens. Letting non-ASCII non-space, non-control runes reach FTS5 MATCH
// in exclusion clauses preserves searchable emoji while SQLite treats
// non-indexed Unicode 6.1 symbols (such as ©) as empty FTS5_EOF matches.
func hasSQLiteExcludeCandidate(s string) bool {
	for _, r := range s {
		if r < 128 {
			if (r >= '0' && r <= '9') || (r >= 'A' && r <= 'Z') || (r >= 'a' && r <= 'z') {
				return true
			}
			continue
		}
		if !unicode.IsSpace(r) && !unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func quoteSQLiteFTSTerm(t string) string {
	t = strings.ReplaceAll(t, `"`, `""`)
	t = strings.ReplaceAll(t, "*", "")
	return `"` + t + `"*`
}

// SQLiteFTSExpr formats positive user-supplied terms as an FTS5 MATCH argument
// joined by separator (" " for implicit AND, " OR " for disjunction). Terms
// without a Unicode letter or digit are dropped; returns "" when none remain.
func SQLiteFTSExpr(terms []string, separator string) string {
	quoted := make([]string, 0, len(terms))
	for _, t := range terms {
		if !HasFTSToken(t) {
			continue
		}
		quoted = append(quoted, quoteSQLiteFTSTerm(t))
	}
	return strings.Join(quoted, separator)
}

// SQLiteFTSExcludeExpr formats excluded user-supplied terms as an OR-joined
// FTS5 MATCH argument for NOT IN exclusion subqueries. Unlike SQLiteFTSExpr,
// it preserves non-ASCII symbols/emoji that SQLite's unicode61 tokenizer
// indexes (such as post-6.1 emoji); non-indexed Unicode 6.1 separators produce
// harmless FTS5_EOF matches inside NOT IN.
func SQLiteFTSExcludeExpr(terms []string) string {
	quoted := make([]string, 0, len(terms))
	for _, t := range terms {
		if !hasSQLiteExcludeCandidate(t) {
			continue
		}
		quoted = append(quoted, quoteSQLiteFTSTerm(t))
	}
	return strings.Join(quoted, " OR ")
}

// PostgreSQLSearchExcludeClauses returns one NULL-safe NOT predicate per
// usable excluded term so a message matching any excluded term is dropped.
// Tokenless terms match nothing and are omitted.
func PostgreSQLSearchExcludeClauses(terms []string, bodyOnly bool, bind func(any) string) []string {
	var clauses []string
	for _, term := range terms {
		arg := TSQuery([]string{term}, "", " & ")
		if arg == "" {
			continue
		}
		placeholder := bind(arg)
		var pred string
		if bodyOnly {
			pred = PostgreSQLBodyPredicate(placeholder, []string{term})
		} else {
			pred = PostgreSQLSearchPredicate(placeholder, []string{term})
		}
		clauses = append(clauses, "NOT COALESCE("+pred+", FALSE)")
	}
	return clauses
}

// EscapeTSQueryTerm folds accents and case, then tokenizes a single
// user-supplied search term into PostgreSQL `to_tsquery`-safe lexemes.
// The folded input is split on every rune that isn't a Unicode letter or
// digit, so inputs that previously produced invalid tsquery fragments —
// `---` (parse error), `foo-bar` (the `-` is the NOT operator),
// `user@example.com`, `a.b.c` — decompose into their component lexemes that
// to_tsquery accepts, and accented letters match unaccented queries.
//
// Returns an empty slice when the input collapses to nothing usable
// (whitespace-only, all punctuation, or all metacharacters). Each
// returned lexeme is safe to suffix with `:*` for prefix matching and
// join with ` & `.
func EscapeTSQueryTerm(s string) []string {
	s = textmatch.Fold(s)
	var lexemes []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			lexemes = append(lexemes, cur.String())
			cur.Reset()
		}
	}
	for _, r := range s {
		if ftsTokenRune(r) {
			cur.WriteRune(r)
		} else {
			flush()
		}
	}
	flush()
	return lexemes
}

// FoldFTSText folds accents and case while mapping each output byte boundary
// back to the original text.
func FoldFTSText(s string) (string, []int) {
	var b strings.Builder
	b.Grow(len(s))
	offsets := make([]int, 1, len(s)+1)
	for i := 0; i < len(s); {
		if s[i] < utf8.RuneSelf && (i+1 == len(s) || s[i+1] < utf8.RuneSelf) {
			c := s[i]
			switch {
			case c >= 'A' && c <= 'Z':
				b.WriteByte(c + 'a' - 'A')
			case (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9'):
				b.WriteByte(c)
			default:
				b.WriteByte(' ')
			}
			i++
			offsets = append(offsets, i)
			continue
		}
		segLen := norm.NFC.NextBoundaryInString(s[i:], true)
		if segLen <= 0 {
			_, segLen = utf8.DecodeRuneInString(s[i:])
		}
		end := i + segLen
		for end < len(s) {
			r, size := utf8.DecodeRuneInString(s[end:])
			if !unicode.Is(unicode.M, r) {
				break
			}
			end += size
		}
		folded := textmatch.Fold(s[i:end])
		before := b.Len()
		for _, r := range folded {
			if ftsTokenRune(r) {
				b.WriteRune(r)
			} else {
				b.WriteByte(' ')
			}
		}
		if b.Len() == before {
			b.WriteByte(' ')
		}
		written := b.Len() - before
		for j := 1; j < written; j++ {
			offsets = append(offsets, i)
		}
		offsets = append(offsets, end)
		i = end
	}
	return b.String(), offsets
}

// TSQuery builds token groups with a prefix on each final token.
func TSQuery(terms []string, weight, separator string) string {
	var groups []string
	for _, term := range terms {
		parts := EscapeTSQueryTerm(term)
		for i := range parts {
			if i == len(parts)-1 {
				parts[i] += ":*" + weight
			} else if weight != "" {
				parts[i] += ":" + weight
			}
		}
		if len(parts) == 1 {
			groups = append(groups, parts[0])
		} else if len(parts) > 1 {
			group := strings.Join(parts, separator)
			if separator != " & " {
				group = "(" + group + ")"
			}
			groups = append(groups, group)
		}
	}
	return strings.Join(groups, " & ")
}
