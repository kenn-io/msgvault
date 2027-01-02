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

// SQLiteFTSSeparator is the ASCII Unit Separator inserted between unspaced
// script clusters (CJK, Thai, Lao, Khmer, Myanmar) in SQLite FTS5 rows and
// MATCH phrases. SQLite's unicode61 tokenizer treats it as a token boundary,
// while display code strips it without touching real spaces.
const SQLiteFTSSeparator = "\x1f"

// CanonicalFTSText prepares text for collation-independent phrase matching.
func CanonicalFTSText(s string) string {
	return strings.ToLower(strings.Join(EscapeTSQueryTerm(s), " "))
}

// PostgreSQLCanonicalPattern returns the strpos needle for matching term
// against `' ' || CanonicalFTSText(field) || ' '`. Ordinary terms end with
// a prefix boundary; terms ending in an unspaced-script cluster require an
// exact token boundary.
func PostgreSQLCanonicalPattern(term string) string {
	canonical := CanonicalFTSText(term)
	if canonical == "" {
		return ""
	}
	if EndsWithUnspacedCluster(term) {
		return " " + canonical + " "
	}
	return " " + canonical
}

// PostgreSQLSearchPredicate narrows unordered candidates to ordered phrases.
func PostgreSQLSearchPredicate(arg string, terms []string) string {
	clauses := []string{"m.search_fts @@ to_tsquery('simple', " + arg + ")"}
	for _, term := range terms {
		if len(EscapeTSQueryTerm(term)) < 2 {
			continue
		}
		phrase := TSQuery([]string{term}, "", " <-> ")
		pattern := PostgreSQLCanonicalPattern(term)
		clauses = append(clauses, "((m.search_fts_fields IS NULL AND m.search_fts @@ to_tsquery('simple', '"+phrase+"')) OR (m.search_fts_fields IS NOT NULL AND EXISTS (SELECT 1 FROM unnest(m.search_fts_fields) AS f(value) WHERE strpos(' ' || f.value || ' ', '"+pattern+"') > 0)))")
	}
	return strings.Join(clauses, " AND ")
}

// PostgreSQLBodyPredicate confirms every term against the body field.
func PostgreSQLBodyPredicate(arg string, terms []string) string {
	checks := []string{}
	for _, term := range terms {
		if pattern := PostgreSQLCanonicalPattern(term); pattern != "" {
			checks = append(checks, "strpos(' ' || m.search_fts_fields[5] || ' ', '"+pattern+"') > 0")
		}
	}
	return "(m.search_fts @@ to_tsquery('simple', " + arg + ") AND ((m.search_fts_fields IS NULL AND m.search_fts @@ to_tsquery('simple', '" + TSQuery(terms, "D", " <-> ") + "')) OR (m.search_fts_fields IS NOT NULL AND " + strings.Join(checks, " AND ") + ")))"
}

// PostgreSQLSubjectBodyPredicate confirms every term against the subject (A) or body (D) field.
func PostgreSQLSubjectBodyPredicate(arg string, terms []string) string {
	checks := []string{}
	for _, term := range terms {
		if pattern := PostgreSQLCanonicalPattern(term); pattern != "" {
			checks = append(checks, "(strpos(' ' || m.search_fts_fields[1] || ' ', '"+pattern+"') > 0 OR strpos(' ' || m.search_fts_fields[5] || ' ', '"+pattern+"') > 0)")
		}
	}
	return "(m.search_fts @@ to_tsquery('simple', " + arg + ") AND ((m.search_fts_fields IS NULL AND m.search_fts @@ to_tsquery('simple', '" + TSQuery(terms, "AD", " <-> ") + "')) OR (m.search_fts_fields IS NOT NULL AND " + strings.Join(checks, " AND ") + ")))"
}

func ftsTokenRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// isUnspacedLetter reports whether r belongs to a script that does not
// separate words with spaces (Chinese, Japanese, Korean, Thai, Lao, Khmer,
// Myanmar) or is a CJK/kana iteration or prolonged-sound letter mark.
func isUnspacedLetter(r rune) bool {
	if r < 0x0E00 {
		return false
	}
	switch r {
	case 0x3005, // 々 IDEOGRAPHIC ITERATION MARK
		0x3006, // 〆 IDEOGRAPHIC CLOSING MARK
		0x303B, // 〻 VERTICAL IDEOGRAPHIC ITERATION MARK
		0x309D, // ゝ HIRAGANA ITERATION MARK
		0x309E, // ゞ HIRAGANA VOICED ITERATION MARK
		0x30FC, // ー KATAKANA-HIRAGANA PROLONGED SOUND MARK
		0x30FD, // ヽ KATAKANA ITERATION MARK
		0x30FE, // ヾ KATAKANA VOICED ITERATION MARK
		0xFF70, // ｰ HALFWIDTH KATAKANA-HIRAGANA PROLONGED SOUND MARK
		0xFF9E, // ﾞ HALFWIDTH KATAKANA VOICED SOUND MARK
		0xFF9F: // ﾟ HALFWIDTH KATAKANA SEMI-VOICED SOUND MARK
		return true
	}
	if !unicode.IsLetter(r) {
		return false
	}
	return unicode.Is(unicode.Han, r) ||
		unicode.Is(unicode.Hiragana, r) ||
		unicode.Is(unicode.Katakana, r) ||
		unicode.Is(unicode.Hangul, r) ||
		unicode.Is(unicode.Thai, r) ||
		unicode.Is(unicode.Lao, r) ||
		unicode.Is(unicode.Khmer, r) ||
		unicode.Is(unicode.Myanmar, r)
}

// HasUnspacedText reports whether s contains at least one letter from an
// unspaced script that requires cluster segmentation for full-text indexing.
func HasUnspacedText(s string) bool {
	for _, r := range s {
		if isUnspacedLetter(r) {
			return true
		}
	}
	return false
}

// StripSQLiteFTSSeparator removes internal unit separators inserted by
// SegmentSQLiteFTSText before displaying snippets or merging stored fields.
func StripSQLiteFTSSeparator(s string) string {
	if !strings.Contains(s, SQLiteFTSSeparator) {
		return s
	}
	return strings.ReplaceAll(s, SQLiteFTSSeparator, "")
}

type segKind uint8

const (
	segNone segKind = iota
	segOrdinary
	segUnspaced
)

// SegmentSQLiteFTSText inserts SQLiteFTSSeparator between unspaced-script
// clusters and at transitions between unspaced clusters and ordinary tokens so
// SQLite FTS5 unicode61 indexes searchable clusters instead of whole phrases.
// Combining marks stay attached to their preceding unspaced letter. Text
// without unspaced scripts is returned unchanged with no allocation.
func SegmentSQLiteFTSText(s string) string {
	if !HasUnspacedText(s) {
		return s
	}
	out, _ := segmentSQLiteFTSText(s, false)
	return out
}

// SegmentSQLiteFTSTextWithOffsets segments s for SQLite FTS5 and returns the
// byte-offset table mapping every output byte boundary back to s. When s needs
// no segmentation it returns (s, nil).
func SegmentSQLiteFTSTextWithOffsets(s string) (string, []int) {
	if !HasUnspacedText(s) {
		return s, nil
	}
	return segmentSQLiteFTSText(s, true)
}

func segmentSQLiteFTSText(s string, trackOffsets bool) (string, []int) {
	var b strings.Builder
	b.Grow(len(s) + len(s)/3)
	var offsets []int
	if trackOffsets {
		offsets = make([]int, 1, len(s)+len(s)/3+1)
	}
	appendRange := func(start, end int) {
		b.WriteString(s[start:end])
		if trackOffsets {
			length := end - start
			for j := 1; j <= length; j++ {
				if j == length {
					offsets = append(offsets, end)
				} else {
					offsets = append(offsets, start)
				}
			}
		}
	}
	appendSep := func(pos int) {
		b.WriteString(SQLiteFTSSeparator)
		if trackOffsets {
			offsets = append(offsets, pos)
		}
	}

	prev := segNone
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if isUnspacedLetter(r) {
			if prev != segNone {
				appendSep(i)
			}
			end := i + size
			for end < len(s) {
				mr, msize := utf8.DecodeRuneInString(s[end:])
				if !unicode.IsMark(mr) {
					break
				}
				end += msize
			}
			appendRange(i, end)
			prev = segUnspaced
			i = end
			continue
		}
		if ftsTokenRune(r) {
			if prev == segUnspaced {
				appendSep(i)
			}
			appendRange(i, i+size)
			prev = segOrdinary
			i += size
			continue
		}
		if prev == segOrdinary && unicode.IsMark(r) {
			// Preserve combining marks on ordinary letters without breaking
			// the boundary before a following unspaced cluster (e.g. e\u0301東京).
			appendRange(i, i+size)
			i += size
			continue
		}
		appendRange(i, i+size)
		prev = segNone
		i += size
	}
	return b.String(), offsets
}

// EndsWithUnspacedCluster reports whether the final searchable token in s is
// an unspaced-script cluster rather than an ordinary word or number. Terms
// ending in an unspaced cluster match exact cluster boundaries instead of
// prefix-matching unrelated clusters that add trailing diacritics or marks.
func EndsWithUnspacedCluster(s string) bool {
	lastUnspaced := false
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if isUnspacedLetter(r) {
			end := i + size
			for end < len(s) {
				mr, msize := utf8.DecodeRuneInString(s[end:])
				if !unicode.IsMark(mr) {
					break
				}
				end += msize
			}
			lastUnspaced = true
			i = end
			continue
		}
		if ftsTokenRune(r) {
			lastUnspaced = false
		}
		i += size
	}
	return lastUnspaced
}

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

// QuoteSQLiteFTSTerm formats one user-supplied search term as an FTS5 MATCH
// phrase. Double-quotes are escaped, embedded "*" characters are stripped,
// unspaced-script clusters are segmented to match stored rows, and a trailing
// "*" prefix operator is added unless the term ends with an unspaced cluster.
func QuoteSQLiteFTSTerm(t string) string {
	t = strings.ReplaceAll(t, `"`, `""`)
	t = strings.ReplaceAll(t, "*", "")
	exactEnd := EndsWithUnspacedCluster(t)
	t = SegmentSQLiteFTSText(t)
	if exactEnd {
		return `"` + t + `"`
	}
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
		quoted = append(quoted, QuoteSQLiteFTSTerm(t))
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
		quoted = append(quoted, QuoteSQLiteFTSTerm(t))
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

// EscapeTSQueryTerm tokenizes a single user-supplied search term into
// PostgreSQL `to_tsquery`-safe lexemes. Ordinary words split on every rune
// that isn't a Unicode letter or digit, while letters in unspaced scripts
// (CJK, Thai, Lao, Khmer, Myanmar) emit one lexeme per base-letter+marks
// cluster so words embedded inside unspaced sentences match as ordered phrases.
//
// Returns an empty slice when the input collapses to nothing usable
// (whitespace-only, all punctuation, or all metacharacters).
func EscapeTSQueryTerm(s string) []string {
	var lexemes []string
	var cur strings.Builder
	flush := func() {
		if cur.Len() > 0 {
			lexemes = append(lexemes, cur.String())
			cur.Reset()
		}
	}
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if isUnspacedLetter(r) {
			flush()
			end := i + size
			for end < len(s) {
				mr, msize := utf8.DecodeRuneInString(s[end:])
				if !unicode.IsMark(mr) {
					break
				}
				end += msize
			}
			lexemes = append(lexemes, s[i:end])
			i = end
			continue
		}
		if ftsTokenRune(r) {
			cur.WriteRune(r)
		} else {
			flush()
		}
		i += size
	}
	flush()
	return lexemes
}

// FoldFTSText maps each output byte boundary back to the original text.
func FoldFTSText(s string) (string, []int) {
	var b strings.Builder
	b.Grow(len(s) + len(s)/3)
	offsets := make([]int, 1, len(s)+len(s)/3+1)
	appendMappedRune := func(r rune, origStart, origEnd int) {
		length, _ := b.WriteRune(r)
		for j := 1; j <= length; j++ {
			if j == length {
				offsets = append(offsets, origEnd)
			} else {
				offsets = append(offsets, origStart)
			}
		}
	}
	appendSep := func(pos int) {
		b.WriteByte(' ')
		offsets = append(offsets, pos)
	}

	prev := segNone
	for i := 0; i < len(s); {
		r, size := utf8.DecodeRuneInString(s[i:])
		if isUnspacedLetter(r) {
			if prev != segNone {
				appendSep(i)
			}
			appendMappedRune(unicode.ToLower(r), i, i+size)
			end := i + size
			for end < len(s) {
				mr, msize := utf8.DecodeRuneInString(s[end:])
				if !unicode.IsMark(mr) {
					break
				}
				appendMappedRune(mr, end, end+msize)
				end += msize
			}
			prev = segUnspaced
			i = end
			continue
		}
		end := i + size
		if ftsTokenRune(r) {
			if prev == segUnspaced {
				appendSep(i)
			}
			appendMappedRune(unicode.ToLower(r), i, end)
			prev = segOrdinary
		} else {
			for range size {
				b.WriteByte(' ')
			}
			for j := 1; j <= size; j++ {
				if j == size {
					offsets = append(offsets, end)
				} else {
					offsets = append(offsets, i)
				}
			}
			prev = segNone
		}
		i = end
	}
	return b.String(), offsets
}

// TSQuery builds token groups with a prefix on each final ordinary token and
// an exact match on each final unspaced-script cluster.
func TSQuery(terms []string, weight, separator string) string {
	var groups []string
	for _, term := range terms {
		parts := EscapeTSQueryTerm(strings.ToLower(term))
		exactEnd := EndsWithUnspacedCluster(term)
		for i := range parts {
			if i == len(parts)-1 {
				if exactEnd {
					if weight != "" {
						parts[i] += ":" + weight
					}
				} else {
					parts[i] += ":*" + weight
				}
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
