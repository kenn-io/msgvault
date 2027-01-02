package querydialect

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// TestSQLiteBuildFTSTerm asserts the SQLite dialect renders a
// dialect-neutral term slice into an FTS5 MATCH argument: each term is
// double-quote-wrapped with a trailing "*" for prefix matching, embedded
// double-quotes are doubled (FTS5 escaping that neutralizes operator
// injection), and stray "*" inside a term is stripped. This is the
// injection-relevant check that keeps
// dialect.go's FTS5 escaping (quote-doubling, star-stripping) under
// direct test now that the hybrid path renders terms per-dialect.
func TestSQLiteBuildFTSTerm(t *testing.T) {
	t.Parallel()
	d := SQLite{}

	cases := []struct {
		name    string
		terms   []string
		wantArg string
	}{
		{
			name:    "plain terms quote-wrapped and prefix-matched",
			terms:   []string{"security", "alert"},
			wantArg: `"security"* "alert"*`,
		},
		{
			name:    "embedded double-quote doubled",
			terms:   []string{`a"b`},
			wantArg: `"a""b"*`,
		},
		{
			name:    "stray star stripped",
			terms:   []string{"a*b"},
			wantArg: `"ab"*`,
		},
		{
			name:    "unspaced script segmented without trailing wildcard",
			terms:   []string{"東京"},
			wantArg: "\"東\x1f京\"",
		},
		{
			name:    "unspaced script followed by latin keeps prefix wildcard",
			terms:   []string{"東京exam"},
			wantArg: "\"東\x1f京\x1fexam\"*",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			expr, arg := d.BuildFTSTerm(tc.terms)
			assert.Equal("messages_fts MATCH ?", expr)
			assert.Equal(tc.wantArg, arg)
		})
	}
}

func TestBuildFTSBodyTermScopesExactBodyField(t *testing.T) {
	t.Parallel()
	t.Run("SQLite body column", func(t *testing.T) {
		expr, arg := (SQLite{}).BuildFTSBodyTerm([]string{"foo", "bar"})
		assert.Equal(t, "messages_fts MATCH ?", expr)
		assert.Equal(t, `body : ("foo"* "bar"*)`, arg)
	})
}

func TestSQLiteBuildFTSExclude(t *testing.T) {
	t.Parallel()
	d := SQLite{}

	exclExpr, exclArgs := d.BuildFTSExclude([]string{"sam", "weekly digest", "---"})
	assert.Equal(t, "m.id NOT IN (SELECT rowid FROM messages_fts WHERE messages_fts MATCH ?)", exclExpr)
	assert.Equal(t, []any{`"sam"* OR "weekly digest"*`}, exclArgs)

	emptyExpr, emptyArgs := d.BuildFTSExclude([]string{"---", "!!!"})
	assert.Empty(t, emptyExpr)
	assert.Nil(t, emptyArgs)

	bodyExclExpr, bodyExclArgs := d.BuildFTSBodyExclude([]string{"sam"})
	assert.Equal(t, "m.id NOT IN (SELECT rowid FROM messages_fts WHERE messages_fts MATCH ?)", bodyExclExpr)
	assert.Equal(t, []any{`body : ("sam"*)`}, bodyExclArgs)
}
