package sqldialect

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRebindPostgreSQL(t *testing.T) {
	tests := []struct {
		name, in, want string
	}{
		{"none", "SELECT 1", "SELECT 1"},
		{"one", "SELECT * FROM t WHERE a = ?", "SELECT * FROM t WHERE a = $1"},
		{"two", "INSERT INTO t (a, b) VALUES (?, ?)", "INSERT INTO t (a, b) VALUES ($1, $2)"},
		{"quoted_question_mark", "SELECT '? literal' FROM t WHERE x = ?",
			"SELECT '? literal' FROM t WHERE x = $1"},
		{"three_alternating",
			"SELECT * FROM t WHERE a = ? AND b = '?' AND c = ?",
			"SELECT * FROM t WHERE a = $1 AND b = '?' AND c = $2"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, RebindPostgreSQL(tc.in), "RebindPostgreSQL(%q)", tc.in)
		})
	}
}

func TestEscapeTSQueryTerm(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want []string
	}{
		{"plain", "invoice", []string{"invoice"}},
		{"accents_folded", "café Réunion résumé", []string{"cafe", "reunion", "resume"}},
		{"nfd_accents_folded", "re\u0301sume\u0301", []string{"resume"}},
		{"strip_meta_inline", "in&voice|!", []string{"in", "voice"}},
		{"whitespace_splits", "hello world", []string{"hello", "world"}},
		{"all_meta_empty", "&|!():*\\'<>#$=", nil},
		{"colon_splits", "user:foo", []string{"user", "foo"}},

		// R3 regression cases: previously these leaked punctuation
		// into the tsquery argument and caused to_tsquery to error.
		{"dashes_only", "---", nil},
		{"hyphenated_word", "foo-bar", []string{"foo", "bar"}},
		{"email_address", "user@example.com",
			[]string{"user", "example", "com"}},
		{"dotted_acronym", "a.b.c", []string{"a", "b", "c"}},
		{"mixed_punct", "v1.2.3-rc.1",
			[]string{"v1", "2", "3", "rc", "1"}},
		{"trailing_punct", "invoice---", []string{"invoice"}},
		{"leading_punct", "---invoice", []string{"invoice"}},
		{"digit_only", "12345", []string{"12345"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, EscapeTSQueryTerm(tc.in), "EscapeTSQueryTerm(%q)", tc.in)
		})
	}
}

func TestSQLiteFTSExpr(t *testing.T) {
	tests := []struct {
		name      string
		terms     []string
		separator string
		want      string
	}{
		{"and_terms", []string{"security", "alert"}, " ", `"security"* "alert"*`},
		{"or_terms", []string{"sam", "weekly digest"}, " OR ", `"sam"* OR "weekly digest"*`},
		{"drops_tokenless_and_non_indexed_symbols", []string{"hello", "-", "!!!", "---", "©", "world"}, " ", `"hello"* "world"*`},
		{"all_tokenless_returns_empty", []string{"-", "---", "!!!", "©", "   \t\u00a0"}, " OR ", ""},
		{"escapes_quotes_and_strips_stars", []string{`a"b*c`}, " ", `"a""bc"*`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, SQLiteFTSExpr(tc.terms, tc.separator))
		})
	}
}

func TestSQLiteFTSExcludeExpr(t *testing.T) {
	tests := []struct {
		name  string
		terms []string
		want  string
	}{
		{"or_terms", []string{"sam", "weekly digest"}, `"sam"* OR "weekly digest"*`},
		{"drops_ascii_punctuation_and_whitespace", []string{"-", "---", "!!!", "   \t\u00a0"}, ""},
		{"preserves_unicode61_post61_emoji", []string{"🫨"}, `"🫨"*`},
		{"preserves_unicode61_emoji_with_ascii_punct", []string{"!!!", "🫨", "sam"}, `"🫨"* OR "sam"*`},
		{"escapes_quotes_and_strips_stars", []string{`a"b*c`}, `"a""bc"*`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, SQLiteFTSExcludeExpr(tc.terms))
		})
	}
}

func TestPostgreSQLSearchExcludeClauses(t *testing.T) {
	var args []any
	clauses := PostgreSQLSearchExcludeClauses([]string{"sam", "weekly digest", "---"}, false, func(v any) string {
		args = append(args, v)
		return "?"
	})
	assert.Len(t, clauses, 2)
	assert.Equal(t, []any{"sam:*", "weekly & digest:*"}, args)
	assert.Contains(t, clauses[0], "NOT COALESCE(")
	assert.Contains(t, clauses[1], "weekly <-> digest:*")

	// Body-only exclusions scope to weight D / search_fts_fields[5].
	var bodyArgs []any
	bodyClauses := PostgreSQLSearchExcludeClauses([]string{"sam"}, true, func(v any) string {
		bodyArgs = append(bodyArgs, v)
		return "?"
	})
	assert.Len(t, bodyClauses, 1)
	assert.Equal(t, []any{"sam:*"}, bodyArgs)
	assert.Contains(t, bodyClauses[0], "sam:*D")
}

func TestFoldFTSText(t *testing.T) {
	tests := []struct {
		name     string
		in       string
		wantFold string
		tokens   map[string]string // folded token -> exact slice in original string
	}{
		{
			name:     "nfc_accents",
			in:       "Café Réunion résumé!",
			wantFold: "cafe reunion resume ",
			tokens: map[string]string{
				"cafe":    "Café",
				"reunion": "Réunion",
				"resume":  "résumé",
			},
		},
		{
			name:     "nfd_decomposed",
			in:       "Re\u0301union and re\u0301sume\u0301",
			wantFold: "reunion and resume",
			tokens: map[string]string{
				"reunion": "Re\u0301union",
				"resume":  "re\u0301sume\u0301",
			},
		},
		{
			name:     "special_letters_and_ligatures",
			in:       "Straße ﬁle Øyvind ОТЧЁТ",
			wantFold: "strasse file oyvind отчет",
			tokens: map[string]string{
				"strasse": "Straße",
				"file":    "ﬁle",
				"oyvind":  "Øyvind",
				"отчет":   "ОТЧЁТ",
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			folded, offsets := FoldFTSText(tc.in)
			assert.Equal(t, tc.wantFold, folded)
			require.Len(t, offsets, len(folded)+1)
			assert.Equal(t, 0, offsets[0])
			assert.Equal(t, len(tc.in), offsets[len(folded)])
			for i := 1; i < len(offsets); i++ {
				assert.LessOrEqual(t, offsets[i-1], offsets[i], "offsets must be monotonic at %d", i)
			}
			for tok, wantOrig := range tc.tokens {
				idx := strings.Index(folded, tok)
				require.NotEqual(t, -1, idx, "folded text %q missing token %q", folded, tok)
				gotOrig := tc.in[offsets[idx]:offsets[idx+len(tok)]]
				assert.Equal(t, wantOrig, gotOrig, "token %q original slice", tok)
			}
		})
	}
}
