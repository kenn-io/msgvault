package api

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/querytest"
)

// deletionMockStore layers manifest-capability fakes over mockStore.
type deletionMockStore struct {
	mockStore

	saved       []*deletion.Manifest
	manifests   map[deletion.Status][]*deletion.Manifest
	getStatus   deletion.Status
	getManifest *deletion.Manifest
	getErr      error
	cancelled   []string
	cancelErr   error

	saveErr     error
	saveStarted chan struct{} // if non-nil, receives one value when a save begins
	saveRelease chan struct{} // if non-nil, save blocks until this channel is closed
}

type deletionIdentityStore struct {
	*recordingMessageIdentityStore

	saved []*deletion.Manifest
}

func (s *deletionIdentityStore) SaveCLIDeletionManifest(_ context.Context, manifest *deletion.Manifest) error {
	s.saved = append(s.saved, manifest)
	return nil
}

func (s *deletionMockStore) SaveCLIDeletionManifest(_ context.Context, m *deletion.Manifest) error {
	if s.saveStarted != nil {
		s.saveStarted <- struct{}{}
	}
	if s.saveRelease != nil {
		<-s.saveRelease
	}
	if s.saveErr != nil {
		return s.saveErr
	}
	s.saved = append(s.saved, m)
	return nil
}

func (s *deletionMockStore) ListDeletionManifests(_ context.Context, status deletion.Status) ([]*deletion.Manifest, error) {
	if status != "" {
		return s.manifests[status], nil
	}
	var all []*deletion.Manifest
	for _, st := range deletion.PersistedStatuses() {
		all = append(all, s.manifests[st]...)
	}
	return all, nil
}

func (s *deletionMockStore) GetDeletionManifest(_ context.Context, id string) (*deletion.Manifest, deletion.Status, error) {
	if s.getErr != nil {
		return nil, "", s.getErr
	}
	if s.getManifest != nil {
		return s.getManifest, s.getStatus, nil
	}
	return &deletion.Manifest{ID: id, Status: s.getStatus}, s.getStatus, nil
}

func (s *deletionMockStore) CancelDeletionManifest(_ context.Context, id string) error {
	if s.cancelErr != nil {
		return s.cancelErr
	}
	s.cancelled = append(s.cancelled, id)
	return nil
}

func newDeletionTestServer(t *testing.T, st MessageStore, engine query.Engine) *Server {
	t.Helper()
	return NewServerWithOptions(ServerOptions{
		Config: &config.Config{Server: config.ServerConfig{APIPort: 8080}},
		Store:  st,
		Engine: engine,
		Logger: testLogger(),
	})
}

func postDeletions(t *testing.T, srv *Server, body string) *httptest.ResponseRecorder {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/deletions", bytes.NewBufferString(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	return w
}

func TestStageDeletionLegacyFilterIsDryRunOnly(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	st := &deletionMockStore{}
	var gotFilter query.MessageFilter
	engine := &querytest.MockEngine{
		GetDeletionTargetsByFilterFunc: func(_ context.Context, f query.MessageFilter) ([]query.DeletionTarget, error) {
			gotFilter = f
			return []query.DeletionTarget{
				{MessageID: 1, SourceID: 7, SourceType: "gmail", SourceIdentifier: "user@example.com", SourceMessageID: "gm-1"},
				{MessageID: 2, SourceID: 7, SourceType: "gmail", SourceIdentifier: "user@example.com", SourceMessageID: "gm-2"},
			}, nil
		},
	}
	srv := newDeletionTestServer(t, st, engine)

	w := postDeletions(t, srv, `{
		"filter": {"sender": "alice@example.com", "after": "2019-01-01", "before": "2020-01-01"},
		"description": "old alice mail", "dry_run": true
	}`)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	assert.Equal("alice@example.com", gotFilter.Sender)
	require.NotNil(gotFilter.After, "after parsed")
	assert.Equal(time.Date(2019, 1, 1, 0, 0, 0, 0, time.UTC), gotFilter.After.UTC())
	require.NotNil(gotFilter.Before, "before parsed")

	var resp StageDeletionResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode")
	assert.True(resp.DryRun)
	assert.Equal(2, resp.MessageCount)
	assert.Equal("user@example.com", resp.Account, "resolved account reported")
	assert.Equal([]string{"gm-1", "gm-2"}, resp.SampleGmailIDs)
	assert.Empty(resp.ID)
	assert.Empty(st.saved, "legacy filter preview must not persist a manifest")

	mutation := postDeletions(t, srv, `{"filter":{"sender":"alice@example.com"}}`)
	assert.Equal(http.StatusPreconditionRequired, mutation.Code, mutation.Body.String())
	assert.Contains(mutation.Body.String(), "preflight_required")
}

func TestStageDeletionListIDFilterIsForwardedAndRecorded(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)

	st := &deletionMockStore{}
	var gotFilter query.MessageFilter
	engine := &querytest.MockEngine{
		GetDeletionTargetsByFilterFunc: func(_ context.Context, f query.MessageFilter) ([]query.DeletionTarget, error) {
			gotFilter = f
			return []query.DeletionTarget{{
				MessageID: 1, SourceID: 7, SourceType: "gmail",
				SourceIdentifier: "user@example.com", SourceMessageID: "gm-1",
			}}, nil
		},
	}
	srv := newDeletionTestServer(t, st, engine)

	w := postDeletions(t, srv, `{"filter":{"list_id":"announce.example.test"},"dry_run":true}`)

	requirements.Equal(http.StatusOK, w.Code, w.Body.String())
	assertions.Equal("announce.example.test", gotFilter.ListID)
	assertions.Equal(
		[]string{"announce.example.test"},
		manifestFiltersFromRequest(&StageDeletionFilter{ListID: "announce.example.test"}).ListIDs,
	)
}

func TestStageDeletionLegacyExplicitMessageIDsRemainCompatible(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	st := &deletionMockStore{}
	engine := &querytest.MockEngine{
		GetDeletionTargetsByMessageIDsFunc: func(_ context.Context, ids []int64) ([]query.DeletionTarget, error) {
			assert.Equal([]int64{7, 8}, ids)
			return []query.DeletionTarget{
				{MessageID: 7, SourceID: 9, SourceType: "gmail", SourceIdentifier: "user@example.com", SourceMessageID: "gm-2"},
				{MessageID: 8, SourceID: 9, SourceType: "gmail", SourceIdentifier: "user@example.com", SourceMessageID: "gm-3"},
			}, nil
		},
	}
	srv := newDeletionTestServer(t, st, engine)

	w := postDeletions(t, srv, `{"message_ids": [7, 8]}`)

	require.Equal(http.StatusCreated, w.Code, "status (body: %s)", w.Body.String())
	var response StageDeletionResponse
	require.NoError(json.Unmarshal(w.Body.Bytes(), &response))
	assert.Equal(2, response.MessageCount)
	assert.Equal("user@example.com", response.Account)
	require.Len(st.saved, 1)
	assert.Equal([]string{"gm-2", "gm-3"}, st.saved[0].GmailIDs)
}

func TestStageDeletionLegacyFilterCannotPiggybackOnExplicitMessageIDs(t *testing.T) {
	t.Parallel()
	st := &deletionMockStore{}
	srv := newDeletionTestServer(t, st, &querytest.MockEngine{})

	w := postDeletions(t, srv, `{"filter":{"sender":"alice@example.com"},"message_ids":[7,8]}`)

	assert.Equal(t, http.StatusPreconditionRequired, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "preflight_required")
	assert.Empty(t, st.saved)
}

func TestStageDeletionRejectsMultiAccountSelection(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	st := &deletionMockStore{}
	engine := &querytest.MockEngine{
		DeletionTargets: []query.DeletionTarget{
			{MessageID: 1, SourceID: 10, SourceType: "gmail", SourceIdentifier: "a@example.invalid", SourceMessageID: "gm-1"},
			{MessageID: 2, SourceID: 20, SourceType: "gmail", SourceIdentifier: "b@example.invalid", SourceMessageID: "gm-2"},
		},
	}
	srv := newDeletionTestServer(t, st, engine)

	for _, body := range []string{
		`{"filter": {"domain": "example.com"}, "dry_run": true}`,
	} {
		w := postDeletions(t, srv, body)
		assert.Equal(http.StatusBadRequest, w.Code, "body %s -> status", body)
		assert.Contains(w.Body.String(), "multi_account_selection", "body %s -> error code", body)
		assert.Contains(w.Body.String(), "multiple sources", "body %s -> guidance", body)
	}
	assert.Empty(st.saved, "nothing staged across accounts")
}

func TestStageDeletionDryRun(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	st := &deletionMockStore{}
	ids := make([]string, 25)
	for i := range ids {
		ids[i] = "gm-" + string(rune('a'+i))
	}
	engine := &querytest.MockEngine{
		GmailIDs: ids,
		Accounts: []query.AccountInfo{{ID: 1, SourceType: "gmail", Identifier: "user@example.com"}},
	}
	srv := newDeletionTestServer(t, st, engine)

	w := postDeletions(t, srv, `{"filter": {"domain": "example.com"}, "dry_run": true}`)

	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	var resp StageDeletionResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode")
	assert.True(resp.DryRun)
	assert.Equal(25, resp.MessageCount)
	assert.Equal("user@example.com", resp.Account, "dry run reports the account")
	require.NotNil(resp.Source)
	assert.Equal(deletion.SourceReference{ID: 1, Type: "gmail", Identifier: "user@example.com"}, *resp.Source)
	assert.Len(resp.SampleGmailIDs, 10, "sample capped at 10")
	assert.Empty(resp.ID, "dry run stages nothing")
	assert.Empty(st.saved, "dry run writes nothing")
}

func TestStageDeletionSelectionRequiresAndConsumesExactPreflightAuthority(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	engine := newExploreDuckDBFixture(t)
	st := &deletionMockStore{}
	srv := newDeletionTestServer(t, st, engine)

	explore := postExploreJSON(t, srv, "/api/v1/explore", `{"filters":[{"dimension":"source","values":["1"]}]}`)
	requirements.Equal(http.StatusOK, explore.Code, explore.Body.String())
	var explored struct {
		CacheRevision string `json:"cache_revision"`
	}
	requirements.NoError(json.Unmarshal(explore.Body.Bytes(), &explored))
	selection := fmt.Sprintf(`{"mode":"all_matching","predicate":{"filters":[{"dimension":"source","values":["1"]}]},"exclusions":["source:1:message:m1"],"cache_revision":%q}`, explored.CacheRevision)

	withoutPreflight := postDeletions(t, srv, `{"selection":`+selection+`}`)
	assertions.Equal(http.StatusPreconditionRequired, withoutPreflight.Code, withoutPreflight.Body.String())
	assertions.Contains(withoutPreflight.Body.String(), "preflight_required")

	preflight := postExploreJSON(t, srv, "/api/v1/explore/preflight", `{"selection":`+selection+`}`)
	requirements.Equal(http.StatusOK, preflight.Code, preflight.Body.String())
	var reviewed ExplorePreflightResponse
	requirements.NoError(json.Unmarshal(preflight.Body.Bytes(), &reviewed))
	requirements.NotEmpty(reviewed.OperationToken)

	dryRun := postDeletions(t, srv, fmt.Sprintf(`{"selection":%s,"operation_token":%q,"dry_run":true}`, selection, reviewed.OperationToken))
	requirements.Equal(http.StatusOK, dryRun.Code, dryRun.Body.String())
	var preview StageDeletionResponse
	requirements.NoError(json.Unmarshal(dryRun.Body.Bytes(), &preview))
	assertions.True(preview.DryRun)
	assertions.Equal(1, preview.MessageCount)
	assertions.Equal([]string{"m2"}, preview.SampleGmailIDs)
	assertions.Empty(st.saved, "dry-run must not persist a manifest")

	stage := postDeletions(t, srv, fmt.Sprintf(`{"selection":%s,"operation_token":%q,"description":"reviewed batch"}`, selection, reviewed.OperationToken))
	requirements.Equal(http.StatusCreated, stage.Code, stage.Body.String())
	requirements.Len(st.saved, 1)
	assertions.Equal([]string{"m2"}, st.saved[0].GmailIDs)
	assertions.Equal("archive-a@example.com", st.saved[0].Filters.Account)

	reused := postDeletions(t, srv, fmt.Sprintf(`{"selection":%s,"operation_token":%q}`, selection, reviewed.OperationToken))
	assertions.Equal(http.StatusConflict, reused.Code, reused.Body.String())
	assertions.Contains(reused.Body.String(), "operation_token_invalid")
	assertions.Len(st.saved, 1, "one-shot authority must not create another manifest")
}

func TestStageDeletionReplaysResolvedIdentityFilterOnceAfterPreflight(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	fixture := newExploreIdentityAPIFixture(t)
	st := &deletionIdentityStore{recordingMessageIdentityStore: fixture.store}
	srv := newDeletionTestServer(t, st, fixture.server.QueryEngine())
	filters := `[
		{"dimension":"source","values":["1"]},
		{"dimension":"identity","values":["1","BOB@MEMBERS.EXAMPLE","recipient"]}
	]`

	explore := postExploreJSON(t, srv, "/api/v1/explore", `{"filters":`+filters+`}`)
	requirements.Equal(http.StatusOK, explore.Code, explore.Body.String())
	var explored ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(explore.Body.Bytes(), &explored))
	selection := fmt.Sprintf(
		`{"mode":"all_matching","predicate":{"filters":%s},"cache_revision":%q}`,
		filters,
		explored.CacheRevision,
	)

	preflight := postExploreJSON(t, srv, "/api/v1/explore/preflight", `{"selection":`+selection+`}`)
	requirements.Equal(http.StatusOK, preflight.Code, preflight.Body.String())
	var reviewed ExplorePreflightResponse
	requirements.NoError(json.Unmarshal(preflight.Body.Bytes(), &reviewed))
	requirements.NotEmpty(reviewed.OperationToken)
	assertions.Equal(int64(1), reviewed.Count)

	fixture.store.resolveCalls = 0
	stage := postDeletions(t, srv, fmt.Sprintf(
		`{"selection":%s,"operation_token":%q,"description":"identity-filtered batch"}`,
		selection,
		reviewed.OperationToken,
	))

	requirements.Equal(http.StatusCreated, stage.Code, stage.Body.String())
	requirements.Len(st.saved, 1)
	assertions.Equal([]string{"m2"}, st.saved[0].GmailIDs)
	assertions.Equal(1, fixture.store.resolveCalls)
}

// preflightDeletionSelection runs explore + preflight against the
// DuckDB fixture and returns the selection JSON (source 1 minus m1,
// i.e. exactly m2) with its one-shot operation token.
func preflightDeletionSelection(t *testing.T, srv *Server) (selection, token string) {
	t.Helper()
	requirements := require.New(t)

	explore := postExploreJSON(t, srv, "/api/v1/explore", `{"filters":[{"dimension":"source","values":["1"]}]}`)
	requirements.Equal(http.StatusOK, explore.Code, explore.Body.String())
	var explored struct {
		CacheRevision string `json:"cache_revision"`
	}
	requirements.NoError(json.Unmarshal(explore.Body.Bytes(), &explored))
	selection = fmt.Sprintf(`{"mode":"all_matching","predicate":{"filters":[{"dimension":"source","values":["1"]}]},"exclusions":["source:1:message:m1"],"cache_revision":%q}`, explored.CacheRevision)

	preflight := postExploreJSON(t, srv, "/api/v1/explore/preflight", `{"selection":`+selection+`}`)
	requirements.Equal(http.StatusOK, preflight.Code, preflight.Body.String())
	var reviewed ExplorePreflightResponse
	requirements.NoError(json.Unmarshal(preflight.Body.Bytes(), &reviewed))
	requirements.NotEmpty(reviewed.OperationToken)
	return selection, reviewed.OperationToken
}

func TestStageDeletionPersistFailureLeavesTokenRetryable(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	engine := newExploreDuckDBFixture(t)
	st := &deletionMockStore{saveErr: errors.New("disk full")}
	srv := newDeletionTestServer(t, st, engine)

	selection, token := preflightDeletionSelection(t, srv)
	body := fmt.Sprintf(`{"selection":%s,"operation_token":%q}`, selection, token)

	failed := postDeletions(t, srv, body)
	requirements.Equal(http.StatusInternalServerError, failed.Code, failed.Body.String())
	assertions.Contains(failed.Body.String(), "stage_deletion_failed")
	assertions.Empty(st.saved, "failed persistence must not record a manifest")

	// Persistence failure rolls the reservation back: the same token
	// must authorize a retry without a fresh preflight.
	st.saveErr = nil
	retry := postDeletions(t, srv, body)
	requirements.Equal(http.StatusCreated, retry.Code, retry.Body.String())
	requirements.Len(st.saved, 1)
	assertions.Equal([]string{"m2"}, st.saved[0].GmailIDs)

	reused := postDeletions(t, srv, body)
	assertions.Equal(http.StatusConflict, reused.Code, reused.Body.String())
	assertions.Contains(reused.Body.String(), "operation_token_invalid")
	assertions.Len(st.saved, 1, "committed token must not stage again")
}

func TestStageDeletionConcurrentDoubleSubmitStagesExactlyOnce(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	engine := newExploreDuckDBFixture(t)
	st := &deletionMockStore{saveStarted: make(chan struct{}), saveRelease: make(chan struct{})}
	srv := newDeletionTestServer(t, st, engine)

	selection, token := preflightDeletionSelection(t, srv)
	body := fmt.Sprintf(`{"selection":%s,"operation_token":%q}`, selection, token)

	first := make(chan *httptest.ResponseRecorder, 1)
	go func() { first <- postDeletions(t, srv, body) }()
	<-st.saveStarted // first request holds the reservation, parked in persistence

	// The duplicate must fail on the reserved token while the first
	// request is still in flight — no second manifest, no waiting.
	second := postDeletions(t, srv, body)
	assertions.Equal(http.StatusConflict, second.Code, second.Body.String())
	assertions.Contains(second.Body.String(), "operation_token_invalid")

	close(st.saveRelease)
	winner := <-first
	requirements.Equal(http.StatusCreated, winner.Code, winner.Body.String())
	requirements.Len(st.saved, 1, "exactly one manifest staged")
	assertions.Equal([]string{"m2"}, st.saved[0].GmailIDs)
}

// mixedDeletabilityFixtureMessages puts a live Gmail email, a calendar event,
// and a legacy blank-typed Gmail email in one source, so a selection over the
// source matches three items of which two can be deleted.
const mixedDeletabilityFixtureMessages = `(1::BIGINT, 1::BIGINT, 'm1', 101::BIGINT, 'Receipt', 'alpha', TIMESTAMP '2026-07-18 10:00:00', 100::BIGINT, true, 1::INTEGER, NULL::TIMESTAMP, NULL::BIGINT, NULL::BIGINT, 'email', NULL::VARCHAR, false, 2026, 7),
	(2::BIGINT, 1::BIGINT, 'm2', 102::BIGINT, 'Standup', 'beta', TIMESTAMP '2026-07-18 11:00:00', 200::BIGINT, true, 1::INTEGER, NULL::TIMESTAMP, NULL::BIGINT, NULL::BIGINT, 'calendar_event', NULL::VARCHAR, false, 2026, 7),
	(3::BIGINT, 1::BIGINT, 'm3', 103::BIGINT, 'Old receipt', 'gamma', TIMESTAMP '2026-07-18 09:00:00', 300::BIGINT, false, 0::INTEGER, NULL::TIMESTAMP, NULL::BIGINT, NULL::BIGINT, '', NULL::VARCHAR, false, 2026, 7)`

// TestStageDeletionStagesDeletableSubsetOfMixedSelection is the issue #768
// reproduction: a search that also matches items no source can delete used to
// reject the whole selection, dry run included. It must stage the deletable
// subset instead and report what it left out, with the legacy blank-typed
// Gmail row counted as email.
func TestStageDeletionStagesDeletableSubsetOfMixedSelection(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	engine, _ := newExploreDuckDBFixtureWithMessages(t, mixedDeletabilityFixtureMessages, 3)
	st := &deletionMockStore{}
	srv := newDeletionTestServer(t, st, engine)

	explore := postExploreJSON(t, srv, "/api/v1/explore", `{"filters":[{"dimension":"source","values":["1"]}]}`)
	requirements.Equal(http.StatusOK, explore.Code, explore.Body.String())
	var explored struct {
		CacheRevision string `json:"cache_revision"`
	}
	requirements.NoError(json.Unmarshal(explore.Body.Bytes(), &explored))
	selection := fmt.Sprintf(
		`{"mode":"all_matching","predicate":{"filters":[{"dimension":"source","values":["1"]}]},"cache_revision":%q}`,
		explored.CacheRevision)

	preflight := postExploreJSON(t, srv, "/api/v1/explore/preflight", `{"selection":`+selection+`}`)
	requirements.Equal(http.StatusOK, preflight.Code, preflight.Body.String())
	var reviewed ExplorePreflightResponse
	requirements.NoError(json.Unmarshal(preflight.Body.Bytes(), &reviewed))
	assertions.Equal(int64(3), reviewed.Count, "all three items match")
	assertions.Equal(int64(2), reviewed.DeletableCount, "preflight discloses the deletable subset")
	assertions.NotContains(reviewed.UnavailableActions, ExploreUnavailableAction{
		Action: "stage_deletion", Reason: "selection_contains_items_that_cannot_be_deleted_from_source",
	}, "a partly deletable selection can still be staged")

	dryRun := postDeletions(t, srv, fmt.Sprintf(
		`{"selection":%s,"operation_token":%q,"dry_run":true}`, selection, reviewed.OperationToken))
	requirements.Equal(http.StatusOK, dryRun.Code, dryRun.Body.String())
	var preview StageDeletionResponse
	requirements.NoError(json.Unmarshal(dryRun.Body.Bytes(), &preview))
	assertions.True(preview.DryRun)
	assertions.Equal(2, preview.MessageCount, "dry run previews the deletable subset")
	assertions.Equal(3, preview.MatchedCount)
	assertions.Equal(1, preview.SkippedCount)
	assertions.ElementsMatch([]string{"m1", "m3"}, preview.SampleGmailIDs)
	assertions.Empty(st.saved, "dry run persists nothing")

	stage := postDeletions(t, srv, fmt.Sprintf(
		`{"selection":%s,"operation_token":%q,"description":"mixed batch"}`, selection, reviewed.OperationToken))
	requirements.Equal(http.StatusCreated, stage.Code, stage.Body.String())
	var staged StageDeletionResponse
	requirements.NoError(json.Unmarshal(stage.Body.Bytes(), &staged))
	assertions.Equal(2, staged.MessageCount, "staging matches the dry run")
	assertions.Equal(3, staged.MatchedCount)
	assertions.Equal(1, staged.SkippedCount)
	requirements.Len(st.saved, 1)
	assertions.ElementsMatch([]string{"m1", "m3"}, st.saved[0].GmailIDs)
}

// TestStageDeletionRejectsSelectionWithNothingDeletable keeps the dead-end
// case an error: partial staging only helps when something is stageable.
func TestStageDeletionRejectsSelectionWithNothingDeletable(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	engine := newExploreDuckDBFixture(t)
	st := &deletionMockStore{}
	srv := newDeletionTestServer(t, st, engine)

	explore := postExploreJSON(t, srv, "/api/v1/explore", `{"filters":[{"dimension":"source","values":["2"]}]}`)
	requirements.Equal(http.StatusOK, explore.Code, explore.Body.String())
	var explored struct {
		CacheRevision string `json:"cache_revision"`
	}
	requirements.NoError(json.Unmarshal(explore.Body.Bytes(), &explored))
	selection := fmt.Sprintf(
		`{"mode":"all_matching","predicate":{"filters":[{"dimension":"source","values":["2"]}]},"cache_revision":%q}`,
		explored.CacheRevision)

	preflight := postExploreJSON(t, srv, "/api/v1/explore/preflight", `{"selection":`+selection+`}`)
	requirements.Equal(http.StatusOK, preflight.Code, preflight.Body.String())
	var reviewed ExplorePreflightResponse
	requirements.NoError(json.Unmarshal(preflight.Body.Bytes(), &reviewed))
	assertions.Contains(reviewed.UnavailableActions, ExploreUnavailableAction{
		Action: "stage_deletion", Reason: "selection_contains_items_that_cannot_be_deleted_from_source",
	})

	stage := postDeletions(t, srv, fmt.Sprintf(
		`{"selection":%s,"operation_token":%q}`, selection, reviewed.OperationToken))
	assertions.Equal(http.StatusConflict, stage.Code, stage.Body.String())
	assertions.Contains(stage.Body.String(), "selection_not_deletable")
	assertions.Empty(st.saved)
}

// TestDeletionSelectionRejectsEmptyAddressFilter covers the widening form of
// a narrowing typo: from: with no value renders as LIKE '%%' and would stage
// the whole archive.
func TestDeletionSelectionRejectsEmptyAddressFilter(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	engine := newExploreDuckDBFixture(t)
	st := &deletionMockStore{}
	srv := newDeletionTestServer(t, st, engine)

	for _, queryText := range []string{"from:", `to:"   "`, `cc:""`, "bcc:"} {
		selection := fmt.Sprintf(
			`{"mode":"all_matching","predicate":{"query":%q,"search_mode":"full_text","filters":[{"dimension":"source","values":["1"]}]},"cache_revision":"cache-1"}`,
			queryText)

		explore := postExploreJSON(t, srv, "/api/v1/explore", fmt.Sprintf(`{"query":%q,"search_mode":"full_text"}`, queryText))
		assertions.Equal(http.StatusBadRequest, explore.Code, explore.Body.String())
		assertions.Contains(explore.Body.String(), "non-empty address filter")

		preflight := postExploreJSON(t, srv, "/api/v1/explore/preflight", `{"selection":`+selection+`}`)
		assertions.Equal(http.StatusBadRequest, preflight.Code, "query %q -> preflight status", queryText)
		assertions.Contains(preflight.Body.String(), "invalid_query", "query %q -> preflight code", queryText)

		stage := postDeletions(t, srv, `{"selection":`+selection+`,"operation_token":"token-1"}`)
		assertions.Equal(http.StatusBadRequest, stage.Code, "query %q -> stage status", queryText)
		assertions.Contains(stage.Body.String(), "invalid_query", "query %q -> stage code", queryText)
	}
	requirements.Empty(st.saved, "nothing staged from a wildcard address filter")
}

func TestStageDeletionRejectsEmptyFilter(t *testing.T) {
	t.Parallel()
	st := &deletionMockStore{}
	srv := newDeletionTestServer(t, st, &querytest.MockEngine{})

	for _, body := range []string{`{}`, `{"filter": {}}`, `{"filter": {"sender": ""}, "message_ids": []}`} {
		w := postDeletions(t, srv, body)
		assert.Equal(t, http.StatusBadRequest, w.Code, "body %s -> status", body)
		assert.Contains(t, w.Body.String(), "empty_filter", "body %s -> error code", body)
	}
	assert.Empty(t, st.saved)
}

func TestStageDeletionNoMatches(t *testing.T) {
	t.Parallel()
	st := &deletionMockStore{}
	engine := &querytest.MockEngine{
		GetDeletionTargetsByFilterFunc: func(_ context.Context, _ query.MessageFilter) ([]query.DeletionTarget, error) {
			return nil, nil
		},
	}
	srv := newDeletionTestServer(t, st, engine)

	w := postDeletions(t, srv, `{"filter": {"sender": "nobody@example.com"}, "dry_run": true}`)

	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "no_messages_matched")
	assert.Empty(t, st.saved)
}

func TestStageDeletionInvalidDate(t *testing.T) {
	t.Parallel()
	srv := newDeletionTestServer(t, &deletionMockStore{}, &querytest.MockEngine{})
	w := postDeletions(t, srv, `{"filter": {"after": "not-a-date"}, "dry_run": true}`)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "invalid_date")
}

func TestStageDeletionRejectsUnknownFields(t *testing.T) {
	t.Parallel()
	st := &deletionMockStore{}
	engine := &querytest.MockEngine{GmailIDs: []string{"gm-1"}}
	srv := newDeletionTestServer(t, st, engine)

	// A typo'd narrowing key must fail the request, not silently widen it.
	for _, body := range []string{
		`{"filter": {"snder": "alice@example.com", "domain": "example.com"}}`,
		`{"filter": {"sender": "alice@example.com"}, "dry_rn": true}`,
	} {
		w := postDeletions(t, srv, body)
		assert.Equal(t, http.StatusBadRequest, w.Code, "body %s -> status", body)
		assert.Contains(t, w.Body.String(), "unknown object member name", "body %s -> error detail", body)
	}
	assert.Empty(t, st.saved, "nothing staged from rejected requests")
}

func TestStageDeletionEngineUnavailable(t *testing.T) {
	t.Parallel()
	srv := newDeletionTestServer(t, &deletionMockStore{}, nil)
	w := postDeletions(t, srv, `{"filter": {"sender": "alice@example.com"}}`)
	assert.Equal(t, http.StatusServiceUnavailable, w.Code)
	assert.Contains(t, w.Body.String(), "engine_unavailable")
}

func TestListDeletions(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	now := time.Date(2026, 7, 1, 12, 0, 0, 0, time.UTC)
	st := &deletionMockStore{manifests: map[deletion.Status][]*deletion.Manifest{
		deletion.StatusPending: {{
			ID: "batch-1", Status: deletion.StatusPending, CreatedAt: now,
			CreatedBy: "api", Description: "old mail", GmailIDs: []string{"gm-1", "gm-2"},
			Filters: deletion.Filters{Account: "work@example.com"},
		}},
		deletion.StatusFailed: {{
			ID: "retry", Status: deletion.StatusFailed, CreatedAt: now.Add(-time.Hour), GmailIDs: []string{"gm-4"},
			Execution: &deletion.Execution{CompletedAt: &now, Failed: 1, FailedIDs: []string{"gm-4"}},
		}},
		deletion.StatusCancelled: {{
			ID: "batch-2", Status: deletion.StatusCancelled, CreatedAt: now.Add(time.Hour),
			CreatedBy: "tui", Description: "cancelled batch", GmailIDs: []string{"gm-3"},
			Filters: deletion.Filters{Account: "personal@example.com"},
		}},
	}}
	srv := newDeletionTestServer(t, st, &querytest.MockEngine{})

	// All statuses, newest first.
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/deletions", nil))
	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	var resp ListDeletionsResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode")
	require.Len(resp.Manifests, 3)
	assert.Nil(resp.Manifests[1].Succeeded)
	require.NotNil(resp.Manifests[2].Succeeded)
	assert.Equal(0, *resp.Manifests[2].Succeeded)
	assert.Equal("batch-2", resp.Manifests[0].ID, "newest first")
	assert.Equal("personal@example.com", resp.Manifests[0].Account)
	assert.Equal("work@example.com", resp.Manifests[1].Account)
	assert.Equal(2, resp.Manifests[1].MessageCount)

	// Filtered by status.
	w = httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/deletions?status=pending", nil))
	require.Equal(http.StatusOK, w.Code)
	resp = ListDeletionsResponse{}
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode filtered")
	require.Len(resp.Manifests, 1)
	assert.Equal("batch-1", resp.Manifests[0].ID)

	// Invalid status.
	w = httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/deletions?status=bogus", nil))
	assert.Equal(http.StatusBadRequest, w.Code)
	assert.Contains(w.Body.String(), "invalid_status")
}

func TestGetDeletionReturnsManifestLifecycleDetail(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	completedAt := time.Date(2026, 7, 1, 13, 0, 0, 0, time.UTC)
	manifest := &deletion.Manifest{
		Version: 2, ID: "batch-1", Status: deletion.StatusFailed, CreatedAt: completedAt.Add(-time.Hour),
		CreatedBy: "api", Description: "reviewed batch", GmailIDs: []string{"gm-1", "gm-2"},
		Filters: deletion.Filters{Account: "user@example.com"},
		Source:  &deletion.SourceReference{ID: 42, Type: "gmail", Identifier: "user@example.com"},
		Execution: &deletion.Execution{StartedAt: completedAt.Add(-time.Minute), CompletedAt: &completedAt,
			Method: deletion.MethodTrash, Succeeded: 1, Failed: 1, FailedIDs: []string{"gm-2"}},
	}
	st := &deletionMockStore{getStatus: deletion.StatusFailed}
	st.getManifest = manifest
	srv := newDeletionTestServer(t, st, &querytest.MockEngine{})

	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/deletions/batch-1", nil))

	requirements.Equal(http.StatusOK, w.Code, w.Body.String())
	var detail DeletionManifestDetail
	requirements.NoError(json.Unmarshal(w.Body.Bytes(), &detail))
	assertions.Equal("batch-1", detail.ID)
	assertions.Equal("failed", detail.Status)
	assertions.Equal("user@example.com", detail.Account)
	assertions.Equal(2, detail.MessageCount)
	requirements.NotNil(detail.Source)
	assertions.Equal(*manifest.Source, *detail.Source)
	requirements.NotNil(detail.Execution)
	assertions.Equal(1, detail.Execution.Failed)
	assertions.Equal([]string{"gm-2"}, detail.Execution.FailedIDs)
}

func deleteDeletion(ctx context.Context, srv *Server, id string) *httptest.ResponseRecorder {
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, httptest.NewRequestWithContext(ctx, http.MethodDelete, "/api/v1/deletions/"+id, nil))
	return w
}

func TestCancelDeletion(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	st := &deletionMockStore{getStatus: deletion.StatusPending}
	srv := newDeletionTestServer(t, st, &querytest.MockEngine{})

	w := deleteDeletion(t.Context(), srv, "batch-1")
	require.Equal(http.StatusOK, w.Code, "status (body: %s)", w.Body.String())
	var resp CancelDeletionResponse
	require.NoError(json.NewDecoder(w.Body).Decode(&resp), "decode")
	assert.Equal("batch-1", resp.ID)
	assert.Equal("cancelled", resp.Status)
	assert.Equal([]string{"batch-1"}, st.cancelled)
}

func TestCancelFailedDeletion(t *testing.T) {
	st := &deletionMockStore{getStatus: deletion.StatusFailed}
	srv := newDeletionTestServer(t, st, &querytest.MockEngine{})
	w := deleteDeletion(t.Context(), srv, "retry")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

func TestCancelDeletionNotFound(t *testing.T) {
	t.Parallel()
	st := &deletionMockStore{getErr: fmt.Errorf("manifest batch-x: %w", deletion.ErrManifestNotFound)}
	srv := newDeletionTestServer(t, st, &querytest.MockEngine{})

	w := deleteDeletion(t.Context(), srv, "batch-x")
	assert.Equal(t, http.StatusNotFound, w.Code)
	assert.Contains(t, w.Body.String(), "not_found")
	assert.Empty(t, st.cancelled)
}

func TestCancelDeletionNotCancellable(t *testing.T) {
	t.Parallel()
	for _, status := range []deletion.Status{deletion.StatusCompleted, deletion.StatusCancelled} {
		st := &deletionMockStore{getStatus: status}
		srv := newDeletionTestServer(t, st, &querytest.MockEngine{})

		w := deleteDeletion(t.Context(), srv, "batch-1")
		assert.Equal(t, http.StatusConflict, w.Code, "status %s", status)
		assert.Contains(t, w.Body.String(), "not_cancellable", "status %s", status)
		assert.Empty(t, st.cancelled, "status %s", status)
	}
}

func TestCancelDeletionRejectsTraversalID(t *testing.T) {
	t.Parallel()
	st := &deletionMockStore{getStatus: deletion.StatusPending}
	srv := newDeletionTestServer(t, st, &querytest.MockEngine{})

	// Traversal-shaped ID — must be rejected by ValidateManifestID before
	// it ever reaches the store. A "../"-style ID would be normalized away
	// by Go's ServeMux before routing, so this uses an ID that reaches the
	// handler (dots aren't path separators) but still fails validation
	// (dots aren't in the allowed alphabet either).
	w := deleteDeletion(t.Context(), srv, "bad..id")
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "invalid_manifest_id")
	assert.Empty(t, st.cancelled)
}

func TestStageDeletionRequiresCompleteSearchIndex(t *testing.T) {
	t.Parallel()
	requirements := require.New(t)
	assertions := assert.New(t)
	st := &deletionMockStore{}
	st.messages = []APIMessage{{ID: 1}, {ID: 2}}
	st.total = 2
	srv := newDeletionTestServer(t, st, newExploreDuckDBFixture(t))
	predicate := `{"query":"-invoice","search_mode":"full_text"}`

	explore := postExploreJSON(t, srv, "/api/v1/explore", predicate)
	requirements.Equal(http.StatusOK, explore.Code, explore.Body.String())
	var explored ExploreHTTPResponse
	requirements.NoError(json.Unmarshal(explore.Body.Bytes(), &explored))
	provenance, err := json.Marshal(explored.SearchProvenance)
	requirements.NoError(err)
	selection := fmt.Sprintf(`{"mode":"all_matching","predicate":%s,"cache_revision":%q,"search_provenance":%s}`,
		predicate, explored.CacheRevision, provenance)
	preflight := postExploreJSON(t, srv, "/api/v1/explore/preflight", `{"selection":`+selection+`}`)
	requirements.Equal(http.StatusOK, preflight.Code, preflight.Body.String())
	var reviewed ExplorePreflightResponse
	requirements.NoError(json.Unmarshal(preflight.Body.Bytes(), &reviewed))
	stageBody := fmt.Sprintf(`{"selection":%s,"operation_token":%q}`, selection, reviewed.OperationToken)

	srv.ftsEnsureRunning.Store(true)
	srv.ftsIndexState.Store(cliSearchIndexStateChecking)
	refused := postDeletions(t, srv, stageBody)
	assertions.Equal(http.StatusConflict, refused.Code, refused.Body.String())
	assertions.Contains(refused.Body.String(), "search_index_incomplete")
	assertions.Empty(st.saved)

	srv.ftsIndexComplete.Store(true)
	staged := postDeletions(t, srv, stageBody)
	assertions.Equal(http.StatusCreated, staged.Code, staged.Body.String())
	assertions.Len(st.saved, 1)
}

func TestStageDeletionSemanticSearchNeedsIndexOnlyForExcludedWords(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct{ query, want string }{
		{"receipt -invoice", "search_index_incomplete"},
		{"receipt", "candidate_snapshot_expired"}, // reaches the search, where this snapshot is unknown
	} {
		t.Run(tc.query, func(t *testing.T) {
			srv := newDeletionTestServer(t, &deletionMockStore{}, newExploreDuckDBFixture(t))
			srv.ftsEnsureRunning.Store(true)
			srv.ftsIndexState.Store(cliSearchIndexStateChecking)
			refused := postDeletions(t, srv, fmt.Sprintf(
				`{"operation_token":"token","selection":{"mode":"all_matching","predicate":{"query":%q,"search_mode":"semantic"},"cache_revision":"revision","candidate_snapshot_id":"snapshot"}}`,
				tc.query))
			assert.Contains(t, refused.Body.String(), tc.want)
		})
	}
}

func TestStageDeletionIndexUseFollowsQueryAlternatives(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		query     string
		wantIndex bool
	}{
		{"subject:receipt | subject:invoice", false},
		{"subject:receipt | invoice", true},
	} {
		t.Run(tc.query, func(t *testing.T) {
			srv := newDeletionTestServer(t, &deletionMockStore{}, newExploreDuckDBFixture(t))
			srv.ftsEnsureRunning.Store(true)
			srv.ftsIndexState.Store(cliSearchIndexStateChecking)
			response := postDeletions(t, srv, fmt.Sprintf(
				`{"operation_token":"token","selection":{"mode":"all_matching","predicate":{"query":%q,"search_mode":"full_text"},"cache_revision":"revision"}}`,
				tc.query))
			if tc.wantIndex {
				assert.Contains(t, response.Body.String(), "search_index_incomplete")
			} else {
				assert.NotContains(t, response.Body.String(), "search_index_incomplete")
			}
		})
	}
}

func TestSearchIndexWatchNoticesRebuild(t *testing.T) {
	t.Parallel()
	srv := &Server{}
	assert.False(t, srv.watchSearchIndex()(), "not verified yet")
	srv.ftsIndexComplete.Store(true)
	intact := srv.watchSearchIndex()
	assert.True(t, intact())
	srv.ftsRebuildGen.Add(1)
	assert.False(t, intact(), "rebuild running")
	srv.ftsRebuildGen.Add(1)
	assert.False(t, intact(), "rebuilt while the search ran")
	assert.True(t, srv.watchSearchIndex()(), "a search after the rebuild")
}

func TestStageDeletionReportsSkippedMessageIDs(t *testing.T) {
	t.Parallel()
	engine := &querytest.MockEngine{
		GetDeletionTargetsByMessageIDsFunc: func(_ context.Context, ids []int64) ([]query.DeletionTarget, error) {
			if len(ids) > 0 && ids[0] == 2 {
				return nil, nil
			}
			assert.Equal(t, []int64{1, 2, 3}, ids)
			return []query.DeletionTarget{
				{MessageID: 1, SourceID: 9, SourceType: "gmail", SourceIdentifier: "user@example.com", SourceMessageID: "gm-1"},
			}, nil
		},
	}
	srv := newDeletionTestServer(t, &deletionMockStore{}, engine)
	for _, dryRun := range []bool{true, false} {
		w := postDeletions(t, srv, fmt.Sprintf(`{"message_ids":[1,2,3],"dry_run":%t}`, dryRun))
		require.Less(t, w.Code, http.StatusBadRequest, w.Body.String())
		var response StageDeletionResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &response))
		assert.Equal(t, 1, response.MessageCount)
		assert.Equal(t, 3, response.MatchedCount)
		assert.Equal(t, 2, response.SkippedCount)
	}
	w := postDeletions(t, srv, `{"message_ids":[2,3,3]}`)
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Contains(t, w.Body.String(), "Skipped 2: not found, already deleted, or not deletable from their source")
}
