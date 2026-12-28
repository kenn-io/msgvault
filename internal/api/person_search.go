package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/api/directory"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/personsearch"
)

const (
	defaultPersonSearchLimit = 20
	maximumPersonSearchLimit = 100
)

// PersonSearchEngine is the semantic people service consumed by the HTTP
// route. Production installs the concrete personsearch engine with the vector
// subsystem; tests can supply a focused service double.
type PersonSearchEngine interface {
	Search(ctx context.Context, query string, limit int, organizationID int64) ([]personsearch.Result, error)
}

type PersonSearchRequest struct {
	Query          string `json:"query" minLength:"1"`
	OrganizationID int64  `json:"organization_id,omitzero" minimum:"0"`
	Limit          int    `json:"limit,omitzero" minimum:"0" maximum:"100" default:"20"`
}

type PersonSearchResult struct {
	Person store.Person `json:"person"`
	Score  float64      `json:"score"`
}

type PersonSearchResponse struct {
	Results []PersonSearchResult `json:"results"`
}

func registerSemanticPersonSearch(api huma.API) {
	search := rawAPIV1Operation("searchPeople", http.MethodPost, "/people/search",
		"Search durable people semantically")
	search.Description = "Ranks supported current searchable non-sensitive profile fields, excluding private Notes and observations. Sends query text to the configured embedding provider under separate people consent. Optional organization_id restricts results to current employment at an active canonical organization. Ranking is not exhaustive."
	search.RequestBody = apiwire.JSONRequestBodyFor[PersonSearchRequest](api)
	search.Responses = apiwire.JSONResponsesFor[PersonSearchResponse](api)
	apiwire.AddErrorResponses(api, search.Responses, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, search, withServer((*Server).handleSemanticPersonSearch))
}

func (s *Server) handleSemanticPersonSearch(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var request PersonSearchRequest
	if !directory.DecodePersonRequest(w, r, &request) {
		return
	}
	request.Query = strings.TrimSpace(request.Query)
	if request.Query == "" {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_query", "query must contain non-whitespace text")
		return
	}
	if request.OrganizationID < 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_organization_id", "organization_id must not be negative")
		return
	}
	if request.Limit < 0 || request.Limit > maximumPersonSearchLimit {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_limit", "limit must be between 0 and 100")
		return
	}
	if request.Limit == 0 {
		request.Limit = defaultPersonSearchLimit
	}

	if !s.vectorSearchPreflight(r.Context(), w) {
		return
	}
	status, _ := s.VectorStatus()
	if status != VectorStatusReady {
		s.writeVectorUnavailable(w)
		return
	}
	engine := s.personSearchComponent()
	if engine == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "vector_not_enabled",
			"Semantic person search is not configured on this server")
		return
	}
	results, err := engine.Search(r.Context(), request.Query, request.Limit, request.OrganizationID)
	if err != nil {
		s.writePersonSearchError(r.Context(), w, err)
		return
	}
	response := PersonSearchResponse{Results: make([]PersonSearchResult, len(results))}
	for i, result := range results {
		response.Results[i] = PersonSearchResult{Person: result.Person, Score: result.Score}
	}
	apiwire.WriteJSON(w, http.StatusOK, response)
}

func (s *Server) writePersonSearchError(ctx context.Context, w http.ResponseWriter, err error) {
	if apiwire.WriteIfContextError(w, err) {
		return
	}
	switch {
	case errors.Is(err, vector.ErrSemanticPersonEmbeddingsDisabled):
		apiwire.WriteError(w, http.StatusServiceUnavailable, "person_embeddings_disabled",
			"Semantic person search requires [vector.people] enabled = true")
	case errors.Is(err, vector.ErrSemanticPersonEmbeddingConsentRequired):
		apiwire.WriteError(w, http.StatusServiceUnavailable, "person_embedding_consent_required",
			"Semantic person search requires active exact consent; run `msgvault person provider consent --semantic-embeddings` to review and grant the current policy")
	case errors.Is(err, vector.ErrSemanticPersonEmbeddingPolicyUnavailable):
		s.logger.Error("semantic person embedding policy unavailable", "error", err)
		apiwire.WriteError(w, http.StatusServiceUnavailable, "person_embedding_policy_unavailable",
			"Semantic person search cannot verify the current semantic person embedding policy or exact consent; check the live configuration and consent store")
	case errors.Is(err, vector.ErrNotEnabled):
		apiwire.WriteError(w, http.StatusServiceUnavailable, "vector_not_enabled", "Vector search is not configured")
	case errors.Is(err, vector.ErrSemanticPersonEmbeddingRuntimeStale):
		apiwire.WriteError(w, http.StatusServiceUnavailable, "index_stale", "The vector index does not match configured embedding settings")
	case errors.Is(err, vector.ErrIndexStale):
		s.writeIndexStale(ctx, w, err)
	case errors.Is(err, personsearch.ErrPersonCoverageIncomplete):
		var coverageErr *personsearch.CoverageIncompleteError
		if errors.As(err, &coverageErr) && coverageErr.Rejected > 0 {
			apiwire.WriteError(w, http.StatusServiceUnavailable, "index_building", fmt.Sprintf(
				"The semantic person index has %d terminally rejected curated person profile record(s); run `msgvault embeddings resume --backstop` first to reconcile current profiles; if terminal rejections remain, correct or edit the affected current profiles so their source revisions change, then rerun the command",
				coverageErr.Rejected))
			return
		}
		apiwire.WriteError(w, http.StatusServiceUnavailable, "index_building",
			"The semantic person index is incomplete; run `msgvault embeddings resume --backstop` to embed curated person profiles")
	case errors.Is(err, vector.ErrIndexBuilding):
		apiwire.WriteError(w, http.StatusServiceUnavailable, "index_building", "The vector index is still being built")
	case errors.Is(err, vector.ErrEmbeddingTimeout):
		apiwire.WriteError(w, http.StatusServiceUnavailable, "embedding_timeout", "The embedding endpoint did not respond in time")
	default:
		s.logger.Error("semantic person search failed", "error", err)
		apiwire.WriteError(w, http.StatusServiceUnavailable, "semantic_search_unavailable",
			"Semantic person search could not resolve candidates")
	}
}
