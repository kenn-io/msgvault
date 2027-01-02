package api

import (
	"context"
	"database/sql"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"

	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/api/queryapi"
	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/sourcescope"
)

func agentReadDenied(permission agentgrant.Permission) *apiwire.HTTPError {
	return apiwire.NewHTTPError(http.StatusForbidden, "permission_denied", "Agent grant requires "+string(permission)+" on the requested sources")
}

// agentTokenUseMiddleware refuses a request whose token ended while it waited
// behind another operation, and marks the token as in use until the request is
// done. An account merge waits for that, so that the request sees the accounts
// that its token was issued for.
func (s *Server) agentTokenUseMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if grant := s.requestAuthentication(r).Grant; grant != nil && s.agentGrants != nil {
			done, ok := s.agentGrants.Use(grant.ID)
			if !ok {
				apiwire.WriteHTTPError(w, apiwire.NewHTTPError(http.StatusUnauthorized, "unauthorized", "The agent token is no longer valid"))
				return
			}
			defer done()
		}
		next.ServeHTTP(w, r)
	})
}

// refuseCalendarEvent answers a request for a calendar event that the grant does
// not let the agent read as an event, and reports whether it did.
func (s *Server) refuseCalendarEvent(w http.ResponseWriter, r *http.Request, messageType string) bool {
	grant := s.requestAuthentication(r).Grant
	if messageType != gcal.MessageTypeCalendarEvent || grant == nil || grant.HasPermission(agentgrant.PermissionCalendarEventRead) {
		return false
	}
	apiwire.WriteHTTPError(w, agentReadDenied(agentgrant.PermissionCalendarEventRead))
	return true
}

func (s *Server) agentObjectSourceAllowed(r *http.Request, sourceID int64) bool {
	if ids := sourcescope.IDs(r.Context()); ids != nil && !slices.Contains(ids, sourceID) {
		return false
	}
	return s.requestAuthentication(r).Grant == nil || slices.Contains(agentReadSourceIDs(r), sourceID)
}

// hostScopedCLIReads are the CLI reads a host may serve under a source scope.
// They take the agent-read path with no grant: the host's scope is the set of
// granted sources, and every query is limited to it inside msgvault.
var hostScopedCLIReads = map[string]agentgrant.Permission{
	"getCLIStats": agentgrant.PermissionStatsRead, "searchCLI": agentgrant.PermissionSearchRead,
	"getCLIMessage": agentgrant.PermissionMessageRead, "getCLIMessageThread": agentgrant.PermissionMessageRead,
	"exportCLIMessages": agentgrant.PermissionMessageRead,
}

// agentReadScoped reports whether authorizeAgentRead limited r to sources,
// under an agent grant or a host's source scope.
func agentReadScoped(r *http.Request) bool {
	_, ok := r.Context().Value(agentReadScopeKey{}).(agentReadScope)
	return ok
}

// agentReadScopeLabel names the population a scoped CLI read covers.
func (s *Server) agentReadScopeLabel(r *http.Request) string {
	if s.requestAuthentication(r).Grant != nil {
		return "agent grant"
	}
	return "authorized sources"
}

func agentReadPermission(operation string, grant *agentgrant.Grant) (agentgrant.Permission, *apiwire.HTTPError) {
	permission := operationPolicies[operation].AgentReadPermission
	if permission == "" {
		// Other delegated operations use their own handler checks.
		return "", nil
	}
	if operation == "listCLIAccounts" || operation == "listCLICollections" {
		permission = agentDiscoveryPermission(grant)
		if permission == "" {
			return "", apiwire.NewHTTPError(http.StatusForbidden, "permission_denied", "Agent grant requires search.read, message.read, attachment.read, or stats.read on the requested sources")
		}
		return permission, nil
	}
	if grant == nil || permission == "" || !grant.HasPermission(permission) {
		return "", agentReadDenied(permission)
	}
	return permission, nil
}

// readSnapshotConcurrency stays below the SQLite pool size (4) because each agent
// or caller-scoped read holds one connection for its snapshot; sync writes and
// owner reads keep the rest.
const readSnapshotConcurrency = 2

type agentReadSnapshotStore interface {
	BeginReadSnapshotContext(ctx context.Context) (context.Context, func(), error)
	DB() *sql.DB
	IsPostgreSQL() bool
}

// beginAgentRead binds req to one read snapshot and authorizes its source scope.
// The returned release frees the snapshot and its concurrency slot.
func (s *Server) beginAgentRead(req *http.Request, operation string, grant *agentgrant.Grant, permission agentgrant.Permission) (func(), *apiwire.HTTPError) {
	snapshotStore, ok := s.store.(agentReadSnapshotStore)
	if !ok {
		return nil, apiwire.NewHTTPError(http.StatusServiceUnavailable, "source_scope_unavailable", "Source authorization is unavailable")
	}
	select {
	case s.readSnapshotSlots <- struct{}{}:
	case <-req.Context().Done():
		return nil, apiwire.NewHTTPError(http.StatusServiceUnavailable, "agent_read_busy", "Agent reads are at capacity; retry later")
	}
	indexGeneration := s.ftsRebuildGen.Load()
	indexComplete := s.ftsIndexComplete.Load()
	ftsSearchReady := captureFTSSearchReady(snapshotStore)
	begin := snapshotStore.BeginReadSnapshotContext
	if operation == "listChangedMessages" {
		feedStore, ok := s.store.(interface {
			BeginChangedMessagesReadSnapshotContext(ctx context.Context) (context.Context, func(), error)
		})
		if !ok {
			<-s.readSnapshotSlots
			return nil, apiwire.NewHTTPError(http.StatusServiceUnavailable, "source_scope_unavailable", "Source authorization is unavailable")
		}
		begin = feedStore.BeginChangedMessagesReadSnapshotContext
	}
	readContext, releaseSnapshot, err := begin(req.Context())
	if err != nil {
		<-s.readSnapshotSlots
		if operation == "listChangedMessages" {
			if apiErr := apiwire.ContextError(err); apiErr != nil {
				return nil, apiErr
			}
			s.logger.Error("changed messages query failed", "error", err)
			return nil, apiwire.NewHTTPError(http.StatusInternalServerError, "internal_error", "Message change query failed")
		}
		return nil, apiwire.NewHTTPError(http.StatusServiceUnavailable, "source_scope_unavailable", "Source authorization is unavailable")
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			releaseSnapshot()
			<-s.readSnapshotSlots
		})
	}
	if boundary, ok := req.Context().Value(readResponseKey{}).(*readResponseWriter); ok {
		boundary.release = release
	}
	if s.queryEngineForContext(readContext) != nil {
		engine := newScopedSQLEngine(snapshotStore, ftsSearchReady)
		readContext = context.WithValue(readContext, analyticsEngineContextKey{}, &analyticsEngineState{engine: engine, mode: AnalyticsModeSQL})
	}
	if grant != nil && !grant.HasPermission(agentgrant.PermissionVerificationRead) {
		readContext = sourcescope.WithoutCodes(readContext)
	}
	if grant != nil && !grant.HasPermission(agentgrant.PermissionCalendarEventRead) &&
		operation != "getMessage" && operation != "getCLIMessage" &&
		operation != "getCLIMessageThread" && operation != "getCLIMessageOriginal" {
		readContext = sourcescope.WithoutCalendarEvents(readContext)
	}
	*req = *req.WithContext(readContext)
	if apiErr := s.authorizeAgentRead(req, operation, grant, permission, indexGeneration, indexComplete); apiErr != nil {
		release()
		return nil, apiErr
	}
	return release, nil
}

type agentReadScopeKey struct{}
type agentReadScope struct {
	ids        []int64
	scope      cliScope
	indexState string
}

func (s agentReadScope) sourceCount() int {
	count := 0
	for _, id := range s.ids {
		if id > 0 {
			count++
		}
	}
	return count
}

func hasIncomingSenders(incoming map[int64][]string) bool {
	for _, keys := range incoming {
		if len(keys) > 0 {
			return true
		}
	}
	return false
}

func installAgentReadScope(r *http.Request, allowed []int64, incoming map[int64][]string, scope agentReadScope) {
	ctx := sourcescope.WithSourceIDs(r.Context(), allowed)
	if hasIncomingSenders(incoming) {
		ctx = sourcescope.WithIncomingSenders(ctx, incoming)
	}
	*r = *r.WithContext(context.WithValue(ctx, agentReadScopeKey{}, scope))
}

func resolveAgentReadScope(r *http.Request, st CLIStore, bySourceID bool) (cliScope, error) {
	q := r.URL.Query()
	if bySourceID {
		return resolveCLIReadScope(r, st, q.Get("account"), q.Get("collection"))
	}
	return resolveCLIStatsScope(r.Context(), st, q.Get("account"), q.Get("collection"))
}

func (s *Server) authorizeAgentRead(r *http.Request, operation string, grant *agentgrant.Grant, permission agentgrant.Permission, indexGeneration uint64, indexComplete bool) *apiwire.HTTPError {
	resolver, ok := s.store.(operationSourceLister)
	if !ok {
		return apiwire.NewHTTPError(503, "source_scope_unavailable", "Source authorization is unavailable")
	}
	sources, err := resolver.ListSourcesContext(r.Context(), "")
	if err != nil {
		return apiwire.NewHTTPError(503, "source_scope_unavailable", "Source authorization is unavailable")
	}
	allowed := make([]int64, 0)
	incoming := make(map[int64][]string)
	account := r.URL.Query().Get("account")
	accountGranted := false
	for _, src := range sources {
		if grant == nil {
			allowed = append(allowed, src.ID)
			accountGranted = accountGranted || src.Identifier == account
			continue
		}
		ref := agentgrant.SourceRef{Type: src.SourceType, Identifier: src.Identifier}
		if selected, ok := grant.MatchingSource(ref); ok {
			allowed = append(allowed, src.ID)
			incoming[src.ID] = selected.IncomingSenderKeys
			accountGranted = accountGranted || src.Identifier == account
		}
	}
	switch operation {
	case "getMeetingRecord", "suggestMeetingLinks", "listChangedMessages", "getTimeline":
		if grant != nil {
			for _, source := range grant.Sources {
				if len(source.IncomingSenderKeys) > 0 {
					return agentReadDenied(permission)
				}
			}
		}
		installAgentReadScope(r, allowed, nil, agentReadScope{ids: allowed})
		return nil
	case "getCLIMessageThread":
		if account != "" && !accountGranted {
			return agentReadDenied(permission)
		}
		installAgentReadScope(r, allowed, incoming, agentReadScope{ids: allowed})
		return nil
	case "listCLICollections":
		ctx := r.Context()
		if hasIncomingSenders(incoming) {
			ctx = sourcescope.WithIncomingSenders(ctx, incoming)
		}
		*r = *r.WithContext(context.WithValue(ctx, agentReadScopeKey{}, agentReadScope{ids: allowed}))
		return nil
	case "getMessage", "getCLIMessage", "getAttachment", "getAttachmentContent", "getCLIAttachment", "listCLIAccounts":
		installAgentReadScope(r, allowed, incoming, agentReadScope{ids: allowed})
		return nil
	}
	single, hasSingle, err := apiwire.QueryInt64(r, "source_id")
	if err != nil {
		return apiwire.NewHTTPError(400, "invalid_source", err.Error())
	}
	if !hasSingle && r.URL.Query().Has("source_id") {
		return apiwire.NewHTTPError(400, "invalid_source", "source_id must not be empty")
	}
	ids, hasMultiple, err := apiwire.QueryInt64s(r, "source_ids")
	if err != nil {
		return apiwire.NewHTTPError(400, "invalid_source", err.Error())
	}
	var requested []int64
	bySourceID := operation == "searchCLI" && hasSingle && !hasMultiple
	var resolved cliScope
	q := r.URL.Query()
	if q.Get("account") != "" || q.Get("collection") != "" || bySourceID {
		st, apiErr := s.cliStore()
		if apiErr != nil {
			return apiErr
		}
		scope, err := resolveAgentReadScope(r, bindCLIStoreContext(r.Context(), st), bySourceID)
		if err != nil {
			return agentReadDenied(permission)
		}
		resolved, requested = scope, scope.sourceIDs()
		if requested == nil {
			requested = []int64{}
		}
		// Every member must be granted, even when source_ids narrows the scope below.
		for _, id := range requested {
			if !slices.Contains(allowed, id) {
				return agentReadDenied(permission)
			}
		}
	}
	if hasMultiple || hasSingle {
		// Match appendSourceFilter: plural IDs override the validated scalar.
		if !hasMultiple {
			ids = []int64{single}
		}
		if requested != nil {
			for _, id := range ids {
				if !slices.Contains(requested, id) {
					return agentReadDenied(permission)
				}
			}
		}
		requested = ids
	}
	if requested == nil {
		requested = allowed
	}
	requested = queryapi.NormalizeSourceIDs(requested)
	for _, id := range requested {
		if !slices.Contains(allowed, id) {
			return agentReadDenied(permission)
		}
	}
	if mode := q.Get("mode"); operation == "searchMessages" && mode != "" && mode != "fts" {
		return apiwire.NewHTTPError(400, "unsupported_agent_scope", "Agent search supports fts mode only")
	}
	q.Del("account")
	q.Del("collection")
	q.Del("source_id")
	q.Del("source_ids")
	if len(requested) == 0 {
		requested = []int64{-1}
	} // an explicit empty population must never become unrestricted.
	installAgentReadScope(r, allowed, incoming, agentReadScope{ids: requested, scope: resolved})
	if operation == "deepSearch" {
		if len(requested) != 1 {
			return apiwire.NewHTTPError(400, "unsupported_agent_scope", "Deep search requires exactly one granted source")
		}
		q.Set("source_id", strconv.FormatInt(requested[0], 10))
	} else {
		ids := make([]string, len(requested))
		for i, id := range requested {
			ids[i] = strconv.FormatInt(id, 10)
		}
		q.Set("source_ids", strings.Join(ids, ","))
	}
	r.URL.RawQuery = q.Encode()
	switch operation {
	case "searchCLI", "fastSearch", "deepSearch", "searchMessages", "getAggregates", "getSubAggregates", "filterMessages", "getTotalStats":
		if q.Get("q") != "" || q.Get("search_query") != "" {
			st, apiErr := s.cliStore()
			if apiErr != nil {
				return apiErr
			}
			admitted, _ := r.Context().Value(agentReadScopeKey{}).(agentReadScope)
			admitted.indexState = s.ensureCLISearchIndexAsync(bindCLIStoreContext(r.Context(), st), false)
			if admitted.indexState == "" && (!indexComplete || indexGeneration%2 != 0 || indexGeneration != s.ftsRebuildGen.Load()) {
				admitted.indexState = cliSearchIndexStateUnverified
			}
			*r = *r.WithContext(context.WithValue(r.Context(), agentReadScopeKey{}, admitted))
		}
	}
	return nil
}

func agentReadSourceIDs(r *http.Request) []int64 {
	scope, _ := r.Context().Value(agentReadScopeKey{}).(agentReadScope)
	return scope.ids
}

func (s *Server) agentScopedStats(w http.ResponseWriter, r *http.Request, cli bool) {
	st, apiErr := s.cliStore()
	if apiErr != nil {
		apiwire.WriteHTTPError(w, apiErr)
		return
	}
	scope, _ := r.Context().Value(agentReadScopeKey{}).(agentReadScope)
	if cli && scope.scope.Account.Input != "" && len(scope.scope.sourceIDs()) == 0 {
		collection := ""
		if scope.scope.Collection != nil {
			collection = scope.scope.Collection.Name
		}
		apiwire.WriteError(w, http.StatusBadRequest, "empty_scope", cliEmptyScopeMessage(scope.scope.Account.Input, collection))
		return
	}
	stats, err := getCLIStatsForScope(r.Context(), bindCLIStoreContext(r.Context(), st), scope.ids)
	if err != nil {
		if apiwire.WriteIfContextError(w, err) {
			return
		}
		apiwire.WriteError(w, 500, "stats_failed", "Could not retrieve scoped statistics")
		return
	}
	granted := scope.sourceCount()
	stats.SourceCount = int64(granted)
	// Archive file size is global, so scoped grants do not disclose it.
	resp := statsResponseFromStore(stats)
	resp.DatabaseSize = nil
	if cli {
		label := s.agentReadScopeLabel(r)
		if scope.scope.Account.Input != "" {
			label = scope.scope.displayName()
		}
		apiwire.WriteJSON(w, 200, cliStatsResponse{Stats: resp, ScopeLabel: label, ScopeSourceCount: granted})
	} else {
		apiwire.WriteJSON(w, 200, resp)
	}
}

// agentDiscoveryPermissions lists the read permissions that admit account and
// collection discovery, in a fixed order so denials and logs are stable.
var agentDiscoveryPermissions = []agentgrant.Permission{
	agentgrant.PermissionSearchRead, agentgrant.PermissionMessageRead,
	agentgrant.PermissionAttachmentRead, agentgrant.PermissionStatsRead,
}

func agentDiscoveryPermission(grant *agentgrant.Grant) agentgrant.Permission {
	if grant != nil {
		for _, p := range agentDiscoveryPermissions {
			if grant.HasPermission(p) {
				return p
			}
		}
	}
	return ""
}

func agentIndexState(r *http.Request) string {
	scope, _ := r.Context().Value(agentReadScopeKey{}).(agentReadScope)
	return scope.indexState
}
