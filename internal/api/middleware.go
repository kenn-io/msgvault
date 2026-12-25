package api

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonauth"
	"golang.org/x/sync/semaphore"
	"golang.org/x/time/rate"
)

// CORSConfig holds CORS configuration.
type CORSConfig struct {
	AllowedOrigins   []string
	AllowedMethods   []string
	AllowedHeaders   []string
	AllowCredentials bool
	MaxAge           int // Preflight cache duration in seconds
}

// DefaultCORSConfig returns a permissive CORS configuration for local development.
func DefaultCORSConfig() CORSConfig {
	return CORSConfig{
		AllowedOrigins:   []string{"*"},
		AllowedMethods:   defaultCORSAllowedMethods(),
		AllowedHeaders:   defaultCORSAllowedHeaders(),
		AllowCredentials: false,
		MaxAge:           86400, // 24 hours
	}
}

func defaultCORSAllowedMethods() []string {
	return []string{
		http.MethodGet,
		http.MethodPost,
		http.MethodPut,
		http.MethodPatch,
		http.MethodDelete,
		http.MethodOptions,
	}
}

// defaultCORSAllowedHeaders lists the request headers cross-origin clients
// send: If-Match carries concurrency tokens, Idempotency-Key carries person
// merge and split retry keys, and X-Request-Id carries task creation retry keys.
func defaultCORSAllowedHeaders() []string {
	return []string{
		"Accept", "Authorization", "Content-Type", ifMatchHeaderName,
		idempotencyKeyHeaderName, "X-API-Key", "X-Request-Id", csrfHeaderName,
	}
}

// corsExposedHeaders is the Access-Control-Expose-Headers value. ETag carries
// the primary resource concurrency token; X-New-Person-ETag carries the second
// token created by a person split; the upgrade header marks saved results; the
// analytics refresh header marks results that a cache change may replace; the
// engine header names the engine that served them.
const (
	corsExposedHeaders         = etagHeaderName + ", " + newPersonETagOpenAPIHeaderName + ", " + archiveUpgradeHeaderName + ", " + analyticsRefreshHeaderName + ", " + analyticsEngineHeaderName
	archiveUpgradeHeaderName   = "X-Msgvault-Archive-Upgrade"
	analyticsRefreshHeaderName = "X-Msgvault-Analytics-Refresh"
	analyticsEngineHeaderName  = "X-Msgvault-Analytics-Engine"
	etagHeaderName             = "ETag"
	ifMatchHeaderName          = "If-Match"
	headerParamLocation        = "header"
	pathKey                    = "path"
	nameKey                    = "name"

	// formatInt64 is the OpenAPI schema format for 64-bit identifiers.
	formatInt64 = "int64"
)

// CORSMiddleware returns a middleware that handles CORS headers.
//
// Origins listed exactly in cfg.AllowedOrigins are reflected and may carry
// Access-Control-Allow-Credentials when cfg.AllowCredentials is set. A "*"
// entry only ever emits the literal wildcard and never credentials: reflecting
// arbitrary origins alongside Allow-Credentials would let any page — including
// same-site pages on other ports of the same host — read cookie-authenticated
// responses. Cross-origin clients matched by the wildcard must authenticate
// explicitly (API key), not with ambient cookies.
func CORSMiddleware(cfg CORSConfig) func(http.Handler) http.Handler {
	allowAnyOrigin := slices.Contains(cfg.AllowedOrigins, "*")
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if len(cfg.AllowedOrigins) > 0 {
				// The Allow-Origin value depends on the request Origin.
				w.Header().Add("Vary", "Origin")
			}
			origin := r.Header.Get("Origin")
			exact := origin != "" && origin != "*" && slices.Contains(cfg.AllowedOrigins, origin)

			switch {
			case exact:
				w.Header().Set("Access-Control-Allow-Origin", origin)
				if cfg.AllowCredentials {
					w.Header().Set("Access-Control-Allow-Credentials", "true")
				}
			case allowAnyOrigin && origin != "":
				w.Header().Set("Access-Control-Allow-Origin", "*")
			default:
				next.ServeHTTP(w, r)
				return
			}

			// Handle preflight
			if r.Method == http.MethodOptions {
				w.Header().Set("Access-Control-Allow-Methods", strings.Join(cfg.AllowedMethods, ", "))
				w.Header().Set("Access-Control-Allow-Headers", strings.Join(cfg.AllowedHeaders, ", "))
				if cfg.MaxAge > 0 {
					w.Header().Set("Access-Control-Max-Age", strconv.Itoa(cfg.MaxAge))
				}
				w.WriteHeader(http.StatusNoContent)
				return
			}

			w.Header().Set("Access-Control-Expose-Headers", corsExposedHeaders)
			next.ServeHTTP(w, r)
		})
	}
}

// apiCacheControlMiddleware applies a default Cache-Control: no-store to every
// /api/ response so shared caches (reverse proxies, CDN edges) never store an
// authenticated payload — file downloads, attachment bytes, message bodies,
// JSON listings — under its predictable URL and replay it to a requester that
// never reached the authentication middleware. The header is set before the
// handler runs, so handlers that deliberately permit caching (e.g. inline MIME
// images send "private, max-age=…, immutable") override the default. Non-API
// routes (SPA shell, static assets) keep the web handler's own caching policy.
func apiCacheControlMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasPrefix(r.URL.Path, "/api/") || isNativeMCPPath(r.URL.Path) {
			w.Header().Set("Cache-Control", "no-store")
		}
		next.ServeHTTP(w, r)
	})
}

// rateLimiterEntry tracks a limiter and when it was last used for TTL eviction.
type rateLimiterEntry struct {
	limiter  *rate.Limiter
	lastSeen time.Time
}

// RateLimiter provides per-IP rate limiting with TTL-based eviction.
type RateLimiter struct {
	mu        sync.Mutex
	limiters  map[string]*rateLimiterEntry
	rate      rate.Limit
	burst     int
	ttl       time.Duration
	stop      chan struct{} // closed by Close() to stop evictLoop
	closeOnce sync.Once
}

// NewRateLimiter creates a new rate limiter.
// rps is requests per second, burst is the maximum burst size.
func NewRateLimiter(rps float64, burst int) *RateLimiter {
	rl := &RateLimiter{
		limiters: make(map[string]*rateLimiterEntry),
		rate:     rate.Limit(rps),
		burst:    burst,
		ttl:      10 * time.Minute,
		stop:     make(chan struct{}),
	}
	go rl.evictLoop()
	return rl
}

// Close stops the background eviction goroutine. Safe to call multiple
// times concurrently.
func (rl *RateLimiter) Close() {
	rl.closeOnce.Do(func() { close(rl.stop) })
}

// evictLoop periodically removes stale limiter entries.
func (rl *RateLimiter) evictLoop() {
	ticker := time.NewTicker(rl.ttl)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			rl.mu.Lock()
			cutoff := time.Now().Add(-rl.ttl)
			for key, entry := range rl.limiters {
				if entry.lastSeen.Before(cutoff) {
					delete(rl.limiters, key)
				}
			}
			rl.mu.Unlock()
		case <-rl.stop:
			return
		}
	}
}

// Allow checks if a request from the given key should be allowed.
func (rl *RateLimiter) Allow(key string) bool {
	rl.mu.Lock()
	entry, exists := rl.limiters[key]
	if !exists {
		entry = &rateLimiterEntry{limiter: rate.NewLimiter(rl.rate, rl.burst)}
		rl.limiters[key] = entry
	}
	entry.lastSeen = time.Now()
	rl.mu.Unlock()
	return entry.limiter.Allow()
}

// exhausted reports whether Allow would refuse key now, without counting it.
func (rl *RateLimiter) exhausted(key string) bool {
	rl.mu.Lock()
	defer rl.mu.Unlock()
	entry, exists := rl.limiters[key]
	return exists && entry.limiter.Tokens() < 1
}

// clientIP extracts the host IP from RemoteAddr, stripping the port.
func clientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// isLoopbackRequest reports whether the request originates from a loopback
// address. It uses r.RemoteAddr (via clientIP), never forwarded-for headers,
// so it cannot be spoofed by a remote client. Shared by the rate-limiter
// exemption and the pprof gate.
func isLoopbackRequest(r *http.Request) bool {
	parsed := net.ParseIP(clientIP(r))
	return parsed != nil && parsed.IsLoopback()
}

type requestAuthentication struct {
	Mode                  AuthMode
	SessionID             string
	Session               browserSession
	trustedForCLIDuration bool
	Grant                 *agentgrant.Grant
	RemoteClient          *config.RemoteClientConfig
}

type preclassifiedAuthContextKey struct{}

func withPreclassifiedAuth(ctx context.Context, auth requestAuthentication) context.Context {
	return context.WithValue(ctx, preclassifiedAuthContextKey{}, auth)
}

func preclassifiedAuthFromRequest(r *http.Request) (requestAuthentication, bool) {
	auth, ok := r.Context().Value(preclassifiedAuthContextKey{}).(requestAuthentication)
	return auth, ok
}

func (s *Server) requestAuthentication(r *http.Request) requestAuthentication {
	if security, ok := securityFromRequest(r); ok {
		return security.auth
	}
	if auth, ok := preclassifiedAuthFromRequest(r); ok {
		return auth
	}
	return s.classifyAPIRequestDirect(r)
}

// credentialRateLimitKey returns a stable per-credential bucket key for an
// authenticated request. Unauthenticated requests, failed credentials, and
// keyless mode return ("", false) so callers fall back to the client IP.
func credentialRateLimitKey(auth requestAuthentication) (string, bool) {
	switch auth.Mode {
	case AuthModeAPIKey:
		return "owner", true
	case AuthModeRemoteClient:
		if auth.RemoteClient != nil && auth.RemoteClient.ClientID != "" {
			return "remote:" + auth.RemoteClient.ClientID, true
		}
		return "", false
	case AuthModeDelegated:
		if auth.Grant != nil && auth.Grant.ID != "" {
			return "grant:" + auth.Grant.ID, true
		}
		return "", false
	case AuthModeSession:
		if auth.SessionID != "" {
			sum := sha256.Sum256([]byte(auth.SessionID))
			return "session:" + hex.EncodeToString(sum[:16]), true
		}
		return "", false
	case AuthModeCaller:
		return "caller", true
	default:
		return "", false
	}
}

// routeRateLimitKey keys per-route limiters on the authenticated credential
// when one is present, falling back to the client IP for unauthenticated or
// keyless requests.
func (s *Server) routeRateLimitKey(r *http.Request) string {
	if key, ok := credentialRateLimitKey(s.requestAuthentication(r)); ok {
		return key
	}
	return "ip:" + clientIP(r)
}

func (s *Server) classifyAPIRequestDirect(r *http.Request) requestAuthentication {
	// Agent token takes priority: if the header is present, the request must
	// authenticate as a delegated caller; we never fall through to other modes.
	if agentVal, agentPresent := agentTokenHeaderValue(r); agentPresent {
		if s.agentGrants == nil || agentVal == "" || ownerCredentialPresented(r) {
			return requestAuthentication{Mode: AuthModeRequired}
		}
		if grant, ok := s.agentGrants.Lookup(agentVal); ok {
			return requestAuthentication{Mode: AuthModeDelegated, Grant: &grant}
		}
		return requestAuthentication{Mode: AuthModeRequired}
	}

	// Preserve the existing keyless mode: secure startup confines the daemon to
	// loopback unless the operator explicitly opts into unauthenticated remote
	// access, and every request remains authorized when no key is configured.
	if s.cfg.Server.AuthenticationKey() == "" {
		return requestAuthentication{
			Mode:                  AuthModeLoopback,
			trustedForCLIDuration: isLoopbackRequest(r),
		}
	}

	authHeader := r.Header.Get("Authorization")
	if authHeader == "" {
		authHeader = r.Header.Get("X-Api-Key")
	}
	if len(authHeader) > 7 && authHeader[:7] == "Bearer " {
		authHeader = authHeader[7:]
	}
	if credential, ok := apiprotocol.BearerAuthorization(r); ok {
		authHeader = credential
	}
	if constantTimeAPIKeyEqual(authHeader, s.cfg.Server.AuthenticationKey()) {
		return requestAuthentication{
			Mode:                  AuthModeAPIKey,
			trustedForCLIDuration: true,
		}
	}
	for i := range s.cfg.Server.RemoteClients {
		if client := &s.cfg.Server.RemoteClients[i]; client.APIKey != "" && constantTimeAPIKeyEqual(authHeader, client.APIKey) {
			return requestAuthentication{
				Mode:                  AuthModeRemoteClient,
				RemoteClient:          client,
				trustedForCLIDuration: true,
			}
		}
	}

	if cookie, err := r.Cookie(sessionCookieName); err == nil && s.sessions != nil {
		if session, ok := s.sessions.lookup(cookie.Value); ok {
			return requestAuthentication{
				Mode:      AuthModeSession,
				SessionID: cookie.Value,
				Session:   session,
			}
		}
	}
	return requestAuthentication{Mode: AuthModeRequired}
}

// agentTokenHeaderValue returns the value of the agent token header and whether
// it was present. Returns ("", true) if the header was present but empty or
// duplicated (a failed claim); returns ("", false) if absent.
func agentTokenHeaderValue(r *http.Request) (string, bool) {
	vals := r.Header[http.CanonicalHeaderKey(apiprotocol.AgentTokenHeader)]
	if len(vals) == 0 {
		return "", false
	}
	if len(vals) != 1 || vals[0] == "" {
		return "", true
	}
	return vals[0], true
}

// ownerCredentialPresented returns true if the request carries any credential
// that could identify the owner: API key, Authorization header, session cookie,
// or daemon runtime token.
func ownerCredentialPresented(r *http.Request) bool {
	if v := r.Header.Get("X-Api-Key"); v != "" {
		return true
	}
	if v := r.Header.Get("Authorization"); v != "" {
		return true
	}
	if _, err := r.Cookie(sessionCookieName); err == nil {
		return true
	}
	if v := r.Header.Get(apiprotocol.DaemonRuntimeTokenHeader); v != "" {
		return true
	}
	return false
}

func (s *Server) apiRequestAuthorized(r *http.Request) bool {
	switch s.requestAuthentication(r).Mode {
	case AuthModeLoopback, AuthModeAPIKey, AuthModeSession, AuthModeCaller:
		return true
	default:
		return false
	}
}

// requestGateEligible reports whether the request should participate in the
// operation gate. Owner, session, and loopback requests register as waiters or
// holders on any gated route. Delegated callers reach this predicate on
// /api/v1/cli/run and /api/v1/calendar/control. CLI requests use
// cliRunGateDecision; calendar control acquires the gate only for actual writes. Other
// delegated reads use a SQL snapshot during scoped route admission.
// Remote clients reach the gate only for collection writes they are granted.
// Unauthenticated requests (AuthModeRequired) pass straight through so they
// reach the API auth layer without touching gate state.
func (s *Server) requestGateEligible(r *http.Request) bool {
	auth := s.requestAuthentication(r)
	if auth.Mode == AuthModeDelegated {
		return r.URL.Path == "/api/v1/cli/run" || r.URL.Path == "/api/v1/calendar/control"
	}
	if auth.Mode == AuthModeRemoteClient {
		return auth.RemoteClient.CollectionsWrite && strings.HasPrefix(r.URL.Path, "/api/v1/cli/collections")
	}
	return auth.Mode != AuthModeRequired
}

// RateLimitMiddleware returns a middleware that rate limits requests by IP.
// The exempt predicate lets trusted requests bypass the limiter: the local
// TUI/CLI legitimately bursts far past the remote budget (daemon discovery
// alone fires a dozen parallel pings, and TUI drill-downs issue many aggregate
// queries at once), and the limiter exists to protect non-local exposure.
//
// A bare loopback address is NOT trusted on its own: behind a same-host
// reverse proxy, SSH tunnel, or TLS terminator forwarding to loopback, remote
// traffic arrives as 127.0.0.1 and could brute-force the API key unthrottled.
// The predicate (see Server.loopbackRateLimitExempt) therefore also requires
// that the request be authenticated or that no API key be configured, except
// for credential-free discovery GETs to ping and daemon identity. The
// loopback check inside it uses r.RemoteAddr, never forwarded-for headers, so
// it cannot be spoofed remotely.
func RateLimitMiddleware(
	limiter *RateLimiter,
	exempt func(*http.Request) bool,
) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if exempt != nil && exempt(r) {
				next.ServeHTTP(w, r)
				return
			}

			ip := clientIP(r)
			if !limiter.Allow(ip) {
				writeRateLimitExceeded(w)
				return
			}

			next.ServeHTTP(w, r)
		})
	}
}

const (
	changeFeedConcurrency     = 2
	mediaSearchConcurrency    = 2
	visualCoverageConcurrency = 1
	defaultRouteSlotWait      = 5 * time.Second
)

// minUnguessableKeyLength is the key length from which guessing is hopeless at
// any rate.
const minUnguessableKeyLength = 20

// couldBeGuessedKey reports whether a correct key can be the result of guessing.
// Such a request must meet the same limit as the wrong guesses from its address.
// If it always got through, the limit would not slow down an attacker, who can
// ignore the refusals. Long keys are left out, because the limit would only let
// others block their owner. Local clients prove that they can
// read the daemon's runtime token.
func (s *Server) couldBeGuessedKey(r *http.Request, auth requestAuthentication) bool {
	var key string
	switch {
	case auth.Mode == AuthModeAPIKey:
		key = s.cfg.Server.AuthenticationKey()
	case auth.Mode == AuthModeRemoteClient && auth.RemoteClient != nil:
		key = auth.RemoteClient.APIKey
	default:
		return false
	}
	if len(key) >= minUnguessableKeyLength {
		return false
	}
	return !daemonauth.VerifyClientProof(s.shutdownToken, r.Header.Get(apiprotocol.LocalClientProofHeader))
}

// generalRateLimitMiddleware classifies request authentication once, enforces
// the strict per-IP bucket on unauthenticated, failed-auth, non-loopback
// keyless, and session-login traffic, and enforces a separate per-credential
// bucket (when enabled) on authenticated callers.
func (s *Server) generalRateLimitMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		auth := s.classifyAPIRequestDirect(r)
		r = r.WithContext(withPreclassifiedAuth(r.Context(), auth))

		if r.Method == http.MethodPost && r.URL.Path == sessionLoginPath {
			if !s.rateLimiter.Allow(clientIP(r)) {
				writeRateLimitExceeded(w)
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		if s.couldBeGuessedKey(r, auth) && s.rateLimiter.exhausted(clientIP(r)) {
			writeRateLimitExceeded(w)
			return
		}

		if s.loopbackRateLimitExemptWithAuth(r, auth) {
			next.ServeHTTP(w, r)
			return
		}

		if credKey, ok := credentialRateLimitKey(auth); ok {
			if s.authRateLimiter != nil && !s.authRateLimiter.Allow(credKey) {
				writeRateLimitExceeded(w)
				return
			}
			next.ServeHTTP(w, r)
			return
		}

		if !s.rateLimiter.Allow(clientIP(r)) {
			writeRateLimitExceeded(w)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) acquireRouteSlot(
	w http.ResponseWriter, r *http.Request, sem *semaphore.Weighted, busyCode, busyMsg string,
) (func(), bool) {
	if sem == nil {
		return func() {}, true
	}
	waitLimit := s.routeSlotWait
	if waitLimit <= 0 {
		waitLimit = defaultRouteSlotWait
	}
	waitCtx, cancel := context.WithTimeout(r.Context(), waitLimit)
	defer cancel()
	if err := sem.Acquire(waitCtx, 1); err != nil {
		if r.Context().Err() != nil {
			if !s.writeIfContextError(w, r.Context().Err()) {
				writeError(w, http.StatusServiceUnavailable, "query_canceled", "the request was canceled before it completed")
			}
			return nil, false
		}
		if busyCode != "" {
			w.Header().Set("Retry-After", "1")
			writeError(w, http.StatusTooManyRequests, busyCode, busyMsg)
		} else {
			writeRateLimitExceeded(w)
		}
		return nil, false
	}
	return func() { sem.Release(1) }, true
}

func writeRateLimitExceeded(w http.ResponseWriter) {
	w.Header().Set("Content-Type", applicationJSONMediaType)
	w.Header().Set("Retry-After", "1")
	w.WriteHeader(http.StatusTooManyRequests)
	_, _ = w.Write([]byte(`{"error":"rate_limit_exceeded","message":"Too many requests. Please slow down."}`))
}
