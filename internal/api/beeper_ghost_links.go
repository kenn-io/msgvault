package api

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/store"
)

type beeperGhostLinkStore interface {
	LinkBeeperGhostParticipantsContext(ctx context.Context, options store.BeeperGhostLinkOptions) (*store.BeeperGhostLinkResult, error)
}

func registerBeeperGhostLinkRoute(api huma.API) {
	op := rawAPIV1Operation("linkBeeperGhostParticipants", http.MethodPost, "/identity/beeper-links", "Preview, apply, or undo links between Beeper participants on different bridges")
	op.RequestBody = jsonRequestBodyFor[store.BeeperGhostLinkOptions](api)
	op.RequestBody.Required = true
	op.Responses = jsonResponsesFor[store.BeeperGhostLinkResult](api)
	addErrorResponses(api, op.Responses, http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusInternalServerError, http.StatusServiceUnavailable)
	registerRawHumaRoute(api, op, withServer((*Server).handleBeeperGhostLinks))
}

func (s *Server) handleBeeperGhostLinks(w http.ResponseWriter, r *http.Request) {
	// Omission means apply; an explicit null must never authorize a write.
	request := struct {
		store.BeeperGhostLinkOptions

		DryRun *bool `json:"dry_run"`
	}{DryRun: new(bool)}
	if !decodeIdentityMatchJSON(w, r, &request) {
		return
	}
	if request.DryRun == nil {
		writeError(w, http.StatusBadRequest, "invalid_request", "dry_run must be a boolean")
		return
	}
	options := request.BeeperGhostLinkOptions
	options.DryRun = *request.DryRun
	links, ok := s.store.(beeperGhostLinkStore)
	if !ok {
		writeError(w, http.StatusServiceUnavailable, "beeper_links_unavailable", "Beeper linking is unavailable")
		return
	}
	result, err := links.LinkBeeperGhostParticipantsContext(r.Context(), options)
	if errors.Is(err, store.ErrBeeperLinkOptions) {
		writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
		return
	}
	if errors.Is(err, store.ErrBeeperBatchNotFound) {
		writeError(w, http.StatusNotFound, "beeper_batch_not_found", err.Error())
		return
	}
	if err != nil {
		s.writeIdentityMatchError(w, err)
		return
	}
	if !options.DryRun && result.IdentityRevision > 0 {
		result.CacheState = s.refreshIdentityCacheState(r.Context())
	}
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, result)
}
