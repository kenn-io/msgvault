package query_test

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/bodycontext"
	"go.kenn.io/msgvault/internal/query/parquettest"
	"go.kenn.io/msgvault/internal/query/querydialect"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// TestSearchFast_MetadataOnly runs against SQLite by default and PostgreSQL in
// the test-pg lane. It exercises the production query engine and real FTS
// index so body terms cannot accidentally leak back into the metadata path.
func TestSearchFast_MetadataOnly(t *testing.T) {
	t.Parallel()
	rootRequire := require.New(t)
	rootAssert := assert.New(t)
	f := storetest.New(t)
	ctx := t.Context()

	senderID := f.EnsureParticipant("senderneedle@example.com", "Sender Needle", "example.com")
	recipientID := f.EnsureParticipant("recipientneedle@example.com", "Recipient Needle", "example.com")

	subjectID := createSearchScopeMessage(t, f, "scope-subject", "subjectneedle update", "ordinary preview", "ordinary body", 0, 0)
	snippetID := createSearchScopeMessage(t, f, "scope-snippet", "ordinary subject", "snippetneedle preview", "ordinary body", 0, 0)
	senderMessageID := createSearchScopeMessage(t, f, "scope-sender", "ordinary subject", "ordinary preview", "ordinary body", senderID, 0)
	recipientMessageID := createSearchScopeMessage(t, f, "scope-recipient", "ordinary subject", "ordinary preview", "ordinary body", 0, recipientID)
	bodyOnlyID := createSearchScopeMessage(t, f, "scope-body", "ordinary subject", "ordinary preview", "bodyneedle appears only in the body", 0, 0)

	_, err := f.Store.BackfillFTS(nil)
	rootRequire.NoError(err, "BackfillFTS")

	engine := query.NewSQLiteEngine(f.Store.DB())
	if f.Store.IsPostgreSQL() {
		engine = query.NewEngineWithDialect(f.Store.DB(), querydialect.PostgreSQL{})
	}

	tests := []struct {
		name string
		term string
		want []int64
	}{
		{name: "subject", term: "subjectneedle", want: []int64{subjectID}},
		{name: "snippet", term: "snippetneedle", want: []int64{snippetID}},
		{name: "sender", term: "senderneedle", want: []int64{senderMessageID}},
		{name: "recipient", term: "recipientneedle", want: []int64{recipientMessageID}},
		{name: "body_only", term: "bodyneedle", want: []int64{}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			q := &search.Query{TextTerms: []string{tc.term}}
			messages, err := engine.SearchFast(ctx, q, query.MessageFilter{}, 50, 0)
			require.NoError(err, "SearchFast")

			gotIDs := make([]int64, len(messages))
			for i := range messages {
				gotIDs[i] = messages[i].ID
			}
			assert.ElementsMatch(tc.want, gotIDs, "SearchFast IDs")

			count, err := engine.SearchFastCount(ctx, q, query.MessageFilter{})
			require.NoError(err, "SearchFastCount")
			assert.Equal(int64(len(messages)), count, "result/count agreement")
		})
	}

	// The generic search contract remains composite and must still find body
	// text after the metadata-only fast path is corrected.
	messages, err := engine.Search(ctx, &search.Query{TextTerms: []string{"bodyneedle"}}, 50, 0)
	rootRequire.NoError(err, "Search")
	rootRequire.Len(messages, 1, "generic Search body hit")
	rootAssert.Equal(bodyOnlyID, messages[0].ID, "generic Search body hit ID")
}

func TestSearchFastWithStats_MetadataPredicateConsistency(t *testing.T) {
	t.Parallel()
	rootRequire := require.New(t)
	f := storetest.New(t)
	ctx := t.Context()

	metadataID := createSearchScopeMessage(t, f, "scope-stats-metadata",
		"metadatastatneedle subject", "ordinary preview", "ordinary body", 0, 0)
	createSearchScopeMessage(t, f, "scope-stats-body",
		"ordinary subject", "ordinary preview", "bodystatneedle appears only in the body", 0, 0)
	_, err := f.Store.BackfillFTS(nil)
	rootRequire.NoError(err, "BackfillFTS")

	engine := query.NewSQLiteEngine(f.Store.DB())
	if f.Store.IsPostgreSQL() {
		engine = query.NewEngineWithDialect(f.Store.DB(), querydialect.PostgreSQL{})
	}

	tests := []struct {
		name    string
		term    string
		wantIDs []int64
	}{
		{name: "body-only term", term: "bodystatneedle", wantIDs: []int64{}},
		{name: "metadata term", term: "metadatastatneedle", wantIDs: []int64{metadataID}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			result, err := engine.SearchFastWithStats(ctx,
				&search.Query{TextTerms: []string{tc.term}}, tc.term,
				query.MessageFilter{}, query.ViewSenders, 50, 0)
			require.NoError(err, "SearchFastWithStats")
			require.NotNil(result.Stats, "search stats")

			gotIDs := make([]int64, len(result.Messages))
			for i := range result.Messages {
				gotIDs[i] = result.Messages[i].ID
			}
			assert.ElementsMatch(tc.wantIDs, gotIDs, "message IDs")
			assert.Equal(int64(len(tc.wantIDs)), result.TotalCount, "total count")
			assert.Equal(result.TotalCount, result.Stats.MessageCount,
				"stats must describe the same metadata-only matches")
		})
	}
}

func TestSearchFast_MetadataUnicodeCaseFold(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	ctx := t.Context()

	subjectID := createSearchScopeMessage(t, f, "unicode-metadata-subject",
		"École newsletter", "ordinary preview", "ordinary body", 0, 0)
	snippetID := createSearchScopeMessage(t, f, "unicode-metadata-snippet",
		"ordinary subject", "École preview", "ordinary body", 0, 0)
	senderID := f.EnsureParticipant("unicode@example.com", "Élodie Example", "example.com")
	senderMessageID := createSearchScopeMessage(t, f, "unicode-metadata-sender",
		"ordinary subject", "ordinary preview", "ordinary body", senderID, 0)

	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	tests := []struct {
		name    string
		term    string
		wantIDs []int64
	}{
		{name: "subject and snippet", term: "école", wantIDs: []int64{subjectID, snippetID}},
		{name: "participant display name", term: "élodie", wantIDs: []int64{senderMessageID}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			q := &search.Query{TextTerms: []string{tc.term}}
			var gotIDs []int64
			for offset := range len(tc.wantIDs) {
				page, err := engine.SearchFast(ctx, q, query.MessageFilter{}, 1, offset)
				require.NoError(err, "SearchFast page %d", offset)
				require.Len(page, 1, "SearchFast page %d", offset)
				gotIDs = append(gotIDs, page[0].ID)
			}
			assert.ElementsMatch(tc.wantIDs, gotIDs, "paginated message IDs")

			count, err := engine.SearchFastCount(ctx, q, query.MessageFilter{})
			require.NoError(err, "SearchFastCount")
			assert.Equal(int64(len(tc.wantIDs)), count, "total count")

			result, err := engine.SearchFastWithStats(ctx, q, tc.term,
				query.MessageFilter{}, query.ViewSenders, 1, 0)
			require.NoError(err, "SearchFastWithStats")
			require.NotNil(result.Stats, "metadata stats")
			assert.Equal(count, result.TotalCount, "result total")
			assert.Equal(count, result.Stats.MessageCount, "stats total")
		})
	}
}

func TestSearchFast_StructuredMetadataUnicodeCaseFold(t *testing.T) {
	t.Parallel()
	f := storetest.New(t)
	ctx := t.Context()

	subjectID := createSearchScopeMessage(t, f, "unicode-structured-subject",
		"École newsletter", "ordinary preview", "ordinary body", 0, 0)
	labelMessageID := createSearchScopeMessage(t, f, "unicode-structured-label",
		"ordinary subject", "ordinary preview", "ordinary body", 0, 0)
	labels := f.EnsureLabels(map[string]string{"unicode-label": "Étiquette"}, "user")
	require.NoError(t, f.Store.ReplaceMessageLabels(labelMessageID, []int64{labels["unicode-label"]}),
		"ReplaceMessageLabels")

	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	tests := []struct {
		name     string
		query    *search.Query
		queryStr string
		groupBy  query.ViewType
		wantID   int64
	}{
		{
			name:     "subject",
			query:    &search.Query{SubjectTerms: []string{"école"}},
			queryStr: "subject:école",
			groupBy:  query.ViewSenders,
			wantID:   subjectID,
		},
		{
			name:     "label",
			query:    &search.Query{Labels: []string{"étiquette"}},
			queryStr: "label:étiquette",
			groupBy:  query.ViewLabels,
			wantID:   labelMessageID,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			messages, err := engine.SearchFast(ctx, tc.query, query.MessageFilter{}, 10, 0)
			require.NoError(err, "SearchFast")
			require.Len(messages, 1, "structured metadata hit")
			assert.Equal(tc.wantID, messages[0].ID, "structured metadata hit ID")

			count, err := engine.SearchFastCount(ctx, tc.query, query.MessageFilter{})
			require.NoError(err, "SearchFastCount")
			assert.Equal(int64(1), count, "structured metadata count")

			result, err := engine.SearchFastWithStats(ctx, tc.query, tc.queryStr,
				query.MessageFilter{}, tc.groupBy, 10, 0)
			require.NoError(err, "SearchFastWithStats")
			require.NotNil(result.Stats, "structured metadata stats")
			assert.Equal(int64(1), result.TotalCount, "structured result total")
			assert.Equal(int64(1), result.Stats.MessageCount, "structured stats total")

			if tc.groupBy == query.ViewLabels {
				opts := query.DefaultAggregateOptions()
				opts.SearchQuery = tc.queryStr
				rows, err := engine.Aggregate(ctx, query.ViewLabels, opts)
				require.NoError(err, "Aggregate(ViewLabels)")
				require.Len(rows, 1, "Unicode label aggregate")
				assert.Equal("Étiquette", rows[0].Key, "Unicode label aggregate key")
			}
		})
	}
}

// TestSearchMessageBodies_BodyColumnOnly runs against SQLite by default and
// PostgreSQL in the test-pg lane. Every non-body FTS field carries the same
// term in a different message, proving the optional capability scopes the
// index to the body column/weight instead of returning composite hits.
func TestSearchMessageBodies_BodyColumnOnly(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	ctx := t.Context()

	fromID := f.EnsureParticipant("scopeword@example.com", "Scopeword Sender", "example.com")
	toID := f.EnsureParticipant("scopeword-to@example.com", "Scopeword To", "example.com")
	ccID := f.EnsureParticipant("scopeword-cc@example.com", "Scopeword Cc", "example.com")

	bodyID := createSearchScopeMessage(t, f, "body-scope-body", "ordinary subject", "ordinary preview", "scopeword appears in the body", 0, 0)
	createSearchScopeMessage(t, f, "body-scope-subject", "scopeword subject", "ordinary preview", "ordinary body", 0, 0)
	fromMessageID := createSearchScopeMessage(t, f, "body-scope-from", "ordinary subject", "ordinary preview", "ordinary body", fromID, 0)
	toMessageID := createSearchScopeMessage(t, f, "body-scope-to", "ordinary subject", "ordinary preview", "ordinary body", 0, toID)
	ccMessageID := createSearchScopeMessage(t, f, "body-scope-cc", "ordinary subject", "ordinary preview", "ordinary body", 0, 0)
	require.NoError(f.Store.ReplaceMessageRecipients(
		ccMessageID, "cc", []int64{ccID}, []string{"Scopeword Cc"}), "ReplaceMessageRecipients(cc)")

	_, err := f.Store.BackfillFTS(nil)
	require.NoError(err, "BackfillFTS")

	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	bodySearcher, ok := engine.(query.MessageBodySearcher)
	require.True(ok, "production query engine must expose exact body search")

	messages, err := bodySearcher.SearchMessageBodies(ctx, &search.Query{TextTerms: []string{"scopeword"}}, 50, 0)
	require.NoError(err, "SearchMessageBodies")
	require.Len(messages.Messages, 1, "body-only hits")
	assert.Equal(bodyID, messages.Messages[0].ID, "body-only hit ID")
	require.NotEmpty(messages.Messages[0].BodyContextSnippets, "body-only hit context")
	assert.Contains(messages.Messages[0].BodyContextSnippets[0], "scopeword")

	nonBodyIDs := []int64{fromMessageID, toMessageID, ccMessageID}
	for _, id := range nonBodyIDs {
		assert.NotEqual(id, messages.Messages[0].ID, "metadata-only FTS field must not cross into body scope")
	}
}

func TestSearchMessageBodies_PostgreSQLRejectsStaleLayout(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	if !f.Store.IsPostgreSQL() {
		t.Skip("PostgreSQL indexing_version readiness contract")
	}
	messageID := createSearchScopeMessage(t, f, "body-scope-stale", "ordinary subject", "ordinary preview", "stalecheck body", 0, 0)
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(err, "BackfillFTS")
	assert.False(f.Store.NeedsFTSBackfill(), "fresh layout is ready")

	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		"UPDATE messages SET indexing_version = ? WHERE id = ?"),
		store.CurrentFTSIndexingVersion-1, messageID)
	require.NoError(err, "mark layout stale")
	assert.True(f.Store.NeedsFTSBackfill(), "stale version needs backfill")

	engine := query.NewEngine(f.Store.DB(), true)
	bodySearcher, ok := engine.(query.MessageBodySearcher)
	require.True(ok, "production PostgreSQL engine must expose exact body search")
	_, err = bodySearcher.SearchMessageBodies(
		t.Context(),
		&search.Query{TextTerms: []string{"stalecheck"}}, 50, 0)
	require.Error(err, "stale body search must fail closed")
	require.ErrorIs(err, bodycontext.ErrIndexStale)
	assert.Contains(err.Error(), "rebuild-fts")
	assert.Contains(err.Error(), "backfill")
}

func TestSearchMessageBodies_RejectsCanonicalBodyIndexMismatch(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f := storetest.New(t)
	messageID := createSearchScopeMessage(t, f, "body-canonical-mismatch",
		"ordinary subject", "ordinary preview", "oldneedle marker", 0, 0)
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(err, "BackfillFTS")

	// Simulate a legacy/manual write that predates body-change invalidation.
	// Search still finds the old index document, but context extraction must
	// compare it with canonical storage and fail instead of presenting stale text.
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		"UPDATE message_bodies SET body_text = ? WHERE message_id = ?"),
		"new canonical body", messageID)
	require.NoError(err, "create body/index mismatch")

	bodySearcher, ok := query.NewEngine(
		f.Store.DB(), f.Store.IsPostgreSQL(),
	).(query.MessageBodySearcher)
	require.True(ok, "production query engine must expose exact body search")
	_, err = bodySearcher.SearchMessageBodies(
		t.Context(),
		&search.Query{TextTerms: []string{"oldneedle"}}, 50, 0)
	require.Error(err, "body/index mismatch must fail closed")
	require.ErrorIs(err, bodycontext.ErrIndexStale)
}

func TestSearchMessageBodies_ValidatesTermsBeyondSnippetCap(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f := storetest.New(t)
	messageID := createSearchScopeMessage(t, f, "body-sixth-term-mismatch",
		"ordinary subject", "ordinary preview", "one two three four five six", 0, 0)
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(err, "BackfillFTS")

	// The response can render only five term groups, but the sixth term still
	// participates in the indexed AND query and therefore must be checked
	// against canonical storage before the hit is trusted.
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		"UPDATE message_bodies SET body_text = ? WHERE message_id = ?"),
		"one two three four five", messageID)
	require.NoError(err, "create sixth-term body/index mismatch")

	bodySearcher, ok := query.NewEngine(
		f.Store.DB(), f.Store.IsPostgreSQL(),
	).(query.MessageBodySearcher)
	require.True(ok, "production query engine must expose exact body search")
	_, err = bodySearcher.SearchMessageBodies(t.Context(), &search.Query{
		TextTerms: []string{"one", "two", "three", "four", "five", "six"},
	}, 50, 0)
	require.Error(err, "a non-rendered query group must not hide a stale hit")
	require.ErrorIs(err, bodycontext.ErrIndexStale)
}

func TestSearchMessageBodies_SQLiteOversizedBodyDoesNotPoisonFollowingHit(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	if f.Store.IsPostgreSQL() {
		t.Skip("SQLite octet_length bounded-read regression")
	}

	oversizedID := createSearchScopeMessage(t, f, "body-context-oversized-first",
		"ordinary subject", "ordinary preview",
		"needle "+strings.Repeat("oversized ", 150_000), 0, 0)
	smallID := createSearchScopeMessage(t, f, "body-context-small-second",
		"ordinary subject", "ordinary preview", "small needle marker", 0, 0)
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(err, "BackfillFTS")

	bodySearcher, ok := query.NewEngine(f.Store.DB(), false).(query.MessageBodySearcher)
	require.True(ok, "production query engine must expose exact body search")
	messages, err := bodySearcher.SearchMessageBodies(
		t.Context(),
		&search.Query{TextTerms: []string{"needle"}}, 50, 0)
	require.NoError(err, "SearchMessageBodies")
	require.Len(messages.Messages, 2, "body hits")

	byID := make(map[int64]query.MessageSummary, len(messages.Messages))
	for _, message := range messages.Messages {
		byID[message.ID] = message
	}
	oversized := byID[oversizedID]
	assert.Empty(oversized.BodyContextSnippets,
		"an oversized SQLite cell is skipped before materialization")
	assert.True(oversized.BodyContextSnippetsTruncated)
	small := byID[smallID]
	require.NotEmpty(small.BodyContextSnippets,
		"an oversized preceding row must not suppress a later bounded row")
	assert.Contains(small.BodyContextSnippets[0], "needle")
}

func TestSearchMessageBodies_LimitedHitDoesNotMaskAnotherStaleHit(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f := storetest.New(t)
	createSearchScopeMessage(t, f, "body-wide-valid-hit",
		"ordinary subject", "ordinary preview",
		"needle"+strings.Repeat(" ", 7_000)+"marker", 0, 0)
	staleID := createSearchScopeMessage(t, f, "body-short-stale-hit",
		"ordinary subject", "ordinary preview", "needle marker stale", 0, 0)
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(err, "BackfillFTS")
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		"UPDATE message_bodies SET body_text = ? WHERE message_id = ?"),
		"fresh canonical body", staleID)
	require.NoError(err, "create second body/index mismatch")

	bodySearcher, ok := query.NewEngine(
		f.Store.DB(), f.Store.IsPostgreSQL(),
	).(query.MessageBodySearcher)
	require.True(ok, "production query engine must expose exact body search")
	_, err = bodySearcher.SearchMessageBodies(
		t.Context(),
		&search.Query{TextTerms: []string{"needle marker"}}, 50, 0)
	require.Error(err, "a limited valid hit must not excuse a separate stale hit")
	require.ErrorIs(err, bodycontext.ErrIndexStale)
}

func TestSearchMessageBodies_PhraseGrouping(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	ctx := t.Context()

	adjacentID := createSearchScopeMessage(t, f, "body-phrase-adjacent",
		"ordinary subject", "ordinary preview", "alpha beta marker", 0, 0)
	createSearchScopeMessage(t, f, "body-phrase-separated",
		"ordinary subject", "ordinary preview", "alpha between beta", 0, 0)
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(err, "BackfillFTS")

	engine := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL())
	bodySearcher, ok := engine.(query.MessageBodySearcher)
	require.True(ok, "production query engine must expose exact body search")
	messages, err := bodySearcher.SearchMessageBodies(ctx,
		&search.Query{TextTerms: []string{"alpha beta"}}, 50, 0)
	require.NoError(err, "SearchMessageBodies")
	require.Len(messages.Messages, 1, "phrase body hits")
	assert.Equal(adjacentID, messages.Messages[0].ID, "adjacent phrase hit")
}

func TestSearchMessageBodies_PostgreSQLPhraseContexts(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	if !f.Store.IsPostgreSQL() {
		t.Skip("PostgreSQL indexing")
	}
	createSearchScopeMessage(t, f, "saturated-body", "ordinary", "ordinary", strings.Repeat("alice ", 300)+"alice@example.com appears here", 0, 0)
	createSearchScopeMessage(t, f, "combining-body", "ordinary", "ordinary", "cafe\u0301teria marker foo.bar", 0, 0)
	createSearchScopeMessage(t, f, "accent-lookalikes", "ordinary", "ordinary", "résumé résumé "+strings.Repeat("x", 400)+" resume marker", 0, 0)
	createSearchScopeMessage(t, f, "saturated-subject", strings.Repeat("shared ", 300), "ordinary", "shared body marker", 0, 0)
	mergedID := createSearchScopeMessage(t, f, "merged-omitted-context", "ordinary", "ordinary", "alpha needle "+strings.Repeat("padding ", 45)+"needle tail-marker", 0, 0)
	foldedID := createSearchScopeMessage(t, f, "folded-address", "ordinary", "ordinary", strings.Repeat("padding ", 17000)+"Ⱥ@東京.example appears here", 0, 0)
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(err)
	searcher, ok := query.NewEngine(f.Store.DB(), true).(query.MessageBodySearcher)
	require.True(ok)
	// Each excerpt appears in only one body, so it also identifies the hit.
	for term, excerpt := range map[string]string{"alice@exam": "alice@exam", `"cafe teria"`: "cafe\u0301teria", "foo.bar": "foo.bar", "shared": "shared body marker"} {
		result, err := searcher.SearchMessageBodies(t.Context(), search.Parse(term), 10, 0)
		require.NoError(err, term)
		require.Len(result.Messages, 1, term)
		assert.Contains(strings.Join(result.Messages[0].BodyContextSnippets, " "), excerpt, term)
	}
	result, err := searcher.SearchMessageBodies(t.Context(), search.Parse("resume marker"), 10, 0)
	require.NoError(err)
	require.Len(result.Messages, 1)
	assert.Contains(strings.Join(result.Messages[0].BodyContextSnippets, " "), "resume marker")
	assert.NotContains(strings.Join(result.Messages[0].BodyContextSnippets, " "), "résumé")
	result, err = searcher.SearchMessageBodies(t.Context(), &search.Query{TextTerms: []string{"alpha", "needle"}}, 10, 0)
	require.NoError(err)
	require.Len(result.Messages, 1)
	assert.Equal(mergedID, result.Messages[0].ID)
	assert.True(result.Messages[0].BodyContextSnippetsTruncated)
	assert.NotContains(strings.Join(result.Messages[0].BodyContextSnippets, " "), "tail-marker")
	result, err = searcher.SearchMessageBodies(t.Context(), &search.Query{TextTerms: []string{"ⱥ@東京.exam"}}, 10, 0)
	require.NoError(err)
	require.Len(result.Messages, 1)
	assert.Equal(foldedID, result.Messages[0].ID)
	assert.Contains(strings.Join(result.Messages[0].BodyContextSnippets, " "), "Ⱥ@東京.exam")
}

func TestSearchMessageBodies_PostgreSQLSaturatedPagination(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	if !f.Store.IsPostgreSQL() {
		t.Skip("PostgreSQL indexing")
	}
	id := createSearchScopeMessage(t, f, "exact-candidate", strings.Repeat("alpha ", 300), "ordinary", "alpha@beta.example.com marker", 0, 0)
	falseID := createSearchScopeMessage(t, f, "false-candidate", "ordinary", "ordinary", strings.Repeat("alpha ", 300)+"middle beta marker", 0, 0)
	var firstID int64
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT id FROM messages WHERE id IN ($1, $2) ORDER BY sent_at DESC, id DESC LIMIT 1`, id, falseID).Scan(&firstID))
	require.Equal(falseID, firstID, "nonmatching candidate must sort first")
	createSearchScopeMessage(t, f, "subject-only", strings.Repeat("subjectonly ", 300)+"subjectonly@example.com", "", "ordinary body", 0, 0)
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(err)
	engine := query.NewEngine(f.Store.DB(), true)
	messages, err := engine.Search(t.Context(), &search.Query{TextTerms: []string{"alpha@beta", "marker"}}, 1, 0)
	require.NoError(err)
	require.Len(messages, 1)
	assert.Equal(id, messages[0].ID)
	searcher, ok := engine.(query.MessageBodySearcher)
	require.True(ok)
	result, err := searcher.SearchMessageBodies(t.Context(), &search.Query{TextTerms: []string{"alpha@beta", "marker"}}, 1, 0)
	require.NoError(err)
	require.Len(result.Messages, 1)
	assert.Equal(id, result.Messages[0].ID)
	assert.Contains(strings.Join(result.Messages[0].BodyContextSnippets, " "), "alpha@beta.example.com")
	result, err = searcher.SearchMessageBodies(t.Context(), &search.Query{TextTerms: []string{"subjectonly@example.com"}}, 10, 0)
	require.NoError(err)
	assert.Empty(result.Messages)
}

func TestSearchMessageBodies_IgnoresUnsearchableContextGroups(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	messageID := createSearchScopeMessage(t, f, "body-unsearchable-group",
		"ordinary subject", "ordinary preview", "needle marker", 0, 0)
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(err, "BackfillFTS")

	bodySearcher, ok := query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL()).(query.MessageBodySearcher)
	require.True(ok, "production query engine must expose exact body search")
	messages, err := bodySearcher.SearchMessageBodies(
		t.Context(),
		&search.Query{TextTerms: []string{"!!!", "needle"}}, 50, 0)
	require.NoError(err, "SearchMessageBodies")
	require.Len(messages.Messages, 1, "body hit")
	assert.Equal(messageID, messages.Messages[0].ID)
	require.NotEmpty(messages.Messages[0].BodyContextSnippets)
	assert.Contains(messages.Messages[0].BodyContextSnippets[0], "needle")
}

func TestSearchMessageBodies_SQLiteUsesNativeTokenizerForTermGroups(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	if f.Store.IsPostgreSQL() {
		t.Skip("SQLite unicode61 term-probe regression")
	}
	matchedID := createSearchScopeMessage(t, f, "body-native-term-group",
		"ordinary subject", "ordinary preview", "🫨 needle marker", 0, 0)
	createSearchScopeMessage(t, f, "body-without-native-term-group",
		"ordinary subject", "ordinary preview", "needle only", 0, 0)
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(err, "BackfillFTS")

	bodySearcher, ok := query.NewEngine(f.Store.DB(), false).(query.MessageBodySearcher)
	require.True(ok, "production query engine must expose exact body search")
	messages, err := bodySearcher.SearchMessageBodies(
		t.Context(),
		&search.Query{TextTerms: []string{"🫨", "needle"}}, 50, 0)
	require.NoError(err, "SearchMessageBodies")
	require.Len(messages.Messages, 1, "native tokenizer AND terms")
	assert.Equal(matchedID, messages.Messages[0].ID,
		"a unicode61 token unknown to Go's letter/digit categories must not be dropped")
}

func TestSearchMessageBodies_SQLiteTermProbeUsesSanitizedLiteral(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	if f.Store.IsPostgreSQL() {
		t.Skip("SQLite FTS5 embedded-star sanitization regression")
	}
	matchedID := createSearchScopeMessage(t, f, "body-sanitized-term-group",
		"ordinary subject", "ordinary preview", "foobar marker", 0, 0)
	createSearchScopeMessage(t, f, "body-unsanitized-term-group",
		"ordinary subject", "ordinary preview", "foo bar marker", 0, 0)
	_, err := f.Store.BackfillFTS(nil)
	require.NoError(err, "BackfillFTS")

	bodySearcher, ok := query.NewEngine(f.Store.DB(), false).(query.MessageBodySearcher)
	require.True(ok, "production query engine must expose exact body search")
	messages, err := bodySearcher.SearchMessageBodies(
		t.Context(),
		&search.Query{TextTerms: []string{"foo*bar"}}, 50, 0)
	require.NoError(err, "SearchMessageBodies")
	require.Len(messages.Messages, 1, "sanitized literal hit")
	assert.Equal(matchedID, messages.Messages[0].ID)
	require.NotEmpty(messages.Messages[0].BodyContextSnippets)
	assert.Contains(messages.Messages[0].BodyContextSnippets[0], "foobar")
}

// TestSearchFastFoldsPreview runs on the selected test store and on DuckDB.
func TestSearchFastFoldsPreview(t *testing.T) {
	t.Parallel()
	check := func(t *testing.T, engine query.Engine, want int64) {
		t.Helper()
		rows, err := engine.SearchFast(t.Context(), search.Parse("отчет"), query.MessageFilter{}, 10, 0)
		require.NoError(t, err)
		require.Len(t, rows, 1)
		assert.Equal(t, want, rows[0].ID)
	}
	t.Run("store", func(t *testing.T) {
		f := storetest.New(t)
		id := createSearchScopeMessage(t, f, "fold-preview", "ordinary subject", "ОТЧЁТ за год", "ordinary body", 0, 0)
		check(t, query.NewEngine(f.Store.DB(), f.Store.IsPostgreSQL()), id)
	})
	t.Run("duckdb", func(t *testing.T) {
		builder := parquettest.NewBuilder(t)
		builder.AddSource("archive@example.test")
		id := builder.AddMessage(parquettest.MessageOpt{Subject: "ordinary subject", Snippet: "ОТЧЁТ за год"})
		check(t, query.BuildEngine(builder), id)
	})
}

func createSearchScopeMessage(
	t *testing.T,
	f *storetest.Fixture,
	sourceMessageID, subject, snippet, body string,
	senderID, recipientID int64,
) int64 {
	t.Helper()

	messageID := f.NewMessage().
		WithSourceMessageID(sourceMessageID).
		WithSubject(subject).
		WithSnippet(snippet).
		Create(t, f.Store)
	require.NoError(t, f.Store.UpsertMessageBody(messageID,
		sql.NullString{String: body, Valid: true}, sql.NullString{}), "UpsertMessageBody")
	if senderID != 0 {
		require.NoError(t, f.Store.ReplaceMessageRecipients(
			messageID, "from", []int64{senderID}, []string{"Sender Needle"}), "ReplaceMessageRecipients(from)")
	}
	if recipientID != 0 {
		require.NoError(t, f.Store.ReplaceMessageRecipients(
			messageID, "to", []int64{recipientID}, []string{"Recipient Needle"}), "ReplaceMessageRecipients(to)")
	}
	return messageID
}

func TestAgentSearchAndLabelInventoryIncomingScope(t *testing.T) {
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	first, allowed, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "first@example.test", "allowed", "allowed code", "")
	requirements.NoError(err)
	_, denied, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "first@example.test", "denied", "denied code", "")
	requirements.NoError(err)
	second, _, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "second@example.test", "other", "other", "")
	requirements.NoError(err)
	for _, tc := range []struct {
		id      int64
		address string
	}{{allowed, "codes@example.test"}, {denied, "other@example.test"}} {
		participant, err := st.EnsureParticipant(tc.address, "", "example.test")
		requirements.NoError(err)
		msg, err := st.GetMessage(tc.id)
		requirements.NoError(err)
		_, err = st.PersistMessageContext(t.Context(), &store.MessagePersistData{Message: &store.Message{SourceID: first.ID, ConversationID: msg.ConversationID, SourceMessageID: msg.SourceMessageID, MessageType: "email", Subject: sql.NullString{String: msg.Subject, Valid: true}}, Recipients: []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{participant}, EmailAddresses: []string{tc.address}}}})
		requirements.NoError(err)
	}
	for _, tc := range []struct {
		source, message int64
		name            string
	}{{first.ID, 0, "empty"}, {first.ID, allowed, "allowed"}, {first.ID, denied, "denied"}, {second.ID, 0, "other empty"}} {
		id, err := st.EnsureLabel(t.Context(), tc.source, tc.name, tc.name, "user")
		requirements.NoError(err)
		if tc.message != 0 {
			requirements.NoError(st.AddMessageLabels(t.Context(), tc.message, []int64{id}))
		}
	}
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	ctx := sourcescope.WithIncomingSenders(t.Context(), map[int64][]string{first.ID: {"codes@example.test"}})
	term := &search.Query{TextTerms: []string{"code"}}
	deep, err := engine.SearchDeepWithStats(ctx, term, query.MessageFilter{}, 50, 0)
	requirements.NoError(err)
	requirements.Len(deep.Messages, 1)
	requirements.Equal(allowed, deep.Messages[0].ID)
	requirements.Equal(int64(1), deep.TotalCount)
	requirements.NotNil(deep.Stats)
	requirements.Equal(int64(1), deep.Stats.MessageCount)
	fast, err := engine.SearchFastWithStats(ctx, term, "code", query.MessageFilter{}, query.ViewSenders, 50, 0)
	requirements.NoError(err)
	requirements.Len(fast.Messages, 1)
	requirements.Equal(allowed, fast.Messages[0].ID)
	requirements.Equal(int64(1), fast.TotalCount)
	requirements.NotNil(fast.Stats)
	requirements.Equal(int64(1), fast.Stats.MessageCount)
	for _, tc := range []struct {
		name              string
		restricted, mixed bool
		want              int64
	}{{"unrestricted", false, false, 3}, {"restricted", true, false, 1}, {"mixed", true, true, 2}} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			incoming := map[int64][]string{first.ID: nil}
			if tc.restricted {
				incoming[first.ID] = []string{"codes@example.test"}
			}
			ids := []int64{first.ID}
			if tc.mixed {
				ids = append(ids, second.ID)
				incoming[second.ID] = nil
			}
			ctx := sourcescope.WithIncomingSenders(sourcescope.WithSourceIDs(t.Context(), ids), incoming)
			stats, err := engine.GetTotalStats(ctx, query.StatsOptions{})
			requirements.NoError(err)
			requirements.Equal(tc.want, stats.LabelCount)
		})
	}
}

func TestRelatedMessageIncomingScope(t *testing.T) {
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, allowed, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "owner@example.test", "allowed", "allowed", "")
	requirements.NoError(err)
	_, target, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "owner@example.test", "target", "target", "")
	requirements.NoError(err)
	for _, tc := range []struct {
		id      int64
		address string
	}{{allowed, "codes@example.test"}, {target, "other@example.test"}} {
		participant, err := st.EnsureParticipant(tc.address, "", "example.test")
		requirements.NoError(err)
		msg, err := st.GetMessage(tc.id)
		requirements.NoError(err)
		_, err = st.PersistMessageContext(t.Context(), &store.MessagePersistData{Message: &store.Message{SourceID: source.ID, ConversationID: msg.ConversationID, SourceMessageID: msg.SourceMessageID, MessageType: "email", Subject: sql.NullString{String: msg.Subject, Valid: true}}, Recipients: []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{participant}, EmailAddresses: []string{tc.address}}}})
		requirements.NoError(err)
	}
	_, err = st.DB().ExecContext(t.Context(), st.Rebind("UPDATE messages SET message_type = ?, metadata = ?, reply_to_message_id = ? WHERE id = ?"), "chatwoot", fmt.Sprintf(`{"meeting_message_id":%d}`, target), target, allowed)
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind("UPDATE messages SET message_type = ? WHERE id = ?"), "meeting_transcript", target)
	requirements.NoError(err)
	ctx := sourcescope.WithIncomingSenders(t.Context(), map[int64][]string{source.ID: {"codes@example.test"}})
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	checkRelated := func(want *int64) {
		message, err := engine.GetMessage(ctx, allowed)
		requirements.NoError(err)
		requirements.Equal(want, message.RelatedMessageID)
		requirements.Equal(want, message.ReplyToMessageID)
		detail, err := st.GetMessageContext(ctx, allowed)
		requirements.NoError(err)
		requirements.Equal(want, detail.ReplyToMessageID)
	}
	checkRelated(nil)
	participant, err := st.EnsureParticipant("codes@example.test", "", "example.test")
	requirements.NoError(err)
	msg, err := st.GetMessage(target)
	requirements.NoError(err)
	_, err = st.PersistMessageContext(t.Context(), &store.MessagePersistData{Message: &store.Message{SourceID: source.ID, ConversationID: msg.ConversationID, SourceMessageID: msg.SourceMessageID, MessageType: "meeting_transcript", Subject: sql.NullString{String: msg.Subject, Valid: true}}, Recipients: []store.RecipientSet{{Type: "from", ParticipantIDs: []int64{participant}, EmailAddresses: []string{"codes@example.test"}}}})
	requirements.NoError(err)
	checkRelated(&target)
}

func TestReplyParentVisibility(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	create := func(owner, id string) (*store.Source, int64) {
		t.Helper()
		source, message, err := testutil.CreateIndexedSourceMessage(ctx, st, owner, id, id, "")
		require.NoError(t, err)
		return source, message
	}
	const owner = "owner@example.test"
	source, child := create(owner, "child")
	_, parent := create(owner, "parent")
	otherSource, other := create("other@example.test", "other")
	_, deleted := create(owner, "deleted")
	_, duplicate := create(owner, "duplicate")
	require.NoError(t, st.MarkMessageDeletedContext(ctx, source.ID, "deleted"))
	_, err := st.DB().ExecContext(ctx, st.Rebind("UPDATE messages SET deleted_at = CURRENT_TIMESTAMP WHERE id = ?"), duplicate)
	require.NoError(t, err)
	limited := sourcescope.WithSourceIDs(ctx, []int64{source.ID})
	both := sourcescope.WithSourceIDs(ctx, []int64{source.ID, otherSource.ID})
	senderLimited := sourcescope.WithIncomingSenders(both, map[int64][]string{
		source.ID:      nil,
		otherSource.ID: {"codes@example.test"},
	})
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	for _, tc := range []struct {
		name         string
		ctx          context.Context
		parent, want *int64
	}{
		{"no parent", ctx, nil, nil},
		{"same source", limited, &parent, &parent},
		{"deleted from source", ctx, &deleted, &deleted},
		{"duplicate", ctx, &duplicate, nil},
		{"other source unrestricted", ctx, &other, &other},
		{"both sources allowed", both, &other, &other},
		{"child source only", limited, &other, nil},
		{"parent sender outside scope", senderLimited, &other, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, err := st.DB().ExecContext(ctx, st.Rebind("UPDATE messages SET reply_to_message_id = ? WHERE id = ?"), tc.parent, child)
			require.NoError(t, err)
			detail, err := st.GetMessageContext(tc.ctx, child)
			require.NoError(t, err)
			assert.Equal(t, tc.want, detail.ReplyToMessageID, "store")
			message, err := engine.GetMessage(tc.ctx, child)
			require.NoError(t, err)
			assert.Equal(t, tc.want, message.ReplyToMessageID, "query")
		})
	}
}
