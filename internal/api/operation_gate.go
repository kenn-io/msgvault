package api

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"
)

const cliRunGateInspectionMaxBytes = 1 << 20

// operationGateWaitLimit bounds how long a gated request queues server-side
// before it is turned away with an operation_in_progress error naming the
// current holder. Clients retry, so short gate holds stay invisible while
// long ones surface who is blocking instead of hanging silently. Variable
// only so tests can shorten it.
var operationGateWaitLimit = 10 * time.Second

var errCLIRunGateInspectionBodyTooLarge = errors.New("cli run request body is too large to inspect before routing")

var errMutationGateBusy = errors.New("archive is busy or shutting down")

// OperationGate serializes daemon-owned mutating work.
type OperationGate interface {
	BeginWork() (func(), bool)
	BeginWorkContext(ctx context.Context) (func(), bool)
}

// LabeledOperationGate is implemented by gates that can report what is
// currently holding them, so waiters can be told what they are waiting for
// and background holders can be told a request is waiting.
type LabeledOperationGate interface {
	OperationGate
	BeginLabeledWorkContext(ctx context.Context, label string) (func(), bool)
	BeginRequestWorkContext(ctx context.Context, label string) (func(), bool)
	Holder() (label string, since time.Time, held bool)
	HasRequestWaiters() bool
	Draining() bool
}

type SerialOperationGate struct {
	initOnce sync.Once
	sem      chan struct{}
	mu       sync.Mutex
	drainCh  chan struct{}
	draining bool
	active   int

	holderLabel    string
	holderSince    time.Time
	requestWaiters int
	requestsDone   chan struct{}
}

func NewSerialOperationGate() *SerialOperationGate {
	return &SerialOperationGate{}
}

func (g *SerialOperationGate) BeginWork() (func(), bool) {
	return g.BeginWorkContext(context.Background())
}

func (g *SerialOperationGate) BeginWorkContext(ctx context.Context) (func(), bool) {
	return g.BeginLabeledWorkContext(ctx, "")
}

// BeginRequestWorkContext is BeginLabeledWorkContext for API-request work.
// While queued, the request counts toward HasRequestWaiters so background
// holders (scheduled syncs, embed passes) know to yield.
func (g *SerialOperationGate) BeginRequestWorkContext(ctx context.Context, label string) (func(), bool) {
	if g != nil {
		g.mu.Lock()
		if g.requestWaiters == 0 {
			g.requestsDone = make(chan struct{})
		}
		g.requestWaiters++
		g.mu.Unlock()
		defer func() {
			g.mu.Lock()
			g.requestWaiters--
			if g.requestWaiters == 0 {
				close(g.requestsDone)
			}
			g.mu.Unlock()
		}()
	}
	return g.beginLabeledWorkContext(ctx, label, true)
}

// HasRequestWaiters reports whether an API request is queued on the gate.
func (g *SerialOperationGate) HasRequestWaiters() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.requestWaiters > 0
}

func (g *SerialOperationGate) BeginLabeledWorkContext(ctx context.Context, label string) (func(), bool) {
	return g.beginLabeledWorkContext(ctx, label, false)
}

// beginLabeledWorkContext keeps background work queued while API requests are
// waiting. The background operation runs after the request queue drains; it is
// never reported as cancelled only because a request arrived first. Requests
// always take priority, so background work can remain queued until the request
// queue drains, its context is cancelled, or the gate starts draining.
func (g *SerialOperationGate) beginLabeledWorkContext(ctx context.Context, label string, requestWork bool) (func(), bool) {
	if g == nil {
		return func() {}, true
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if ctx.Err() != nil {
		return func() {}, false
	}
	sem, drainCh := g.state()
	for {
		if !requestWork {
			g.mu.Lock()
			requestsDone := g.requestsDone
			waiting := g.requestWaiters > 0
			draining := g.draining
			g.mu.Unlock()
			if draining {
				return func() {}, false
			}
			if waiting {
				select {
				case <-requestsDone:
					continue
				case <-ctx.Done():
					return func() {}, false
				case <-drainCh:
					return func() {}, false
				}
			}
		}

		select {
		case sem <- struct{}{}:
			if ctx.Err() != nil {
				<-sem
				return func() {}, false
			}
		case <-ctx.Done():
			return func() {}, false
		case <-drainCh:
			return func() {}, false
		}

		g.mu.Lock()
		if g.draining {
			g.mu.Unlock()
			<-sem
			return func() {}, false
		}
		if !requestWork && g.requestWaiters > 0 {
			g.mu.Unlock()
			<-sem
			continue
		}
		g.active++
		g.holderLabel = label
		g.holderSince = time.Now()
		g.mu.Unlock()
		break
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			g.mu.Lock()
			if g.active > 0 {
				g.active--
			}
			g.holderLabel = ""
			g.holderSince = time.Time{}
			g.mu.Unlock()
			<-sem
		})
	}, true
}

// Holder reports what currently holds the gate, if anything.
func (g *SerialOperationGate) Holder() (string, time.Time, bool) {
	if g == nil {
		return "", time.Time{}, false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.active == 0 {
		return "", time.Time{}, false
	}
	return g.holderLabel, g.holderSince, true
}

// Draining reports whether the gate is rejecting new work for shutdown.
func (g *SerialOperationGate) Draining() bool {
	if g == nil {
		return false
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.draining
}

// Drain rejects queued and future work, then waits for active work to finish.
func (g *SerialOperationGate) Drain(ctx context.Context) error {
	if g == nil {
		return nil
	}
	g.StartDrain()
	return g.Wait(ctx)
}

// StartDrain rejects queued and future work. Active work continues until its
// release function runs.
func (g *SerialOperationGate) StartDrain() {
	g.startDrain()
}

// Wait blocks until active work has released the gate.
func (g *SerialOperationGate) Wait(ctx context.Context) error {
	if g == nil {
		return nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	ticker := time.NewTicker(10 * time.Millisecond)
	defer ticker.Stop()
	for {
		g.mu.Lock()
		active := g.active
		g.mu.Unlock()
		if active == 0 {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (g *SerialOperationGate) startDrain() {
	_, drainCh := g.state()
	g.mu.Lock()
	if !g.draining {
		g.draining = true
		close(drainCh)
	}
	g.mu.Unlock()
}

func (g *SerialOperationGate) state() (chan struct{}, chan struct{}) {
	g.initOnce.Do(func() {
		g.sem = make(chan struct{}, 1)
		g.drainCh = make(chan struct{})
	})
	return g.sem, g.drainCh
}

type operationGateReleaseKey struct{}

func withOperationGateRelease(ctx context.Context, release func()) context.Context {
	return context.WithValue(ctx, operationGateReleaseKey{}, release)
}

// releaseOperationGate releases the middleware-acquired operation gate early,
// after all archive mutations for the request have committed. Later deferred
// cleanup in operationGateMiddleware is a no-op because the stored release
// callback is wrapped in sync.Once.
func releaseOperationGate(ctx context.Context) {
	if ctx == nil {
		return
	}
	if release, ok := ctx.Value(operationGateReleaseKey{}).(func()); ok && release != nil {
		release()
	}
}

// operationGateMiddleware serializes mutating requests behind the operation
// gate. authorized guards gate state from unauthenticated callers: requests
// that fail it pass straight through — without registering as request
// waiters, triggering scheduler yields, or observing operation state — and
// are rejected by the API auth layer below. A nil authorized gates every
// request. The cached request security identifies delegated callers so their
// busy responses omit the holder label.
func operationGateMiddleware(gate OperationGate, authorized func(*http.Request) bool) func(http.Handler) http.Handler {
	return operationGateMiddlewareWithUpgradeFailed(gate, authorized, nil)
}

func operationGateMiddlewareWithUpgradeFailed(gate OperationGate, authorized func(*http.Request) bool, upgradeFailed func() bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		if gate == nil {
			return next
		}
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if authorized != nil && !authorized(r) {
				next.ServeHTTP(w, r)
				return
			}
			security, _ := securityFromRequest(r)
			auth := security.auth
			shouldGate, label, err := operationGateRequest(r, auth)
			if err != nil {
				if errors.Is(err, errCLIRunGateInspectionBodyTooLarge) {
					writeError(w, http.StatusRequestEntityTooLarge, "request_too_large",
						"request body is too large to inspect before routing")
					return
				}
				writeError(w, http.StatusBadRequest, "invalid_request", "request body could not be read")
				return
			}
			if !shouldGate {
				next.ServeHTTP(w, r)
				return
			}
			done, ok := beginGateWorkBounded(r.Context(), gate, label)
			if !ok {
				writeOperationGateBusyWithUpgradeFailed(w, r, gate, upgradeFailed)
				return
			}
			var releaseOnce sync.Once
			release := func() { releaseOnce.Do(done) }
			defer release()
			next.ServeHTTP(w, r.WithContext(withOperationGateRelease(r.Context(), release)))
		})
	}
}

// beginGateWorkBounded queues on the gate for at most operationGateWaitLimit,
// so short holds are absorbed invisibly and long ones fail fast to the busy
// response instead of hanging the client with no feedback.
func beginGateWorkBounded(ctx context.Context, gate OperationGate, label string) (func(), bool) {
	waitCtx, cancel := context.WithTimeout(ctx, operationGateWaitLimit)
	defer cancel()
	if lg, ok := gate.(LabeledOperationGate); ok {
		return lg.BeginRequestWorkContext(waitCtx, label)
	}
	return gate.BeginWorkContext(waitCtx)
}

func (s *Server) beginMutation(label string) func(context.Context) (func(), error) {
	return func(ctx context.Context) (func(), error) {
		if s.operationGate == nil {
			return func() {}, nil
		}
		done, ok := beginGateWorkBounded(ctx, s.operationGate, label)
		if !ok {
			return nil, errMutationGateBusy
		}
		return done, nil
	}
}

func writeOperationGateBusy(w http.ResponseWriter, r *http.Request, gate OperationGate) {
	writeOperationGateBusyWithUpgradeFailed(w, r, gate, nil)
}

func writeOperationGateBusyWithUpgradeFailed(w http.ResponseWriter, r *http.Request, gate OperationGate, upgradeFailed func() bool) {
	lg, ok := gate.(LabeledOperationGate)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "server_busy", "server is busy or shutting down")
		return
	}
	if lg.Draining() {
		writeError(w, http.StatusServiceUnavailable, "server_busy", "server is shutting down")
		return
	}
	message := "another operation is running"
	security, _ := securityFromRequest(r)
	if security.auth.Mode != AuthModeDelegated && security.auth.Mode != AuthModeRemoteClient {
		if label, since, held := lg.Holder(); held && label != "" {
			if label == "archive upgrade" && upgradeFailed != nil && upgradeFailed() {
				message = "archive upgrade failed and is retrying every minute; writes stay paused until it succeeds. Check the daemon log."
			} else {
				message = fmt.Sprintf("%s has been running for %s",
					label, time.Since(since).Round(time.Second))
			}
		}
	}
	writeError(w, http.StatusServiceUnavailable, "operation_in_progress", message)
}

// operationGateExemptPaths bypass the generic mutation gate. Most only read;
// Session and agent-token endpoints mutate process-local authentication state.
// Google OAuth endpoints manage pending authorization under their own mutex and
// write token files without changing the archive. They remain available during
// archive work. Verify is NOT exempt: its subprocess opens the store read-write
// and runs schema init/migrations.
//
// Backup freeze begin, meeting import, and historical import jobs coordinate
// the gate in their handlers. Local search acquires it in its controller after
// installing shared files.
// Meeting import first reads and validates its bounded request body so a slow
// authenticated upload cannot hold the gate. Backup freeze end bypasses the
// gate so it can release the freeze held by begin. Routing these through the
// generic middleware would deadlock their coordination.
//
// DELETE /api/v1/agent-tokens/{id} uses a dynamic path; its exemption is
// handled by the strings.HasPrefix check in operationGateRequest below.
var operationGateExemptPaths = map[string]bool{
	"/api/v1/daemon/restart": true,
	// MCP envelopes delegate gate acquisition to their nested API requests.
	"/mcp":        true,
	"/mcp/writes": true,
	// Calendar control acquires the gate after parsing, authorization, and preview.
	"/api/v1/calendar/control": true,
	// Scoring coordinates the gate around local mutations, never provider I/O.
	"/api/v1/identity/scoring/run":     true,
	"/api/v1/identity/scoring/consent": true,
	"/api/v1/identity/scoring/revoke":  true,
	"/api/v1/carddav/google/authorize": true,
	"/api/v1/carddav/google/callback":  true,
	queryEndpointPath:                  true,
	archiveQueryEndpointPath:           true,
	sessionPath:                        true,
	agentTokensPath:                    true,
	sessionLoginPath:                   true,
	importJobsEndpointPath:             true,
	localEmbeddingsEndpointPath:        true,
	meetingImportEndpointPath:          true,
	messageImportEndpointPath:          true,
	muesliImportEndpointPath:           true,
	hexImportEndpointPath:              true,
	muesliRecordingEndpointPath:        true,
	hexRecordingEndpointPath:           true,
	"/api/v1/cli/add-calendar/plan":    true,
	"/api/v1/cli/delete-staged/plan":   true,
	"/api/v1/cli/embeddings/plan":      true,
	"/api/v1/cli/deduplicate/plan":     true,
	backupFreezeBeginPath:              true,
	backupFreezeEndPath:                true,
	// Telemetry changes no archive state; gating it would make opening the app yield a running sync.
	telemetryEventsPath: true,
}

// readOnlyPostRoutePatterns lists the analytical POST routes whose handlers
// only read committed archive state (plus process-local in-memory state such
// as explore candidate snapshots and preflight operation tokens). They use
// POST solely because their requests are structured predicate bodies, so
// queueing them on the operation gate would serialize pure reads behind long
// archive mutations. Reads never needed the gate: every GET, including
// analytical detail routes such as participant inbox rollups, already
// bypasses it and relies on the committed-cache revision/snapshot machinery
// for consistency instead.
//
// The classification stays deny-by-default: a POST route not listed here
// still gates. TestReadOnlyPostRoutePatternsMatchExplorationRoutes keeps this
// table in sync with the routes registered through registerExploreRoute and
// registerSearchCoverageRoute (the OpenAPI "Exploration" tag), so a new
// analytical route forces a conscious classification decision here.
//
// The remote-image proxy and CardDAV account test are non-Exploration
// entries. Both perform SSRF-validated outbound reads without changing
// archive or persistent configuration state, so they must stay available
// while a long archive operation holds the gate. Meeting actions, context,
// and metrics are also non-Exploration read routes. Kata evidence preparation
// only reads message bodies and Docbank renditions. Message tag reads and
// previews bypass the gate here; their handler takes it for actual writes.
const cardDAVAccountTestPath = "/api/v1/carddav/account/test"

var readOnlyPostRoutePatterns = []string{
	"/api/v1/saved-views/{id}/run",
	remoteImagePath,
	cardDAVAccountTestPath,
	kataEvidencePreparePath,
	"/api/v1/messages/{id}/tags",
	"/api/v1/messages/{id}/archive",
	"/api/v1/explore",
	"/api/v1/explore/groups",
	"/api/v1/explore/preflight",
	"/api/v1/explore/match-counts",
	"/api/v1/explore/files",
	"/api/v1/files/search",
	"/api/v1/files/suggest",
	"/api/v1/people/{id}/files/suggest",
	// Visual attachment search reads the committed vector index and calls
	// the embedding provider; it mutates nothing, and gating it would hold
	// pure reads (and the mutation gate) hostage to provider latency.
	"/api/v1/search/attachments/visual",
	"/api/v1/files/groups",
	"/api/v1/participants/completions",
	"/api/v1/participants/search",
	"/api/v1/participants/{id}/summary",
	"/api/v1/participants/{id}/timeline",
	"/api/v1/participants/{id}/files/search",
	"/api/v1/people/{id}/files/search",
	"/api/v1/domains/search",
	"/api/v1/domains/{domain}/summary",
	"/api/v1/domains/{domain}/timeline",
	"/api/v1/domains/{domain}/files/search",
	"/api/v1/relationships",
	"/api/v1/relationships/{id}/calendar",
	"/api/v1/relationships/{id}/timeline",
	// Meeting actions, context, and metrics read archived meeting rows in a read snapshot.
	"/api/v1/meetings/actions",
	"/api/v1/meetings/context",
	"/api/v1/meetings/metrics",
	"/api/v1/search/coverage",
	// Account matching retry only queues work; its coordinator takes the gate.
	"/api/v1/sources/{source_id}/account-attribution/repair",
}

var (
	readOnlyPostRouteOnce sync.Once
	readOnlyPostRouteMux  *http.ServeMux
)

// readOnlyPostRouteRequest reports whether r targets a POST route that bypasses
// the middleware gate. Matching goes through a net/http ServeMux built
// from readOnlyPostRoutePatterns so the path-parameter routes ({id},
// {domain}) match with the same semantics as the API router itself.
func readOnlyPostRouteRequest(r *http.Request) bool {
	readOnlyPostRouteOnce.Do(func() {
		readOnlyPostRouteMux = http.NewServeMux()
		for _, pattern := range readOnlyPostRoutePatterns {
			readOnlyPostRouteMux.Handle("POST "+pattern, http.NotFoundHandler())
		}
	})
	_, pattern := readOnlyPostRouteMux.Handler(r)
	return pattern != ""
}

// syncTriggerRoutePattern is the route handleTriggerSync serves.
const syncTriggerRoutePattern = "/api/v1/sync/{account}"

var (
	syncTriggerRouteOnce sync.Once
	syncTriggerRouteMux  *http.ServeMux
)

// genericSyncTriggerRequest reports whether r triggers a generic
// (non-account) scheduled job, such as the Apple WhatsApp or iMessage import.
// handleTriggerSync only reserves or queues such a job in the scheduler and
// returns; the run itself takes the gate later, in the scheduler. The request
// therefore must not wait on the gate: while a long import holds it, a
// gated trigger would be turned away with operation_in_progress before it
// could coalesce into a follow-up run or return its disposition. It must not
// count as a request waiter either, or the running job would yield to it.
//
// Account-sync triggers stay gated: they answer 409 on a running sync and
// their gate behaviour is unchanged.
//
// The account is matched through a ServeMux built from the route pattern so
// an escaped identifier (a calendar source is "<email>/<calendar>") resolves
// exactly as the API router resolves it.
func genericSyncTriggerRequest(r *http.Request) bool {
	if r.Method != http.MethodPost {
		return false
	}
	syncTriggerRouteOnce.Do(func() {
		syncTriggerRouteMux = http.NewServeMux()
		syncTriggerRouteMux.HandleFunc("POST "+syncTriggerRoutePattern, func(http.ResponseWriter, *http.Request) {})
	})
	// ServeMux.Handler does not expose path values, so serve a shallow copy
	// and read them from it; r itself is left for the real router.
	probe := r.WithContext(r.Context())
	syncTriggerRouteMux.ServeHTTP(discardResponseWriter{}, probe)
	account := probe.PathValue("account")
	if account == "" {
		return false
	}
	return classifySourceScheduling(r.URL.Query().Get("source_type"), account).kind == sourceScheduleGeneric
}

type discardResponseWriter struct{}

func (discardResponseWriter) Header() http.Header         { return http.Header{} }
func (discardResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (discardResponseWriter) WriteHeader(int)             {}

func operationGateRequest(r *http.Request, auth requestAuthentication) (bool, string, error) {
	if r.URL.Path == DaemonShutdownPath {
		return false, "", nil
	}
	switch r.Method {
	case http.MethodGet, http.MethodHead, http.MethodOptions:
		return false, "", nil
	}
	if operationGateExemptPaths[r.URL.Path] || strings.HasPrefix(r.URL.Path, agentTokensPath+"/") || strings.HasPrefix(r.URL.Path, "/api/v1/carddav/microsoft/authorize") {
		return false, "", nil
	}
	if readOnlyPostRouteRequest(r) {
		return false, "", nil
	}
	if genericSyncTriggerRequest(r) {
		return false, "", nil
	}
	// Provider handlers take the gate only for their local mutations. Device
	// authorization and synthetic network checks must not block archive work.
	if r.Method == http.MethodPost && (r.URL.Path == "/api/v1/mail-sign-in" || r.URL.Path == "/api/v1/settings/people-inference/codex/login" ||
		(strings.HasPrefix(r.URL.Path, "/api/v1/settings/people-inference/providers/") && strings.HasSuffix(r.URL.Path, "/check"))) {
		return false, "", nil
	}
	if r.URL.Path == "/api/v1/cli/repair-message" {
		label, skip, err := cliRepairMessageGateDecision(r)
		if err != nil {
			return false, "", err
		}
		if skip {
			return false, "", nil
		}
		return true, label, nil
	}
	if r.URL.Path == cliRunEndpointPath {
		label, skip, err := cliRunGateDecision(r, auth)
		if err != nil {
			return false, "", err
		}
		if skip {
			return false, "", nil
		}
		return true, label, nil
	}
	return true, operationGateLabelFromPath(r.URL.Path), nil
}

// cliRepairMessageGateDecision bypasses the mutation gate only for a request
// body that the handler will accept as read-only audit mode. The body is
// restored before returning so the Huma handler sees the exact same bytes.
// Malformed and invalid bodies stay gated and are rejected by the handler.
func cliRepairMessageGateDecision(r *http.Request) (label string, skip bool, err error) {
	if r == nil || r.Body == nil {
		return "msgvault repair-message", false, nil
	}
	body, err := io.ReadAll(io.LimitReader(r.Body, cliRunGateInspectionMaxBytes+1))
	if err != nil {
		return "", false, err
	}
	r.Body = io.NopCloser(bytes.NewReader(body))
	if len(body) > cliRunGateInspectionMaxBytes {
		return "", false, errCLIRunGateInspectionBodyTooLarge
	}

	var req CLIRepairMessageRequest
	if json.Unmarshal(body, &req) == nil &&
		req.Audit && strings.TrimSpace(req.Reference) == "" && req.SourceID >= 0 {
		return "", true, nil
	}
	return "msgvault repair-message", false, nil
}

// cliRunReadOnlyCommands are proxied CLI commands that only read. Keys are
// the leading command-path words of CLIRunRequest args (flags follow them).
var cliRunReadOnlyCommands = map[string]bool{
	"diagnose-gmail-inventory": true,
	"export-messages":          true,
	"export-discord":           true,
	"list-folders":             true,
	"list-telegram-chats":      true,
	"policy list":              true,
	"draft-get":                true,
	"draft-send-as":            true,
	"logs":                     true,
	"list-deletions":           true,
	"show-deletion":            true,
	"embeddings list":          true,
	"embeddings status":        true,
	"doctor fts":               true,
	// Tier previews only read.
	"person tiers preview": true,
	"person tiers explain": true,
}

// cliRunSelfGatedCommands are proxied CLI commands that acquire the
// operation gate themselves instead of relying on the middleware: "backup
// create" brackets its own work with the backup freeze begin/end endpoints
// (see handleBackupFreezeBegin), so the middleware must skip it exactly like
// a read-only command or the two acquisitions would deadlock each other.
// Embeddings optimize coordinates its own gate leases between copy batches.
var cliRunSelfGatedCommands = map[string]bool{
	"backup create": true,
}

// IsCLIRunEmbeddingsOptimize identifies the optimize command path using the
// same flag handling as gate inspection. The daemon must handle every matched
// invocation locally, including invalid arguments, rather than launching an
// ungated generic CLI subprocess.
func IsCLIRunEmbeddingsOptimize(args []string) bool {
	return len(args) > 0 && cliRunCommandWords(args) == "embeddings optimize"
}

// IsCLIRunEmbeddingsBuild identifies commands coordinated by the daemon.
func IsCLIRunEmbeddingsBuild(args []string) bool {
	if len(args) == 0 {
		return false
	}
	switch cliRunCommandWords(args) {
	case "embeddings build", "embeddings resume", "build-embeddings":
		return true
	default:
		return false
	}
}

// cliRunEndpointPath runs a CLI command in a child process of the daemon.
const cliRunEndpointPath = "/api/v1/cli/run"

// peekCLIRunArgs returns the command a CLI run request asks for and restores
// the body, so the handler reads the same bytes. The arguments are nil when
// the body is not a request the handler can decode.
func peekCLIRunArgs(r *http.Request) ([]string, error) {
	if r == nil || r.Body == nil {
		return nil, nil
	}
	original := r.Body
	body, err := io.ReadAll(io.LimitReader(original, cliRunGateInspectionMaxBytes+1))
	if err != nil {
		return nil, err
	}
	// What was read, then what was not: a body over the limit stays whole
	// for a caller that goes on to serve it.
	r.Body = struct {
		io.Reader
		io.Closer
	}{io.MultiReader(bytes.NewReader(body), original), original}
	if len(body) > cliRunGateInspectionMaxBytes {
		return nil, errCLIRunGateInspectionBodyTooLarge
	}
	var req struct {
		Args []string `json:"args"`
	}
	// A body that does not decode has no arguments, even when some decoded
	// before the error. The handler reports the decode error to the client.
	if json.Unmarshal(body, &req) != nil {
		req.Args = nil
	}
	return req.Args, nil
}

// cliRunReadOnlyRequest reports whether a CLI run request asks for a command
// that only reads.
func cliRunReadOnlyRequest(r *http.Request) bool {
	args, err := peekCLIRunArgs(r)
	return err == nil && len(args) > 0 && cliRunReadOnlyCommands[cliRunCommandWords(args)]
}

func cliRunGateDecision(r *http.Request, auth requestAuthentication) (label string, skip bool, err error) {
	args, err := peekCLIRunArgs(r)
	if err != nil {
		return "", false, err
	}

	// An unparseable body stays gated with a generic label; the handler
	// produces the real decode error for the client.
	if len(args) > 0 {
		// Delegated callers are admitted by the same command and permission
		// predicate as the handler, so rejected work never takes a gate slot.
		if auth.Mode == AuthModeDelegated && !delegatedCLIRunAdmitted(args, auth.Grant) {
			return "", true, nil
		}
		command := cliRunCommandWords(args)
		if cliRunReadOnlyCommands[command] || cliRunSelfGatedCommands[command] || IsCLIRunEmbeddingsOptimize(args) || IsCLIRunEmbeddingsBuild(args) {
			return "", true, nil
		}
		if command != "" {
			return "msgvault " + command, false, nil
		}
	}
	if auth.Mode == AuthModeDelegated {
		// Unparseable or empty-args body: the handler rejects it; do not gate.
		return "", true, nil
	}
	return "msgvault CLI command", false, nil
}

// cliRunCommandGroups are proxied parent commands whose second arg is a
// subcommand name rather than a positional value.
var cliRunCommandGroups = map[string]bool{
	"policy":     true,
	"embeddings": true,
	"backup":     true,
	"doctor":     true,
}

// cliRunCommandWords extracts the command path while consuming supported flags and their values.
func cliRunCommandWords(args []string) string {
	first := args[0]
	if strings.HasPrefix(first, "-") {
		return ""
	}
	if first == cliRunPersonCommand && len(args) > 2 && args[1] == "tiers" {
		return first + " tiers " + args[2]
	}
	if !cliRunCommandGroups[first] {
		return first
	}
	for i := 1; i < len(args); i++ {
		arg := args[i]
		if !strings.HasPrefix(arg, "-") {
			return first + " " + arg
		}
		name, _, hasValue := strings.Cut(arg, "=")
		switch name {
		case "--json", "--watch", "--verbose", "-v", "--local", "--no-log-file", "--log-sql", "--help", "-h":
		case "--source", "--interval", "--config", "--home", "--log-file", "--log-level", "--log-sql-slow-ms":
			if !hasValue {
				i++
			}
		default:
			// Cobra accepts repeated boolean shorthand, such as -vv.
			if strings.HasPrefix(name, "-v") && strings.Trim(name[1:], "v") == "" {
				continue
			}
			// Unknown flags stay gated because their next argument may be a value.
			return first
		}
	}
	return first
}

func operationGateLabelFromPath(urlPath string) string {
	name := strings.TrimPrefix(urlPath, "/api/v1/")
	name = strings.TrimPrefix(name, "cli/")
	if name == "" {
		return "an API request"
	}
	return "msgvault " + name
}

// beginBackgroundOperationGateWork acquires the gate for daemon-owned
// background work: unlike beginLabeledOperationGateWork it does not count as
// a request waiter, so gate holders that yield to requests (scheduled syncs,
// embed passes) are not interrupted by it.
func (s *Server) beginBackgroundOperationGateWork(ctx context.Context, label string) (func(), bool) {
	if s.operationGate == nil {
		return func() {}, true
	}
	if lg, ok := s.operationGate.(LabeledOperationGate); ok {
		return lg.BeginLabeledWorkContext(ctx, label)
	}
	return s.operationGate.BeginWorkContext(ctx)
}

func (s *Server) beginLabeledOperationGateWork(ctx context.Context, label string) (func(), bool) {
	if s.operationGate == nil {
		return func() {}, true
	}
	if lg, ok := s.operationGate.(LabeledOperationGate); ok {
		// Request work, not plain labeled work: this runs on behalf of an
		// API request, so a scheduled job holding the gate must see it as a
		// waiter and yield.
		return lg.BeginRequestWorkContext(ctx, label)
	}
	return s.operationGate.BeginWorkContext(ctx)
}
