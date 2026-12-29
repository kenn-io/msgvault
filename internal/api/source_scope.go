package api

import (
	"context"
	"database/sql"
	"net/http"
	"sync"

	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
)

type scopedSQLEngineStore interface {
	DB() *sql.DB
	IsPostgreSQL() bool
}

type ftsSearchReadinessChecker interface {
	FTSSearchReady() bool
}

func captureFTSSearchReady(st scopedSQLEngineStore) func() bool {
	checker, ok := st.(ftsSearchReadinessChecker)
	if !ok {
		return nil
	}
	ready := checker.FTSSearchReady()
	return func() bool { return ready }
}

func newScopedSQLEngine(st scopedSQLEngineStore, ftsSearchReady func() bool) query.Engine {
	if st.IsPostgreSQL() {
		return query.NewEngine(st.DB(), true)
	}
	engine := query.NewSQLiteEngine(st.DB())
	if ftsSearchReady != nil {
		engine.SetFTSSearchReady(ftsSearchReady)
	}
	return engine
}

func sourceScopedOperation(r *http.Request, operation Operation) bool {
	if operation.Method != http.MethodGet {
		return false
	}
	if _, ok := hostScopedCLIReads[operation.ID]; ok {
		return true
	}
	switch operation.ID {
	case "listMessages", "getMessage", "getConversation", "getAttachment", "listCLIAccounts", "getMeetingRecord", "suggestMeetingLinks":
		return true
	case "getHealth":
		return true // It reports the server, not archive content.
	case "searchMessages":
		mode := r.URL.Query().Get("mode")
		return mode == "" || mode == searchModeFTS || mode == searchModeVector || mode == exploreSearchModeHybrid || mode == searchModeAuto
	default:
		return false
	}
}

// beginCallerRead keeps source selection and subsequent object hydration in
// one snapshot. The host's separate authorization transaction stays host-owned.
// Caller-scoped and agent snapshots share one connection budget.
func (s *Server) beginCallerRead(r *http.Request) (func(), *apiwire.HTTPError) {
	reader, ok := s.store.(*store.Store)
	if !ok {
		return nil, apiwire.NewHTTPError(http.StatusServiceUnavailable, "source_scope_unavailable", "Source authorization is unavailable")
	}
	select {
	case s.readSnapshotSlots <- struct{}{}:
	case <-r.Context().Done():
		return nil, apiwire.NewHTTPError(http.StatusServiceUnavailable, "source_scope_busy", "Scoped reads are at capacity; retry later")
	}
	ftsSearchReady := captureFTSSearchReady(reader)
	ctx, releaseSnapshot, err := reader.BeginReadSnapshotContext(r.Context())
	if err != nil {
		<-s.readSnapshotSlots
		return nil, apiwire.NewHTTPError(http.StatusServiceUnavailable, "source_scope_unavailable", "Source authorization is unavailable")
	}
	var once sync.Once
	release := func() {
		once.Do(func() {
			releaseSnapshot()
			<-s.readSnapshotSlots
		})
	}
	if boundary, ok := r.Context().Value(readResponseKey{}).(*readResponseWriter); ok {
		boundary.release = release
	}
	if s.queryEngineForContext(ctx) != nil {
		engine := newScopedSQLEngine(reader, ftsSearchReady)
		ctx = context.WithValue(ctx, analyticsEngineContextKey{}, &analyticsEngineState{engine: engine, mode: AnalyticsModeSQL})
	}
	*r = *r.WithContext(ctx)
	return release, nil
}

func (s *Server) sourceScopedRead(r *http.Request) bool {
	return sourcescope.Restricted(r.Context()) || s.requestAuthentication(r).Grant != nil
}
