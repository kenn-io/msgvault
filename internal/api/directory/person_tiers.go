package directory

import (
	"context"
	"errors"
	"fmt"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/persontiers"
	"go.kenn.io/msgvault/internal/store"
)

// PersonTierStore reads the tier preview and explanations. Both only read.
type PersonTierStore interface {
	PreviewPersonTiersContext(ctx context.Context, options store.PersonTierOptions) (*store.PersonTierPreview, error)
	ExplainPersonTierContext(ctx context.Context, personID int64, options store.PersonTierOptions) (*store.PersonTierExplanation, error)
}

var _ PersonTierStore = (*store.Store)(nil)

func (resolve Routes) RegisterPersonTierRoutes(api huma.API) {
	preview := apiwire.NewOperation("previewPersonTiers", http.MethodGet,
		"/people/tiers", "List saved people in tier 1 or 2")
	preview.Responses = apiwire.JSONResponsesFor[store.PersonTierPreview](api)
	apiwire.AddErrorResponses(api, preview.Responses, http.StatusConflict, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, preview, resolve.bind((*Handler).handlePreviewPersonTiers))

	explain := apiwire.NewOperation("explainPersonTier", http.MethodGet,
		"/people/{id}/tier", "Show every count behind one person's tier")
	AddPersonIDParameter(&explain)
	explain.Responses = apiwire.JSONResponsesFor[store.PersonTierExplanation](api)
	apiwire.AddErrorResponses(api, explain.Responses, http.StatusNotFound, http.StatusConflict, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, explain, resolve.bind((*Handler).handleExplainPersonTier))
}

func (s *Handler) handlePreviewPersonTiers(w http.ResponseWriter, r *http.Request) {
	tiers, options, ok := s.personTierRequest(w)
	if !ok {
		return
	}
	preview, err := tiers.PreviewPersonTiersContext(r.Context(), options)
	if err != nil {
		s.writePersonTierError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	apiwire.WriteJSON(w, http.StatusOK, preview)
}

func (s *Handler) handleExplainPersonTier(w http.ResponseWriter, r *http.Request) {
	personID, ok := PersonProfileID(w, r)
	if !ok {
		return
	}
	tiers, options, ok := s.personTierRequest(w)
	if !ok {
		return
	}
	explanation, err := tiers.ExplainPersonTierContext(r.Context(), personID, options)
	if err != nil {
		s.writePersonTierError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	apiwire.WriteJSON(w, http.StatusOK, explanation)
}

// personTierRequest reads [people.tiers] and [activity] from the config file
// as it is now, the same settings a proxied "person tiers" command loads, so
// the HTTP and CLI answers agree after the owner edits thresholds.
func (s *Handler) personTierRequest(w http.ResponseWriter) (PersonTierStore, store.PersonTierOptions, bool) {
	tiers, ok := s.Store.(PersonTierStore)
	if !ok || s.Config == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "person_tiers_unavailable", "Person tiers are unavailable")
		return nil, store.PersonTierOptions{}, false
	}
	// A lenient load records a misspelled [people.tiers] key instead of
	// failing; refuse it rather than answer with the default it hides.
	cfg, err := s.currentPersonTierConfig()
	if err == nil {
		err = cfg.PeopleTiersError()
	}
	if err != nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "person_tiers_config_invalid", err.Error())
		return nil, store.PersonTierOptions{}, false
	}
	return tiers, store.PersonTierOptions{
		Config:            cfg.People.Tiers,
		ActivityTimezone:  cfg.Activity.Timezone,
		ActivityMaxDirect: cfg.Activity.MaxDirectCounterparts,
	}, true
}

func (s *Handler) currentPersonTierConfig() (*config.Config, error) {
	snapshot, err := config.ReadConfigFile(s.Config.ConfigFilePath())
	if err != nil {
		return nil, fmt.Errorf("read config for person tiers: %w", err)
	}
	if !snapshot.Exists {
		return s.Config, nil
	}
	loaded, err := config.LoadClientConfigFile(snapshot, s.Config.HomeDir)
	if err != nil {
		return nil, fmt.Errorf("load config for person tiers: %w", err)
	}
	return loaded, nil
}

func (s *Handler) writePersonTierError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, store.ErrPersonTierRebuilding):
		apiwire.WriteError(w, http.StatusConflict, "activity_projection_rebuilding", err.Error())
	case errors.Is(err, persontiers.ErrInvalidConfig):
		apiwire.WriteError(w, http.StatusServiceUnavailable, "person_tiers_config_invalid", err.Error())
	default:
		s.writePersonError(w, err)
	}
}
