package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/explorecatalog"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
)

func TestExploreRelativeDateRevisionIgnoresParseClock(t *testing.T) {
	t.Parallel()
	firstNow := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
	secondNow := firstNow.Add(time.Minute)
	for _, input := range []string{"alpha newer_than:1d", "newer_than:7d foo | bar"} {
		first := (&search.Parser{Now: func() time.Time { return firstNow }}).ParseOR(input)
		second := (&search.Parser{Now: func() time.Time { return secondNow }}).ParseOR(input)
		filters := query.Context{Timezone: "America/New_York"}
		require.True(t, applyLexicalFilterPushdown(first, filters))
		require.True(t, applyLexicalFilterPushdown(second, filters))
		assert.Equal(t, canonicalParsedExploreQuery(first), canonicalParsedExploreQuery(second), input)
	}
}

func TestExploreIdentityFilterRequiresMatchingSingleSource(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	tests := []struct {
		name    string
		filters []ExploreFilter
	}{
		{
			name: "missing source",
			filters: []ExploreFilter{
				{Dimension: "identity", Values: []string{"14", "masked-shop@example.test", "recipient"}},
			},
		},
		{
			name: "multiple selected sources",
			filters: []ExploreFilter{
				{Dimension: "source", Values: []string{"14", "15"}},
				{Dimension: "identity", Values: []string{"14", "masked-shop@example.test", "recipient"}},
			},
		},
		{
			name: "other selected source",
			filters: []ExploreFilter{
				{Dimension: "source", Values: []string{"15"}},
				{Dimension: "identity", Values: []string{"14", "masked-shop@example.test", "recipient"}},
			},
		},
		{
			name: "duplicate source filter",
			filters: []ExploreFilter{
				{Dimension: "source", Values: []string{"14"}},
				{Dimension: "source", Values: []string{"14"}},
				{Dimension: "identity", Values: []string{"14", "masked-shop@example.test", "recipient"}},
			},
		},
		{
			name: "duplicate identity filter",
			filters: []ExploreFilter{
				{Dimension: "source", Values: []string{"14"}},
				{Dimension: "identity", Values: []string{"14", "masked-shop@example.test", "recipient"}},
				{Dimension: "identity", Values: []string{"14", "masked-shop@example.test", "recipient"}},
			},
		},
		{
			name: "malformed identity tuple",
			filters: []ExploreFilter{
				{Dimension: "source", Values: []string{"14"}},
				{Dimension: "identity", Values: []string{"14", "masked-shop@example.test"}},
			},
		},
		{
			name: "empty identifier",
			filters: []ExploreFilter{
				{Dimension: "source", Values: []string{"14"}},
				{Dimension: "identity", Values: []string{"14", "", "recipient"}},
			},
		},
		{
			name: "invalid direction",
			filters: []ExploreFilter{
				{Dimension: "source", Values: []string{"14"}},
				{Dimension: "identity", Values: []string{"14", "masked-shop@example.test", "sideways"}},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertions := assert.New(t)
			_, err := exploreContext(tt.filters)
			assertions.Error(err)
		})
	}

	ctx, err := exploreContext([]ExploreFilter{
		{Dimension: "source", Values: []string{"14"}},
		{Dimension: "identity", Values: []string{"14", "masked-shop@example.test", "recipient"}},
	})
	requirements.NoError(err)
	requirements.NotNil(ctx.Identity)
	assertions.Equal(int64(14), ctx.Identity.SourceID)
	assertions.Equal(query.IdentityDirectionRecipient, ctx.Identity.Direction)
	assertions.Empty(ctx.Identity.ParticipantIDs)
}

func TestExploreIdentityFilterEmptyDirectionNormalizesToAny(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	request := ExploreHTTPRequest{Filters: []ExploreFilter{
		{Dimension: "source", Values: []string{"14"}},
		{Dimension: "identity", Values: []string{"14", "masked-shop@example.test", ""}},
	}}
	canonicalizeExploreRequest(&request)

	require.Len(request.Filters, 2)
	assert.Equal(ExploreFilter{
		Dimension: "identity",
		Values:    []string{"14", "masked-shop@example.test", "any"},
	}, request.Filters[0])
	ctx, err := exploreContext(request.Filters)
	require.NoError(err)
	require.NotNil(ctx.Identity)
	assert.Equal(query.IdentityDirectionAny, ctx.Identity.Direction)
}

func TestExploreIdentityFilterResolvesConfirmedEmailCaseInsensitively(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "archive-a@example.com")
	requirements.NoError(err)
	_, err = st.GetOrCreateSource("imap", "archive-b@example.com")
	requirements.NoError(err)
	participantID, err := st.EnsureParticipant("alice@example.com", "Alice", "example.com")
	requirements.NoError(err)
	requirements.NoError(st.AddAccountIdentity(source.ID, "Alice@Example.com", "manual"))
	base := newExploreDuckDBFixture(t)
	engine := &recordingExploreEngine{Engine: base, Explorer: base}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st, Engine: engine, Logger: testLogger(),
	})

	response := postExploreJSON(t, srv, "/api/v1/explore", `{
		"filters":[
			{"dimension":"source","values":["1"]},
			{"dimension":"identity","values":["1","ALICE@EXAMPLE.COM","sender"]}
		]
	}`)

	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	requirements.NotNil(engine.request.Context.Identity)
	assertions.Equal(source.ID, engine.request.Context.Identity.SourceID)
	assertions.Equal([]int64{participantID}, engine.request.Context.Identity.ParticipantIDs)
	assertions.Equal("Alice@Example.com", engine.request.Context.Identity.EmailIdentifier,
		"the stored email identifier must reach the predicate for envelope matching")
	assertions.Equal(query.IdentityDirectionSender, engine.request.Context.Identity.Direction)
}

// TestExploreIdentityFilterConfirmedUnseenEmailIdentityKeepsEnvelopePredicate
// covers the merge edge where a confirmed email address no longer resolves to
// any participant: the filter must still carry the envelope predicate (the
// address may survive in message_recipients.envelope_address, the raw header
// snapshot) instead of short-circuiting to match-none.
func TestExploreIdentityFilterConfirmedUnseenEmailIdentityKeepsEnvelopePredicate(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("imap", "primary@example.test")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(source.ID, "unused-mask@example.test", "provider-alias"))
	base := newExploreDuckDBFixture(t)
	engine := &recordingExploreEngine{Engine: base, Explorer: base}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st, Engine: engine, Logger: testLogger(),
	})

	response := postExploreJSON(t, srv, "/api/v1/explore", `{
		"filters":[
			{"dimension":"source","values":["1"]},
			{"dimension":"identity","values":["1","unused-mask@example.test","recipient"]}
		]
	}`)

	require.Equal(http.StatusOK, response.Code, response.Body.String())
	require.NotNil(engine.request.Context.Identity)
	assert.Equal(source.ID, engine.request.Context.Identity.SourceID)
	assert.False(engine.request.Context.Identity.MatchNone,
		"an email identity stays matchable through envelope snapshots")
	assert.Equal("unused-mask@example.test", engine.request.Context.Identity.EmailIdentifier)
	assert.Empty(engine.request.Context.Identity.ParticipantIDs)
	var body ExploreHTTPResponse
	require.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	require.NotNil(body.TotalCount)
	assert.Zero(*body.TotalCount)
}

// TestExploreIdentityFilterAcceptsConfirmedUnseenPhoneIdentityAsMatchNone
// keeps the match-none short-circuit for identifier types without an envelope
// surface: a confirmed phone identity with no participant evidence has
// nothing left to match.
func TestExploreIdentityFilterAcceptsConfirmedUnseenPhoneIdentityAsMatchNone(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("imap", "primary@example.test")
	require.NoError(err)
	require.NoError(st.AddAccountIdentity(source.ID, "+15550100003", "manual"))
	base := newExploreDuckDBFixture(t)
	engine := &recordingExploreEngine{Engine: base, Explorer: base}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st, Engine: engine, Logger: testLogger(),
	})

	response := postExploreJSON(t, srv, "/api/v1/explore", `{
		"filters":[
			{"dimension":"source","values":["1"]},
			{"dimension":"identity","values":["1","+15550100003","recipient"]}
		]
	}`)

	require.Equal(http.StatusOK, response.Code, response.Body.String())
	require.NotNil(engine.request.Context.Identity)
	assert.True(engine.request.Context.Identity.MatchNone)
	assert.Empty(engine.request.Context.Identity.EmailIdentifier)
	assert.Empty(engine.request.Context.Identity.ParticipantIDs)
	var body ExploreHTTPResponse
	require.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	require.NotNil(body.TotalCount)
	assert.Zero(*body.TotalCount)
}

func TestExploreIdentityFilterRejectsInvalidAndUnconfirmedIdentitiesWithoutLoggingAddress(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	sourceA, err := st.GetOrCreateSource("gmail", "archive-a@example.com")
	requirements.NoError(err)
	sourceB, err := st.GetOrCreateSource("imap", "archive-b@example.com")
	requirements.NoError(err)
	_, err = st.EnsureParticipant("unconfirmed-private@example.test", "Preview", "example.test")
	requirements.NoError(err)
	requirements.NoError(st.AddAccountIdentity(sourceB.ID, "other-source-private@example.test", "manual"))

	tests := []struct {
		name    string
		address string
		body    string
	}{
		{
			name:    "unconfirmed",
			address: "unconfirmed-private@example.test",
			body: `{"filters":[
				{"dimension":"source","values":["1"]},
				{"dimension":"identity","values":["1","unconfirmed-private@example.test","any"]}
			]}`,
		},
		{
			name:    "confirmed only for another source",
			address: "other-source-private@example.test",
			body: `{"filters":[
				{"dimension":"source","values":["1"]},
				{"dimension":"identity","values":["1","other-source-private@example.test","any"]}
			]}`,
		},
		{
			name:    "source mismatch",
			address: "other-source-private@example.test",
			body: `{"filters":[
				{"dimension":"source","values":["2"]},
				{"dimension":"identity","values":["1","other-source-private@example.test","any"]}
			]}`,
		},
		{
			name: "all sources",
			body: `{"filters":[
				{"dimension":"source","values":["1","2"]},
				{"dimension":"identity","values":["1","unconfirmed-private@example.test","any"]}
			]}`,
		},
		{
			name: "duplicate source",
			body: `{"filters":[
				{"dimension":"source","values":["1"]},
				{"dimension":"source","values":["1"]},
				{"dimension":"identity","values":["1","unconfirmed-private@example.test","any"]}
			]}`,
		},
		{
			name: "malformed tuple",
			body: `{"filters":[
				{"dimension":"source","values":["1"]},
				{"dimension":"identity","values":["1","unconfirmed-private@example.test"]}
			]}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
			srv := NewServerWithOptions(ServerOptions{
				Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
				Store:  st, Engine: newExploreDuckDBFixture(t), Logger: logger,
			})

			response := postExploreJSON(t, srv, "/api/v1/explore", tt.body)

			assert.Equal(http.StatusBadRequest, response.Code, response.Body.String())
			var apiErr ErrorResponse
			require.NoError(json.Unmarshal(response.Body.Bytes(), &apiErr))
			assert.Equal("invalid_identity_filter", apiErr.Error)
			if tt.address != "" {
				assert.NotContains(apiErr.Message, tt.address)
				assert.NotContains(logs.String(), tt.address)
			}
		})
	}

	assert.New(t).Equal(int64(1), sourceA.ID)
}

func TestExploreIdentityFilterPreservesResolverContextErrors(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "archive-a@example.com")
	require.NoError(err)
	assert.Equal(int64(1), source.ID)

	const identifier = "private-timeout@example.test"
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  &identityResolveErrorStore{MessageStore: st, MessageIdentityStore: st, err: context.DeadlineExceeded},
		Engine: newExploreDuckDBFixture(t), Logger: testLogger(),
	})
	response := postExploreJSON(t, srv, "/api/v1/explore", `{
		"filters":[
			{"dimension":"source","values":["1"]},
			{"dimension":"identity","values":["1","private-timeout@example.test","any"]}
		]
	}`)

	assert.Equal(http.StatusServiceUnavailable, response.Code, response.Body.String())
	var apiErr ErrorResponse
	require.NoError(json.Unmarshal(response.Body.Bytes(), &apiErr))
	assert.Equal("query_timeout", apiErr.Error)
	assert.NotContains(apiErr.Message, identifier)
}

type identityResolveErrorStore struct {
	MessageStore
	MessageIdentityStore

	err error
}

func (s *identityResolveErrorStore) ResolveAccountIdentityContext(
	context.Context,
	int64,
	string,
) (store.ResolvedAccountIdentity, error) {
	return store.ResolvedAccountIdentity{}, s.err
}

func TestExploreFullTextResolverBoundsCandidateTransfer(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	require := require.New(t)
	require.Equal(10_000, query.MaxExploreCandidateMessageIDs)
	store := &mockStore{stats: &StoreStats{}}
	store.searchMessagesQueryFunc = func(_ *search.Query, offset, limit int) ([]APIMessage, int64, error) {
		const resolverResultCount = 10_001
		remaining := resolverResultCount - offset
		if remaining <= 0 {
			return nil, resolverResultCount, nil
		}
		count := min(limit, remaining)
		messages := make([]APIMessage, count)
		for index := range messages {
			messages[index].ID = int64(offset + index + 1)
		}
		return messages, resolverResultCount, nil
	}
	base := newExploreDuckDBFixture(t)
	engine := &recordingExploreEngine{Engine: base, Explorer: base}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  store, Engine: engine, Logger: testLogger(),
	})

	response := postExploreJSON(t, srv, "/api/v1/explore", `{"query":"alpha","search_mode":"full_text","limit":50}`)
	require.Equal(http.StatusOK, response.Code, response.Body.String())
	var body ExploreHTTPResponse
	require.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	assertions.True(body.CandidatePoolSaturated)
	assertions.Nil(body.TotalCount, "a bounded lexical candidate set must not publish an exact total")
	assertions.Equal([]int{query.MaxExploreCandidateMessageIDs}, store.searchMessagesQueryLimits)
	assertions.Equal(10_000, store.searchMessagesQueryTransferred)
	assertions.Len(engine.request.Search.CandidateMessageIDs, 10_000)
	preflight := postExploreJSON(t, srv, "/api/v1/explore/preflight", fmt.Sprintf(`{
		"selection":{"mode":"all_matching","predicate":{"query":"alpha","search_mode":"full_text"},
		"exclusions":[],"cache_revision":%q,"search_provenance":{"lexical_index_revision":%q}}
	}`, body.CacheRevision, body.SearchProvenance.LexicalIndexRevision))
	assertions.Equal(http.StatusConflict, preflight.Code, preflight.Body.String())
	assertions.Contains(preflight.Body.String(), "candidate_pool_saturated")
}

// filteredCandidateMockSearch returns a SearchMessagesQuery stub over a fixed
// population split by source: unfiltered queries see every ID, while queries
// scoped to sourceID see only filteredIDs — mirroring how the real store
// applies AccountIDs inside SQLite before ranking and pagination.
func filteredCandidateMockSearch(allIDs, filteredIDs []int64, sourceID int64) func(*search.Query, int, int) ([]APIMessage, int64, error) {
	return func(q *search.Query, offset, limit int) ([]APIMessage, int64, error) {
		population := allIDs
		if slices.Equal(q.AccountIDs, []int64{sourceID}) {
			population = filteredIDs
		}
		total := int64(len(population))
		if offset >= len(population) {
			return nil, total, nil
		}
		end := min(offset+limit, len(population))
		messages := make([]APIMessage, 0, end-offset)
		for _, id := range population[offset:end] {
			messages = append(messages, APIMessage{ID: id})
		}
		return messages, total, nil
	}
}

func TestExploreFullTextAppliesFiltersBeforeCandidateCap(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	allIDs := make([]int64, query.MaxExploreCandidateMessageIDs+50)
	for i := range allIDs {
		allIDs[i] = int64(i + 1)
	}
	filteredIDs := allIDs[query.MaxExploreCandidateMessageIDs:]
	store := &mockStore{stats: &StoreStats{}}
	store.searchMessagesQueryFunc = filteredCandidateMockSearch(allIDs, filteredIDs, 2)
	base := newExploreDuckDBFixture(t)
	engine := &recordingExploreEngine{Engine: base, Explorer: base}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  store, Engine: engine, Logger: testLogger(),
	})

	response := postExploreJSON(t, srv, "/api/v1/explore", `{
		"query":"alpha","search_mode":"full_text","limit":50,
		"filters":[{"dimension":"source","values":["2"]}]
	}`)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	var body ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	requirements.NotNil(store.searchMessagesQueryLast)
	assertions.Equal([]int64{2}, store.searchMessagesQueryLast.AccountIDs, "the source filter must reach the lexical resolver")
	assertions.False(body.CandidatePoolSaturated, "the filtered population fits the candidate cap")
	assertions.NotNil(body.TotalCount, "an unsaturated candidate pool publishes an exact total")
	assertions.Equal(filteredIDs, engine.request.Search.CandidateMessageIDs, "candidates beyond the unfiltered cap must survive")

	groups := postExploreJSON(t, srv, "/api/v1/explore/groups", `{
		"grouping":["source"],"query":"alpha","search_mode":"full_text",
		"filters":[{"dimension":"source","values":["2"]}]
	}`)
	assertions.Equal(http.StatusOK, groups.Code, groups.Body.String())
}

func TestExploreHybridLexicalBranchResolvesWithFilters(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	allIDs := make([]int64, query.MaxExploreCandidateMessageIDs+1)
	for i := range allIDs {
		allIDs[i] = int64(i + 1)
	}
	backend := &fakeFusingBackend{
		fakeVectorBackend: &fakeVectorBackend{
			active: &vector.Generation{ID: 7, Model: "test", Dimension: 2, Fingerprint: "test:2", State: vector.GenerationActive},
		},
		fusedHits: []vector.FusedHit{{MessageID: 1, RRFScore: .9, VectorScore: .9}},
	}
	hybridEngine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 2}, hybrid.Config{ExpectedFingerprint: "test:2"})
	store := &mockStore{stats: &StoreStats{}}
	store.searchMessagesQueryFunc = filteredCandidateMockSearch(allIDs, []int64{1, 2}, 1)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  store, Engine: newExploreDuckDBFixture(t),
		HybridEngine: hybridEngine, Backend: backend, Logger: testLogger(),
	})

	response := postExploreJSON(t, srv, "/api/v1/explore", `{
		"query":"alpha","search_mode":"hybrid","limit":10,
		"filters":[{"dimension":"source","values":["1"]}]
	}`)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	var body ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	requirements.NotNil(store.searchMessagesQueryLast)
	assertions.Equal([]int64{1}, store.searchMessagesQueryLast.AccountIDs, "the hybrid lexical branch must resolve with filters")
	assertions.False(body.CandidatePoolSaturated, "saturation reflects the filtered lexical membership")
	requirements.NotEmpty(body.CandidateSnapshotID)
	snapshot, ok := srv.exploreState.snapshot(body.CandidateSnapshotID, exploreSnapshotRequestHash(ExploreHTTPRequest{
		Query: "alpha", SearchMode: exploreSearchModeHybrid,
		Filters: []ExploreFilter{{Dimension: "source", Values: []string{"1"}}},
	}))
	requirements.True(ok)
	assertions.Equal([]int64{1, 2}, snapshot.LexicalIDs, "the snapshot stores the filtered lexical membership")
}

// fakeFusingBackend upgrades fakeVectorBackend with the FusingBackend
// capability so hybrid-mode explore requests can run end to end.
type fakeFusingBackend struct {
	*fakeVectorBackend

	fusedHits  []vector.FusedHit
	fusedCalls int
	fusedLast  *vector.FusedRequest
}

func (f *fakeFusingBackend) FusedSearch(_ context.Context, req vector.FusedRequest) ([]vector.FusedHit, vector.SearchMetadata, error) {
	f.fusedCalls++
	f.fusedLast = &req
	return f.fusedHits, vector.SearchMetadata{}, nil
}

func TestExploreHybridLowercasesSubjectTermsForBoost(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	backend := &fakeFusingBackend{
		fakeVectorBackend: &fakeVectorBackend{
			active: &vector.Generation{ID: 7, Model: "test", Dimension: 2, Fingerprint: "test:2", State: vector.GenerationActive},
		},
		fusedHits: []vector.FusedHit{{MessageID: 1, RRFScore: .9, VectorScore: .9}},
	}
	hybridEngine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 2}, hybrid.Config{ExpectedFingerprint: "test:2"})
	store := &mockStore{stats: &StoreStats{}}
	store.searchMessagesQueryFunc = filteredCandidateMockSearch([]int64{1}, nil, -1)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  store, Engine: newExploreDuckDBFixture(t),
		HybridEngine: hybridEngine, Backend: backend, Logger: testLogger(),
	})

	response := postExploreJSON(t, srv, "/api/v1/explore", `{
		"query":"Quarterly Report","search_mode":"hybrid","limit":10
	}`)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	requirements.NotNil(backend.fusedLast, "the hybrid request must reach the fusing backend")
	assertions.Equal([]string{"quarterly", "report"}, backend.fusedLast.SubjectTerms,
		"subject-boost terms must be lowercased to match lowercased subjects")
}

// All three messages match "alpha". Use the same source and conversation
// IDs as exploreFixtureDefaultMessages so either filter can narrow the search.
func newScopedFullTextServer(t *testing.T) (*Server, *store.Store) {
	t.Helper()
	requirements := require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	sourceA, err := st.GetOrCreateSource("gmail", "archive-a@example.com")
	requirements.NoError(err)
	sourceB, err := st.GetOrCreateSource("imap", "archive-b@example.com")
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO conversations
		(id, source_id, source_conversation_id, conversation_type) VALUES
		(101, 1, 'thread-a', 'email_thread'), (102, 1, 'thread-b', 'email_thread'),
		(103, 2, 'thread-c', 'email_thread')`)
	requirements.NoError(err)
	messages := []struct {
		sourceID       int64
		conversationID int64
		sourceMessage  string
		sentAt         time.Time
	}{
		{sourceA.ID, 101, "m1", time.Date(2026, 7, 18, 10, 0, 0, 0, time.UTC)},
		{sourceA.ID, 102, "m2", time.Date(2026, 7, 18, 11, 0, 0, 0, time.UTC)},
		{sourceB.ID, 103, "m3", time.Date(2026, 7, 18, 9, 0, 0, 0, time.UTC)},
	}
	const sharedBody = "alpha shared message body"
	for i, message := range messages {
		messageID, err := st.UpsertMessage(&store.Message{
			ConversationID: message.conversationID, SourceID: message.sourceID,
			SourceMessageID: message.sourceMessage, MessageType: "email",
			SentAt:  sql.NullTime{Time: message.sentAt, Valid: true},
			Subject: sql.NullString{String: sharedBody, Valid: true}, SizeEstimate: 100,
		})
		requirements.NoError(err)
		requirements.Equal(int64(i+1), messageID, "fixture IDs must align with committed analytical facts")
		requirements.NoError(st.UpsertMessageBody(messageID, sql.NullString{String: sharedBody, Valid: true}, sql.NullString{}))
	}
	_, err = st.BackfillFTS(nil)
	requirements.NoError(err)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: st,
		Engine: newExploreDuckDBFixture(t), SavedViewStore: st, Logger: testLogger(),
	})
	// Cleanup runs after t.Context() is canceled.
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	return srv, st
}

func TestExploreFullTextLocalTimeBeforeCandidateCap(t *testing.T) {
	t.Parallel()
	srv, _ := newScopedFullTextServer(t)
	// The three matches are at 09:00, 10:00, and 11:00 UTC.
	for _, tc := range []struct {
		zone, dimension string
		wantIDs         []int64
	}{
		{"Pacific/Kiritimati", "before", []int64{1, 3}},
		{"Pacific/Honolulu", "after", []int64{2}},
	} {
		t.Run(tc.dimension, func(t *testing.T) {
			srv.lexicalCandidateCap = len(tc.wantIDs)
			response := postExploreJSON(t, srv, "/api/v1/explore", fmt.Sprintf(`{
				"query":"alpha","search_mode":"full_text","timezone":%q,
				"filters":[{"dimension":%q,"values":["2026-07-18T10:30:00Z"]}]
			}`, tc.zone, tc.dimension))
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			var body ExploreHTTPResponse
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
			var ids []int64
			for _, row := range body.Rows {
				require.NotNil(t, row.AnchorMessageID)
				ids = append(ids, *row.AnchorMessageID)
			}
			assert.ElementsMatch(t, tc.wantIDs, ids)
			assert.False(t, body.CandidatePoolSaturated)
		})
	}
}

func TestExploreFullTextLocalDayExcludesNextDayBeforeCap(t *testing.T) {
	t.Parallel()
	srv, _ := newScopedFullTextServer(t)
	srv.lexicalCandidateCap = 2

	// Honolulu midnight falls between the 09:00 UTC match and the two newer matches.
	response := postExploreJSON(t, srv, "/api/v1/explore", `{
		"query":"alpha","search_mode":"full_text","timezone":"Pacific/Honolulu",
		"filters":[
			{"dimension":"after","values":["2026-07-17T10:00:00Z"]},
			{"dimension":"before","values":["2026-07-18T10:00:00Z"]}
		]
	}`)
	require.Equal(t, http.StatusOK, response.Code, response.Body.String())
	var body ExploreHTTPResponse
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
	require.Len(t, body.Rows, 1)
	require.NotNil(t, body.Rows[0].AnchorMessageID)
	assert.Equal(t, int64(3), *body.Rows[0].AnchorMessageID)
	assert.False(t, body.CandidatePoolSaturated)
}

func TestExploreFullTextSourceFilterFindsMatchesBeyondUnfilteredCap(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	srv, _ := newScopedFullTextServer(t)
	srv.lexicalCandidateCap = 2

	unfiltered := postExploreJSON(t, srv, "/api/v1/explore", `{"query":"alpha","search_mode":"full_text"}`)
	requirements.Equal(http.StatusOK, unfiltered.Code, unfiltered.Body.String())
	var unfilteredBody ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(unfiltered.Body.Bytes(), &unfilteredBody))
	requirements.True(unfilteredBody.CandidatePoolSaturated, "the shrunken cap must bind for the unfiltered query")

	filtered := postExploreJSON(t, srv, "/api/v1/explore", `{
		"query":"alpha","search_mode":"full_text",
		"filters":[{"dimension":"source","values":["2"]}]
	}`)
	requirements.Equal(http.StatusOK, filtered.Code, filtered.Body.String())
	var body ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(filtered.Body.Bytes(), &body))
	assertions.False(body.CandidatePoolSaturated, "the filtered population fits the cap")
	requirements.Len(body.Rows, 1, "the filtered match ranked beyond the unfiltered cap must be found")
	requirements.NotNil(body.Rows[0].AnchorMessageID)
	assertions.Equal(int64(3), *body.Rows[0].AnchorMessageID)
	requirements.NotNil(body.TotalCount)
	assertions.Equal(int64(1), *body.TotalCount)
}

func TestExploreFullTextMailingListFiltersFindMatchesBeyondUnfilteredCap(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "archive@example.com")
	requirements.NoError(err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "thread", "Thread")
	requirements.NoError(err)

	messages := []struct {
		sourceMessageID string
		listID          string
		sentAt          time.Time
	}{
		{"m1", "<target.example.test>", time.Date(2026, 7, 18, 9, 0, 0, 0, time.UTC)},
		{"m2", "<primary.example.test>", time.Date(2026, 7, 18, 10, 0, 0, 0, time.UTC)},
		{"m3", "<other.example.test>", time.Date(2026, 7, 18, 11, 0, 0, 0, time.UTC)},
	}
	const sharedBody = "alpha shared message body"
	for i, message := range messages {
		messageID, err := st.UpsertMessage(&store.Message{
			ConversationID: conversationID, SourceID: source.ID,
			SourceMessageID: message.sourceMessageID, MessageType: "email",
			SentAt:  sql.NullTime{Time: message.sentAt, Valid: true},
			Subject: sql.NullString{String: sharedBody, Valid: true},
			ListID:  sql.NullString{String: message.listID, Valid: true}, SizeEstimate: 100,
		})
		requirements.NoError(err)
		requirements.Equal(int64(i+1), messageID, "fixture IDs must align with committed analytical facts")
		requirements.NoError(st.UpsertMessageBody(messageID,
			sql.NullString{String: sharedBody, Valid: true}, sql.NullString{}))
	}
	_, err = st.BackfillFTS(nil)
	requirements.NoError(err)

	engine, _ := newExploreDuckDBFixtureWithMessages(t,
		`(1::BIGINT, 1::BIGINT, 'm1', 101::BIGINT, 'Target', 'alpha', TIMESTAMP '2026-07-18 09:00:00', 100::BIGINT, false, 0::INTEGER, NULL::TIMESTAMP, NULL::BIGINT, NULL::BIGINT, 'email', '<target.example.test>', false, 2026, 7),
		(2::BIGINT, 1::BIGINT, 'm2', 102::BIGINT, 'Primary only', 'alpha', TIMESTAMP '2026-07-18 10:00:00', 100::BIGINT, false, 0::INTEGER, NULL::TIMESTAMP, NULL::BIGINT, NULL::BIGINT, 'email', '<primary.example.test>', false, 2026, 7),
		(3::BIGINT, 1::BIGINT, 'm3', 103::BIGINT, 'Other', 'alpha', TIMESTAMP '2026-07-18 11:00:00', 100::BIGINT, false, 0::INTEGER, NULL::TIMESTAMP, NULL::BIGINT, NULL::BIGINT, 'email', '<other.example.test>', false, 2026, 7)`,
		3)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: st,
		Engine: engine, Logger: testLogger(),
	})
	srv.lexicalCandidateCap = 2

	response := postExploreJSON(t, srv, "/api/v1/explore", `{
		"query":"alpha","search_mode":"full_text",
		"filters":[
			{"dimension":"mailing_list","values":["<target.example.test>","<primary.example.test>"]},
			{"dimension":"mailing_list","values":["<target.example.test>","<secondary.example.test>"]}
		]
	}`)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	var body ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	assertions.False(body.CandidatePoolSaturated, "the exact filtered population fits the cap")
	requirements.Len(body.Rows, 1, "the matching list message ranked beyond the unfiltered cap must be found")
	requirements.NotNil(body.Rows[0].AnchorMessageID)
	assertions.Equal(int64(1), *body.Rows[0].AnchorMessageID)
	requirements.NotNil(body.TotalCount)
	assertions.Equal(int64(1), *body.TotalCount)
}

func TestApplyLexicalFilterPushdown(t *testing.T) {
	t.Parallel()
	rooms := []explorecatalog.ScopeValue{{ID: 101}, {ID: 102}}
	sources := []explorecatalog.ScopeValue{{ID: 1, IsSource: true}, {ID: 2, IsSource: true}}
	afterFilter := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	beforeFilter := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	afterQuery := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	beforeQuery := time.Date(2026, 5, 1, 0, 0, 0, 0, time.UTC)
	tests := []struct {
		name      string
		parsed    search.Query
		filters   query.Context
		matchable bool
		want      search.Query
	}{
		{
			name:      "source filter fills empty accounts",
			filters:   query.Context{SourceIDs: []int64{2, 3}},
			matchable: true,
			want:      search.Query{AccountIDs: []int64{2, 3}},
		},
		{
			name:      "source filter intersects in operator",
			parsed:    search.Query{AccountIDs: []int64{1, 2}},
			filters:   query.Context{SourceIDs: []int64{2, 3}},
			matchable: true,
			want:      search.Query{AccountIDs: []int64{2}},
		},
		{
			name:      "disjoint sources match nothing",
			parsed:    search.Query{AccountIDs: []int64{1}},
			filters:   query.Context{SourceIDs: []int64{2}},
			matchable: false,
			want:      search.Query{AccountIDs: []int64{}},
		},
		{
			name:      "scope preserves both query restrictions",
			parsed:    search.Query{AccountIDs: []int64{1, 2, 3}, ConversationIDs: []int64{103}},
			filters:   query.Context{SourceIDs: []int64{2, 3}, ConversationScope: append(sources, rooms...)},
			matchable: true,
			want:      search.Query{AccountIDs: []int64{2, 3}, ConversationIDs: []int64{103}, ConversationScope: append(sources, rooms...)},
		},
		{
			name:      "message type filter lowercases and intersects",
			parsed:    search.Query{MessageTypes: []string{"sms", "mms"}},
			filters:   query.Context{MessageTypes: []string{"SMS"}},
			matchable: true,
			want:      search.Query{MessageTypes: []string{"sms"}},
		},
		{
			name:      "disjoint message types match nothing",
			parsed:    search.Query{MessageTypes: []string{"email"}},
			filters:   query.Context{MessageTypes: []string{"sms"}},
			matchable: false,
			want:      search.Query{MessageTypes: []string{"email"}},
		},
		{
			name:      "date filters only tighten bounds",
			parsed:    search.Query{AfterDate: &afterQuery, BeforeDate: &beforeQuery},
			filters:   query.Context{After: &afterFilter, Before: &beforeFilter},
			matchable: true,
			want:      search.Query{AfterDate: &afterQuery, BeforeDate: &beforeQuery},
		},
		{
			name:      "date filters narrow open bounds",
			filters:   query.Context{After: &afterFilter, Before: &beforeFilter},
			matchable: true,
			want:      search.Query{AfterDate: &afterFilter, BeforeDate: &beforeFilter},
		},
		{
			name:   "mailing list filters preserve exact repeated groups",
			parsed: search.Query{ListIDs: []string{"target"}},
			filters: query.Context{
				MailingLists:                []string{"<target.example.test>", "<primary.example.test>"},
				AdditionalMailingListGroups: [][]string{{"<target.example.test>", "<secondary.example.test>"}},
			},
			matchable: true,
			want: search.Query{
				ListIDs: []string{"target"},
				ListIDExactGroups: [][]string{
					{"<target.example.test>", "<primary.example.test>"},
					{"<target.example.test>", "<secondary.example.test>"},
				},
			},
		},
		{
			name:      "participant and domain filters stay analytical",
			filters:   query.Context{ParticipantIDs: []int64{5}, Domains: []string{"example.com"}, Deletion: query.DeletionDeleted},
			matchable: true,
			want:      search.Query{},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			parsed := tt.parsed
			matchable := applyLexicalFilterPushdown(&parsed, tt.filters)
			assert.Equal(t, tt.matchable, matchable)
			if matchable {
				assert.Equal(t, tt.want, parsed)
			}
		})
	}
}

// TestExploreSemanticVectorFilterMergeMirrorsLexicalPushdown proves the
// vector backend filter obeys the lexical pushdown semantics: request
// filters intersect with equivalent query operators and date bounds only
// tighten, so a filter can never broaden the candidate predicate beyond
// what the query text alone would match.
func TestExploreSemanticVectorFilterMergeMirrorsLexicalPushdown(t *testing.T) {
	t.Parallel()
	utcDate := func(month, day int) *time.Time {
		bound := time.Date(2026, time.Month(month), day, 0, 0, 0, 0, time.UTC)
		return &bound
	}
	tests := []struct {
		name             string
		body             string
		wantSourceIDs    []int64
		wantMessageTypes []string
		wantListIDGroups [][]string
		wantAfter        *time.Time
		wantBefore       *time.Time
	}{
		{
			name: "filters fill open query dimensions",
			body: `{"query":"alpha","search_mode":"semantic","filters":[
				{"dimension":"source","values":["2"]},
				{"dimension":"message_type","values":["email"]}]}`,
			wantSourceIDs:    []int64{2},
			wantMessageTypes: []string{"email"},
		},
		{
			name: "message type filter intersects query operator instead of appending",
			body: `{"query":"alpha message_type:sms","search_mode":"semantic","filters":[
				{"dimension":"message_type","values":["SMS","email"]}]}`,
			wantMessageTypes: []string{"sms"},
		},
		{
			name: "tighter query date bounds survive looser filter bounds",
			body: `{"query":"alpha after:2026-03-01 before:2026-05-01","search_mode":"semantic","filters":[
				{"dimension":"after","values":["2026-01-01T00:00:00Z"]},
				{"dimension":"before","values":["2026-07-01T00:00:00Z"]}]}`,
			wantAfter:  utcDate(3, 1),
			wantBefore: utcDate(5, 1),
		},
		{
			name: "filter dates tighten open query bounds",
			body: `{"query":"alpha","search_mode":"semantic","filters":[
				{"dimension":"after","values":["2026-01-01T00:00:00Z"]}]}`,
			wantAfter: utcDate(1, 1),
		},
		{
			name: "mailing list filters preserve exact repeated groups",
			body: `{"query":"alpha","search_mode":"semantic","filters":[
				{"dimension":"mailing_list","values":["<target.example.test>","<primary.example.test>"]},
				{"dimension":"mailing_list","values":["<target.example.test>","<secondary.example.test>"]}]}`,
			wantListIDGroups: [][]string{
				{"<primary.example.test>", "<target.example.test>"},
				{"<secondary.example.test>", "<target.example.test>"},
			},
		},
	}
	assertBound := func(t *testing.T, want, got *time.Time, bound string) {
		t.Helper()
		if want == nil {
			assert.Nil(t, got, bound)
			return
		}
		require.NotNil(t, got, bound)
		assert.True(t, want.Equal(*got), "%s: want %s, got %s", bound, want, got)
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			backend := &fakeVectorBackend{
				active:     &vector.Generation{ID: 7, Model: "test", Dimension: 2, Fingerprint: "test:2", State: vector.GenerationActive},
				searchHits: []vector.Hit{{MessageID: 1, Score: .9, Rank: 1}},
			}
			hybridEngine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 2}, hybrid.Config{ExpectedFingerprint: "test:2"})
			store := &mockStore{messages: []APIMessage{{ID: 1}}, total: 1, stats: &StoreStats{}}
			srv := NewServerWithOptions(ServerOptions{
				Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: store,
				Engine: newExploreDuckDBFixture(t), HybridEngine: hybridEngine, Backend: backend, Logger: testLogger(),
			})

			response := postExploreJSON(t, srv, "/api/v1/explore", tt.body)
			requirements.Equal(http.StatusOK, response.Code, response.Body.String())
			assertions.Equal(tt.wantSourceIDs, backend.searchFilter.SourceIDs, "SourceIDs")
			assertions.Equal(tt.wantMessageTypes, backend.searchFilter.MessageTypes, "MessageTypes")
			assertions.Equal(tt.wantListIDGroups, backend.searchFilter.ListIDExactGroups, "ListIDExactGroups")
			assertBound(t, tt.wantAfter, backend.searchFilter.After, "After")
			assertBound(t, tt.wantBefore, backend.searchFilter.Before, "Before")
		})
	}
}

func TestExploreSemanticDisjointFilterShortCircuitsToEmptyCandidates(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	backend := &fakeVectorBackend{
		active:     &vector.Generation{ID: 7, Model: "test", Dimension: 2, Fingerprint: "test:2", State: vector.GenerationActive},
		searchHits: []vector.Hit{{MessageID: 3, Score: .9, Rank: 1}},
	}
	hybridEngine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 2}, hybrid.Config{ExpectedFingerprint: "test:2"})
	store := &mockStore{messages: []APIMessage{{ID: 3}}, total: 1, stats: &StoreStats{}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: store,
		Engine: newExploreDuckDBFixture(t), HybridEngine: hybridEngine, Backend: backend, Logger: testLogger(),
	})

	response := postExploreJSON(t, srv, "/api/v1/explore", `{
		"query":"alpha message_type:email","search_mode":"semantic",
		"filters":[{"dimension":"message_type","values":["sms"]}]
	}`)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	var body ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	assertions.Empty(body.Rows, "a disjoint operator/filter intersection matches nothing")
	assertions.False(body.CandidatePoolSaturated)
	assertions.Empty(body.NextCursor)
	requirements.NotNil(body.SearchProvenance.VectorGeneration)
	assertions.Equal(int64(7), *body.SearchProvenance.VectorGeneration)
	assertions.NotEmpty(body.CandidateSnapshotID, "empty candidate sets still issue a snapshot for follow-up calls")
	assertions.Zero(backend.searchLimit, "the vector index must not run a broadened query")
}

func TestExploreHybridDisjointFilterShortCircuitsToEmptyCandidates(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	backend := &fakeFusingBackend{
		fakeVectorBackend: &fakeVectorBackend{
			active: &vector.Generation{ID: 7, Model: "test", Dimension: 2, Fingerprint: "test:2", State: vector.GenerationActive},
		},
		fusedHits: []vector.FusedHit{{MessageID: 3, RRFScore: .9, VectorScore: .9}},
	}
	hybridEngine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 2}, hybrid.Config{ExpectedFingerprint: "test:2"})
	store := &mockStore{messages: []APIMessage{{ID: 3}}, total: 1, stats: &StoreStats{}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: store,
		Engine: newExploreDuckDBFixture(t), HybridEngine: hybridEngine, Backend: backend, Logger: testLogger(),
	})

	response := postExploreJSON(t, srv, "/api/v1/explore", `{
		"query":"alpha message_type:email","search_mode":"hybrid",
		"filters":[{"dimension":"message_type","values":["sms"]}]
	}`)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	var body ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	assertions.Empty(body.Rows)
	requirements.NotNil(body.SearchProvenance.VectorGeneration)
	assertions.Equal(int64(7), *body.SearchProvenance.VectorGeneration)
	assertions.NotEmpty(body.SearchProvenance.LexicalIndexRevision, "hybrid provenance keeps the lexical revision")
	assertions.Zero(backend.fusedCalls, "the fused query must not run for an unsatisfiable predicate")
}

func TestApplySemanticDeletionScope(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name         string
		searchMode   string
		deletion     query.DeletionFilter
		wantScope    string
		wantDeletion query.DeletionFilter
	}{
		{name: "full text leaves the context unrestricted", searchMode: exploreSearchModeFullText, deletion: query.DeletionAny, wantScope: "", wantDeletion: query.DeletionAny},
		{name: "no search leaves the context unrestricted", searchMode: "", deletion: query.DeletionAny, wantScope: "", wantDeletion: query.DeletionAny},
		{name: "semantic narrows unrestricted to active", searchMode: exploreSearchModeSemantic, deletion: query.DeletionAny, wantScope: "active", wantDeletion: query.DeletionActive},
		{name: "hybrid narrows unrestricted to active", searchMode: exploreSearchModeHybrid, deletion: query.DeletionAny, wantScope: "active", wantDeletion: query.DeletionActive},
		{name: "semantic keeps explicit active", searchMode: exploreSearchModeSemantic, deletion: query.DeletionActive, wantScope: "active", wantDeletion: query.DeletionActive},
		{name: "semantic leaves deleted for the resolver to reject", searchMode: exploreSearchModeSemantic, deletion: query.DeletionDeleted, wantScope: "", wantDeletion: query.DeletionDeleted},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			context := query.Context{Deletion: tt.deletion}
			scope := applySemanticDeletionScope(tt.searchMode, &context)
			assert.Equal(t, tt.wantScope, scope)
			assert.Equal(t, tt.wantDeletion, context.Deletion)
		})
	}
}

func TestLexicalDeletionScope(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	assertions.Equal(search.DeletionScopeAny, lexicalDeletionScope(query.DeletionAny),
		"an absent deletion filter is unrestricted, not active-only")
	assertions.Equal(search.DeletionScopeActive, lexicalDeletionScope(query.DeletionActive))
	assertions.Equal(search.DeletionScopeDeleted, lexicalDeletionScope(query.DeletionDeleted))
	assertions.Equal(search.DeletionScopeActive, lexicalDeletionScope(query.DeletionFilter("bogus")),
		"unknown values fail closed to the narrowest population")
}

func TestWithActiveDeletionFilterPinsHybridLexicalScope(t *testing.T) {
	t.Parallel()
	pinned := withActiveDeletionFilter([]ExploreFilter{
		{Dimension: "source", Values: []string{"1"}},
		{Dimension: exploreFilterDeletion, Values: []string{"any"}},
	})
	assert.Equal(t, []ExploreFilter{
		{Dimension: "source", Values: []string{"1"}},
		{Dimension: exploreFilterDeletion, Values: []string{"active"}},
	}, pinned, "an existing deletion filter is replaced, not duplicated")
	assert.Equal(t, []ExploreFilter{{Dimension: exploreFilterDeletion, Values: []string{"active"}}},
		withActiveDeletionFilter(nil), "the active pin is added when no deletion filter exists")
}

func TestExploreSemanticRejectsDeletedOnlyFilter(t *testing.T) {
	t.Parallel()
	srv := newReviewSemanticServer(t)
	response := postExploreJSON(t, srv, "/api/v1/explore", `{
		"query":"alpha","search_mode":"semantic",
		"filters":[{"dimension":"deletion","values":["deleted"]}]
	}`)
	assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), "semantic_deletion_unsupported")
	assert.Contains(t, response.Body.String(), "active messages only")
}

func TestExploreSemanticNarrowsUnrestrictedDeletionToActive(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	base := newExploreDuckDBFixture(t)
	engine := &recordingExploreEngine{Engine: base, Explorer: base}
	backend := &fakeVectorBackend{
		active:     &vector.Generation{ID: 7, Model: "test", Dimension: 2, Fingerprint: "test:2", State: vector.GenerationActive},
		searchHits: []vector.Hit{{MessageID: 1, Score: .9, Rank: 1}},
	}
	hybridEngine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 2}, hybrid.Config{ExpectedFingerprint: "test:2"})
	store := &mockStore{messages: []APIMessage{{ID: 1}}, total: 1, stats: &StoreStats{}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: store,
		Engine: engine, HybridEngine: hybridEngine, Backend: backend, Logger: testLogger(),
	})

	semantic := postExploreJSON(t, srv, "/api/v1/explore", `{"query":"alpha","search_mode":"semantic"}`)
	requirements.Equal(http.StatusOK, semantic.Code, semantic.Body.String())
	var semanticBody ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(semantic.Body.Bytes(), &semanticBody))
	assertions.Equal("active", semanticBody.SearchDeletionScope, "the narrowing must be declared, not silent")
	assertions.Equal(query.DeletionActive, engine.request.Context.Deletion, "the analytical context must match the declared scope")

	fullText := postExploreJSON(t, srv, "/api/v1/explore", `{"query":"alpha","search_mode":"full_text"}`)
	requirements.Equal(http.StatusOK, fullText.Code, fullText.Body.String())
	var raw map[string]json.RawMessage
	requirements.NoError(json.Unmarshal(fullText.Body.Bytes(), &raw))
	assertions.NotContains(raw, "search_deletion_scope", "full text keeps the unrestricted deletion context")
	assertions.Equal(query.DeletionAny, engine.request.Context.Deletion)

	groups := postExploreJSON(t, srv, "/api/v1/explore/groups", `{"grouping":["source"],"query":"alpha","search_mode":"semantic"}`)
	requirements.Equal(http.StatusOK, groups.Code, groups.Body.String())
	var groupsBody ExploreGroupsHTTPResponse
	requirements.NoError(json.Unmarshal(groups.Body.Bytes(), &groupsBody))
	assertions.Equal("active", groupsBody.SearchDeletionScope)

	files := postExploreJSON(t, srv, "/api/v1/explore/files", `{"predicate":{"query":"alpha","search_mode":"semantic"}}`)
	requirements.Equal(http.StatusOK, files.Code, files.Body.String())
	var filesBody ExploreFilesHTTPResponse
	requirements.NoError(json.Unmarshal(files.Body.Bytes(), &filesBody))
	assertions.Equal("active", filesBody.SearchDeletionScope, "file pages declare the narrowing like entries and groups")
}

type recordingExploreEngine struct {
	query.Engine
	query.Explorer

	request query.ExploreRequest
}

func (e *recordingExploreEngine) Explore(ctx context.Context, request query.ExploreRequest) (*query.ExploreResponse, error) {
	e.request = request
	return e.Explorer.Explore(ctx, request)
}

// newReviewSemanticIntersectionServer builds a semantic explore server whose
// vector backend ranks all three fixture messages, so participant and domain
// filters can partition the candidate set: messages 1 and 2 involve only
// Alice (participant 1, example.com) while message 3 also involves Bob
// (participant 2, members.example).
func newReviewSemanticIntersectionServer(t *testing.T) (*Server, *fakeVectorBackend) {
	t.Helper()
	backend := &fakeVectorBackend{
		active: &vector.Generation{ID: 7, Model: "test", Dimension: 2, Fingerprint: "test:2", State: vector.GenerationActive},
		searchHits: []vector.Hit{
			{MessageID: 1, Score: .9, Rank: 1}, {MessageID: 2, Score: .8, Rank: 2}, {MessageID: 3, Score: .7, Rank: 3},
		},
	}
	hybridEngine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 2}, hybrid.Config{ExpectedFingerprint: "test:2"})
	store := &mockStore{messages: []APIMessage{{ID: 1}, {ID: 2}, {ID: 3}}, total: 3, stats: &StoreStats{}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: store,
		Engine: newExploreDuckDBFixture(t), HybridEngine: hybridEngine, Backend: backend, Logger: testLogger(),
	})
	return srv, backend
}

func TestExploreSemanticParticipantAndDomainFiltersNarrowRankedCandidates(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name   string
		filter string
	}{
		{name: "participant filter", filter: `{"dimension":"participant","values":["2"]}`},
		{name: "domain filter", filter: `{"dimension":"domain","values":["members.example"]}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)
			srv, backend := newReviewSemanticIntersectionServer(t)

			response := postExploreJSON(t, srv, "/api/v1/explore", fmt.Sprintf(
				`{"query":"alpha","search_mode":"semantic","limit":10,"filters":[%s]}`, tt.filter,
			))
			requirements.Equal(http.StatusOK, response.Code, response.Body.String())
			var body ExploreHTTPResponse
			requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
			requirements.Len(body.Rows, 1, "only the ranked candidate involving the person or domain survives")
			assertions.Equal("source:2:message:m3", body.Rows[0].Key)
			assertions.False(body.CandidatePoolSaturated)
			requirements.NotNil(body.SearchProvenance.VectorGeneration)
			assertions.Equal(int64(7), *body.SearchProvenance.VectorGeneration)
			assertions.NotEmpty(body.CandidateSnapshotID)
			assertions.True(backend.searchFilter.IsEmpty(), "participant and domain filters must stay out of the vector ranking predicate")
			assertions.Equal(exploreMaxLimit, backend.searchLimit, "the vector query still ranks the unnarrowed population")
		})
	}
}

func TestExploreSemanticGroupsAndPreflightAcceptParticipantFilter(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	srv, _ := newReviewSemanticIntersectionServer(t)

	groups := postExploreJSON(t, srv, "/api/v1/explore/groups", `{
		"grouping":["source"],"query":"alpha","search_mode":"semantic",
		"filters":[{"dimension":"participant","values":["2"]}]
	}`)
	requirements.Equal(http.StatusOK, groups.Code, groups.Body.String())
	var groupsBody ExploreGroupsHTTPResponse
	requirements.NoError(json.Unmarshal(groups.Body.Bytes(), &groupsBody))
	requirements.Len(groupsBody.Rows, 1)
	assertions.Equal("2", groupsBody.Rows[0].Key, "only message 3's source remains after the participant intersection")
	assertions.Equal(int64(1), groupsBody.Rows[0].Count)
	assertions.Equal(int64(1), groupsBody.TotalCount)

	list := postExploreJSON(t, srv, "/api/v1/explore", `{
		"query":"alpha","search_mode":"semantic","limit":10,
		"filters":[{"dimension":"participant","values":["2"]}]
	}`)
	requirements.Equal(http.StatusOK, list.Code, list.Body.String())
	var listBody ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(list.Body.Bytes(), &listBody))
	requirements.NotEmpty(listBody.CandidateSnapshotID)

	preflight := postExploreJSON(t, srv, "/api/v1/explore/preflight", fmt.Sprintf(`{
		"selection":{"mode":"all_matching","predicate":{"query":"alpha","search_mode":"semantic",
		"filters":[{"dimension":"participant","values":["2"]}]},
		"cache_revision":%q,"search_provenance":{"vector_generation":7},"candidate_snapshot_id":%q}
	}`, listBody.CacheRevision, listBody.CandidateSnapshotID))
	requirements.Equal(http.StatusOK, preflight.Code, preflight.Body.String())
	var preflightBody ExplorePreflightResponse
	requirements.NoError(json.Unmarshal(preflight.Body.Bytes(), &preflightBody))
	assertions.Equal(int64(1), preflightBody.Count, "preflight counts the filtered candidate intersection")
	assertions.Equal(int64(300), preflightBody.EstimatedBytes)
	requirements.NotNil(preflightBody.SearchProvenance.VectorGeneration)
	assertions.Equal(int64(7), *preflightBody.SearchProvenance.VectorGeneration)
}

func TestExploreHybridParticipantFilterNarrowsFusedCandidates(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	backend := &fakeFusingBackend{
		fakeVectorBackend: &fakeVectorBackend{
			active: &vector.Generation{ID: 7, Model: "test", Dimension: 2, Fingerprint: "test:2", State: vector.GenerationActive},
		},
		fusedHits: []vector.FusedHit{
			{MessageID: 2, RRFScore: .9, VectorScore: .9}, {MessageID: 3, RRFScore: .8, VectorScore: .8},
		},
	}
	hybridEngine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 2}, hybrid.Config{ExpectedFingerprint: "test:2"})
	store := &mockStore{messages: []APIMessage{{ID: 1}, {ID: 2}, {ID: 3}}, total: 3, stats: &StoreStats{}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: store,
		Engine: newExploreDuckDBFixture(t), HybridEngine: hybridEngine, Backend: backend, Logger: testLogger(),
	})

	response := postExploreJSON(t, srv, "/api/v1/explore", `{
		"query":"alpha","search_mode":"hybrid","limit":10,
		"filters":[{"dimension":"participant","values":["2"]}]
	}`)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	var body ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	requirements.Len(body.Rows, 1)
	assertions.Equal("source:2:message:m3", body.Rows[0].Key)
	requirements.NotNil(body.SearchProvenance.VectorGeneration)
	assertions.Equal(int64(7), *body.SearchProvenance.VectorGeneration)
	assertions.NotEmpty(body.SearchProvenance.LexicalIndexRevision)
	assertions.Equal(1, backend.fusedCalls, "the fused ranking runs once, unnarrowed by the participant filter")
}

func TestExploreHybridMatchCountsUseCompleteLexicalMembership(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	srv := newReviewSemanticServerWithHits(t, []vector.Hit{{MessageID: 1, Score: .9, Rank: 1}})
	request := ExploreHTTPRequest{Query: "alpha", SearchMode: exploreSearchModeHybrid}
	snapshotID := srv.exploreState.issueSnapshot(exploreCandidateSnapshot{
		RequestHash: exploreSnapshotRequestHash(request), IDs: []int64{1}, LexicalIDs: []int64{1, 2},
		Generation: 7, LexicalRevision: "fts5:exact-membership",
	})
	response := postExploreJSON(t, srv, "/api/v1/explore/match-counts", fmt.Sprintf(`{
		"predicate":{"query":"alpha","search_mode":"hybrid","candidate_snapshot_id":%q},
		"row_keys":["source:1:message:m2"]
	}`, snapshotID))
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	var body ExploreMatchCountsResponse
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	requirements.Len(body.Counts, 1)
	assert.Equal(t, int64(1), body.Counts[0].Count)
}

func TestExploreSnapshotPreservesResolvedEmptyLexicalMembership(t *testing.T) {
	t.Parallel()
	state := newExploreServerState(time.Now)
	request := ExploreHTTPRequest{Query: "alpha", SearchMode: exploreSearchModeHybrid}
	token := state.issueSnapshot(exploreCandidateSnapshot{
		RequestHash: exploreSnapshotRequestHash(request),
		IDs:         []int64{1},
		LexicalIDs:  make([]int64, 0),
	})

	snapshot, ok := state.snapshot(token, exploreSnapshotRequestHash(request))
	require.True(t, ok)
	assert.NotNil(t, snapshot.LexicalIDs, "resolved empty membership must remain distinct from unresolved nil membership")
	assert.Empty(t, snapshot.LexicalIDs)
}

func TestApplyIdentityScopeAcceptsCaseEquivalentDomain(t *testing.T) {
	t.Parallel()
	context := query.Context{Domains: []string{"EXAMPLE.COM"}}
	err := applyIdentityScope(&context, ExploreFilter{Dimension: exploreFilterDomain, Values: []string{"example.com"}})
	require.NoError(t, err)
	assert.Equal(t, []string{"EXAMPLE.COM"}, context.Domains, "the base group is preserved")
	assert.Empty(t, context.AdditionalDomainGroups, "a case-equivalent scope is not duplicated")
}

// TestApplyIdentityScopeIsConjunctiveWithBaseParticipantFilter proves the
// endpoint's identity scope AND-composes with a base participant filter
// instead of narrowing or rejecting it: identity filters are conjunctive
// (see exploreContext), so a base group naming a different person yields the
// intersection rather than identity_scope_conflict.
func TestApplyIdentityScopeIsConjunctiveWithBaseParticipantFilter(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	open := query.Context{}
	err := applyIdentityScope(&open, ExploreFilter{Dimension: exploreFilterParticipant, Values: []string{"2", "3"}})
	require.NoError(err)
	assert.Equal([]int64{2, 3}, open.ParticipantIDs, "an open base predicate takes every cluster member")

	overlapping := query.Context{ParticipantIDs: []int64{2, 5}}
	err = applyIdentityScope(&overlapping, ExploreFilter{Dimension: exploreFilterParticipant, Values: []string{"2", "3"}})
	require.NoError(err)
	assert.Equal([]int64{2, 5}, overlapping.ParticipantIDs, "the base group is preserved")
	assert.Equal([][]int64{{2, 3}}, overlapping.AdditionalParticipantGroups, "the scope becomes a conjunctive group")

	disjoint := query.Context{ParticipantIDs: []int64{9}}
	err = applyIdentityScope(&disjoint, ExploreFilter{Dimension: exploreFilterParticipant, Values: []string{"2", "3"}})
	require.NoError(err, "a disjoint base group intersects instead of conflicting")
	assert.Equal([]int64{9}, disjoint.ParticipantIDs)
	assert.Equal([][]int64{{2, 3}}, disjoint.AdditionalParticipantGroups)

	duplicate := query.Context{ParticipantIDs: []int64{3, 2}}
	err = applyIdentityScope(&duplicate, ExploreFilter{Dimension: exploreFilterParticipant, Values: []string{"2", "3"}})
	require.NoError(err)
	assert.Empty(duplicate.AdditionalParticipantGroups, "a scope equal to the base group is not duplicated")
}

// TestApplyIdentityScopeIsConjunctiveWithBaseDomainFilter is the domain
// analogue: a context filtered to domain A can open domain B's scoped
// endpoints and see A∩B instead of identity_scope_conflict.
func TestApplyIdentityScopeIsConjunctiveWithBaseDomainFilter(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	other := query.Context{Domains: []string{"a.example"}}
	err := applyIdentityScope(&other, ExploreFilter{Dimension: exploreFilterDomain, Values: []string{"b.example"}})
	require.NoError(err, "a different base domain intersects instead of conflicting")
	assert.Equal([]string{"a.example"}, other.Domains)
	assert.Equal([][]string{{"b.example"}}, other.AdditionalDomainGroups)

	repeated := query.Context{Domains: []string{"a.example"}, AdditionalDomainGroups: [][]string{{"b.example"}}}
	err = applyIdentityScope(&repeated, ExploreFilter{Dimension: exploreFilterDomain, Values: []string{"B.EXAMPLE"}})
	require.NoError(err)
	assert.Equal([][]string{{"b.example"}}, repeated.AdditionalDomainGroups, "an already-present scope group is not duplicated")
}

// TestExploreContextRepeatedParticipantFilterIsConjunctive proves that a
// second "participant" filter maps to AdditionalParticipantGroups (an AND
// against the first, primary group) instead of being rejected or replacing
// it — the fix for drill-downs widening an existing filter.
func TestExploreContextRepeatedParticipantFilterIsConjunctive(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	ctx, err := exploreContext([]ExploreFilter{
		{Dimension: exploreFilterParticipant, Values: []string{"2"}},
		{Dimension: exploreFilterParticipant, Values: []string{"3", "4"}},
	})
	require.NoError(err)
	assert.Equal([]int64{2}, ctx.ParticipantIDs, "the first occurrence stays the primary group")
	assert.Equal([][]int64{{3, 4}}, ctx.AdditionalParticipantGroups, "later occurrences append conjunctive groups")
}

// TestExploreContextRepeatedDomainFilterIsConjunctive is the domain analogue
// of TestExploreContextRepeatedParticipantFilterIsConjunctive.
func TestExploreContextRepeatedDomainFilterIsConjunctive(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	ctx, err := exploreContext([]ExploreFilter{
		{Dimension: exploreFilterDomain, Values: []string{"a.example"}},
		{Dimension: exploreFilterDomain, Values: []string{"b.example"}},
	})
	require.NoError(err)
	assert.Equal([]string{"a.example"}, ctx.Domains, "the first occurrence stays the primary group")
	assert.Equal([][]string{{"b.example"}}, ctx.AdditionalDomainGroups, "later occurrences append conjunctive groups")
}

func TestExploreKindFilter(t *testing.T) {
	srv := newTestServerWithEngine(t, newExploreSemanticChatDuckDBFixture(t))
	for _, tc := range []struct {
		kind string
		want query.EntryKind
	}{
		{"conversation", query.EntryConversation},
		{"email", query.EntryEmail},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			require := require.New(t)
			response := postExploreJSON(t, srv, "/api/v1/explore",
				fmt.Sprintf(`{"filters":[{"dimension":"kind","values":[%q]}]}`, tc.kind))
			require.Equal(http.StatusOK, response.Code, response.Body.String())
			var body ExploreHTTPResponse
			require.NoError(json.Unmarshal(response.Body.Bytes(), &body))
			require.Len(body.Rows, 1)
			assert.Equal(t, tc.want, body.Rows[0].Kind)
		})
	}
	response := postExploreJSON(t, srv, "/api/v1/explore", `{"filters":[{"dimension":"kind","values":["unknown"]}]}`)
	assert.Equal(t, http.StatusBadRequest, response.Code)
}

// TestExploreContextRejectsRepeatedSingleValuedFilters pins that dimensions
// with no conjunctive meaning (source, message_type, after, before,
// deletion) still reject a repeat, unlike participant/domain.
func TestExploreContextRejectsRepeatedSingleValuedFilters(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		filters []ExploreFilter
	}{
		{name: "source", filters: []ExploreFilter{
			{Dimension: "source", Values: []string{"1"}}, {Dimension: "source", Values: []string{"2"}},
		}},
		{name: exploreFilterMessageType, filters: []ExploreFilter{
			{Dimension: exploreFilterMessageType, Values: []string{"email"}},
			{Dimension: exploreFilterMessageType, Values: []string{"sms"}},
		}},
		{name: exploreFilterDeletion, filters: []ExploreFilter{
			{Dimension: exploreFilterDeletion, Values: []string{"active"}},
			{Dimension: exploreFilterDeletion, Values: []string{"deleted"}},
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			_, err := exploreContext(tt.filters)
			require.Error(t, err)
			assert.Contains(t, err.Error(), "may appear only once")
		})
	}
}

func TestExploreRejectsTamperedCursorsOnEveryPaginatedSurface(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		path      string
		firstBody string
		field     string
		value     any
		server    func(*testing.T) *Server
	}{
		{
			name: "explore offset", path: "/api/v1/explore", firstBody: `{"limit":1}`,
			field: "offset", value: float64(499), server: func(t *testing.T) *Server {
				t.Helper()
				return newTestServerWithEngine(t, newExploreDuckDBFixture(t))
			},
		},
		{
			name: "groups cache revision", path: "/api/v1/explore/groups", firstBody: `{"grouping":["source"],"limit":1}`,
			field: "revision", value: "cache-forged", server: func(t *testing.T) *Server {
				t.Helper()
				return newTestServerWithEngine(t, newExploreDuckDBFixture(t))
			},
		},
		{
			name: "files search revision", path: "/api/v1/explore/files", firstBody: `{"predicate":{},"limit":1}`,
			field: "search_revision", value: "fts5:forged", server: func(t *testing.T) *Server {
				t.Helper()
				return newTestServerWithEngine(t, newExploreDuckDBFixture(t))
			},
		},
		{
			name: "semantic snapshot token", path: "/api/v1/explore", firstBody: `{"query":"alpha","search_mode":"semantic","limit":1}`,
			field: "snapshot", value: "forged-snapshot", server: newReviewSemanticServer,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)
			srv := tt.server(t)
			first := postExploreJSON(t, srv, tt.path, tt.firstBody)
			requirements.Equal(http.StatusOK, first.Code, first.Body.String())
			cursor := nextExploreCursor(t, first)
			tampered := tamperExploreCursor(t, cursor, tt.field, tt.value)
			secondBody := addExploreCursor(t, tt.firstBody, tampered)
			second := postExploreJSON(t, srv, tt.path, secondBody)
			assertions.Equal(http.StatusBadRequest, second.Code, second.Body.String())
			assertions.Contains(second.Body.String(), "invalid_cursor")
		})
	}
}

func TestExploreGroupsValidatesCompletePredicateBeforeQuerying(t *testing.T) {
	t.Parallel()
	srv := newTestServerWithEngine(t, newExploreDuckDBFixture(t))
	tests := []struct {
		name string
		body string
	}{
		{name: "query without mode", body: `{"grouping":["source"],"query":"alpha"}`},
		{name: "mode without query", body: `{"grouping":["source"],"search_mode":"full_text"}`},
		{name: "unsupported presentation", body: `{"grouping":["source"],"presentation":"timeline"}`},
		{name: "unsupported sort", body: `{"grouping":["source"],"sort":[{"field":"key","direction":"sideways"}]}`},
		{name: "unknown group", body: `{"grouping":["sql"]}`},
		{name: "null group", body: `{"grouping":null}`},
		{name: "unknown field", body: `{"grouping":["source"],"sql":"select 1"}`},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			response := postExploreJSON(t, srv, "/api/v1/explore/groups", tt.body)
			assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
		})
	}
}

func TestExploreGroupsPaginatesCompletePopulation(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	srv := newTestServerWithEngine(t, newExploreDuckDBFixture(t))
	first := postExploreJSON(t, srv, "/api/v1/explore/groups", `{"grouping":["source"],"limit":1}`)
	requirements.Equal(http.StatusOK, first.Code, first.Body.String())
	var firstPage ExploreGroupsHTTPResponse
	requirements.NoError(json.Unmarshal(first.Body.Bytes(), &firstPage))
	requirements.Len(firstPage.Rows, 1)
	requirements.NotEmpty(firstPage.NextCursor)

	second := postExploreJSON(t, srv, "/api/v1/explore/groups", fmt.Sprintf(
		`{"grouping":["source"],"limit":1,"cursor":%q}`, firstPage.NextCursor,
	))
	requirements.Equal(http.StatusOK, second.Code, second.Body.String())
	var secondPage ExploreGroupsHTTPResponse
	requirements.NoError(json.Unmarshal(second.Body.Bytes(), &secondPage))
	requirements.Len(secondPage.Rows, 1)
	assertions.NotEqual(firstPage.Rows[0].Key, secondPage.Rows[0].Key)
	assertions.Equal(firstPage.TotalCount, secondPage.TotalCount)
}

func TestExploreSemanticUsesStrongestConversationHitInsteadOfChronologicalAnchor(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	engine := newExploreSemanticChatDuckDBFixture(t)
	const strongest = int64(1)
	const anchor = int64(2)
	const email = int64(3)
	backend := &fakeVectorBackend{
		active: &vector.Generation{ID: 7, Model: "test", Dimension: 2, Fingerprint: "test:2", State: vector.GenerationActive},
		searchHits: []vector.Hit{
			{MessageID: strongest, Score: .95, Rank: 1},
			{MessageID: email, Score: .8, Rank: 2},
			{MessageID: anchor, Score: .4, Rank: 3},
		},
	}
	hybridEngine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 2}, hybrid.Config{ExpectedFingerprint: "test:2"})
	store := &mockStore{messages: []APIMessage{
		{ID: strongest, Snippet: "strongest conversation excerpt"},
		{ID: email, Snippet: "email excerpt"},
		{ID: anchor, Snippet: "newest conversation excerpt"},
	}, total: 3, stats: &StoreStats{}}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: store, Engine: engine,
		HybridEngine: hybridEngine, Backend: backend, Logger: testLogger(),
	})

	response := postExploreJSON(t, srv, "/api/v1/explore", `{"query":"alpha","search_mode":"semantic","limit":10}`)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	var body ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	requirements.Len(body.Rows, 2)
	assertions.Equal(query.EntryConversation, body.Rows[0].Kind)
	requirements.NotNil(body.Rows[0].AnchorMessageID)
	assertions.Equal(anchor, *body.Rows[0].AnchorMessageID, "row identity remains chronological")
	assertions.Equal("strongest conversation excerpt", body.Rows[0].Match.StrongestExcerpt)
	requirements.NotNil(body.Rows[0].Match.SemanticScore)
	assertions.InDelta(.95, *body.Rows[0].Match.SemanticScore, .0001)
	assertions.Equal(query.EntryEmail, body.Rows[1].Kind)
}

func TestExploreMapsEveryCommittedCacheFailureToStructuredUnavailable(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name      string
		readiness cachepub.CacheReadiness
		mutate    func(*testing.T, string)
	}{
		{
			name: "missing root", readiness: cachepub.CacheAbsent,
			mutate: func(t *testing.T, dir string) {
				t.Helper()
				require.NoError(t, os.Rename(dir, dir+".missing"))
			},
		},
		{
			name: "missing state", readiness: cachepub.CacheInterrupted,
			mutate: func(t *testing.T, dir string) {
				t.Helper()
				require.NoError(t, os.Remove(cachepub.CacheStatePath(dir)))
			},
		},
		{
			name: "malformed state", readiness: cachepub.CacheInterrupted,
			mutate: func(t *testing.T, dir string) {
				t.Helper()
				require.NoError(t, os.WriteFile(cachepub.CacheStatePath(dir), []byte("{"), 0o600))
			},
		},
		{
			name: "interrupted state", readiness: cachepub.CacheInterrupted,
			mutate: func(t *testing.T, dir string) {
				t.Helper()
				updateExploreCacheState(t, dir, func(state *cachepub.CacheSyncState) { state.LastSyncAt = time.Time{} })
			},
		},
		{
			name: "stale state", readiness: cachepub.CacheStaleSchema,
			mutate: func(t *testing.T, dir string) {
				t.Helper()
				updateExploreCacheState(t, dir, func(state *cachepub.CacheSyncState) { state.SchemaVersion-- })
			},
		},
		{
			name: "drifted state", readiness: cachepub.CacheDrifted,
			mutate: func(t *testing.T, dir string) {
				t.Helper()
				path := filepath.Join(dir, "messages", "year=2026", "messages.parquet")
				info, err := os.Stat(path)
				require.NoError(t, err)
				require.NoError(t, os.Chtimes(path, info.ModTime().Add(time.Hour), info.ModTime().Add(time.Hour)))
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)
			engine, analyticsDir := newExploreDuckDBFixtureWithDir(t)
			srv := newTestServerWithEngine(t, engine)
			tt.mutate(t, analyticsDir)
			response := postExploreJSON(t, srv, "/api/v1/explore", `{}`)
			requirements.Equal(http.StatusServiceUnavailable, response.Code, response.Body.String())
			var body struct {
				Error          string                  `json:"error"`
				Readiness      cachepub.CacheReadiness `json:"readiness"`
				RecoveryAction string                  `json:"recovery_action"`
			}
			requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
			assertions.Equal("analytical_cache_unavailable", body.Error)
			assertions.Equal(tt.readiness, body.Readiness)
			assertions.NotEmpty(body.RecoveryAction)
		})
	}
}

func TestExploreCanonicalizesParsedFullTextQueryForRevisionAndCountCache(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	engine := newExploreDuckDBFixture(t)
	store := &mockStore{
		messages: []APIMessage{{ID: 1}, {ID: 2}}, total: 2, stats: &StoreStats{},
	}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: store, Engine: engine, Logger: testLogger(),
	})
	pairs := [][2]string{
		{"alpha beta", "alpha   beta"},
		{"from:alice@example.com subject:invoice", "subject:invoice from:alice@example.com"},
		{"from:alice@example.com from:bob@example.com", "from:bob@example.com from:alice@example.com"},
	}
	for _, pair := range pairs {
		first := postExploreJSON(t, srv, "/api/v1/explore", fmt.Sprintf(
			`{"query":%q,"search_mode":"full_text"}`, pair[0],
		))
		requirements.Equal(http.StatusOK, first.Code, first.Body.String())
		second := postExploreJSON(t, srv, "/api/v1/explore", fmt.Sprintf(
			`{"query":%q,"search_mode":"full_text"}`, pair[1],
		))
		requirements.Equal(http.StatusOK, second.Code, second.Body.String())
		var firstBody, secondBody ExploreHTTPResponse
		requirements.NoError(json.Unmarshal(first.Body.Bytes(), &firstBody))
		requirements.NoError(json.Unmarshal(second.Body.Bytes(), &secondBody))
		assertions.Equal(firstBody.SearchProvenance.LexicalIndexRevision, secondBody.SearchProvenance.LexicalIndexRevision, pair)
	}

	bareQueries := []string{"alpha beta", "beta alpha", "alpha alpha beta", "alpha beta beta"}
	var bareRevision string
	for _, queryText := range bareQueries {
		response := postExploreJSON(t, srv, "/api/v1/explore", fmt.Sprintf(
			`{"query":%q,"search_mode":"full_text"}`, queryText,
		))
		requirements.Equal(http.StatusOK, response.Code, response.Body.String())
		var body ExploreHTTPResponse
		requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
		if bareRevision == "" {
			bareRevision = body.SearchProvenance.LexicalIndexRevision
		}
		assertions.Equal(bareRevision, body.SearchProvenance.LexicalIndexRevision, queryText)
	}

	for _, queryText := range bareQueries {
		response := postExploreJSON(t, srv, "/api/v1/explore/match-counts", fmt.Sprintf(`{
			"predicate":{"query":%q,"search_mode":"full_text"},
			"row_keys":["source:1:message:m1"]
		}`, queryText))
		requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	}
	srv.exploreState.mu.Lock()
	assertions.Len(srv.exploreState.matchCounts, 1, "equivalent parsed queries share one count-cache entry")
	srv.exploreState.mu.Unlock()
}

func TestExploreSemanticSnapshotExpiresAndReportsCandidatePoolSaturation(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	hits := make([]vector.Hit, exploreMaxLimit)
	for i := range hits {
		hits[i] = vector.Hit{MessageID: int64(i%2 + 1), Score: .9, Rank: i + 1}
	}
	srv := newReviewSemanticServerWithHits(t, hits)
	now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
	srv.exploreState.now = func() time.Time { return now }

	first := postExploreJSON(t, srv, "/api/v1/explore", `{"query":"alpha","search_mode":"semantic","limit":1}`)
	requirements.Equal(http.StatusOK, first.Code, first.Body.String())
	var firstBody ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(first.Body.Bytes(), &firstBody))
	assertions.True(firstBody.CandidatePoolSaturated)
	requirements.NotEmpty(firstBody.NextCursor)

	now = now.Add(exploreCandidateSnapshotTTL + time.Second)
	second := postExploreJSON(t, srv, "/api/v1/explore", addExploreCursor(t,
		`{"query":"alpha","search_mode":"semantic","limit":1}`, firstBody.NextCursor,
	))
	assertions.Equal(http.StatusConflict, second.Code, second.Body.String())
	assertions.Contains(second.Body.String(), "candidate_snapshot_expired")
}

func TestExploreRequiresAuthenticatedCSRFSafeRemoteMutation(t *testing.T) {
	t.Parallel()
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIKey: testSessionAPIKey}},
		Store:  &mockStore{stats: &StoreStats{}}, Engine: newExploreDuckDBFixture(t), Logger: testLogger(),
	})

	unauthenticated := performSavedViewRequest(t, srv, http.MethodPost, "/api/v1/explore", []byte(`{}`), nil)
	assert.Equal(t, http.StatusUnauthorized, unauthenticated.Code, unauthenticated.Body.String())

	session := loginSavedViewSession(t, srv)
	missingCSRF := performSavedViewRequest(t, srv, http.MethodPost, "/api/v1/explore", []byte(`{}`), session.headers())
	assert.Equal(t, http.StatusForbidden, missingCSRF.Code, missingCSRF.Body.String())

	authorized := performSavedViewRequest(t, srv, http.MethodPost, "/api/v1/explore", []byte(`{}`), session.mutationHeaders())
	assert.Equal(t, http.StatusOK, authorized.Code, authorized.Body.String())
}

func TestExploreFullTextUsesRealSQLiteFTS5Candidates(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "archive@example.com")
	requirements.NoError(err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "thread", "Thread")
	requirements.NoError(err)
	messages := []struct {
		sourceID string
		body     string
	}{
		{sourceID: "m1", body: "alpha uniquely matches this message"},
		{sourceID: "m2", body: "beta belongs to the other message"},
	}
	for i, message := range messages {
		messageID, err := st.UpsertMessage(&store.Message{
			ConversationID: conversationID, SourceID: source.ID, SourceMessageID: message.sourceID,
			MessageType: "email", Subject: sql.NullString{String: message.body, Valid: true}, SizeEstimate: 100,
		})
		requirements.NoError(err)
		requirements.Equal(int64(i+1), messageID, "fixture IDs must align with committed analytical facts")
		requirements.NoError(st.UpsertMessageBody(messageID, sql.NullString{String: message.body, Valid: true}, sql.NullString{}))
	}
	_, err = st.BackfillFTS(nil)
	requirements.NoError(err)
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: st,
		Engine: newExploreDuckDBFixture(t), Logger: testLogger(),
	})

	response := postExploreJSON(t, srv, "/api/v1/explore", `{"query":"alpha","search_mode":"full_text"}`)
	requirements.Equal(http.StatusOK, response.Code, response.Body.String())
	var body ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(response.Body.Bytes(), &body))
	requirements.Len(body.Rows, 1)
	requirements.NotNil(body.Rows[0].AnchorMessageID)
	assertions.Equal(int64(1), *body.Rows[0].AnchorMessageID)
	assertions.NotEmpty(body.SearchProvenance.LexicalIndexRevision)
}

func updateExploreCacheState(t *testing.T, analyticsDir string, update func(*cachepub.CacheSyncState)) {
	t.Helper()
	data, err := os.ReadFile(cachepub.CacheStatePath(analyticsDir))
	require.NoError(t, err)
	var state cachepub.CacheSyncState
	require.NoError(t, json.Unmarshal(data, &state))
	update(&state)
	data, err = json.Marshal(state)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cachepub.CacheStatePath(analyticsDir), data, 0o600))
}

func newExploreSemanticChatDuckDBFixture(t *testing.T) *analytics.Engine {
	t.Helper()
	analyticsDir := t.TempDir()
	db, err := sql.Open("duckdb", "")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, db.Close()) })
	tables := []struct {
		dir, file, columns, values string
		empty                      bool
	}{
		{
			dir: "messages/year=2026", file: "messages.parquet",
			columns: "id, source_id, source_message_id, conversation_id, subject, snippet, sent_at, size_estimate, has_attachments, attachment_count, deleted_from_source_at, sender_id, owner_participant_id, message_type, is_from_me, year, month",
			values: `(1::BIGINT, 1::BIGINT, 'chat-1', 700::BIGINT, '', 'strongest conversation excerpt', TIMESTAMP '2026-07-18 10:00:00', 100::BIGINT, false, 0::INTEGER, NULL::TIMESTAMP, NULL::BIGINT, NULL::BIGINT, 'imessage', false, 2026, 7),
				(2::BIGINT, 1::BIGINT, 'chat-2', 700::BIGINT, '', 'newest conversation excerpt', TIMESTAMP '2026-07-18 12:00:00', 100::BIGINT, false, 0::INTEGER, NULL::TIMESTAMP, NULL::BIGINT, NULL::BIGINT, 'imessage', false, 2026, 7),
				(3::BIGINT, 2::BIGINT, 'mail-1', 701::BIGINT, 'middle-ranked email', 'email excerpt', TIMESTAMP '2026-07-18 11:00:00', 100::BIGINT, false, 0::INTEGER, NULL::TIMESTAMP, NULL::BIGINT, NULL::BIGINT, 'email', false, 2026, 7)`,
		},
		{dir: "sources", file: "sources.parquet", columns: "id, account_email, source_type", values: `(1::BIGINT, '+15550000000', 'imessage'), (2::BIGINT, 'archive@example.com', 'gmail')`},
		{dir: "participants", file: "participants.parquet", columns: "id, email_address, domain, display_name, phone_number", values: `(1::BIGINT, 'alice@example.com', 'example.com', 'Alice', '')`, empty: true},
		{dir: "participant_identifiers", file: "participant_identifiers.parquet", columns: "participant_id, identifier_type, identifier_value, display_value, is_primary", values: `(1::BIGINT, 'email', 'alice@example.com', 'alice@example.com', true)`, empty: true},
		{dir: "message_recipients", file: "message_recipients.parquet", columns: "message_id, participant_id, recipient_type, display_name", values: `(1::BIGINT, 1::BIGINT, 'from', 'Alice')`, empty: true},
		{dir: "labels", file: "labels.parquet", columns: "id, name", values: `(0::BIGINT, '')`, empty: true},
		{dir: "message_labels", file: "message_labels.parquet", columns: "message_id, label_id", values: `(0::BIGINT, 0::BIGINT)`, empty: true},
		{dir: "attachments", file: "attachments.parquet", columns: "attachment_id, message_id, size, filename", values: `(0::BIGINT, 1::BIGINT, 0::BIGINT, '')`, empty: true},
		{dir: "conversations", file: "conversations.parquet", columns: "id, source_conversation_id, title, conversation_type", values: `(700::BIGINT, 'chat', 'Conversation', 'direct_chat'), (701::BIGINT, 'mail', '', 'email')`},
		{dir: "conversation_participants", file: "conversation_participants.parquet", columns: "conversation_id, participant_id", values: `(0::BIGINT, 0::BIGINT)`, empty: true},
		{dir: "owner_participants", file: "owner_participants.parquet", columns: "source_id, participant_id", values: `(0::BIGINT, 0::BIGINT)`, empty: true},
		{dir: "participant_clusters", file: "participant_clusters.parquet", columns: "participant_id, canonical_id", values: `(0::BIGINT, 0::BIGINT)`, empty: true},
	}
	for _, table := range tables {
		dir := filepath.Join(analyticsDir, table.dir)
		require.NoError(t, os.MkdirAll(dir, 0o755))
		where := ""
		if table.empty {
			where = " WHERE false"
		}
		path := filepath.ToSlash(filepath.Join(dir, table.file))
		projection := identityFixtureProjection(table.dir)
		if strings.HasPrefix(table.dir, "messages/") {
			projection += ", false AS archive_only"
		}
		_, err := db.ExecContext(t.Context(), fmt.Sprintf("COPY (SELECT %s FROM (VALUES %s) AS t(%s)%s) TO '%s' (FORMAT PARQUET)", projection, table.values, table.columns, where, path))
		require.NoError(t, err, "write %s", table.dir)
	}
	ensureIdentityCacheFixtureDatasets(t, db, analyticsDir, identityCacheFixtureOptions{})
	fingerprint, err := cachepub.CacheDatasetFingerprint(analyticsDir)
	require.NoError(t, err)
	state, err := json.Marshal(cachepub.CacheSyncState{
		LastMessageID: 3, LastSyncAt: time.Date(2026, 7, 18, 12, 0, 0, 0, time.UTC),
		SchemaVersion: cachepub.CacheSchemaVersion, PublishedAt: time.Date(2026, 7, 18, 12, 1, 0, 0, time.UTC),
		DatasetFingerprint: fingerprint,
	})
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(cachepub.CacheStatePath(analyticsDir), state, 0o600))
	engine, err := analytics.Open(t.Context(), analyticsDir, "", nil)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, engine.Close()) })
	return engine
}

func newReviewSemanticServer(t *testing.T) *Server {
	t.Helper()
	return newReviewSemanticServerWithHits(t, []vector.Hit{
		{MessageID: 1, Score: .9, Rank: 1}, {MessageID: 2, Score: .8, Rank: 2},
	})
}

func newReviewSemanticServerWithHits(t *testing.T, hits []vector.Hit) *Server {
	t.Helper()
	engine := newExploreDuckDBFixture(t)
	backend := &fakeVectorBackend{
		active:     &vector.Generation{ID: 7, Model: "test", Dimension: 2, Fingerprint: "test:2", State: vector.GenerationActive},
		searchHits: hits,
	}
	hybridEngine := hybrid.NewEngine(backend, nil, realEmbedder{dim: 2}, hybrid.Config{ExpectedFingerprint: "test:2"})
	store := &mockStore{messages: []APIMessage{{ID: 1}, {ID: 2}}, total: 2, stats: &StoreStats{}}
	return NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: store, Engine: engine,
		HybridEngine: hybridEngine, Backend: backend, Logger: testLogger(),
	})
}

func nextExploreCursor(t *testing.T, response *httptest.ResponseRecorder) string {
	t.Helper()
	var body struct {
		NextCursor string `json:"next_cursor"`
	}
	require.NoError(t, json.Unmarshal(response.Body.Bytes(), &body))
	require.NotEmpty(t, body.NextCursor)
	return body.NextCursor
}

func tamperExploreCursor(t *testing.T, encoded, field string, value any) string {
	t.Helper()
	payload, _, _ := strings.Cut(encoded, ".")
	data, err := base64.RawURLEncoding.DecodeString(payload)
	require.NoError(t, err)
	var cursor map[string]any
	require.NoError(t, json.Unmarshal(data, &cursor))
	cursor[field] = value
	data, err = json.Marshal(cursor)
	require.NoError(t, err)
	tamperedPayload := base64.RawURLEncoding.EncodeToString(data)
	if _, signature, found := strings.Cut(encoded, "."); found {
		return tamperedPayload + "." + signature
	}
	return tamperedPayload
}

func addExploreCursor(t *testing.T, body, cursor string) string {
	t.Helper()
	var object map[string]any
	require.NoError(t, json.Unmarshal([]byte(body), &object))
	object["cursor"] = cursor
	data, err := json.Marshal(object)
	require.NoError(t, err)
	return string(data)
}

func TestExploreSemanticAndHybridPipeLiteral(t *testing.T) {
	for _, mode := range []string{"semantic", "hybrid"} {
		t.Run(mode, func(t *testing.T) {
			parsed, failure := validateExploreSearchDefinition(ExploreHTTPRequest{Query: "alpha | gamma", SearchMode: mode}, query.Context{})
			require.Nil(t, failure)
			assert.Equal(t, search.Parse("alpha | gamma"), parsed)
		})
	}
}

func TestExplorePipeORPlainHashUnchanged(t *testing.T) {
	q := search.Parse("alpha from:a@example.org")
	assert.Equal(t, hashCanonicalValue(q, false), canonicalParsedExploreQuery(search.ParseOR("alpha from:a@example.org")))
}

func newExploreSearchFixture(t *testing.T, subjects []string) (*store.Store, *analytics.Engine) {
	t.Helper()
	require := require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "archive@example.org")
	require.NoError(err)
	conversation, err := st.EnsureConversation(t.Context(), source.ID, "explore", "Explore")
	require.NoError(err)
	var messages strings.Builder
	for i, subject := range subjects {
		sentAt := time.Date(2026, 7, 18, 10+i, 0, 0, 0, time.UTC)
		id, err := st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: conversation,
			SourceMessageID: fmt.Sprintf("m%d", i+1), MessageType: "email", Subject: sql.NullString{String: subject, Valid: true},
			Snippet: sql.NullString{String: subject, Valid: true}, SentAt: sql.NullTime{Time: sentAt, Valid: true}})
		require.NoError(err)
		require.Equal(int64(i+1), id)
		require.NoError(st.UpsertMessageBody(id, sql.NullString{String: subject, Valid: true}, sql.NullString{}))
		if i > 0 {
			messages.WriteByte(',')
		}
		fmt.Fprintf(&messages, `(%d::BIGINT, %d::BIGINT, 'm%d', %d::BIGINT, '%s', '%s', TIMESTAMP '%s', 0::BIGINT, false, 0::INTEGER, NULL::TIMESTAMP, NULL::BIGINT, NULL::BIGINT, 'email', NULL::VARCHAR, false, 2026, 7)`, id, source.ID, i+1, conversation, subject, subject, sentAt.Format("2006-01-02 15:04:05"))
	}
	_, err = st.BackfillFTS(nil)
	require.NoError(err)
	engine, _ := newExploreDuckDBFixtureWithMessages(t, messages.String(), int64(len(subjects)))
	return st, engine
}

func TestExplorePipeORCountsAndPagination(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st, engine := newExploreSearchFixture(t, []string{"alpha beta", "gamma", "ordinary"})
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}}, Store: st,
		Engine: engine, Logger: testLogger(),
	})
	state := `{"query":"alpha beta | gamma","search_mode":"full_text","limit":1}`
	first := postExploreJSON(t, srv, "/api/v1/explore", state)
	require.Equal(http.StatusOK, first.Code, first.Body.String())
	var page ExploreHTTPResponse
	require.NoError(json.Unmarshal(first.Body.Bytes(), &page))
	require.NotNil(page.TotalCount)
	assert.Equal(int64(2), *page.TotalCount)
	require.Len(page.Rows, 1)
	assert.Equal("gamma", page.Rows[0].Title)
	assert.Equal("gamma", page.Rows[0].Preview)
	require.NotNil(page.Rows[0].AnchorMessageID)
	assert.Equal(int64(2), *page.Rows[0].AnchorMessageID)
	require.NotEmpty(page.NextCursor)
	counts := postExploreJSON(t, srv, "/api/v1/explore/match-counts", fmt.Sprintf(`{"predicate":%s,"row_keys":[%q]}`, state, page.Rows[0].Key))
	require.Equal(http.StatusOK, counts.Code, counts.Body.String())
	var countPage ExploreMatchCountsResponse
	require.NoError(json.Unmarshal(counts.Body.Bytes(), &countPage))
	require.Len(countPage.Counts, 1)
	assert.Equal(page.Rows[0].Key, countPage.Counts[0].RowKey)
	assert.Equal(int64(1), countPage.Counts[0].Count)
	firstKey := page.Rows[0].Key
	second := postExploreJSON(t, srv, "/api/v1/explore", addExploreCursor(t, state, page.NextCursor))
	require.Equal(http.StatusOK, second.Code, second.Body.String())
	page = ExploreHTTPResponse{}
	require.NoError(json.Unmarshal(second.Body.Bytes(), &page))
	require.NotNil(page.TotalCount)
	assert.Equal(int64(2), *page.TotalCount)
	require.Len(page.Rows, 1)
	assert.Equal("alpha beta", page.Rows[0].Title)
	assert.Equal("alpha beta", page.Rows[0].Preview)
	require.NotNil(page.Rows[0].AnchorMessageID)
	assert.Equal(int64(1), *page.Rows[0].AnchorMessageID)
	assert.NotEqual(firstKey, page.Rows[0].Key)
	assert.Empty(page.NextCursor)
}
