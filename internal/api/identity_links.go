package api

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/api/directory"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

// IdentityLinkStore mutates the participant link graph. Implemented by the
// serve daemon's store adapter as a direct pass-through to *store.Store.
type IdentityLinkStore interface {
	LinkParticipants(a, b int64) (int64, error)
	UnlinkParticipants(a, b int64) (int64, error)
}

// ClusterLookupStore resolves a participant's cluster membership and edges,
// read-only. The participant-detail handler (see handleGetParticipant in people.go)
// uses it to enrich a cluster-aware query.PersonSummary with a PersonCluster
// block; the query layer itself stays free of a store dependency, so this
// capability is composed in at the HTTP handler instead. Implemented by the
// serve daemon's store adapter as a direct pass-through to *store.Store.
type ClusterLookupStore interface {
	ClusterMembers(id int64) ([]int64, error)
	ClusterEdges(id int64) ([]store.LinkEdge, error)
}

// IdentityCacheRefresher rebuilds the identity-derived Parquet datasets after
// a link/unlink mutation commits, so cached analytics reflect the new
// participant clusters without waiting for the next scheduled cache build.
// Implemented by the serve daemon's store adapter, which runs the refresh in
// a short-lived resource-bounded build-cache child process.
type IdentityCacheRefresher interface {
	RefreshIdentityDatasets(ctx context.Context) (int64, error)
}

var (
	ErrIdentityCacheBuildRequired = errors.New("identity cache requires a build")
	ErrIdentityCacheUnsupported   = errors.New("identity cache is unavailable on PostgreSQL")
	errIdentityRefreshPaused      = errors.New("identity cache refresh paused for backup freeze")
)

const (
	identityCacheStateReady  = "ready"
	identityCacheStateStale  = "stale"
	identityCacheRefreshWait = 2 * time.Second
)

// identityCacheRefresher runs post-mutation identity-dataset refreshes in the
// background off the daemon operation gate, one run at a time, collapsing
// concurrent requests into a single follow-up pass. Each caller waits up to a
// bounded budget for a run that started after its mutation committed; if that
// run does not finish in time (or fails), the caller returns cache_state
// "stale" while the background run continues on the server's lifetime context.
//
// Like backgroundCacheRefresher in cmd/msgvault/cmd, it supports pause and
// resume so backup freezes can cancel an active reader before taking a SQLite
// checkpoint and re-run interrupted work afterward.
type identityCacheRefresher struct {
	mu               sync.Mutex
	refresher        IdentityCacheRefresher
	requestedGen     uint64
	finishedGen      uint64
	completedGen     uint64
	lastRevision     int64
	lastErr          error
	pendingRequestID string
	running          bool
	paused           bool
	runCancel        context.CancelFunc
	runDone          chan struct{}
	doneCh           chan struct{}
	// afterRunOnce is an optional test hook called after runOnce returns and
	// before loop acquires mu to decide whether to continue or exit.
	afterRunOnce func()
}

func (r *identityCacheRefresher) broadcastLocked() {
	if r.doneCh != nil {
		close(r.doneCh)
	}
	r.doneCh = make(chan struct{})
}

func (r *identityCacheRefresher) refresh(
	reqCtx context.Context,
	s *Server,
	refresher IdentityCacheRefresher,
	wait time.Duration,
) string {
	lifetimeCtx := s.importContext
	if lifetimeCtx == nil {
		lifetimeCtx = context.Background()
	}
	if lifetimeCtx.Err() != nil {
		return identityCacheStateStale
	}
	requestID := sqltrace.RequestIDFromContext(reqCtx)

	r.mu.Lock()
	if r.doneCh == nil {
		r.doneCh = make(chan struct{})
	}
	r.refresher = refresher
	r.requestedGen++
	r.pendingRequestID = requestID
	targetGen := r.requestedGen
	if !r.running && !r.paused {
		runGen := r.requestedGen
		runReqID := r.pendingRequestID
		if !s.startImportTask(func() {
			r.loop(s, refresher, runGen, runReqID)
		}) {
			r.mu.Unlock()
			return identityCacheStateStale
		}
		r.running = true
	}
	if r.paused {
		r.mu.Unlock()
		return identityCacheStateStale
	}
	waitCh := r.doneCh
	r.mu.Unlock()

	timer := time.NewTimer(wait)
	defer timer.Stop()
	for {
		select {
		case <-waitCh:
			r.mu.Lock()
			if r.finishedGen >= targetGen {
				ready := r.completedGen >= targetGen
				r.mu.Unlock()
				if ready {
					return identityCacheStateReady
				}
				return identityCacheStateStale
			}
			if r.paused {
				r.mu.Unlock()
				return identityCacheStateStale
			}
			waitCh = r.doneCh
			r.mu.Unlock()
		case <-timer.C:
			return identityCacheStateStale
		case <-reqCtx.Done():
			return identityCacheStateStale
		case <-lifetimeCtx.Done():
			return identityCacheStateStale
		}
	}
}

func (r *identityCacheRefresher) waitForResult(
	reqCtx context.Context,
	s *Server,
	refresher IdentityCacheRefresher,
) (int64, error) {
	lifetimeCtx := s.importContext
	if lifetimeCtx == nil {
		lifetimeCtx = context.Background()
	}
	if err := lifetimeCtx.Err(); err != nil {
		return 0, err
	}
	requestID := sqltrace.RequestIDFromContext(reqCtx)

	r.mu.Lock()
	if r.doneCh == nil {
		r.doneCh = make(chan struct{})
	}
	r.refresher = refresher
	if !r.running || r.requestedGen <= r.finishedGen {
		r.requestedGen++
		r.pendingRequestID = requestID
	}
	targetGen := r.requestedGen
	if !r.running && !r.paused {
		runGen := r.requestedGen
		runReqID := r.pendingRequestID
		if !s.startImportTask(func() {
			r.loop(s, refresher, runGen, runReqID)
		}) {
			r.mu.Unlock()
			return 0, context.Canceled
		}
		r.running = true
	}
	waitCh := r.doneCh
	r.mu.Unlock()

	for {
		select {
		case <-waitCh:
			r.mu.Lock()
			if r.finishedGen >= targetGen {
				rev, err := r.lastRevision, r.lastErr
				r.mu.Unlock()
				return rev, err
			}
			waitCh = r.doneCh
			r.mu.Unlock()
		case <-reqCtx.Done():
			return 0, reqCtx.Err()
		case <-lifetimeCtx.Done():
			return 0, lifetimeCtx.Err()
		}
	}
}

func (r *identityCacheRefresher) loop(
	s *Server,
	refresher IdentityCacheRefresher,
	runGen uint64,
	requestID string,
) {
	lifetimeCtx := s.importContext
	if lifetimeCtx == nil {
		lifetimeCtx = context.Background()
	}
	for {
		r.runOnce(lifetimeCtx, s, refresher, runGen, requestID)
		r.mu.Lock()
		afterHook := r.afterRunOnce
		r.mu.Unlock()
		if afterHook != nil {
			afterHook()
		}
		r.mu.Lock()
		if r.paused || r.requestedGen <= r.finishedGen || lifetimeCtx.Err() != nil {
			r.running = false
			r.mu.Unlock()
			return
		}
		runGen = r.requestedGen
		requestID = r.pendingRequestID
		refresher = r.refresher
		r.mu.Unlock()
	}
}

func (r *identityCacheRefresher) runOnce(
	lifetimeCtx context.Context,
	s *Server,
	refresher IdentityCacheRefresher,
	runGen uint64,
	requestID string,
) {
	if s.idleTracker != nil {
		finishIdle, ok := s.idleTracker.BeginMaintenanceWorkContext(lifetimeCtx)
		if !ok {
			r.mu.Lock()
			r.finishedGen = max(r.finishedGen, r.requestedGen)
			r.lastRevision = 0
			r.lastErr = context.Canceled
			r.broadcastLocked()
			r.mu.Unlock()
			return
		}
		defer finishIdle()
	}

	runBase := lifetimeCtx
	if requestID != "" {
		runBase = sqltrace.WithRequestID(runBase, requestID)
	}
	timeoutCtx, cancelTimeout := context.WithTimeout(runBase, DaemonLongRequestTimeout)
	defer cancelTimeout()
	runCtx, cancelPause := context.WithCancelCause(timeoutCtx)
	defer cancelPause(nil)
	runDone := make(chan struct{})
	defer close(runDone)

	r.mu.Lock()
	if r.paused {
		r.mu.Unlock()
		return
	}
	r.runCancel = func() { cancelPause(errIdentityRefreshPaused) }
	r.runDone = runDone
	r.mu.Unlock()

	revision, err := refresher.RefreshIdentityDatasets(runCtx)

	r.mu.Lock()
	r.runCancel, r.runDone = nil, nil
	interrupted := err != nil && errors.Is(context.Cause(runCtx), errIdentityRefreshPaused)
	if !interrupted {
		r.finishedGen = max(r.finishedGen, runGen)
		r.lastRevision = revision
		r.lastErr = err
		if err == nil {
			r.completedGen = max(r.completedGen, runGen)
		}
		r.broadcastLocked()
	}
	r.mu.Unlock()

	if err != nil && lifetimeCtx.Err() == nil && !interrupted {
		logger := s.logger
		if logger == nil {
			logger = slog.Default()
		}
		logger.Error("identity cache refresh failed", "error", err)
	}
}

func (r *identityCacheRefresher) pause(ctx context.Context, s *Server) (func(), error) {
	r.mu.Lock()
	r.paused = true
	r.broadcastLocked()
	cancel, runDone := r.runCancel, r.runDone
	r.mu.Unlock()
	if cancel != nil {
		cancel()
		select {
		case <-runDone:
		case <-ctx.Done():
			r.resume(s)
			return nil, fmt.Errorf("the background identity cache refresh did not stop: %w", ctx.Err())
		}
	}
	var once sync.Once
	return func() { once.Do(func() { r.resume(s) }) }, nil
}

func (r *identityCacheRefresher) resume(s *Server) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.paused = false
	if r.running || r.refresher == nil || r.requestedGen <= r.finishedGen {
		return
	}
	runGen := r.requestedGen
	requestID := r.pendingRequestID
	refresher := r.refresher
	if s.startImportTask(func() {
		r.loop(s, refresher, runGen, requestID)
	}) {
		r.running = true
	}
}

// IdentityLinkRequest is the POST /api/v1/identity/links and
// /api/v1/identity/unlinks request body.
type IdentityLinkRequest struct {
	ParticipantA int64 `json:"participant_a"`
	ParticipantB int64 `json:"participant_b"`
}

// IdentityLinkResponse reports the identity revision after the mutation
// committed and whether the bounded identity cache refresh caught up before
// the response returned. The mutation is durable regardless: cache_state
// "stale" only means the Parquet identity datasets are still catching up in
// the background or failed to refresh.
type IdentityLinkResponse struct {
	IdentityRevision int64  `json:"identity_revision"`
	CacheState       string `json:"cache_state" enum:"ready,stale"`
}

func registerIdentityLinkRoutes(api huma.API) {
	registerAPIV1RawHumaJSONRouteWithErrors[IdentityLinkResponse](api, "refreshIdentityCache", http.MethodPost,
		"/identity/cache-refresh", "Refresh identity datasets", withServer((*Server).handleRefreshIdentityCache), http.StatusServiceUnavailable)
	link := rawAPIV1Operation("linkIdentityParticipants", http.MethodPost,
		"/identity/links", "Assert two participants are the same person")
	link.RequestBody = apiwire.JSONRequestBodyFor[IdentityLinkRequest](api)
	link.Responses = apiwire.JSONResponsesFor[IdentityLinkResponse](api)
	link.Responses[apiwire.HTTPStatusKey(http.StatusConflict)] = directory.PersonMergeConflictResponseFor(api)
	apiwire.RegisterRawRoute(api, link, withServer((*Server).handleLinkIdentity))
	registerAPIV1RawHumaJSONRouteWithRequest[IdentityLinkRequest, IdentityLinkResponse](
		api, "unlinkIdentityParticipants", http.MethodPost, "/identity/unlinks",
		"Remove a link edge between two participants", withServer((*Server).handleUnlinkIdentity),
	)
}

func (s *Server) handleRefreshIdentityCache(w http.ResponseWriter, r *http.Request) {
	releaseOperationGate(r.Context())

	refresher, ok := s.store.(IdentityCacheRefresher)
	if !ok {
		apiwire.WriteHTTPError(w, cliStoreUnavailableError())
		return
	}
	revision, err := s.identityRefresh.waitForResult(r.Context(), s, refresher)
	if errors.Is(err, ErrIdentityCacheBuildRequired) {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "identity_cache_build_required", "Run msgvault build-cache to refresh related views.")
		return
	}
	if errors.Is(err, ErrIdentityCacheUnsupported) {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "identity_cache_unsupported", "People and relationship analytics are unavailable with PostgreSQL.")
		return
	}
	if apiwire.WriteIfContextError(w, err) {
		return
	}
	if err != nil {
		s.logger.Error("identity cache refresh failed", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "Couldn't refresh related views.")
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, IdentityLinkResponse{IdentityRevision: revision, CacheState: identityCacheStateReady})
}

func (s *Server) handleLinkIdentity(w http.ResponseWriter, r *http.Request) {
	s.handleIdentityLinkMutation(w, r, IdentityLinkStore.LinkParticipants)
}

func (s *Server) handleUnlinkIdentity(w http.ResponseWriter, r *http.Request) {
	s.handleIdentityLinkMutation(w, r, IdentityLinkStore.UnlinkParticipants)
}

// handleIdentityLinkMutation is shared by the link and unlink handlers:
// decode and validate the pair, run the requested mutation, then release the
// operation gate and wait up to a bounded budget for the background identity
// cache refresh to report its outcome. The mutation commits before the refresh
// starts, so a slow or failing refresh never rolls back or fails the request.
//
// Store errors are mapped by kind, not lumped into one status: ErrAlreadyLinked
// is a 409 (the edge is redundant, not invalid); ErrParticipantNotFound and
// ErrInvalidParticipantID are 400s (the request named a bad participant);
// anything else (lock contention, I/O failure, context cancellation) is an
// internal failure and must not leak driver text to the client as a 400.
func (s *Server) handleIdentityLinkMutation(
	w http.ResponseWriter,
	r *http.Request,
	mutate func(IdentityLinkStore, int64, int64) (int64, error),
) {
	linker, ok := s.store.(IdentityLinkStore)
	if !ok {
		apiwire.WriteHTTPError(w, cliStoreUnavailableError())
		return
	}

	var req IdentityLinkRequest
	if !decodeIdentityLinkRequest(w, r, &req) {
		return
	}
	if req.ParticipantA <= 0 || req.ParticipantB <= 0 || req.ParticipantA == req.ParticipantB {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_participant_id",
			"participant_a and participant_b must be distinct positive participant IDs")
		return
	}

	revision, err := mutate(linker, req.ParticipantA, req.ParticipantB)
	switch {
	case errors.Is(err, store.ErrPersonBindingConflict):
		if s.directoryHandler().WritePersonMergeRequired(w, r, err) {
			return
		}
		apiwire.WriteError(w, http.StatusConflict, "person_binding_conflict",
			"The identity clusters belong to different person profiles")
		return
	case errors.Is(err, store.ErrAlreadyLinked):
		apiwire.WriteError(w, http.StatusConflict, "already_linked",
			"these participants are already connected through other links")
		return
	case errors.Is(err, store.ErrParticipantNotFound), errors.Is(err, store.ErrInvalidParticipantID):
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_participant_id", err.Error())
		return
	case err != nil:
		s.logger.Error("identity link mutation failed", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "internal_error", "failed to update participant links")
		return
	}

	apiwire.WriteJSON(w, http.StatusOK, IdentityLinkResponse{
		IdentityRevision: revision,
		CacheState:       s.refreshIdentityCacheState(r.Context()),
	})
}

// decodeIdentityLinkRequest decodes the request body, rejecting unknown
// fields so a typo in participant_a/participant_b is not silently ignored,
// and trailing data so only one JSON value can drive the mutation.
func decodeIdentityLinkRequest(w http.ResponseWriter, r *http.Request, req *IdentityLinkRequest) bool {
	dec := jsontext.NewDecoder(r.Body, json.RejectUnknownMembers(true))

	if err := json.UnmarshalDecode(dec, req); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request",
			fmt.Sprintf("invalid JSON request body: %v", err))
		return false
	}
	return apiwire.RequireSingleJSONValue(w, dec, "invalid_request")
}

// refreshIdentityCacheState releases the request's operation gate after a
// committed mutation, triggers the coalesced background identity-dataset
// refresh, and waits up to a bounded budget for a run covering this mutation
// to complete. A missing refresher capability, refresh error, or deferred
// background refresh degrades to "stale" rather than blocking or failing the
// caller's request: the mutation that triggered the refresh already committed.
func (s *Server) refreshIdentityCacheState(ctx context.Context) string {
	releaseOperationGate(ctx)

	refresher, ok := s.store.(IdentityCacheRefresher)
	if !ok {
		return identityCacheStateStale
	}
	wait := s.identityCacheRefreshWait
	if wait <= 0 {
		wait = identityCacheRefreshWait
	}
	return s.identityRefresh.refresh(ctx, s, refresher, wait)
}

func (s *Server) startImportTask(fn func()) bool {
	s.importMu.Lock()
	defer s.importMu.Unlock()
	if s.importsClosed {
		return false
	}
	s.importWG.Go(fn)
	return true
}
