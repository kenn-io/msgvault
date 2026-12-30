package api

import (
	"net/http"

	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/api/mediasearch"
)

const (
	mediaSearchRequestsPerSecond = 1
	mediaSearchRequestBurst      = 2
)

func (s *Server) mediaSearchGuard(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if s.requestAuthentication(r).Mode == AuthModeLoopback &&
			s.crossOriginAmbientReadRequest(r) {
			apiwire.WriteError(w, http.StatusForbidden, "cross_origin_loopback",
				"Keyless loopback media search requests must be same-origin; "+
					"configure an API key for cross-origin access")
			return
		}
		if !s.mediaSearchRateLimiter.Allow(s.routeRateLimitKey(r)) {
			writeRateLimitExceeded(w)
			return
		}
		releaseSlot, ok := s.acquireRouteSlot(w, r, s.mediaSearchSlots, "", "")
		if !ok {
			return
		}
		defer releaseSlot()
		next(w, r)
	}
}

func (s *Server) mediaHandler() *mediasearch.Handler {
	return &mediasearch.Handler{
		Recordings:            s.messageRecordings,
		Attachments:           s.docbankAttachments,
		Engine:                s.queryEngineForContext,
		WritePersonScopeError: s.writePersonScopeError,
		Logger:                s.logger,
	}
}

func withMediaHandler(handle func(*mediasearch.Handler, http.ResponseWriter, *http.Request)) http.HandlerFunc {
	return withServer(func(s *Server, w http.ResponseWriter, r *http.Request) {
		handle(s.mediaHandler(), w, r)
	})
}

func (s *Server) guardedMediaSearch(w http.ResponseWriter, r *http.Request) {
	s.mediaSearchGuard(s.mediaHandler().Search)(w, r)
}
