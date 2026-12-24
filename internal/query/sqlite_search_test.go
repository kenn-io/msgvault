package query

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
	"go.kenn.io/msgvault/internal/testutil/ptr"
)

func TestRankDuringBackfill(t *testing.T) {
	env := newTestEnv(t)
	env.EnableFTS()
	var probes atomic.Int32
	env.Engine.SetFTSSearchReady(func() bool { return probes.Add(1) > 1 })
	q := search.Parse("World")
	q.SortRelevance = true
	assert.NotEmpty(t, env.MustSearch(q, 100, 0))
}

func TestSearchPipeOR(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	env := newTestEnv(t)
	_, err := env.DB.ExecContext(t.Context(), `UPDATE message_bodies SET body_text = CASE message_id WHEN 1 THEN 'alpha beta' WHEN 2 THEN 'gamma' ELSE 'ordinary body' END`)
	requirements.NoError(err)
	env.EnableFTS()
	t.Run("empty FTS term", func(t *testing.T) {
		assertMessageIDs(t, env.MustSearch(search.ParseOR("!!! | subject:final"), 100, 0), []int64{5})
	})
	t.Run("parent AccountAddrs", func(t *testing.T) {
		require := require.New(t)
		db := dbtest.NewTestDB(t, "../store/schema.sql")
		source := db.AddSource(dbtest.SourceOpts{Identifier: "test@example.com"})
		conversation := db.AddConversation(dbtest.ConversationOpts{SourceID: source})
		_, err := db.DB.ExecContext(t.Context(), `INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, subject, account_address, account_path)
			VALUES (?, ?, 'work@example.org', 'email', 'invoice', 'work@example.org', 'inbound'), (?, ?, 'other@example.org', 'email', 'invoice', 'other@example.org', 'inbound')`, source, conversation, source, conversation)
		require.NoError(err)
		q := search.ParseOR("account:other@example.org | subject:invoice")
		q.AccountAddrs = []string{"work@example.org"}
		rows, err := NewSQLiteEngine(db.DB).SearchFast(t.Context(), q, MessageFilter{}, 100, 0)
		require.NoError(err)
		require.Len(rows, 1)
		assert.Equal(t, []string{"work@example.org"}, []string{rows[0].SourceMessageID})
	})
	q := search.ParseOR("alpha beta | gamma")
	rows := env.MustSearch(q, 100, 0)
	assertMessageIDs(t, rows, []int64{1, 2})
	_, err = env.DB.ExecContext(t.Context(), `DELETE FROM messages_fts WHERE rowid = 3`)
	requirements.NoError(err)
	rows = env.MustSearch(search.ParseOR("from:alice@example.com | gamma"), 100, 0)
	assertMessageIDs(t, rows, []int64{1, 2, 3})
	q.AccountIDs = []int64{999}
	assertions.Empty(env.MustSearch(q, 100, 0))
	q.AccountIDs = []int64{1}
	assertMessageIDs(t, env.MustSearch(q, 100, 0), []int64{1, 2})
	env.MarkDeletedByID(2)
	q.DeletionScope = search.DeletionScopeActive
	assertMessageIDs(t, env.MustSearch(q, 100, 0), []int64{1})
	q.DeletionScope = search.DeletionScopeDeleted
	assertMessageIDs(t, env.MustSearch(q, 100, 0), []int64{2})
	q.DeletionScope = search.DeletionScopeAny
	targets, err := env.Engine.GetDeletionTargetsBySearch(env.Ctx, q, MessageFilter{}, DeletionSearchDeep)
	requirements.NoError(err)
	ids := make([]int64, len(targets))
	for i, target := range targets {
		ids[i] = target.MessageID
	}
	assertions.ElementsMatch([]int64{1}, ids)
}

func TestSearchPipeORDateOrder(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	dbtest.SkipIfPostgres(t, "SQLite fixtures require SQLite")
	db := dbtest.NewTestDB(t, "../store/schema.sql")
	source := db.AddSource(dbtest.SourceOpts{Identifier: "work@example.org"})
	conversation := db.AddConversation(dbtest.ConversationOpts{SourceID: source, Title: "Staging"})
	_, err := db.DB.ExecContext(t.Context(), `INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, subject, sent_at)
		VALUES (?, ?, 'message-1', 'email', 'first', '2026-01-01'), (?, ?, 'message-2', 'email', 'second', '2026-01-02')`, source, conversation, source, conversation)
	require.NoError(err)
	rows, err := NewSQLiteEngine(db.DB).SearchFast(t.Context(), search.ParseOR("subject:first | subject:second"), MessageFilter{}, 100, 0)
	require.NoError(err)
	require.Len(rows, 2)
	assert.Equal(t, []string{"message-2", "message-1"}, []string{rows[0].SourceMessageID, rows[1].SourceMessageID})
}

func TestSearch_Filters(t *testing.T) {
	t.Parallel()
	after := ptr.Date(2024, 2, 1)
	before := ptr.Date(2024, 3, 1)
	largerThan := int64(2500)

	tests := []struct {
		name      string
		query     *search.Query
		wantCount int
		setup     func(*testEnv)
		validator func(MessageSummary) bool
		validDesc string
	}{
		{
			name:      "WithoutFTS",
			query:     &search.Query{TextTerms: []string{"Hello"}},
			wantCount: 2,
		},
		{
			name:      "FromFilter",
			query:     &search.Query{FromAddrs: []string{"alice@example.com"}},
			wantCount: 3,
			validator: func(m MessageSummary) bool { return m.FromEmail == "alice@example.com" },
			validDesc: "FromEmail=alice@example.com",
		},
		{
			name:      "LabelFilter",
			query:     &search.Query{Labels: []string{"Work"}},
			wantCount: 2,
		},
		{
			name:      "LabelFilter_CaseInsensitive",
			query:     &search.Query{Labels: []string{"work"}},
			wantCount: 2,
		},
		{
			name:      "LabelFilter_Substring",
			query:     &search.Query{Labels: []string{"wor"}},
			wantCount: 2, // matches "Work"
		},
		{
			name:      "DateRangeFilter",
			query:     &search.Query{AfterDate: &after, BeforeDate: &before},
			wantCount: 2,
		},
		{
			name:      "HasAttachment",
			query:     &search.Query{HasAttachment: new(true)},
			wantCount: 2,
			validator: func(m MessageSummary) bool { return m.HasAttachments },
			validDesc: "HasAttachments=true",
		},
		{
			name:      "CombinedFilters",
			query:     &search.Query{FromAddrs: []string{"alice@example.com"}, Labels: []string{"Work"}},
			wantCount: 1,
		},
		{
			name:      "ConversationIDFilter",
			query:     &search.Query{ConversationIDs: []int64{1, 104}},
			wantCount: 4,
			setup: func(env *testEnv) {
				_, err := env.DB.ExecContext(t.Context(), `
					INSERT INTO conversations (
						id, source_id, source_conversation_id, conversation_type, title
					) VALUES
						(104, 1, 'thread104', 'email_thread', 'Included thread'),
						(105, 1, 'thread105', 'email_thread', 'Excluded thread');
					UPDATE messages SET conversation_id = 104 WHERE id = 4;
					UPDATE messages SET conversation_id = 105 WHERE id = 5;
				`)
				require.NoError(t, err, "seed conversation filter scope")
			},
			validator: func(m MessageSummary) bool {
				return m.ConversationID == 1 || m.ConversationID == 104
			},
			validDesc: "ConversationID is in requested scope",
		},
		{
			name:      "SizeFilter",
			query:     &search.Query{LargerThan: new(largerThan)},
			wantCount: 1,
			validator: func(m MessageSummary) bool { return m.SizeEstimate > largerThan },
			validDesc: "SizeEstimate>2500",
		},
		{
			name:      "EmptyQuery",
			query:     &search.Query{},
			wantCount: 5,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			env := newTestEnv(t)
			if tc.setup != nil {
				tc.setup(env)
			}
			results := assertSearchCount(t, env, tc.query, tc.wantCount)
			if tc.validator != nil {
				assertAllResults(t, results, tc.validDesc, tc.validator)
			}
		})
	}
}

func TestSearch_CaseInsensitiveFallback(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	if env.Engine.hasFTSTable(env.Ctx) {
		t.Skip("FTS is available; this test covers the non-FTS fallback path")
	}

	q := &search.Query{TextTerms: []string{"hello"}}
	assertSearchCount(t, env, q, 2)

	q = &search.Query{TextTerms: []string{"WORLD"}}
	results := assertSearchCount(t, env, q, 1)

	if len(results) > 0 {
		assert.Equal(t, "Hello World", results[0].Subject)
	}
}

func TestSearch_SubjectTermsCaseInsensitive(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	if env.Engine.hasFTSTable(env.Ctx) {
		t.Skip("FTS is available; this test covers the non-FTS fallback path")
	}

	q := &search.Query{SubjectTerms: []string{"HELLO"}}
	assertSearchCount(t, env, q, 2)
}

func TestSearch_WithFTS(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	env.EnableFTS()

	q := &search.Query{TextTerms: []string{"World"}}
	results := assertSearchCount(t, env, q, 1)

	require.NotEmpty(t, results)
	assert.Equal(t, "Hello World", results[0].Subject)
}

func TestSearch_MessageTypeFilter(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	env := newTestEnv(t)
	aliceID := env.MustLookupParticipant("alice@example.com")
	bobID := env.MustLookupParticipant("bob@company.org")
	smsID := env.AddMessage(dbtest.MessageOpts{
		Subject: "lunch plan",
		SentAt:  "2024-04-10 10:00:00",
		FromID:  aliceID,
		ToIDs:   []int64{bobID},
	})
	emailID := env.AddMessage(dbtest.MessageOpts{
		Subject: "lunch receipt",
		SentAt:  "2024-04-11 10:00:00",
		FromID:  aliceID,
		ToIDs:   []int64{bobID},
	})
	_, err := env.DB.ExecContext(t.Context(), `UPDATE messages SET message_type = 'sms' WHERE id = ?`, smsID)
	require.NoError(err, "set sms message_type")
	_, err = env.DB.ExecContext(t.Context(), `UPDATE messages SET message_type = 'email' WHERE id = ?`, emailID)
	require.NoError(err, "set email message_type")

	results := env.MustSearch(search.Parse("message_type:sms"), 100, 0)
	require.Len(results, 1, "filter-only message_type search")
	assert.Equal(smsID, results[0].ID)
	assert.Equal("sms", results[0].MessageType)

	env.EnableFTS()
	results = env.MustSearch(search.Parse("message_type:sms lunch"), 100, 0)
	require.Len(results, 1, "message_type must scope FTS search")
	assert.Equal(smsID, results[0].ID)
	assert.Equal("sms", results[0].MessageType)
}

func TestSearch_FromNameWithApostrophe(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	dana := env.AddParticipant(dbtest.ParticipantOpts{
		Email: new("dana.o'neil@example.test"),
	})
	otto := env.AddParticipant(dbtest.ParticipantOpts{
		Email: new("otto@example.test"),
	})
	danaMessage := env.AddMessage(dbtest.MessageOpts{Subject: "Minutes", FromID: dana})
	ottoMessage := env.AddMessage(dbtest.MessageOpts{Subject: "Lunch", FromID: otto, ToIDs: []int64{dana}})
	env.SetFromName(danaMessage, "Dana O'Neil")
	env.SetFromName(ottoMessage, "Otto Bay")
	_, err := env.DB.ExecContext(t.Context(), `
		INSERT INTO message_bodies (message_id, body_text) VALUES (?, ?), (?, ?)`,
		danaMessage, "Don't forget the blue folder.", ottoMessage, "Neil booked a table.")
	require.NoError(t, err)
	env.EnableFTS()

	ids := func(query string) []int64 {
		t.Helper()
		rows := env.MustSearch(search.Parse(query), 100, 0)
		ids := make([]int64, len(rows))
		for i, row := range rows {
			ids[i] = row.ID
		}
		return ids
	}

	assert.ElementsMatch(t, []int64{danaMessage}, ids(`from:O'Neil`))
	assert.ElementsMatch(t, []int64{danaMessage}, ids(`from:"O'Neil"`))
	assert.ElementsMatch(t, []int64{danaMessage}, ids(`from:O'Neil subject:Minutes`))
	assert.ElementsMatch(t, []int64{ottoMessage}, ids(`to:dana.o'neil@example.test`))
	assert.ElementsMatch(t, []int64{danaMessage}, ids(`"don't"`))
}

// TestSearch_ListIDFilters catches Search dropping list: predicates after FTS
// candidate selection. It exercises case folding, literal LIKE escaping, and
// repeated-operator AND semantics against real message rows.
func TestSearch_ListIDFilters(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	aliceID := env.MustLookupParticipant("alice@example.com")
	bobID := env.MustLookupParticipant("bob@company.org")
	matchingID := env.AddMessage(dbtest.MessageOpts{
		Subject: "shared list announcement", SentAt: "2024-04-10 10:00:00", FromID: aliceID, ToIDs: []int64{bobID},
	})
	announceOnlyID := env.AddMessage(dbtest.MessageOpts{
		Subject: "shared list digest", SentAt: "2024-04-11 10:00:00", FromID: aliceID, ToIDs: []int64{bobID},
	})
	literalID := env.AddMessage(dbtest.MessageOpts{
		Subject: "literal list marker", SentAt: "2024-04-12 10:00:00", FromID: aliceID, ToIDs: []int64{bobID},
	})
	unicodeID := env.AddMessage(dbtest.MessageOpts{
		Subject: "unicode list marker", SentAt: "2024-04-13 10:00:00", FromID: aliceID, ToIDs: []int64{bobID},
	})
	_, err := env.DB.ExecContext(t.Context(), `UPDATE messages SET list_id = CASE id
		WHEN ? THEN '<Announce.Shared.example.org>'
		WHEN ? THEN '<announce.example.net>'
		WHEN ? THEN '<Ops%_Team\Archive.example.org>'
		WHEN ? THEN '<ÉCOLE.example.org>'
	END WHERE id IN (?, ?, ?, ?)`,
		matchingID, announceOnlyID, literalID, unicodeID, matchingID, announceOnlyID, literalID, unicodeID)
	require.NoError(t, err, "seed list ids")
	env.EnableFTS()

	assertIDs := func(q *search.Query, want ...int64) {
		t.Helper()
		results := env.MustSearch(q, 100, 0)
		got := make([]int64, len(results))
		for i, result := range results {
			got[i] = result.ID
		}
		assert.ElementsMatch(t, want, got)
	}

	assertIDs(&search.Query{ListIDs: []string{"ANNOUNCE"}}, matchingID, announceOnlyID)
	assertIDs(&search.Query{ListIDs: []string{"announce", "shared"}}, matchingID)
	assertIDs(&search.Query{ListIDs: []string{"ops%_team"}}, literalID)
	assertIDs(&search.Query{ListIDs: []string{"ops%_team\\archive"}}, literalID)
	assertIDs(&search.Query{ListIDs: []string{"école"}}, unicodeID)

	before := env.MustSearch(&search.Query{TextTerms: []string{"shared"}}, 100, 0)
	after := env.MustSearch(&search.Query{TextTerms: []string{"shared"}, ListIDs: []string{"announce"}}, 100, 0)
	beforeIDs := make([]int64, len(before))
	afterIDs := make([]int64, len(after))
	for i, result := range before {
		beforeIDs[i] = result.ID
	}
	for i, result := range after {
		afterIDs[i] = result.ID
	}
	assert.Equal(t, []int64{announceOnlyID, matchingID}, beforeIDs)
	assert.Equal(t, beforeIDs, afterIDs, "List-Id narrowing preserves canonical search order")
}

// TestSearch_WithFTS_SpecialChars verifies that FTS5 special characters in
// search terms don't cause syntax errors. Without quoting, these characters
// are interpreted as FTS5 operators (- = NOT, : = column filter, () = grouping).
func TestSearch_WithFTS_SpecialChars(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	env.EnableFTS()

	tests := []struct {
		name string
		term string
	}{
		{"colon", "Re:"},
		{"hyphen", "foo-bar"},
		{"parens", "(test)"},
		{"mixed_special", "re:hello-world"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			q := &search.Query{TextTerms: []string{tc.term}}
			_, err := env.Engine.Search(env.Ctx, q, 100, 0)
			assert.NoError(t, err, "FTS5 search for %q should not error", tc.term)
		})
	}
}

func TestHasFTSTable(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	assert.False(t, env.Engine.hasFTSTable(env.Ctx),
		"expected hasFTSTable to return false for test DB without FTS")

	_, err := env.DB.ExecContext(t.Context(), `
		CREATE VIRTUAL TABLE messages_fts USING fts5(subject, snippet);
	`)
	if err != nil {
		t.Skipf("FTS5 not available in this SQLite build: %v", err)
	}

	engine2 := NewSQLiteEngine(env.DB)

	assert.True(t, engine2.hasFTSTable(env.Ctx),
		"expected hasFTSTable to return true after creating FTS table")
}

// ftsModuleMissingDialect simulates an fts5-less SQLite binary: the
// messages_fts row exists in sqlite_master (HasFTSTableSQL still returns
// >0, inherited from SQLiteQueryDialect), but the runtime liveness probe
// fails as it would with `no such module: fts5`. We model the failure by
// pointing the liveness SQL at a relation that does not exist, which the
// SQLite driver rejects with an error (not sql.ErrNoRows).
type ftsModuleMissingDialect struct {
	SQLiteQueryDialect
}

func (ftsModuleMissingDialect) FTSLivenessSQL() string {
	return `SELECT 1 FROM messages_fts_module_absent LIMIT 1`
}

// TestHasFTSTable_LivenessProbeFailureFallsBack pins pg-fts-sql-1: when the
// messages_fts table is listed in sqlite_master but is not actually
// queryable (fts5 module absent), hasFTSTable must return false so Search
// falls back to LIKE instead of emitting a `no such module: fts5` error.
//
// Revert-proof: drop the dialect-aware liveness probe in hasFTSTable (trust
// only HasFTSTableSQL's sqlite_master COUNT) and this test fails —
// hasFTSTable returns true and Search would JOIN messages_fts and error.
func TestHasFTSTable_LivenessProbeFailureFallsBack(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	env.EnableFTS() // creates a real, queryable messages_fts table

	// Sanity: with the real dialect the table is live and detected.
	require.True(t, env.Engine.hasFTSTable(env.Ctx),
		"baseline: real FTS table must be detected as available")

	// Now build an engine whose liveness probe fails as if fts5 were absent.
	// HasFTSTableSQL still reports the table present (it exists in
	// sqlite_master), so only the liveness probe distinguishes the two cases.
	brokenEngine := NewEngineWithDialect(env.DB, ftsModuleMissingDialect{})
	assert.False(t, brokenEngine.hasFTSTable(env.Ctx),
		"FTS must be treated as unavailable when the liveness probe fails")

	// And Search must still work via the LIKE fallback, not error out.
	q := &search.Query{TextTerms: []string{"World"}}
	results, err := brokenEngine.Search(env.Ctx, q, 100, 0)
	assert.NoError(t, err, "Search must fall back to LIKE, not surface a module error")
	_ = results
}

func TestHasFTSTable_ErrorDoesNotCache(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	_, err := env.DB.ExecContext(t.Context(), `
		CREATE VIRTUAL TABLE messages_fts USING fts5(subject, snippet);
	`)
	if err != nil {
		t.Skipf("FTS5 not available, cannot verify error-does-not-cache behavior: %v", err)
	}

	env.Engine = NewSQLiteEngine(env.DB)

	canceledCtx, cancel := context.WithCancel(t.Context())
	cancel()

	firstResult := env.Engine.hasFTSTable(canceledCtx)

	if firstResult {
		t.Skip("SQLite driver does not error on canceled context; cannot test error-retry behavior")
	}

	validCtx := t.Context()
	secondResult := env.Engine.hasFTSTable(validCtx)

	assert.True(t, secondResult,
		"hasFTSTable retry returned false, but FTS is available; error was incorrectly cached")

	thirdResult := env.Engine.hasFTSTable(validCtx)
	assert.True(t, thirdResult, "hasFTSTable cached result is false, expected true")
}

func TestHasFTSTable_RespectsStoreSearchReadinessWithoutCachingFalse(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	env := newTestEnv(t)
	env.EnableFTS()

	// Empty messages_fts to simulate an archive where messages_fts exists but
	// deferred backfill has not finished yet.
	_, err := env.DB.ExecContext(env.Ctx, `DELETE FROM messages_fts`)
	require.NoError(err)

	var ready atomic.Bool
	env.Engine.SetFTSSearchReady(ready.Load)

	assert.False(env.Engine.hasFTSTable(env.Ctx), "hasFTSTable must stay false while store search readiness is false")
	// Search must use the subject/snippet fallback and find matching messages
	// even though messages_fts is empty.
	fallbackResults, err := env.Engine.Search(env.Ctx, &search.Query{TextTerms: []string{"World"}}, 100, 0)
	require.NoError(err)
	assert.NotEmpty(fallbackResults, "subject/snippet fallback must find messages while messages_fts is unpopulated")

	// Once backfill finishes and readiness flips true, the same engine instance
	// must switch to FTS5 without caching false.
	_, err = env.DB.ExecContext(env.Ctx, `INSERT INTO messages_fts (rowid, subject, body) VALUES (1, 'Hello World', 'DeferredFTSSwitchBodyNeedle')`)
	require.NoError(err)
	ready.Store(true)

	assert.True(env.Engine.hasFTSTable(env.Ctx), "hasFTSTable must return true once store search readiness becomes true")
	ftsResults, err := env.Engine.Search(env.Ctx, &search.Query{TextTerms: []string{"DeferredFTSSwitchBodyNeedle"}}, 100, 0)
	require.NoError(err)
	require.Len(ftsResults, 1, "body-only FTS query must succeed on the same engine once readiness flips true")
	assert.Equal(int64(1), ftsResults[0].ID)
}

func TestSearchWithDomainFilter(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	q := &search.Query{FromAddrs: []string{"@example.com"}}
	results, err := env.Engine.Search(env.Ctx, q, 1000, 0)
	require.NoError(t, err, "Search")
	require.GreaterOrEqual(t, len(results), 3, "expected at least 3 results")
	assertAllResults(t, results, "FromEmail ends with @example.com", func(m MessageSummary) bool {
		return m.FromEmail == "" || strings.HasSuffix(m.FromEmail, "@example.com")
	})
}

// TestSearchFastCountMatchesSearch verifies that SearchFastCount returns the same
// count as the number of results from Search for various query types.
func TestSearchFastCountMatchesSearch(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	tests := []struct {
		name  string
		query *search.Query
	}{
		{
			name:  "from filter",
			query: &search.Query{FromAddrs: []string{"alice@example.com"}},
		},
		{
			name:  "to filter",
			query: &search.Query{ToAddrs: []string{"bob@example.com"}},
		},
		{
			name:  "label filter",
			query: &search.Query{Labels: []string{"INBOX"}},
		},
		{
			name:  "subject filter",
			query: &search.Query{SubjectTerms: []string{"Test"}},
		},
		{
			name:  "combined filters",
			query: &search.Query{FromAddrs: []string{"alice@example.com"}, Labels: []string{"INBOX"}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			results, err := env.Engine.Search(env.Ctx, tc.query, 1000, 0)
			require.NoError(t, err, "Search")

			count, err := env.Engine.SearchFastCount(env.Ctx, tc.query, MessageFilter{})
			require.NoError(t, err, "SearchFastCount")

			assert.Equal(t, int64(len(results)), count, "SearchFastCount mismatch")
		})
	}
}

// =============================================================================
// MergeFilterIntoQuery tests
// =============================================================================

func TestMergeFilterIntoQuery(t *testing.T) {
	t.Parallel()
	sourceID42 := int64(42)
	sourceID1 := int64(1)

	tests := []struct {
		name     string
		initial  *search.Query
		filter   MessageFilter
		expected *search.Query
	}{
		{
			name: "EmptyFilter",
			initial: &search.Query{
				TextTerms: []string{"test", "query"},
				FromAddrs: []string{"alice@example.com"},
				Labels:    []string{"inbox"},
			},
			filter: MessageFilter{},
			expected: &search.Query{
				TextTerms: []string{"test", "query"},
				FromAddrs: []string{"alice@example.com"},
				Labels:    []string{"inbox"},
			},
		},
		{
			name:     "SourceID",
			initial:  &search.Query{},
			filter:   MessageFilter{SourceID: &sourceID42},
			expected: &search.Query{AccountIDs: []int64{sourceID42}},
		},
		{
			name:     "SenderRemainsSeparate",
			initial:  &search.Query{FromAddrs: []string{"alice@example.com"}},
			filter:   MessageFilter{Sender: "bob@example.com"},
			expected: &search.Query{FromAddrs: []string{"alice@example.com"}},
		},
		{
			name:     "RecipientAppends",
			initial:  &search.Query{ToAddrs: []string{"recipient1@example.com"}},
			filter:   MessageFilter{Recipient: "recipient2@example.com"},
			expected: &search.Query{ToAddrs: []string{"recipient1@example.com", "recipient2@example.com"}},
		},
		{
			name:     "LabelStaysExact",
			initial:  &search.Query{Labels: []string{"inbox"}},
			filter:   MessageFilter{Label: "important"},
			expected: &search.Query{Labels: []string{"inbox"}, ExactLabels: []string{"important"}},
		},
		{
			name:     "Attachments",
			initial:  &search.Query{},
			filter:   MessageFilter{WithAttachmentsOnly: true},
			expected: &search.Query{HasAttachment: new(true)},
		},
		{
			name:     "Domain",
			initial:  &search.Query{},
			filter:   MessageFilter{Domain: "example.com"},
			expected: &search.Query{},
		},
		{
			name: "MultipleFilters",
			initial: &search.Query{
				TextTerms: []string{"search", "term"},
				FromAddrs: []string{"alice@example.com"},
			},
			filter: MessageFilter{
				SourceID:            &sourceID1,
				Sender:              "bob@example.com",
				Recipient:           "carol@example.com",
				Label:               "starred",
				WithAttachmentsOnly: true,
				Domain:              "domain.com",
			},
			expected: &search.Query{
				TextTerms:     []string{"search", "term"},
				FromAddrs:     []string{"alice@example.com"},
				ToAddrs:       []string{"carol@example.com"},
				ExactLabels:   []string{"starred"},
				HasAttachment: new(true),
				AccountIDs:    []int64{sourceID1},
			},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			merged := MergeFilterIntoQuery(tc.initial, tc.filter)
			diff := cmp.Diff(tc.expected, merged, cmpopts.EquateEmpty(),
				cmpopts.IgnoreUnexported(search.Query{}))
			assert.Empty(t, diff, "MergeFilterIntoQuery mismatch (-want +got):\n%s", diff)
		})
	}
}

func TestMergeFilterIntoQuery_ConversationID(t *testing.T) {
	t.Parallel()
	conversationID := int64(42)
	original := &search.Query{ConversationIDs: []int64{7, 42}}

	merged := MergeFilterIntoQuery(original, MessageFilter{ConversationID: &conversationID})

	assert.Equal(t, []int64{42}, merged.ConversationIDs,
		"drill-down conversation must scope the merged search")
	assert.Equal(t, []int64{7, 42}, original.ConversationIDs,
		"merge must not mutate the original query")
}

func TestMergeFilterIntoQuery_ConflictingConversationIDMatchesNothing(t *testing.T) {
	t.Parallel()
	conversationID := int64(42)
	original := &search.Query{ConversationIDs: []int64{7, 8}}

	merged := MergeFilterIntoQuery(original, MessageFilter{ConversationID: &conversationID})

	require.NotNil(t, merged.ConversationIDs,
		"a conflicting scope must remain distinguishable from no scope")
	assert.Empty(t, merged.ConversationIDs, "conflicting scopes must match nothing")
	conditions, _ := appendConversationFilter(
		nil, nil, "m.conversation_id", merged.ConversationIDs,
	)
	assert.Equal(t, []string{"1=0"}, conditions,
		"an explicit empty scope must become a match-nothing condition")
}

// TestMergeFilterIntoQuery_EmptySourceIDsClearsAccountScope verifies that
// an explicit empty (non-nil) SourceIDs slice is treated as match-nothing,
// matching appendSourceFilter's contract. Previously the code only
// applied SourceIDs when len > 0, so an explicit empty slice silently
// fell through and let the original query's AccountIDs leak through.
func TestMergeFilterIntoQuery_EmptySourceIDsClearsAccountScope(t *testing.T) {
	t.Parallel()
	q := &search.Query{AccountIDs: []int64{1, 2, 3}}
	filter := MessageFilter{SourceIDs: []int64{}} // non-nil, len=0

	merged := MergeFilterIntoQuery(q, filter)
	require.NotNil(t, merged.AccountIDs, "want non-nil empty slice (match-nothing)")
	assert.Empty(t, merged.AccountIDs, "want empty (match-nothing)")
}

// TestMergeFilterIntoQuery_NilSourceIDsPreservesAccountScope verifies the
// flip-side: a nil SourceIDs slice is "no override", and the original
// query's AccountIDs survive unchanged.
func TestMergeFilterIntoQuery_NilSourceIDsPreservesAccountScope(t *testing.T) {
	t.Parallel()
	q := &search.Query{AccountIDs: []int64{1, 2, 3}}
	filter := MessageFilter{} // SourceIDs is nil

	merged := MergeFilterIntoQuery(q, filter)
	assert.Len(t, merged.AccountIDs, 3, "want [1 2 3]")
}

func TestMergeFilterIntoQuery_SliceAliasingMutation(t *testing.T) {
	t.Parallel()
	backing := make([]string, 1, 10)
	backing[0] = "original@example.com"

	q := &search.Query{ToAddrs: backing[:1]}
	filter := MessageFilter{Recipient: "added@example.com"}

	merged := MergeFilterIntoQuery(q, filter)

	require.Len(t, merged.ToAddrs, 2)

	q.ToAddrs = append(q.ToAddrs, "later@example.com")
	assert.Equal(t, "added@example.com", merged.ToAddrs[1], "Appending to the original query changed the merged recipient")
}

// TestSearchByDomains_HidesDeleted verifies SearchByDomains applies the
// same live-message filter as Search/SearchFast: dedup losers (deleted_at)
// are always hidden, and source-deleted rows (deleted_from_source_at) are
// hidden too. Without the predicate this MCP-facing surface would surface
// rows that every other read path suppresses.
func TestSearchByDomains_HidesDeleted(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	env := newTestEnv(t)
	ctx := t.Context()

	all, err := env.Engine.SearchByDomains(ctx, []string{"example.com"}, nil, nil, 100, 0, nil)
	require.NoError(err, "SearchByDomains baseline")
	require.Len(all.Messages, 5, "baseline result count")

	// Dedup-soft-delete one message — must always be hidden.
	env.MarkDedupLoserByID(1)
	// Source-delete another — also hidden by the full live-message predicate.
	env.MarkDeletedByID(2)

	results, err := env.Engine.SearchByDomains(ctx, []string{"example.com"}, nil, nil, 100, 0, nil)
	require.NoError(err, "SearchByDomains after deletes")
	assert.Len(results.Messages, 3, "after deletes")
	for _, r := range results.Messages {
		assert.NotEqual(int64(1), r.ID, "dedup-loser message 1 leaked into results")
		assert.NotEqual(int64(2), r.ID, "source-deleted message 2 leaked into results")
	}
}

func TestSearchByDomains_SourceFilter(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	env := newTestEnv(t)
	ctx := t.Context()

	own, err := env.Engine.SearchByDomains(ctx, []string{"example.com"}, nil, nil, 100, 0, []int64{1})
	require.NoError(err)
	require.Len(own.Messages, 5, "the fixture's own source keeps every match")
	other, err := env.Engine.SearchByDomains(ctx, []string{"example.com"}, nil, nil, 100, 0, []int64{999})
	require.NoError(err)
	require.Empty(other.Messages, "another source filters every match out")
}

// TestSearchByDomains_HasMore verifies the engine probes one row past the
// page, so a page that ends exactly on the last match reports no more.
func TestSearchByDomains_HasMore(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	ctx := t.Context()

	for _, tc := range []struct {
		name          string
		limit, offset int
		wantLen       int
		wantHasMore   bool
	}{
		{"partial page", 2, 0, 2, true},
		{"exactly the remaining matches", 5, 0, 5, false},
		{"exactly full last page", 2, 3, 2, false},
		{"past the end", 2, 9, 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := env.Engine.SearchByDomains(ctx, []string{"example.com"}, nil, nil, tc.limit, tc.offset, nil)
			require.NoError(t, err)
			assert.Len(t, got.Messages, tc.wantLen)
			assert.Equal(t, tc.wantHasMore, got.HasMore)
		})
	}
}

func TestSearch_DeletionScope(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)

	// Source deletion is selectable; dedup-hidden rows are never searchable.
	env.MarkDeletedByID(1)
	env.MarkDedupLoserByID(2)

	tests := []struct {
		name        string
		scope       search.DeletionScope
		hideDeleted bool
		wantIDs     []int64
	}{
		{name: "zero_value_keeps_hide_deleted_off", wantIDs: []int64{1, 3, 4, 5}},
		{name: "zero_value_keeps_hide_deleted_on", hideDeleted: true, wantIDs: []int64{3, 4, 5}},
		{name: "active", scope: search.DeletionScopeActive, wantIDs: []int64{3, 4, 5}},
		{name: "deleted", scope: search.DeletionScopeDeleted, wantIDs: []int64{1}},
		{name: "any", scope: search.DeletionScopeAny, wantIDs: []int64{1, 3, 4, 5}},
		{name: "unknown_fails_closed_to_active", scope: search.DeletionScope("bogus"), wantIDs: []int64{3, 4, 5}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			results := env.MustSearch(&search.Query{
				DeletionScope: tt.scope,
				HideDeleted:   tt.hideDeleted,
			}, 100, 0)
			gotIDs := make([]int64, 0, len(results))
			for _, result := range results {
				gotIDs = append(gotIDs, result.ID)
			}
			require.ElementsMatch(t, tt.wantIDs, gotIDs)
		})
	}

	// MergeFilterIntoQuery carries HideDeletedFromSource → HideDeleted
	baseQ := &search.Query{}
	filter := MessageFilter{HideDeletedFromSource: true}
	merged := MergeFilterIntoQuery(baseQ, filter)
	require.True(t, merged.HideDeleted,
		"MergeFilterIntoQuery should set HideDeleted from HideDeletedFromSource")
	results := env.MustSearch(merged, 100, 0)
	require.Len(t, results, 3, "Search via merged query")
}

func TestSearchFilenameLiteralFilters(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	id := env.AddMessage(dbtest.MessageOpts{Subject: "shared plan", SentAt: "2026-01-01 10:00:00"})
	other := env.AddMessage(dbtest.MessageOpts{Subject: "shared plan", SentAt: "2026-02-01 10:00:00"})
	_, err := env.DB.ExecContext(t.Context(), `INSERT INTO attachments(message_id,filename,mime_type,size,storage_path,content_hash) VALUES (?, 'Budget%_Plan.PDF','application/pdf',10,'synthetic',NULL),(?,'界.csv','text/csv',10,'synthetic',NULL),(?,'BudgetXXPlan.pdf','application/pdf',10,'synthetic',NULL),(?,'界.csv','text/csv',10,'synthetic',NULL)`, id, id, other, other)
	require.NoError(t, err)
	env.EnableFTS()
	rows := env.MustSearch(search.Parse(`shared filename:budget%_ filename:界`), 1, 0)
	require.Len(t, rows, 1)
	assert.Equal(t, id, rows[0].ID)
}

func addDomainSearchFiller(t *testing.T, db *dbtest.TestDB) {
	t.Helper()
	// Leave at least eight messages per recipient in the standard fixture.
	_, err := db.DB.ExecContext(t.Context(), `
		WITH RECURSIVE filler(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM filler WHERE n < 88)
		INSERT INTO messages (conversation_id, source_id, source_message_id, message_type, sent_at)
		SELECT 1, 1, 'filler-' || n, 'email', '2023-01-01 00:00:00' FROM filler`)
	require.NoError(t, err)
}

func TestSearchByDomains_SmallResultUsesRecipientIndexes(t *testing.T) {
	t.Parallel()
	db := testutil.NewSQLiteTestStore(t).DB()
	fixture := &dbtest.TestDB{DB: db, T: t}
	fixture.SeedStandardDataSet()
	addDomainSearchFiller(t, fixture)
	// One group email exceeds the lookup threshold if each recipient counts.
	_, err := db.ExecContext(t.Context(), `
		WITH RECURSIVE copies(n) AS (VALUES(1) UNION ALL SELECT n+1 FROM copies WHERE n < 12)
		INSERT INTO participants (email_address, domain)
		SELECT 'person' || n || '@group.example', 'group.example' FROM copies;
		INSERT INTO message_recipients (message_id, participant_id, recipient_type, email_address)
		SELECT 1, id, 'to', email_address FROM participants WHERE domain = 'group.example'`)
	require.NoError(t, err)
	for domain, count := range map[string]int{"missing.example": 0, "example.com": 5, "group.example": 1} {
		t.Run(domain, func(t *testing.T) {
			dialect := &rebindRecordingDialect{Dialect: SQLiteQueryDialect{}}
			engine := NewEngineWithDialect(db, dialect)
			got, err := engine.SearchByDomains(t.Context(), []string{domain}, nil, nil, 5, 0, nil)
			require.NoError(t, err)
			assert.Len(t, got.Messages, count)
			require.GreaterOrEqual(t, len(dialect.queries), 3)
			plan := dbtest.ExplainQueryPlan(t, db, dialect.queries[2], domain, 6, 0)
			assert.Contains(t, plan, "SEARCH mr_dom USING INDEX idx_message_recipients_participant")
			assert.Contains(t, plan, "idx_participants_domain_lower")
			assert.Contains(t, plan, "idx_message_recipients_relayed_domain")
		})
	}
}

func TestSearchByDomains_CommonDomainWithDateFilter(t *testing.T) {
	t.Parallel()
	db := testutil.NewSQLiteTestStore(t).DB()
	(&dbtest.TestDB{DB: db, T: t}).SeedStandardDataSet()
	dialect := &rebindRecordingDialect{Dialect: SQLiteQueryDialect{}}
	engine := NewEngineWithDialect(db, dialect)
	after := time.Date(2024, 3, 1, 0, 0, 0, 0, time.UTC)

	got, err := engine.SearchByDomains(t.Context(), []string{"example.com"}, &after, nil, 2, 0, nil)
	require.NoError(t, err)
	assertMessageIDs(t, got.Messages, []int64{5})
	require.GreaterOrEqual(t, len(dialect.queries), 3)
	plan := dbtest.ExplainQueryPlan(t, db, dialect.queries[2], "example.com", dialect.DateParam(after), 3, 0)
	assert.Contains(t, plan, "SEARCH mr_dom USING INDEX idx_message_recipients_message")
}

func TestSearchByDomains_LargeList(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	domains := make([]string, 17000)
	for i := range domains {
		domains[i] = "missing.example"
	}
	domains[len(domains)-1] = "example.com"
	got, err := env.Engine.SearchByDomains(t.Context(), domains, nil, nil, 10, 0, nil)
	require.NoError(t, err)
	assert.Len(t, got.Messages, 5)
}

func TestSearchByDomains_RelayAndParticipantMatches(t *testing.T) {
	t.Parallel()
	env := newTestEnv(t)
	addDomainSearchFiller(t, env.TestDB)
	_, err := env.DB.ExecContext(t.Context(), `
		UPDATE message_recipients SET is_relayed = TRUE, email_address = 'sender@Relay.example'
		WHERE recipient_type = 'from' AND message_id = 2;
		UPDATE participants SET domain = 'rare.example', email_address = 'carol@rare.example' WHERE id = 3`)
	require.NoError(t, err)

	got, err := env.Engine.SearchByDomains(t.Context(), []string{"RELAY.example", "rare.example"}, nil, nil, 10, 0, []int64{1})
	require.NoError(t, err)
	assertMessageIDs(t, got.Messages, []int64{2, 1})

	got, err = env.Engine.SearchByDomains(t.Context(), []string{"example.com"}, nil, nil, 10, 0, nil)
	require.NoError(t, err)
	assertMessageIDs(t, got.Messages, []int64{5, 4, 3, 1})
}
