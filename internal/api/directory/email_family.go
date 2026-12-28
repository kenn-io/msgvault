package directory

import (
	"context"
	"errors"
	"net/http"
	"strconv"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/store"
)

// EmailFamilyStore is the archive-only read behind the related-copies route.
type EmailFamilyStore interface {
	EmailFamilyContext(ctx context.Context, messageID int64) (*store.EmailFamily, error)
}

var _ EmailFamilyStore = (*store.Store)(nil)

func (resolve Routes) RegisterEmailFamilyRoutes(api huma.API) {
	op := apiwire.NewOperation("getEmailFamily", http.MethodGet, "/messages/{id}/family", "Read the other archived copies, replies and forwards of an email")
	op.Parameters = []*huma.Param{apiwire.PathIntegerParam("Live archived email message ID")}
	op.Responses = apiwire.JSONResponsesFor[store.EmailFamily](api)
	apiwire.AddErrorResponses(api, op.Responses, http.StatusBadRequest, http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, op, resolve.bind((*Handler).handleGetEmailFamily))
}

func (s *Handler) handleGetEmailFamily(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id < 1 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_message_id", "Message ID must be a positive integer")
		return
	}
	backend, ok := s.Store.(EmailFamilyStore)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "email_family_unavailable", "Email family lookup is unavailable")
		return
	}
	family, err := backend.EmailFamilyContext(r.Context(), id)
	if errors.Is(err, store.ErrMessageNotFound) {
		apiwire.WriteError(w, http.StatusNotFound, "not_found", "Message not found")
		return
	}
	if err != nil {
		s.Logger.Error("email family lookup failed", "error", err)
		apiwire.WriteError(w, http.StatusServiceUnavailable, "email_family_unavailable", "Email family lookup is unavailable")
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, family)
}
