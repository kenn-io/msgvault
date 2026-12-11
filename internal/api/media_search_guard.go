package api

import "net/http"

const (
	mediaSearchRequestsPerSecond = 1
	mediaSearchRequestBurst      = 2
)

func (s *Server) mediaSearchGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.requestAuthentication(r).Mode == AuthModeLoopback &&
			s.crossOriginAmbientReadRequest(r) {
			writeError(w, http.StatusForbidden, "cross_origin_loopback",
				"Keyless loopback media search requests must be same-origin; "+
					"configure an API key for cross-origin access")
			return
		}
		if !s.mediaSearchRateLimiter.Allow(clientIP(r)) {
			writeRateLimitExceeded(w)
			return
		}
		next(w, r)
	}
}
