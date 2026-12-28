package api

import (
	"net/http"
	"strings"

	"go.kenn.io/msgvault/internal/api/apiwire"
)

const (
	changeFeedRequestsPerSecond = 2
	changeFeedRequestBurst      = 4
)

// changeFeedGuard protects the one GET endpoint whose storage path briefly
// takes SQLite's writer lock. It runs inside requestSecurityMiddleware, so the
// request already carries the effective origin and authentication mode.
func (s *Server) changeFeedGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.requestAuthentication(r).Mode == AuthModeLoopback &&
			s.crossOriginAmbientReadRequest(r) {
			apiwire.WriteError(w, http.StatusForbidden, "cross_origin_loopback",
				"Keyless loopback change-feed requests must be same-origin; "+
					"configure an API key for cross-origin access")
			return
		}

		// This limiter has no trusted-loopback exemption. Even an authenticated
		// local caller can otherwise acquire the database lock in a tight loop.
		// Key on the authenticated credential when present so distinct callers
		// behind one IP or proxy do not starve each other, and cap server-wide
		// concurrency so many callers cannot pile onto the SQLite writer lock.
		if !s.changesRateLimiter.Allow(s.routeRateLimitKey(r)) {
			writeRateLimitExceeded(w)
			return
		}
		releaseSlot, ok := s.acquireRouteSlot(w, r, s.changesSlots, "", "")
		if !ok {
			return
		}
		defer releaseSlot()
		next(w, r)
	}
}

func (s *Server) crossOriginAmbientReadRequest(r *http.Request) bool {
	security, ok := securityFromRequest(r)
	if !ok && len(r.Header.Values("Origin")) > 0 {
		return true
	}
	return crossOriginRead(r, security.scheme, security.host)
}

// crossOriginRead reports whether a browser says that a page of another origin
// makes this request to scheme and host. Other clients send neither header.
func crossOriginRead(r *http.Request, scheme, host string) bool {
	if !ambientOriginAllowed(r, scheme, host) {
		return true
	}

	values := r.Header.Values("Sec-Fetch-Site")
	if len(values) == 0 {
		return false
	}
	if len(values) != 1 {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(values[0])) {
	case "same-origin", "none":
		return false
	default:
		return true
	}
}

func (s *Server) guardedMessageChanges(w http.ResponseWriter, r *http.Request) {
	s.changeFeedGuard(s.handleMessageChanges)(w, r)
}
