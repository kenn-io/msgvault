package query

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query/querydialect"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

// Wrapping the dialect selects the historical scan path without changing its
// SQL semantics. EXPLAIN separately proves the other engine uses trigram MATCH.
type metadataScanDialect struct{ querydialect.SQLite }

func metadataSearchDB(tb testing.TB) *sql.DB {
	tb.Helper()
	dbtest.SkipIfPostgres(tb, "SQLite fixtures require SQLite")
	st, err := store.OpenForTest(tb.Context(), filepath.Join(tb.TempDir(), "metadata.db"))
	require.NoError(tb, err)
	tb.Cleanup(func() { require.NoError(tb, st.Close()) })
	require.NoError(tb, st.InitSchema())
	_, err = st.DB().ExecContext(tb.Context(), `INSERT INTO sources(id,source_type,identifier) VALUES(1,'gmail','archive@example.org');
 INSERT INTO conversations(id,source_id,source_conversation_id,conversation_type) VALUES(1,1,'synthetic-thread','email_thread');
 INSERT INTO participants(id,email_address,display_name,phone_number) VALUES(1,'contact@example.org','ÉCOLE Contact','+15550001111');
 INSERT INTO messages(id,conversation_id,source_id,message_type,source_message_id,subject,snippet,sent_at,sender_id)
 VALUES(1,1,1,'email','synthetic-1','prefix Needle suffix','preview','2024-01-01',NULL),
 (2,1,1,'email','synthetic-2','other','snippet needle','2024-01-02',NULL),
 (3,1,1,'email','synthetic-3','direct sender','other','2024-01-03',1),
 (4,1,1,'email','synthetic-4','recipient','other','2024-01-04',NULL);
 INSERT INTO message_recipients(id,message_id,participant_id,recipient_type,display_name) VALUES(1,4,1,'to','Occurrence Alias');`)
	require.NoError(tb, err)
	return st.DB()
}

// searchResultsSQL is the SQL executeSearchQuery runs on SQLite.
func searchResultsSQL(pageSource, whereClause string) string {
	engine := &SQLiteEngine{dialect: querydialect.SQLite{}}
	page, _ := engine.pageIDs(pageSource, whereClause, newestFirstOrder, nil, 0, 0)
	return searchPageSQL(page, newestFirstOrder, false)
}

func metadataPlan(t *testing.T, e *SQLiteEngine, q *search.Query) string {
	t.Helper()
	conditions, args, join := e.buildFilteredMetadataSearchQueryParts(t.Context(), q, MessageFilter{})
	return dbtest.ExplainQueryPlan(t, e.db, searchResultsSQL(join, strings.Join(conditions, " AND ")), append(args, 50, 0)...)
}

func TestMetadataSearchIndexedPlan(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	e := NewSQLiteEngine(metadataSearchDB(t))
	for _, q := range []*search.Query{{TextTerms: []string{"eedle"}}, {TextTerms: []string{"ÉCOLE"}, AccountIDs: []int64{1}}} {
		plan := metadataPlan(t, e, q)
		assert.NotRegexp(`(?m)^SCAN m(?: |$)`, plan)
		assert.Contains(plan, "messages_metadata_fts VIRTUAL TABLE INDEX")
		assert.Contains(plan, "participants_metadata_fts VIRTUAL TABLE INDEX")
		assert.Contains(plan, "recipients_metadata_fts VIRTUAL TABLE INDEX")
		if len(q.AccountIDs) > 0 {
			assert.Contains(plan, "source_id=? AND rowid=?")
		}
	}
	for _, q := range []*search.Query{search.Parse("after:2024-01-01 needle"), search.Parse("from:contact@example.org needle"), search.Parse("conversation_id:1 needle"), {TextTerms: []string{"ee"}}, {TextTerms: []string{"e\u0301x"}}} {
		assert.NotContains(metadataPlan(t, e, q), "messages_metadata_fts VIRTUAL TABLE INDEX")
	}
}

func TestMetadataSearchLiteralFields(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	e := NewSQLiteEngine(metadataSearchDB(t))
	for _, tc := range []struct {
		term string
		want []int64
	}{
		{"eedle", []int64{2, 1}}, {"ÉCOLE", []int64{4, 3}}, {"00011", []int64{4, 3}}, {"rrence", []int64{4}},
	} {
		got, err := e.SearchFast(t.Context(), &search.Query{TextTerms: []string{tc.term}}, MessageFilter{}, 50, 0)
		require.NoError(err)
		var ids []int64
		for _, m := range got {
			ids = append(ids, m.ID)
		}
		assert.Equal(tc.want, ids, tc.term)
		count, err := e.SearchFastCount(t.Context(), &search.Query{TextTerms: []string{tc.term}}, MessageFilter{})
		require.NoError(err)
		assert.Equal(int64(len(tc.want)), count)
	}
}

func TestMetadataSearchUnavailableIndex(t *testing.T) {
	t.Parallel()
	for _, damage := range []string{`DROP TABLE recipients_metadata_fts`, `DELETE FROM archive_metadata WHERE key='metadata_fts_version'`, `UPDATE archive_metadata SET value='0' WHERE key='metadata_fts_version'`} {
		t.Run(damage, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			db := metadataSearchDB(t)
			_, err := db.ExecContext(t.Context(), damage)
			require.NoError(err)
			e := NewSQLiteEngine(db)
			assert.NotContains(metadataPlan(t, e, &search.Query{TextTerms: []string{"needle"}}), "messages_metadata_fts VIRTUAL TABLE INDEX")
			got, err := e.SearchFast(t.Context(), &search.Query{TextTerms: []string{"needle"}}, MessageFilter{}, 50, 0)
			require.NoError(err)
			assert.Len(got, 2)
		})
	}
	db := metadataSearchDB(t)
	e := NewSQLiteEngine(db)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := e.SearchFast(ctx, &search.Query{TextTerms: []string{"needle"}}, MessageFilter{}, 50, 0)
	require.ErrorIs(t, err, context.Canceled)
	assert.Contains(t, metadataPlan(t, e, &search.Query{TextTerms: []string{"needle"}}), "messages_metadata_fts VIRTUAL TABLE INDEX", "cancelled probe must retry")
}

// A setup without FTS5 removes the readiness marker and stops index
// maintenance while a long-running engine may already be using the index.
func TestMetadataSearchStopsUsingDisabledIndex(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	db := metadataSearchDB(t)
	e := NewSQLiteEngine(db)
	needle := &search.Query{TextTerms: []string{"needle"}}
	require.Contains(metadataPlan(t, e, needle), "messages_metadata_fts VIRTUAL TABLE INDEX")
	_, err := db.ExecContext(t.Context(), `DELETE FROM archive_metadata WHERE key='metadata_fts_version';
 DROP TRIGGER messages_metadata_fts_insert;
 INSERT INTO messages(id,conversation_id,source_id,message_type,source_message_id,subject,snippet,sent_at)
 VALUES(5,1,1,'email','synthetic-5','unindexed needle','other','2024-01-05');`)
	require.NoError(err)
	assert.NotContains(metadataPlan(t, e, needle), "messages_metadata_fts VIRTUAL TABLE INDEX")
	got, err := e.SearchFast(t.Context(), needle, MessageFilter{}, 50, 0)
	require.NoError(err)
	var ids []int64
	for _, m := range got {
		ids = append(ids, m.ID)
	}
	assert.Equal([]int64{5, 2, 1}, ids)
}

// The real SQLite authorizer lets cancellation land at a particular query
// phase without a throughput race or a fake database implementation.
func TestMetadataSearchCancellationDuringAggregates(t *testing.T) {
	t.Parallel()
	for _, phase := range []string{"count", "sum"} {
		t.Run(phase, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			db := metadataSearchDB(t)
			db.SetMaxOpenConns(1)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			conn, err := db.Conn(t.Context())
			require.NoError(err)
			fired := false
			require.NoError(conn.Raw(func(driverConn any) error {
				sqliteConn, ok := sqliteutil.SQLiteConnection(driverConn)
				require.True(ok)
				sqliteConn.RegisterAuthorizer(func(op int, _, function, _ string) int {
					if op == sqlite3.SQLITE_FUNCTION && function == phase {
						fired = true
						cancel()
					}
					return sqlite3.SQLITE_OK
				})
				return nil
			}))
			require.NoError(conn.Close())
			e := NewEngineWithDialect(db, metadataScanDialect{})
			got, err := e.SearchFastWithStats(ctx, &search.Query{TextTerms: []string{"needle"}}, "", MessageFilter{}, ViewSenders, 50, 0)
			assert.True(fired, "real count/stat statement must run")
			assert.Nil(got, "cancellation must not look like partial success")
			assert.ErrorIs(err, context.Canceled)
		})
	}
}
