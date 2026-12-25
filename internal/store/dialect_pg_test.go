package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"net/url"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPostgreSQLDialect_Rebind(t *testing.T) {
	d := &PostgreSQLDialect{}
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "empty query",
			in:   "",
			want: "",
		},
		{
			name: "no placeholders",
			in:   "SELECT 1",
			want: "SELECT 1",
		},
		{
			name: "single placeholder",
			in:   "SELECT * FROM t WHERE id = ?",
			want: "SELECT * FROM t WHERE id = $1",
		},
		{
			name: "multiple placeholders",
			in:   "INSERT INTO t (a, b, c) VALUES (?, ?, ?)",
			want: "INSERT INTO t (a, b, c) VALUES ($1, $2, $3)",
		},
		{
			name: "placeholder inside quoted string is not converted",
			in:   "SELECT * FROM t WHERE name = 'what?' AND id = ?",
			want: "SELECT * FROM t WHERE name = 'what?' AND id = $1",
		},
		{
			name: "multiple quoted strings",
			in:   "SELECT * FROM t WHERE a = 'foo?' AND b = 'bar?' AND c = ?",
			want: "SELECT * FROM t WHERE a = 'foo?' AND b = 'bar?' AND c = $1",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, d.Rebind(tc.in), "Rebind(%q)", tc.in)
		})
	}
}

func TestPostgreSQLDialect_InsertOrIgnore(t *testing.T) {
	d := &PostgreSQLDialect{}
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "complete statement gets ON CONFLICT DO NOTHING",
			in:   "INSERT OR IGNORE INTO t (a) VALUES (?)",
			want: "INSERT INTO t (a) VALUES (?) ON CONFLICT DO NOTHING",
		},
		{
			name: "multi-value complete statement",
			in:   "INSERT OR IGNORE INTO t (a, b) VALUES (?, ?)",
			want: "INSERT INTO t (a, b) VALUES (?, ?) ON CONFLICT DO NOTHING",
		},
		{
			name: "prefix-only (ends with VALUES ) leaves suffix to caller",
			in:   "INSERT OR IGNORE INTO message_labels (message_id, label_id) VALUES ",
			want: "INSERT INTO message_labels (message_id, label_id) VALUES ",
		},
		{
			name: "INSERT ... SELECT gets ON CONFLICT DO NOTHING",
			in:   "INSERT OR IGNORE INTO collection_sources (collection_id, source_id) SELECT ?, id FROM sources",
			want: "INSERT INTO collection_sources (collection_id, source_id) SELECT ?, id FROM sources ON CONFLICT DO NOTHING",
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, d.InsertOrIgnore(tc.in), "InsertOrIgnore(%q)", tc.in)
		})
	}
}

func TestPostgreSQLDialect_FTSSearchClause(t *testing.T) {
	assert := assert.New(t)
	d := &PostgreSQLDialect{}
	_, _, orderBy, orderArgCount := d.FTSSearchClause(false, []string{"foo-bar"})
	assert.Equal("-ts_rank(ARRAY[0.1, 0.1, 0.4, 1.0]::real[], m.search_fts, to_tsquery('simple', ?))", orderBy)
	assert.Equal(1, orderArgCount)
}

type recordingFTSQuerier struct {
	query string
	args  []any
	all   []string
}

func (q *recordingFTSQuerier) Exec(query string, args ...any) (sql.Result, error) {
	q.query = query
	q.args = args
	q.all = append(q.all, query)
	return driver.RowsAffected(1), nil
}

func (*recordingFTSQuerier) QueryRow(string, ...any) *sql.Row {
	panic("unexpected QueryRow")
}

func TestPostgreSQLDialect_FTSVectorWeights(t *testing.T) {
	assert := assert.New(t)
	vector, _ := pgFTSVector(FTSDoc{
		MessageID: 1,
		Subject:   "subject",
		Body:      "body",
		FromAddr:  "from@example.com",
		ToAddrs:   "to@example.com",
		CcAddrs:   "cc@example.com",
	})

	assert.Contains(vector, "setweight(to_tsvector('simple', COALESCE($2, '')", "subject vector")
	assert.Contains(vector, "), 'A')", "subject weight")
	assert.Contains(vector, "setweight(to_tsvector('simple', COALESCE($4, '')", "sender vector")
	assert.Contains(vector, "), 'B')", "sender weight")
	assert.Contains(vector, "setweight(to_tsvector('simple', COALESCE($5, '')", "to vector")
	assert.Contains(vector, "setweight(to_tsvector('simple', COALESCE($6, '')", "cc vector")
	assert.Contains(vector, "), 'C')", "recipient weight")
	assert.Contains(vector, "setweight(to_tsvector('simple', COALESCE($3, '')", "body vector")
	assert.Contains(vector, "), 'D')", "body weight")
}

func TestPostgreSQLDialect_FTSNeedsBackfillSQLUsesLiteralVersion(t *testing.T) {
	sql := postgresFTSNeedsBackfillSQL()
	assert.Contains(t, sql, "indexing_version IS DISTINCT FROM 3")
	assert.NotContains(t, sql, "$1", "partial-index predicate must remain plan-time provable")
}

func TestPostgreSQLDialect_EnsureFTSIndexUsesVersionedStalePredicate(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	d := &PostgreSQLDialect{}
	q := &recordingFTSQuerier{}
	require.NoError(d.EnsureFTSIndex(q), "EnsureFTSIndex")
	assert.Contains(q.all[1], "idx_messages_search_fts_stale_v3")
	assert.Contains(q.all[1], "indexing_version IS DISTINCT FROM 3")
}

func TestPostgreSQLDialect_InsertOrIgnorePrefix(t *testing.T) {
	d := &PostgreSQLDialect{}
	in := "INSERT OR IGNORE INTO message_labels (message_id, label_id) VALUES "
	want := "INSERT INTO message_labels (message_id, label_id) VALUES "
	assert.Equal(t, want, d.InsertOrIgnorePrefix(in), "InsertOrIgnorePrefix(%q)", in)
}

func TestPostgresFoldFunctionFallbacks(t *testing.T) {
	assert.Contains(t, postgresFoldFunctionSQL("SQL_ASCII", false), "RETURN lower(value)")
	noICU := postgresFoldFunctionSQL("UTF8", false)
	assert.Contains(t, noICU, "translate(lower(value)")
	assert.NotContains(t, noICU, "und-x-icu")
	assert.Contains(t, noICU, "É")
	if !IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")) {
		return
	}
	ctx := t.Context()
	adminDB, err := sql.Open("pgx", os.Getenv("MSGVAULT_TEST_DB"))
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, adminDB.Close()) })
	var name string
	require.NoError(t, adminDB.QueryRowContext(ctx,
		`SELECT 'msgvault_noicu_' || substr(md5(random()::text), 1, 12)`).Scan(&name))
	_, err = adminDB.ExecContext(ctx,
		`CREATE DATABASE `+name+` ENCODING 'UTF8' LC_COLLATE 'C' LC_CTYPE 'C' TEMPLATE template0`)
	require.NoError(t, err)
	t.Cleanup(func() {
		_, err := adminDB.ExecContext(context.WithoutCancel(ctx), `DROP DATABASE `+name+` WITH (FORCE)`)
		assert.NoError(t, err)
	})
	target, err := url.Parse(os.Getenv("MSGVAULT_TEST_DB"))
	require.NoError(t, err)
	target.Path = "/" + name
	db, err := sql.Open("pgx", target.String())
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, db.Close()) })
	_, err = db.ExecContext(ctx, noICU)
	require.NoError(t, err)
	var folded string
	require.NoError(t, db.QueryRowContext(ctx, `SELECT msgvault_fold('École')`).Scan(&folded))
	assert.Equal(t, "ecole", folded)
}
