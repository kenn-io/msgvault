package sqldialect

import (
	"testing"

	"github.com/stretchr/testify/assert"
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
		{"unicode_kept", "café", []string{"café"}},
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

func TestUnspacedScriptSegmentation(t *testing.T) {
	t.Run("EscapeTSQueryTerm", func(t *testing.T) {
		tests := []struct {
			name string
			in   string
			want []string
		}{
			{"japanese_kanji", "東京駅", []string{"東", "京", "駅"}},
			{"japanese_katakana_prolonged", "ラーメン", []string{"ラ", "ー", "メ", "ン"}},
			{"chinese", "项目预算", []string{"项", "目", "预", "算"}},
			{"mixed_digits_and_cjk", "2026年東京駅", []string{"2026", "年", "東", "京", "駅"}},
			{"mixed_cjk_and_latin", "café@東京.exam", []string{"café", "東", "京", "exam"}},
			{"thai_clusters", "กรุงเทพ", []string{"ก", "รุ", "ง", "เ", "ท", "พ"}},
			{"lao_clusters", "ວຽງຈັນ", []string{"ວ", "ຽ", "ງ", "ຈັ", "ນ"}},
			{"khmer_clusters", "ភ្នំពេញ", []string{"ភ្", "នំ", "ពេ", "ញ"}},
			{"myanmar_clusters", "မြန်မာ", []string{"မြ", "န်", "မာ"}},
			{"latin_combining_mark_stays_separator", "cafe\u0301teria", []string{"cafe", "teria"}},
		}
		for _, tc := range tests {
			t.Run(tc.name, func(t *testing.T) {
				assert.Equal(t, tc.want, EscapeTSQueryTerm(tc.in))
			})
		}
	})

	t.Run("SegmentSQLiteFTSText_idempotent_and_exact_roundtrip", func(t *testing.T) {
		inputs := []string{
			"明日の会議は東京駅で行います",
			"今年的项目预算报告",
			"東京 大阪",
			"2026年東京駅",
			"ការប្រជុំនៅភ្នំពេញ",
			"การประชุมที่กรุงเทพ",
			"ການປະຊຸມຢູ່ວຽງຈັນ",
			"plain ascii text",
		}
		for _, in := range inputs {
			seg := SegmentSQLiteFTSText(in)
			assert.Equal(t, seg, SegmentSQLiteFTSText(seg), "idempotent for %q", in)
			assert.Equal(t, in, StripSQLiteFTSSeparator(seg), "strip roundtrip for %q", in)
		}
		assert.Equal(t, "東\x1f京 大\x1f阪", SegmentSQLiteFTSText("東京 大阪"))
		assert.Equal(t, "2026\x1f年\x1f東\x1f京\x1f駅", SegmentSQLiteFTSText("2026年東京駅"))
		assert.Equal(t, "ភ្\x1fនំ\x1fពេ\x1fញ", SegmentSQLiteFTSText("ភ្នំពេញ"))
	})

	t.Run("QuoteSQLiteFTSTerm_and_TSQuery_boundary_rules", func(t *testing.T) {
		assert.Equal(t, `"東`+"\x1f"+`京"`, QuoteSQLiteFTSTerm("東京"))
		assert.Equal(t, `"東`+"\x1f"+`京`+"\x1f"+`exam"*`, QuoteSQLiteFTSTerm("東京exam"))
		assert.Equal(t, `"café@東`+"\x1f"+`京.exam"*`, QuoteSQLiteFTSTerm("café@東京.exam"))
		assert.Equal(t, "東 & 京", TSQuery([]string{"東京"}, "", " & "))
		assert.Equal(t, "(東 <-> 京)", TSQuery([]string{"東京"}, "", " <-> "))
		assert.Equal(t, "(東 <-> 京 <-> exam:*)", TSQuery([]string{"東京exam"}, "", " <-> "))
		assert.Equal(t, " 東 京 ", PostgreSQLCanonicalPattern("東京"))
		assert.Equal(t, " 東 京 exam", PostgreSQLCanonicalPattern("東京exam"))
	})

	t.Run("offsets_map_back_to_original_bytes", func(t *testing.T) {
		src := "明日の東京駅で2026年"
		seg, segOffsets := SegmentSQLiteFTSTextWithOffsets(src)
		assert.Len(t, segOffsets, len(seg)+1)
		assert.Equal(t, 0, segOffsets[0])
		assert.Equal(t, len(src), segOffsets[len(seg)])

		folded, foldOffsets := FoldFTSText(src)
		assert.Len(t, foldOffsets, len(folded)+1)
		assert.Equal(t, 0, foldOffsets[0])
		assert.Equal(t, len(src), foldOffsets[len(folded)])

		// Verify a slice around "東京" in both maps back verbatim to "東京".
		segIdx := len("明\x1f日\x1fの\x1f")
		segLen := len("東\x1f京")
		assert.Equal(t, "東京", src[segOffsets[segIdx]:segOffsets[segIdx+segLen]])

		foldIdx := len("明 日 の ")
		foldLen := len("東 京")
		assert.Equal(t, "東京", src[foldOffsets[foldIdx]:foldOffsets[foldIdx+foldLen]])
	})
}
