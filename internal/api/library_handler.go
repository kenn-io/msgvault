package api

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"github.com/danielgtaylor/huma/v2/adapters/humago"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/sourcescope"
)

// Operation identifies a registered operation. It is never taken from headers.
type Operation struct {
	ID     string
	Method string
	Path   string
}

// Handler serves the complete API with caller-supplied authorization. Unlike
// Router, it adds no daemon transport authentication, listener, or browser UI.
// A nil callback adds no authorization: the caller must supply access control
// when exposing this handler, including browser origin and CSRF policy. On
// rejection the callback writes the response.
//
// Authorized operations then pass through the configured OperationGate, so
// rejected requests never wait on or observe archive work. The handler also
// applies RequestTimeout, request IDs, panic recovery, and default no-store
// response headers as Router does. Unlike Router, the CLI client-class header
// never lifts RequestTimeout or the host server's connection deadlines: a
// request header must not override the caller's server policy.
//
// Without a caller source scope, an admitted request acts as the archive owner.
// That includes daemon shutdown through ServerOptions' shutdown callback, backup
// freezes, and agent token management, without the daemon's shutdown token or
// same-host checks.
func (s *Server) Handler(authorize func(http.ResponseWriter, *http.Request, Operation) bool) http.Handler {
	router := sharedRouter(sharedRouterKey{daemonVersion: s.daemonVersion, library: true})
	call := libraryCall{authorize: authorize, gate: s.requestGateMiddleware(nil)}
	var h http.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		boundary := &readResponseWriter{ResponseWriter: w}
		ctx := context.WithValue(r.Context(), readResponseKey{}, boundary)
		scheme := "http"
		if r.TLS != nil {
			scheme = schemeHTTPS
		}
		security := requestSecurity{
			auth: requestAuthentication{Mode: AuthModeRequired}, scheme: scheme, host: r.Host,
		}
		ctx = context.WithValue(ctx, requestSecurityContextKey{}, security)
		ctx = context.WithValue(ctx, servingServerKey{}, s)
		ctx = context.WithValue(ctx, libraryCallKey{}, call)
		router.ServeHTTP(boundary, r.WithContext(ctx))
	})
	h = s.analyticsEngineMiddleware(h)
	h = s.recoverMiddleware(h)
	h = apiCacheControlMiddleware(h)
	return requestIDMiddleware(h)
}

type libraryCallKey struct{}

// libraryCall holds what one Handler adds to the routes it shares.
type libraryCall struct {
	authorize func(http.ResponseWriter, *http.Request, Operation) bool
	gate      func(http.Handler) http.Handler
}

func libraryMiddleware(ctx huma.Context, next func(huma.Context)) {
	r, w := humago.Unwrap(ctx)
	s := servingServer(r.Context())
	call, ok := r.Context().Value(libraryCallKey{}).(libraryCall)
	if !ok {
		panic("api: library route has no Handler")
	}
	op := ctx.Operation()
	operation := Operation{ID: op.OperationID, Method: op.Method, Path: op.Path}
	if call.authorize != nil && !call.authorize(w, r, operation) {
		return
	}
	if sourcescope.Restricted(r.Context()) && !sourceScopedOperation(r, operation) {
		apiwire.WriteError(w, http.StatusForbidden, "unsupported_source_scope", "This operation does not support source authorization")
		return
	}
	// The humago context retains this request pointer. Update it after
	// admission so both raw handlers and the gate see caller authorization.
	security, _ := securityFromRequest(r)
	security.auth = requestAuthentication{Mode: AuthModeCaller}
	*r = *r.WithContext(context.WithValue(r.Context(), requestSecurityContextKey{}, security))
	// Select timeout policy after admission. Keep Huma's request pointer in
	// sync with the context and body passed through timeout and gate handling.
	s.timeoutMiddleware(call.gate(http.HandlerFunc(func(_ http.ResponseWriter, timed *http.Request) {
		*r = *timed
		// getHealth reports server status rather than archive rows, so it
		// skips the read snapshot slot just like delegated health probes.
		if sourcescope.Restricted(r.Context()) && operation.ID != "getHealth" {
			begin := s.beginCallerRead
			if permission, ok := hostScopedCLIReads[operation.ID]; ok {
				begin = func(r *http.Request) (func(), *apiwire.HTTPError) {
					return s.beginAgentRead(r, operation.ID, nil, permission)
				}
			}
			release, apiErr := begin(r)
			if apiErr != nil {
				apiwire.WriteHTTPError(w, apiErr)
				return
			}
			defer release()
		}
		s.stampAnalyticsEngine(r.Context(), w)
		next(ctx)
	}))).ServeHTTP(w, r)
}
