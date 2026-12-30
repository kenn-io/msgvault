package api

import (
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/promo"
)

type promoNotice struct {
	Text string `json:"text"`
	URL  string `json:"url"`
}

// registerPromoRoute lets the bundled web UI claim the one-time Kenn app
// notice. It stays out of the API contract because nothing else uses it, so it
// is registered beside the other hidden routes and checks its own caller.
func registerPromoRoute(api huma.API) {
	apiwire.RegisterRawRoute(api, huma.Operation{
		OperationID: "claimPromoNotice",
		Method:      http.MethodPost,
		Path:        "/api/v1/promo/claim",
		Summary:     "Claim the one-time Kenn app notice",
		Hidden:      true,
	}, withServer((*Server).handlePromoClaim))
}

// handlePromoClaim answers only the owner's own browser on the daemon's
// computer, so shared and proxied archives never show the notice.
func (s *Server) handlePromoClaim(w http.ResponseWriter, r *http.Request) {
	mode := s.requestAuthentication(r).Mode
	owner := (mode == AuthModeLoopback || mode == AuthModeSession) &&
		isLoopbackRequest(r) && isLoopbackAuthority(r.Host, 0) &&
		r.Header.Get("Forwarded") == "" && r.Header.Get("X-Forwarded-For") == ""
	if !owner || !promo.Claim(s.cfg.Data.DataDir, s.cfg.DisablePromo) {
		w.WriteHeader(http.StatusNoContent)
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, promoNotice{Text: promo.Text, URL: promo.URL})
}
