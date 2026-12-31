package api

import (
	"net/http"

	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/promo"
)

const promoClaimPath = "/api/v1/promo/claim"

type promoNotice struct {
	Text string `json:"text"`
	URL  string `json:"url"`
}

// handlePromoClaim gives the bundled Web UI the one-time Kenn app notice. It
// answers only the owner's own browser on the daemon's computer, so shared and
// proxied archives never show the notice.
func (s *Server) handlePromoClaim(w http.ResponseWriter, r *http.Request) {
	mode := s.requestAuthentication(r).Mode
	owner := (mode == AuthModeLoopback || mode == AuthModeSession) &&
		isLoopbackRequest(r) && isLoopbackAuthority(r.Host, 0) &&
		r.Header.Get("Forwarded") == "" && r.Header.Get("X-Forwarded-For") == "" &&
		// The browser's own Origin catches a local proxy that rewrites Host.
		r.Header.Get("Origin") == "http://"+r.Host
	if !owner || !promo.Claim(s.cfg.Data.DataDir, s.cfg.DisablePromo) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, promoNotice{Text: promo.Text, URL: promo.URL})
}
