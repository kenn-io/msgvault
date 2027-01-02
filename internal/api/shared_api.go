package api

import (
	"context"
	"net/http"
	"strings"
	"sync"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/msgvault/internal/api/queryapi"
)

type servingServerKey struct{}

// servingServer returns the server that handles a request. Routes are shared by
// every server in the process, so a route has no server of its own.
func servingServer(ctx context.Context) *Server {
	s, ok := ctx.Value(servingServerKey{}).(*Server)
	if !ok {
		panic("api: request reached a shared route without a server")
	}
	return s
}

// withServer adapts a server method to a route handler.
func withServer(handler func(*Server, http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) { handler(servingServer(r.Context()), w, r) }
}

func withQueryHandler(handle func(*queryapi.Handler, http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return withServer(func(s *Server, w http.ResponseWriter, r *http.Request) {
		handle(&queryapi.Handler{
			Engine:              s.queryEngineForContext,
			WriteIfInitializing: s.writeIfAnalyticsInitializing,
			IndexState:          agentIndexState,
			Logger:              s.logger,
			SearchLocation:      s.searchLocation(),
		}, w, r)
	})
}

// serve marks the requests of next as belonging to s.
func (s *Server) serve(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		next.ServeHTTP(w, r.WithContext(context.WithValue(r.Context(), servingServerKey{}, s)))
	})
}

// sharedRouterKey lists what changes the API document or its middleware.
type sharedRouterKey struct {
	daemonVersion string
	library       bool
}

var sharedRouters = struct {
	sync.Mutex

	byKey map[sharedRouterKey]*http.ServeMux
}{byKey: map[sharedRouterKey]*http.ServeMux{}}

// sharedRouter returns the API routes. Registering them derives every schema
// from its Go type and builds the API document, which are the same for all
// servers, so a process does this once.
func sharedRouter(key sharedRouterKey) *http.ServeMux {
	sharedRouters.Lock()
	defer sharedRouters.Unlock()
	if router := sharedRouters.byKey[key]; router != nil {
		return router
	}
	router := http.NewServeMux()
	api := setupHumaAPI(documentMux{router, &sync.Mutex{}}, key.daemonVersion)
	if key.library {
		api.UseMiddleware(libraryMiddleware)
		registerHumaRoutes(api, huma.NewGroup(api, "/api/v1"))
	} else {
		registerHumaRoutes(api, setupAPIV1Group(api))
	}
	sharedRouters.byKey[key] = router
	return router
}

// documentMux makes Huma's API document handlers safe to share. Each fills a
// cache on its first request without a lock, so fill it once beforehand.
type documentMux struct {
	*http.ServeMux

	mu *sync.Mutex
}

func (m documentMux) HandleFunc(pattern string, handler func(http.ResponseWriter, *http.Request)) {
	if _, path, _ := strings.Cut(pattern, " "); strings.HasPrefix(path, "/openapi") {
		var filled sync.Once
		document := handler
		handler = func(w http.ResponseWriter, r *http.Request) {
			filled.Do(func() {
				m.mu.Lock()
				defer m.mu.Unlock()
				document(discardResponse{}, r)
			})
			document(w, r)
		}
	}
	m.ServeMux.HandleFunc(pattern, handler)
}

type discardResponse struct{}

func (discardResponse) Header() http.Header         { return http.Header{} }
func (discardResponse) Write(p []byte) (int, error) { return len(p), nil }
func (discardResponse) WriteHeader(int)             {}
