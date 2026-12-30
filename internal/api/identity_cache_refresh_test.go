package api

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/api/directory"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

type blockingRefreshCall struct {
	ctx      context.Context
	release  chan error
	done     chan error
	revision atomic.Int64
}

type controlledIdentityCacheTestStore interface {
	identityCacheTestStore
	CLIStore
	ContextCLIStore
	SourceIdentityCatalogStore
}

// controlledIdentityCacheStore wraps a real *store.Store while giving tests
// deterministic per-call control over RefreshIdentityDatasets.
type controlledIdentityCacheStore struct {
	controlledIdentityCacheTestStore

	Store   *store.Store
	calls   chan *blockingRefreshCall
	active  atomic.Int32
	maxSeen atomic.Int32
	total   atomic.Int32
}

func newControlledIdentityCacheStore(st *store.Store) *controlledIdentityCacheStore {
	return &controlledIdentityCacheStore{
		controlledIdentityCacheTestStore: st,
		Store:                            st,
		calls:                            make(chan *blockingRefreshCall, 16),
	}
}

func (s *controlledIdentityCacheStore) RefreshIdentityDatasets(ctx context.Context) (int64, error) {
	s.total.Add(1)
	cur := s.active.Add(1)
	for {
		prev := s.maxSeen.Load()
		if cur <= prev || s.maxSeen.CompareAndSwap(prev, cur) {
			break
		}
	}
	defer s.active.Add(-1)

	call := &blockingRefreshCall{
		ctx:     ctx,
		release: make(chan error, 1),
		done:    make(chan error, 1),
	}
	call.revision.Store(1)
	s.calls <- call

	var err error
	select {
	case err = <-call.release:
	case <-ctx.Done():
		err = ctx.Err()
	}
	call.done <- err
	if err != nil {
		return 0, err
	}
	return call.revision.Load(), nil
}

func (s *controlledIdentityCacheStore) ReconcileCardDAVParticipantBindingsContext(
	_ context.Context, _ store.CardDAVParticipantBindingOptions,
) (*store.CardDAVParticipantBindingResult, error) {
	return &store.CardDAVParticipantBindingResult{}, nil
}

func TestPersonMergeSlowRefresherReturnsStaleAndReleasesGate(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	ctx := t.Context()

	survivorParticipant, err := st.EnsureParticipant("merge-slow-survivor@example.test", "Survivor", "example.test")
	require.NoError(t, err)
	absorbedParticipant, err := st.EnsureParticipant("merge-slow-absorbed@example.test", "Absorbed", "example.test")
	require.NoError(t, err)
	unrelatedParticipant, err := st.EnsureParticipant("merge-slow-unrelated@example.test", "Unrelated", "example.test")
	require.NoError(t, err)

	survivor, _, err := st.CreatePersonFromParticipantContext(ctx, survivorParticipant)
	require.NoError(t, err)
	absorbed, _, err := st.CreatePersonFromParticipantContext(ctx, absorbedParticipant)
	require.NoError(t, err)

	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)

		wrapped := newControlledIdentityCacheStore(st)
		gate := NewSerialOperationGate()
		cardDAVService := &cardDAVMutationFixture{}
		srv := NewServerWithOptions(ServerOptions{
			Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:         wrapped,
			Logger:        testLogger(),
			OperationGate: gate,
			CardDAV:       &CardDAVController{service: cardDAVService},
		})
		defer func() { require.NoError(srv.Shutdown(t.Context())) }()

		mergePath := fmt.Sprintf("/api/v1/people/%d/merge", survivor.ID)
		mergeBody := fmt.Appendf(nil, `{"absorbed_person_id":%d}`, absorbed.ID)
		mergeHeaders := map[string]string{
			"If-Match":                    fmt.Sprintf(`%s, %s`, directory.PersonETag(*survivor), directory.PersonETag(*absorbed)),
			"Idempotency-Key":             "slow-refresh-merge-1",
			apiprotocol.ClientClassHeader: apiprotocol.ClientClassCLI,
		}

		// Start the person merge request in a goroutine; its refresher will stay blocked.
		mergeDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			mergeDone <- personMergeAPIRequest(t, srv, http.MethodPost, mergePath, mergeBody, mergeHeaders)
		}()

		// Wait until the background refresh starts. Because the operation gate
		// is released right after the DB commit (before launching the refresh),
		// unrelated writes and syncs must succeed even while the merge request
		// is still within its bounded wait and the refresher is blocked.
		firstCall := <-wrapped.calls

		_, _, held := gate.Holder()
		assert.False(held, "operation gate must be released before waiting on derived cache refresh")

		createResp := personMergeAPIRequest(t, srv, http.MethodPost, directory.PeoplePath,
			fmt.Appendf(nil, `{"participant_id":%d}`, unrelatedParticipant), nil)
		require.Equal(http.StatusCreated, createResp.Code, createResp.Body.String())

		syncResp := personMergeAPIRequest(t, srv, http.MethodPost, "/api/v1/carddav/sync", []byte(`{}`), nil)
		require.Equal(http.StatusOK, syncResp.Code, syncResp.Body.String())

		// Let the merge request's bounded wait expire while firstCall stays blocked.
		mergeResp := <-mergeDone
		require.Equal(http.StatusOK, mergeResp.Code, mergeResp.Body.String())
		var firstMerged store.PersonMergeResult
		require.NoError(json.Unmarshal(mergeResp.Body.Bytes(), &firstMerged))
		assert.Equal(survivor.ID, firstMerged.Person.ID)
		assert.Positive(firstMerged.IdentityRevision)
		assert.Equal(identityCacheStateStale, firstMerged.CacheState)
		assert.Equal(directory.PersonETag(firstMerged.Person), mergeResp.Header().Get("ETag"))

		// Confirm the merge committed durably while the refresher is still blocked.
		persisted, getErr := st.GetPersonContext(t.Context(), survivor.ID)
		require.NoError(getErr)
		assert.Equal(firstMerged.Person.Revision, persisted.Revision)
		merges, listErr := st.ListPersonMergesPageContext(t.Context(), survivor.ID, 10, 0)
		require.NoError(listErr)
		require.Len(merges, 1)
		assert.Equal(firstMerged.Merge.ID, merges[0].Merge.ID)

		// An idempotent retry while the refresher is still blocked returns the
		// exact same committed merge result and cache_state: stale without
		// starting a second concurrent refresh.
		retryResp := personMergeAPIRequest(t, srv, http.MethodPost, mergePath, mergeBody, mergeHeaders)
		require.Equal(http.StatusOK, retryResp.Code, retryResp.Body.String())
		var retriedMerged store.PersonMergeResult
		require.NoError(json.Unmarshal(retryResp.Body.Bytes(), &retriedMerged))
		assert.Equal(firstMerged.Merge.ID, retriedMerged.Merge.ID)
		assert.Equal(firstMerged.Person.Revision, retriedMerged.Person.Revision)
		assert.Equal(firstMerged.IdentityRevision, retriedMerged.IdentityRevision)
		assert.Equal(identityCacheStateStale, retriedMerged.CacheState)
		assert.Equal(int32(1), wrapped.total.Load(), "retry must coalesce while run 1 is still active")
		assert.Equal(int32(1), wrapped.maxSeen.Load(), "never run concurrent identity cache refreshes")

		// Unblock run 1; the coalesced follow-up run (from the retry) starts next.
		firstCall.release <- nil
		require.NoError(<-firstCall.done)
		secondCall := <-wrapped.calls
		secondCall.release <- nil
		require.NoError(<-secondCall.done)
	})
}

func TestPersonSplitLinkMatchPatchAndBindingsSlowRefresherDoNotBlockGate(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	ctx := t.Context()

	p1, err := st.EnsureParticipant("audit-p1@example.test", "P1", "example.test")
	require.NoError(t, err)
	p2, err := st.EnsureParticipant("audit-p2@example.test", "P2", "example.test")
	require.NoError(t, err)
	p3, err := st.EnsureParticipant("audit-p3@example.test", "P3", "example.test")
	require.NoError(t, err)
	p4, err := st.EnsureParticipant("audit-p4@example.test", "P4", "example.test")
	require.NoError(t, err)
	p5, err := st.EnsureParticipant("audit-p5@example.test", "P5", "example.test")
	require.NoError(t, err)
	p6, err := st.EnsureParticipant("audit-p6@example.test", "P6", "example.test")
	require.NoError(t, err)

	survivor, _, err := st.CreatePersonFromParticipantContext(ctx, p1)
	require.NoError(t, err)
	absorbed, _, err := st.CreatePersonFromParticipantContext(ctx, p2)
	require.NoError(t, err)
	merged, err := st.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID:               survivor.ID,
		AbsorbedID:               absorbed.ID,
		ExpectedSurvivorRevision: survivor.Revision,
		ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey:           "seed-merge-for-split",
		Actor:                    "test",
	})
	require.NoError(t, err)

	handle := "beeper:@example:beeper.local"
	candidate, _, err := st.UpsertIdentityMatchCandidateContext(ctx, store.IdentityMatchCandidateInput{
		LeftKind:        store.IdentityMatchParticipant,
		LeftID:          p5,
		RightKind:       store.IdentityMatchParticipant,
		RightID:         p6,
		Basis:           store.IdentityMatchServiceScopeUsername,
		NormalizedValue: &handle,
		State:           store.IdentityMatchStateCandidate,
		Source:          store.ProvenanceArchiveObservation,
	})
	require.NoError(t, err)

	p7, err := st.EnsureParticipant("audit-p7@example.test", "P7", "example.test")
	require.NoError(t, err)
	p8, err := st.EnsureParticipant("audit-p8@example.test", "P8", "example.test")
	require.NoError(t, err)
	rejectHandle := "beeper:@reject:beeper.local"
	rejectCandidate, _, err := st.UpsertIdentityMatchCandidateContext(ctx, store.IdentityMatchCandidateInput{
		LeftKind:        store.IdentityMatchParticipant,
		LeftID:          p7,
		RightKind:       store.IdentityMatchParticipant,
		RightID:         p8,
		Basis:           store.IdentityMatchServiceScopeUsername,
		NormalizedValue: &rejectHandle,
		State:           store.IdentityMatchStateCandidate,
		Source:          store.ProvenanceArchiveObservation,
	})
	require.NoError(t, err)

	cliSource, err := st.GetOrCreateSource("gmail", "cli-owner@example.test")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(cliSource.ID, "cli-confirmed@example.test", "manual"))

	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)

		wrapped := newControlledIdentityCacheStore(st)
		gate := NewSerialOperationGate()
		srv := NewServerWithOptions(ServerOptions{
			Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:         wrapped,
			Logger:        testLogger(),
			OperationGate: gate,
		})
		defer func() { require.NoError(srv.Shutdown(t.Context())) }()

		assertGateFreeDuringBlockedRefresh := func(trigger func() *httptest.ResponseRecorder, verify func(*httptest.ResponseRecorder)) {
			t.Helper()
			done := make(chan *httptest.ResponseRecorder, 1)
			go func() {
				done <- trigger()
			}()
			call := <-wrapped.calls
			_, _, held := gate.Holder()
			assert.False(held, "operation gate must be released while refresh is blocked")
			resp := <-done
			verify(resp)
			call.release <- nil
			require.NoError(<-call.done)
		}

		// 1. Person split (and idempotent retry while refresh is blocked).
		splitPath := fmt.Sprintf("/api/v1/people/%d/split", merged.Person.ID)
		splitBody := fmt.Appendf(nil, `{"merge_id":%d,"participant_ids":[%d]}`, merged.Merge.ID, p2)
		splitHeaders := map[string]string{
			"If-Match":        directory.PersonETag(merged.Person),
			"Idempotency-Key": "slow-refresh-split-1",
		}
		assertGateFreeDuringBlockedRefresh(
			func() *httptest.ResponseRecorder {
				return personMergeAPIRequest(t, srv, http.MethodPost, splitPath, splitBody, splitHeaders)
			},
			func(resp *httptest.ResponseRecorder) {
				require.Equal(http.StatusOK, resp.Code, resp.Body.String())
				var out store.PersonSplitResult
				require.NoError(json.Unmarshal(resp.Body.Bytes(), &out))
				assert.Equal(identityCacheStateStale, out.CacheState)
				assert.True(out.ExactReversal)

				// Retry while refresh is still blocked remains idempotent and stale.
				retry := personMergeAPIRequest(t, srv, http.MethodPost, splitPath, splitBody, splitHeaders)
				require.Equal(http.StatusOK, retry.Code, retry.Body.String())
				var retried store.PersonSplitResult
				require.NoError(json.Unmarshal(retry.Body.Bytes(), &retried))
				assert.Equal(out.Split.ID, retried.Split.ID)
				assert.Equal(identityCacheStateStale, retried.CacheState)
			},
		)
		// Drain the coalesced follow-up run triggered by the split retry.
		drainCall := <-wrapped.calls
		drainCall.release <- nil
		require.NoError(<-drainCall.done)

		// 2. Identity link and unlink.
		linkBody := fmt.Appendf(nil, `{"participant_a":%d,"participant_b":%d}`, p3, p4)
		assertGateFreeDuringBlockedRefresh(
			func() *httptest.ResponseRecorder {
				return personMergeAPIRequest(t, srv, http.MethodPost, "/api/v1/identity/links", linkBody, nil)
			},
			func(resp *httptest.ResponseRecorder) {
				require.Equal(http.StatusOK, resp.Code, resp.Body.String())
				assert.Equal(identityCacheStateStale, decodeIdentityLinkResponse(t, resp).CacheState)
			},
		)
		assertGateFreeDuringBlockedRefresh(
			func() *httptest.ResponseRecorder {
				return personMergeAPIRequest(t, srv, http.MethodPost, "/api/v1/identity/unlinks", linkBody, nil)
			},
			func(resp *httptest.ResponseRecorder) {
				require.Equal(http.StatusOK, resp.Code, resp.Body.String())
				assert.Equal(identityCacheStateStale, decodeIdentityLinkResponse(t, resp).CacheState)
			},
		)

		// 3. Identity match candidate review accept and reject.
		decisionBody := identityDecisionBody(t, srv, candidate.ID, "confirmed")
		assertGateFreeDuringBlockedRefresh(
			func() *httptest.ResponseRecorder {
				return personMergeAPIRequest(t, srv, http.MethodPost, acceptPath(candidate.ID), decisionBody, nil)
			},
			func(resp *httptest.ResponseRecorder) {
				require.Equal(http.StatusOK, resp.Code, resp.Body.String())
				var out IdentityMatchAcceptResponse
				require.NoError(json.Unmarshal(resp.Body.Bytes(), &out))
				assert.Equal(identityCacheStateStale, out.CacheState)
				assert.Equal(store.IdentityMatchStateAccepted, out.Candidate.State)
			},
		)
		rejectBody := identityDecisionBody(t, srv, rejectCandidate.ID, "different people")
		assertGateFreeDuringBlockedRefresh(
			func() *httptest.ResponseRecorder {
				return personMergeAPIRequest(t, srv, http.MethodPost, rejectPath(rejectCandidate.ID), rejectBody, nil)
			},
			func(resp *httptest.ResponseRecorder) {
				require.Equal(http.StatusOK, resp.Code, resp.Body.String())
				var out IdentityMatchRejectResponse
				require.NoError(json.Unmarshal(resp.Body.Bytes(), &out))
				assert.Equal(identityCacheStateStale, out.CacheState)
				assert.Equal(store.IdentityMatchStateRejected, out.Candidate.State)
			},
		)

		// 4. PATCH /api/v1/people/{id} (person set-display-name).
		current, getErr := st.GetPersonContext(t.Context(), survivor.ID)
		require.NoError(getErr)
		assertGateFreeDuringBlockedRefresh(
			func() *httptest.ResponseRecorder {
				return personMergeAPIRequest(t, srv, http.MethodPatch,
					fmt.Sprintf("%s/%d", directory.PeoplePath, current.ID),
					[]byte(`{"display_name":"Renamed Survivor"}`),
					map[string]string{
						"If-Match":                    directory.PersonETag(*current),
						apiprotocol.ClientClassHeader: apiprotocol.ClientClassCLI,
					})
			},
			func(resp *httptest.ResponseRecorder) {
				require.Equal(http.StatusOK, resp.Code, resp.Body.String())
				var out store.Person
				require.NoError(json.Unmarshal(resp.Body.Bytes(), &out))
				require.NotNil(out.DisplayName)
				assert.Equal("Renamed Survivor", *out.DisplayName)
			},
		)

		// 5. POST /api/v1/carddav/participant-bindings.
		assertGateFreeDuringBlockedRefresh(
			func() *httptest.ResponseRecorder {
				return personMergeAPIRequest(t, srv, http.MethodPost, "/api/v1/carddav/participant-bindings", []byte(`{}`), nil)
			},
			func(resp *httptest.ResponseRecorder) {
				require.Equal(http.StatusOK, resp.Code, resp.Body.String())
			},
		)

		// 6. Huma-typed CLI non-mutating identity confirmation (POST /api/v1/cli/identities).
		assertGateFreeDuringBlockedRefresh(
			func() *httptest.ResponseRecorder {
				return personMergeAPIRequest(t, srv, http.MethodPost, "/api/v1/cli/identities",
					[]byte(`{"account":"cli-owner@example.test","identifier":"cli-confirmed@example.test","signal":"manual"}`), nil)
			},
			func(resp *httptest.ResponseRecorder) {
				require.Equal(http.StatusOK, resp.Code, resp.Body.String())
				var out cliIdentityAddResponse
				require.NoError(json.Unmarshal(resp.Body.Bytes(), &out))
				assert.Equal(identityCacheStateStale, out.CacheState)
			},
		)

		assert.Equal(int32(1), wrapped.maxSeen.Load(), "never run concurrent identity cache refreshes")
	})
}

func TestIdentityCacheRefreshCoalescesAndOutlivesClientCancel(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	p1, err := st.EnsureParticipant("coalesce-1@example.test", "One", "example.test")
	require.NoError(t, err)
	p2, err := st.EnsureParticipant("coalesce-2@example.test", "Two", "example.test")
	require.NoError(t, err)
	p3, err := st.EnsureParticipant("coalesce-3@example.test", "Three", "example.test")
	require.NoError(t, err)
	p4, err := st.EnsureParticipant("coalesce-4@example.test", "Four", "example.test")
	require.NoError(t, err)

	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)

		wrapped := newControlledIdentityCacheStore(st)
		srv := NewServerWithOptions(ServerOptions{
			Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:         wrapped,
			Logger:        testLogger(),
			OperationGate: NewSerialOperationGate(),
		})
		defer func() { require.NoError(srv.Shutdown(t.Context())) }()

		// Cancel the client request right after the background refresh starts;
		// the background refresh must stay alive on the server lifetime context.
		reqCtx, cancelReq := context.WithCancel(t.Context())
		firstDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			req := httptest.NewRequestWithContext(reqCtx, http.MethodPost, "/api/v1/identity/links",
				bytes.NewReader(fmt.Appendf(nil, `{"participant_a":%d,"participant_b":%d}`, p1, p2)))
			req.Header.Set("Content-Type", "application/json")
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)
			firstDone <- w
		}()
		firstCall := <-wrapped.calls
		cancelReq()
		firstResp := <-firstDone
		require.Equal(http.StatusOK, firstResp.Code, firstResp.Body.String())
		assert.Equal(identityCacheStateStale, decodeIdentityLinkResponse(t, firstResp).CacheState)
		require.NoError(firstCall.ctx.Err(), "client cancel must not cancel the background refresh")

		// While run 1 is still active, two more mutations commit. Completing run 1
		// must NOT satisfy either newer mutation as ready because run 1 started
		// before them; both coalesce into a single run 2 that makes both ready.
		secondDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			secondDone <- personMergeAPIRequest(t, srv, http.MethodPost, "/api/v1/identity/links",
				fmt.Appendf(nil, `{"participant_a":%d,"participant_b":%d}`, p2, p3), nil)
		}()
		thirdDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			thirdDone <- personMergeAPIRequest(t, srv, http.MethodPost, "/api/v1/identity/links",
				fmt.Appendf(nil, `{"participant_a":%d,"participant_b":%d}`, p3, p4), nil)
		}()
		synctest.Wait()

		// Finish run 1; run 2 should immediately start. Let the waiting requests
		// process run 1's wakeup and settle before checking that neither returned
		// early while run 2 is still blocked.
		firstCall.release <- nil
		require.NoError(<-firstCall.done)
		secondCall := <-wrapped.calls
		synctest.Wait()
		for name, ch := range map[string]chan *httptest.ResponseRecorder{"second": secondDone, "third": thirdDone} {
			select {
			case resp := <-ch:
				t.Fatalf("%s mutation returned early (%d: %s) before run 2 finished", name, resp.Code, resp.Body.String())
			default:
			}
		}

		// Finish run 2 within the wait budget; both newer mutations now report ready
		// without triggering a third run.
		secondCall.release <- nil
		require.NoError(<-secondCall.done)
		for _, ch := range []chan *httptest.ResponseRecorder{secondDone, thirdDone} {
			resp := <-ch
			require.Equal(http.StatusOK, resp.Code, resp.Body.String())
			assert.Equal(identityCacheStateReady, decodeIdentityLinkResponse(t, resp).CacheState)
		}
		assert.Equal(int32(2), wrapped.total.Load(), "two concurrent mutations must coalesce into one follow-up run")
		assert.Equal(int32(1), wrapped.maxSeen.Load())
	})
}

func TestBackupFreezePausesAndResumesBackgroundIdentityRefresh(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	p1, err := st.EnsureParticipant("freeze-1@example.test", "Freeze One", "example.test")
	require.NoError(t, err)
	p2, err := st.EnsureParticipant("freeze-2@example.test", "Freeze Two", "example.test")
	require.NoError(t, err)

	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)

		wrapped := newControlledIdentityCacheStore(st)
		var quiesceSawActive int32
		srv := NewServerWithOptions(ServerOptions{
			Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:         wrapped,
			Logger:        testLogger(),
			OperationGate: NewSerialOperationGate(),
			BackupQuiesce: func(context.Context) (func(), error) {
				quiesceSawActive = wrapped.active.Load()
				return func() {}, nil
			},
		})
		defer func() { require.NoError(srv.Shutdown(t.Context())) }()

		linkDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			linkDone <- personMergeAPIRequest(t, srv, http.MethodPost, "/api/v1/identity/links",
				fmt.Appendf(nil, `{"participant_a":%d,"participant_b":%d}`, p1, p2), nil)
		}()
		firstCall := <-wrapped.calls
		resp := <-linkDone
		require.Equal(http.StatusOK, resp.Code, resp.Body.String())
		assert.Equal(identityCacheStateStale, decodeIdentityLinkResponse(t, resp).CacheState)

		// Begin backup freeze while firstCall is still active; freeze must cancel
		// and wait for firstCall BEFORE calling BackupQuiesce.
		token := beginBackupFreeze(t, srv)
		require.ErrorIs(<-firstCall.done, context.Canceled)
		assert.Zero(quiesceSawActive, "background identity refresh must stop before BackupQuiesce runs")

		// End backup freeze; the interrupted refresh must automatically restart.
		endResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(endResp, endBackupFreeze(t, token))
		require.Equal(http.StatusOK, endResp.Code, endResp.Body.String())

		resumedCall := <-wrapped.calls
		resumedCall.release <- nil
		require.NoError(<-resumedCall.done)
		assert.Equal(int32(2), wrapped.total.Load())
	})
}

func TestIdentityCacheRefreshResumeBeforeWorkerExitDoesNotStrandPending(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)

	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)

		wrapped := newControlledIdentityCacheStore(st)
		srv := NewServerWithOptions(ServerOptions{
			Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:         wrapped,
			Logger:        testLogger(),
			OperationGate: NewSerialOperationGate(),
		})
		defer func() { require.NoError(srv.Shutdown(t.Context())) }()

		enteredAfterRunOnce := make(chan struct{}, 1)
		allowExitCheck := make(chan struct{})
		var hooked atomic.Bool
		srv.identityRefresh.afterRunOnce = func() {
			if hooked.CompareAndSwap(false, true) {
				enteredAfterRunOnce <- struct{}{}
				<-allowExitCheck
			}
		}

		// Seed a pending refresh where the worker enters runOnce after pause
		// has already been set, so runOnce returns early without invoking the
		// underlying refresher.
		srv.identityRefresh.mu.Lock()
		srv.identityRefresh.refresher = wrapped
		srv.identityRefresh.requestedGen = 1
		srv.identityRefresh.running = true
		srv.identityRefresh.paused = true
		srv.identityRefresh.mu.Unlock()
		require.True(srv.startImportTask(func() {
			srv.identityRefresh.loop(srv, wrapped, 1, "")
		}))

		// Wait until runOnce has observed paused=true and returned, right
		// before loop locks mu to decide whether to exit.
		<-enteredAfterRunOnce

		// Resume now while running is still true: resume must rely on the
		// active worker, and the worker's atomic exit check must observe
		// paused=false with requestedGen > finishedGen and run the refresh.
		srv.identityRefresh.resume(srv)
		close(allowExitCheck)

		call := <-wrapped.calls
		call.release <- nil
		require.NoError(<-call.done)
		assert.Equal(int32(1), wrapped.total.Load())
	})
}

func TestRefreshIdentityCacheEndpointJoinsInFlightRefreshOffGate(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	ctx := t.Context()

	p1, err := st.EnsureParticipant("retry-1@example.test", "Retry One", "example.test")
	require.NoError(t, err)
	p2, err := st.EnsureParticipant("retry-2@example.test", "Retry Two", "example.test")
	require.NoError(t, err)
	p3, err := st.EnsureParticipant("retry-3@example.test", "Retry Three", "example.test")
	require.NoError(t, err)
	survivor, _, err := st.CreatePersonFromParticipantContext(ctx, p1)
	require.NoError(t, err)
	absorbed, _, err := st.CreatePersonFromParticipantContext(ctx, p2)
	require.NoError(t, err)

	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)

		wrapped := newControlledIdentityCacheStore(st)
		gate := NewSerialOperationGate()
		srv := NewServerWithOptions(ServerOptions{
			Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:         wrapped,
			Logger:        testLogger(),
			OperationGate: gate,
		})
		defer func() { require.NoError(srv.Shutdown(t.Context())) }()

		// Merge returns stale after 2s while its background refresh remains active.
		mergeDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			mergeDone <- personMergeAPIRequest(t, srv, http.MethodPost,
				fmt.Sprintf("/api/v1/people/%d/merge", survivor.ID),
				fmt.Appendf(nil, `{"absorbed_person_id":%d}`, absorbed.ID),
				map[string]string{
					"If-Match":        fmt.Sprintf(`%s, %s`, directory.PersonETag(*survivor), directory.PersonETag(*absorbed)),
					"Idempotency-Key": "retry-join-merge",
				})
		}()
		inFlight := <-wrapped.calls
		inFlight.revision.Store(7)
		mergeResp := <-mergeDone
		require.Equal(http.StatusOK, mergeResp.Code, mergeResp.Body.String())

		// Clicking Retry in the UI posts /api/v1/identity/cache-refresh while
		// inFlight is still running. It must release the gate immediately and
		// join inFlight without starting a second refresh.
		retryDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			retryDone <- personMergeAPIRequest(t, srv, http.MethodPost, "/api/v1/identity/cache-refresh", nil, nil)
		}()
		synctest.Wait()

		_, _, held := gate.Holder()
		assert.False(held, "POST /api/v1/identity/cache-refresh must not hold the operation gate")

		createResp := personMergeAPIRequest(t, srv, http.MethodPost, directory.PeoplePath,
			fmt.Appendf(nil, `{"participant_id":%d}`, p3), nil)
		require.Equal(http.StatusCreated, createResp.Code, createResp.Body.String())

		inFlight.release <- nil
		require.NoError(<-inFlight.done)
		retryResp := <-retryDone
		require.Equal(http.StatusOK, retryResp.Code, retryResp.Body.String())
		assert.Equal(IdentityLinkResponse{IdentityRevision: 7, CacheState: identityCacheStateReady}, decodeIdentityLinkResponse(t, retryResp))
		assert.Equal(int32(1), wrapped.total.Load(), "Retry must join the in-flight refresh rather than duplicating it")
	})
}

func TestIdentityCacheRefreshShutdownCancelsBlockedRunAndWakesWaiters(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	p1, err := st.EnsureParticipant("shutdown-1@example.test", "Shutdown One", "example.test")
	require.NoError(t, err)
	p2, err := st.EnsureParticipant("shutdown-2@example.test", "Shutdown Two", "example.test")
	require.NoError(t, err)

	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)

		wrapped := newControlledIdentityCacheStore(st)
		srv := NewServerWithOptions(ServerOptions{
			Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:         wrapped,
			Logger:        testLogger(),
			OperationGate: NewSerialOperationGate(),
		})

		startedAt := time.Now()
		linkDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			linkDone <- personMergeAPIRequest(t, srv, http.MethodPost, "/api/v1/identity/links",
				fmt.Appendf(nil, `{"participant_a":%d,"participant_b":%d}`, p1, p2), nil)
		}()
		call := <-wrapped.calls
		synctest.Wait()

		// Shut down before the 2s wait budget elapses; Shutdown must cancel the
		// blocked refresh and wake the waiting request immediately.
		require.NoError(srv.Shutdown(t.Context()))
		require.ErrorIs(<-call.done, context.Canceled)

		resp := <-linkDone
		require.Equal(http.StatusOK, resp.Code, resp.Body.String())
		assert.Equal(identityCacheStateStale, decodeIdentityLinkResponse(t, resp).CacheState)
		assert.Less(time.Since(startedAt), identityCacheRefreshWait, "waiter must exit on shutdown rather than waiting out the budget")
	})
}

type uncancellableIdentityCacheTestStore interface {
	MessageStore
	IdentityLinkStore
	ClusterLookupStore
}

type uncancellableIdentityCacheStore struct {
	uncancellableIdentityCacheTestStore

	started chan struct{}
	release chan struct{}
}

func (s *uncancellableIdentityCacheStore) RefreshIdentityDatasets(_ context.Context) (int64, error) {
	close(s.started)
	<-s.release
	return 1, nil
}

func TestBackupFreezeReturnsBusyWhenIdentityRefreshIgnoresCancel(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	p1, err := st.EnsureParticipant("busy-freeze-1@example.test", "Busy One", "example.test")
	require.NoError(t, err)
	p2, err := st.EnsureParticipant("busy-freeze-2@example.test", "Busy Two", "example.test")
	require.NoError(t, err)

	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)

		wrapped := &uncancellableIdentityCacheStore{
			uncancellableIdentityCacheTestStore: st,
			started:                             make(chan struct{}),
			release:                             make(chan struct{}),
		}
		gate := NewSerialOperationGate()
		srv := NewServerWithOptions(ServerOptions{
			Config:        &config.Config{Server: config.ServerConfig{APIPort: 8080}},
			Store:         wrapped,
			Logger:        testLogger(),
			OperationGate: gate,
		})
		defer func() {
			close(wrapped.release)
			require.NoError(srv.Shutdown(t.Context()))
		}()

		linkDone := make(chan *httptest.ResponseRecorder, 1)
		go func() {
			linkDone <- personMergeAPIRequest(t, srv, http.MethodPost, "/api/v1/identity/links",
				fmt.Appendf(nil, `{"participant_a":%d,"participant_b":%d}`, p1, p2), nil)
		}()
		<-wrapped.started
		resp := <-linkDone
		require.Equal(http.StatusOK, resp.Code, resp.Body.String())

		freezeResp := httptest.NewRecorder()
		srv.Router().ServeHTTP(freezeResp, loopbackRequest(t.Context(), backupFreezeBeginPath, nil))
		require.Equal(http.StatusServiceUnavailable, freezeResp.Code, freezeResp.Body.String())
		var apiErr apiwire.ErrorResponse
		require.NoError(json.Unmarshal(freezeResp.Body.Bytes(), &apiErr))
		assert.Equal("backup_readers_busy", apiErr.Error)

		_, _, held := gate.Holder()
		assert.False(held, "failed backup freeze must release the operation gate")
	})
}
