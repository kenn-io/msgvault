package enrichmentjob

import (
	"context"

	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/enrichment"
)

// States reports provider status and any setup problem preventing scheduled work.
func States(ctx context.Context, st *store.Store, cfg personenrichment.Config, lookup personenrichment.CredentialLookup, credentials personenrichment.ProviderCredentialLookup) ([]enrichment.PersonEnrichmentProviderState, string, error) {
	_, profiles, err := Prepare(ctx, st, cfg, lookup)
	var problem string
	if err != nil {
		problem = "No lookups will run after a restart until this is fixed: " + err.Error()
	}
	var states []enrichment.PersonEnrichmentProviderState
	for _, p := range cfg.Providers {
		if problem != "" {
			states = append(states, enrichment.PersonEnrichmentProviderState{Name: p.Name, Notice: problem})
			continue
		}
		if profile, ok := profiles[p.Name]; ok {
			state, err := State(ctx, enrichment.New(st), profile, credentials)
			if err != nil {
				return nil, "", err
			}
			states = append(states, state)
		}
	}
	return states, problem, nil
}

// State includes credential availability when the store has no other notice.
func State(ctx context.Context, st *enrichment.Store, profile personenrichment.ProviderProfile, credentials personenrichment.ProviderCredentialLookup) (enrichment.PersonEnrichmentProviderState, error) {
	state, err := st.PersonEnrichmentProviderStateContext(ctx, profile)
	if err == nil && state.Notice == "" && credentials != nil {
		if _, ok, keyErr := credentials(profile); keyErr != nil {
			state.Notice = "Can't read the API key for " + profile.Name
		} else if !ok {
			state.Notice = "Waiting: no API key for " + profile.Name
		}
	}
	return state, err
}
