package api

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/api/directory"
	"go.kenn.io/msgvault/internal/store"
)

const (
	// These mirror the store's clamping. Duplicating them is deliberate: the
	// response echoes the effective page size, and a bounded result is an
	// endpoint contract rather than a store implementation detail.
	identityMatchDefaultLimit = 100
	identityMatchMaxLimit     = 500
)

// IdentityMatchStore is the feature-local capability for reviewable identity
// match candidates.
type IdentityMatchStore interface {
	ListIdentityMatchReviewsContext(
		ctx context.Context, states []store.IdentityMatchState, limit, offset int,
	) ([]store.IdentityMatchCandidate, error)
	GetIdentityMatchReviewContext(
		ctx context.Context, candidateID int64,
	) (*store.IdentityMatchCandidate, error)
	DecideIdentityMatchReviewedContext(
		ctx context.Context, candidateID int64, token string,
		decision store.IdentityMatchState, notes *string,
	) (*store.IdentityMatchCandidate, int64, error)
}

// IdentityMatchCandidatesResponse is a bounded page of candidates with their
// evidence.
type IdentityMatchCandidatesResponse struct {
	Candidates []store.IdentityMatchCandidate `json:"candidates"`
	Limit      int                            `json:"limit"`
	Offset     int                            `json:"offset"`
}

type DecideIdentityMatchReviewedRequest struct {
	ReviewToken string  `json:"review_token"`
	Notes       *string `json:"notes,omitzero" nullable:"false"`
}

// IdentityMatchAcceptResponse reports the decided candidate, identity revision,
// and analytics-cache state after the bounded refresh wait. The link is
// durable even when the cache is stale.
type IdentityMatchAcceptResponse struct {
	Candidate        store.IdentityMatchCandidate `json:"candidate"`
	IdentityRevision int64                        `json:"identity_revision"`
	CacheState       string                       `json:"cache_state" enum:"ready,stale"`
}

// IdentityMatchRejectResponse reports the retained rejected candidate, the
// post-mutation identity revision, and the analytics-cache state after the
// bounded refresh wait. A rejection of an earlier system acceptance can remove
// an owned direct edge; in that case the revision and cache state have the
// same contract as accept.
type IdentityMatchRejectResponse struct {
	Candidate        store.IdentityMatchCandidate `json:"candidate"`
	IdentityRevision int64                        `json:"identity_revision"`
	CacheState       string                       `json:"cache_state" enum:"ready,stale"`
}

func registerIdentityMatchRoutes(api huma.API) {
	list := rawAPIV1Operation("listIdentityMatchCandidates", http.MethodGet,
		"/identity/match-candidates", "List reviewable identity match candidates")
	list.Description = "Candidates are evidence-backed suggestions, never applied links. " +
		"Only a repeated stable provider or Beeper user ID is confirmed automatically; a " +
		"username, phone, email, display name, or shared conversation is evidence and waits " +
		"for an explicit decision."
	list.Responses = apiwire.JSONResponsesFor[IdentityMatchCandidatesResponse](api)
	apiwire.AddErrorResponses(api, list.Responses, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, list, withServer((*Server).handleListIdentityMatchCandidates))

	get := rawAPIV1Operation("getIdentityMatchCandidate", http.MethodGet,
		"/identity/match-candidates/{id}", "Get an identity match candidate for review")
	get.Responses = apiwire.JSONResponsesFor[store.IdentityMatchCandidate](api)
	apiwire.AddErrorResponses(api, get.Responses, http.StatusNotFound, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, get, withServer((*Server).handleGetIdentityMatchCandidate))

	for _, action := range []string{"accept", "reject"} {
		op := rawAPIV1Operation("review"+strings.ToUpper(action[:1])+action[1:]+"IdentityMatchCandidate",
			http.MethodPost, "/identity/match-candidates/{id}/review/"+action,
			"Review and "+action+" an identity match candidate")
		op.Description = "Requires the exact review token from a fresh list or get response. " +
			"Changed evidence returns a conflict without making a new decision."
		op.RequestBody = apiwire.JSONRequestBodyFor[DecideIdentityMatchReviewedRequest](api)
		op.RequestBody.Required = true
		if action == "accept" {
			op.Responses = apiwire.JSONResponsesFor[IdentityMatchAcceptResponse](api)
		} else {
			op.Responses = apiwire.JSONResponsesFor[IdentityMatchRejectResponse](api)
		}
		apiwire.AddErrorResponses(api, op.Responses, http.StatusBadRequest, http.StatusConflict,
			http.StatusNotFound, http.StatusServiceUnavailable)
		if action == "accept" {
			op.Responses[apiwire.HTTPStatusKey(http.StatusConflict)] = directory.PersonMergeConflictResponseFor(api)
			apiwire.RegisterRawRoute(api, op, withServer((*Server).handleReviewedIdentityMatchAccept))
		} else {
			apiwire.RegisterRawRoute(api, op, withServer((*Server).handleReviewedIdentityMatchReject))
		}
	}
}

func (s *Server) handleListIdentityMatchCandidates(w http.ResponseWriter, r *http.Request) {
	matches, ok := s.identityMatchStore(w)
	if !ok {
		return
	}
	states, ok := identityMatchStates(w, r)
	if !ok {
		return
	}
	limit, _, err := apiwire.QueryInt(r, "limit")
	if err != nil {
		apiwire.RejectBadParam(w, err)
		return
	}
	offset, _, err := apiwire.QueryInt(r, "offset")
	if err != nil {
		apiwire.RejectBadParam(w, err)
		return
	}
	limit = clampIdentityMatchLimit(limit)
	if offset < 0 {
		offset = 0
	}

	candidates, err := matches.ListIdentityMatchReviewsContext(r.Context(), states, limit, offset)
	if err != nil {
		s.writeIdentityMatchError(w, err)
		return
	}
	if candidates == nil {
		candidates = []store.IdentityMatchCandidate{}
	}
	w.Header().Set("Cache-Control", "no-store")
	apiwire.WriteJSON(w, http.StatusOK, IdentityMatchCandidatesResponse{
		Candidates: candidates, Limit: limit, Offset: offset,
	})
}

func (s *Server) handleGetIdentityMatchCandidate(w http.ResponseWriter, r *http.Request) {
	matches, ok := s.identityMatchStore(w)
	if !ok {
		return
	}
	id, ok := identityMatchCandidateID(w, r)
	if !ok {
		return
	}
	candidate, err := matches.GetIdentityMatchReviewContext(r.Context(), id)
	if err != nil {
		s.writeIdentityMatchError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	apiwire.WriteJSON(w, http.StatusOK, candidate)
}

func (s *Server) handleReviewedIdentityMatchAccept(w http.ResponseWriter, r *http.Request) {
	s.handleReviewedIdentityMatchDecision(w, r, store.IdentityMatchStateAccepted)
}

func (s *Server) handleReviewedIdentityMatchReject(w http.ResponseWriter, r *http.Request) {
	s.handleReviewedIdentityMatchDecision(w, r, store.IdentityMatchStateRejected)
}

func (s *Server) handleReviewedIdentityMatchDecision(
	w http.ResponseWriter, r *http.Request, decision store.IdentityMatchState,
) {
	w.Header().Set("Cache-Control", "no-store")
	matches, ok := s.identityMatchStore(w)
	if !ok {
		return
	}
	id, ok := identityMatchCandidateID(w, r)
	if !ok {
		return
	}
	var request DecideIdentityMatchReviewedRequest
	if !decodeIdentityMatchReviewedRequest(w, r, &request) {
		return
	}
	_, revision, err := matches.DecideIdentityMatchReviewedContext(
		r.Context(), id, request.ReviewToken, decision, request.Notes)
	if err != nil {
		if s.directoryHandler().WritePersonMergeRequired(w, r, err) {
			return
		}
		s.writeIdentityMatchError(w, err)
		return
	}
	// Read back after the link transaction: the returned decision snapshot may
	// still carry application_pending from before its guarded link write.
	current, readErr := matches.GetIdentityMatchReviewContext(r.Context(), id)
	if readErr != nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "identity_match_state_unavailable",
			"The decision was recorded, but its current state is unavailable; read the candidate before retrying")
		return
	}
	if decision == store.IdentityMatchStateAccepted {
		apiwire.WriteJSON(w, http.StatusOK, IdentityMatchAcceptResponse{
			Candidate: *current, IdentityRevision: revision,
			CacheState: s.refreshIdentityCacheState(r.Context()),
		})
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, IdentityMatchRejectResponse{
		Candidate: *current, IdentityRevision: revision,
		CacheState: s.refreshIdentityCacheState(r.Context()),
	})
}

func decodeIdentityMatchReviewedRequest(
	w http.ResponseWriter, r *http.Request, request *DecideIdentityMatchReviewedRequest,
) bool {
	if !decodeIdentityMatchJSON(w, r, request) {
		return false
	}
	if strings.TrimSpace(request.ReviewToken) == "" {
		apiwire.WriteError(w, http.StatusBadRequest, "review_token_required", "Review token is required")
		return false
	}
	return true
}

func (s *Server) identityMatchStore(w http.ResponseWriter) (IdentityMatchStore, bool) {
	matches, ok := s.store.(IdentityMatchStore)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "identity_matches_unavailable",
			"Identity match review is unavailable")
	}
	return matches, ok
}

func clampIdentityMatchLimit(limit int) int {
	switch {
	case limit <= 0:
		return identityMatchDefaultLimit
	case limit > identityMatchMaxLimit:
		return identityMatchMaxLimit
	default:
		return limit
	}
}

// identityMatchStates parses the repeatable, optionally comma-separated state
// filter. An empty filter means every state.
func identityMatchStates(
	w http.ResponseWriter, r *http.Request,
) ([]store.IdentityMatchState, bool) {
	allowed := []string{
		string(store.IdentityMatchStateCandidate),
		string(store.IdentityMatchStateAccepted),
		string(store.IdentityMatchStateRejected),
		string(store.IdentityMatchStateConflict),
	}
	var states []store.IdentityMatchState
	for _, raw := range r.URL.Query()["state"] {
		for value := range strings.SplitSeq(raw, ",") {
			value = strings.TrimSpace(value)
			if value == "" {
				continue
			}
			if !slices.Contains(allowed, value) {
				apiwire.WriteHTTPError(w, apiwire.HTTPErrorFromParam(
					apiwire.EnumParamError("state", value, allowed)))
				return nil, false
			}
			states = append(states, store.IdentityMatchState(value))
		}
	}
	return states, true
}

func identityMatchCandidateID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_candidate_id",
			"Identity match candidate ID must be a positive integer")
		return 0, false
	}
	return id, true
}

func decodeIdentityMatchJSON(w http.ResponseWriter, r *http.Request, request any) bool {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request", "Invalid request body")
		return false
	}
	if len(bytes.TrimSpace(body)) == 0 {
		return true
	}
	decoder := jsontext.NewDecoder(bytes.NewReader(body), json.RejectUnknownMembers(true))

	if err := json.UnmarshalDecode(decoder, request); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_request",
			"Invalid JSON request body: "+err.Error())
		return false
	}
	return apiwire.RequireSingleJSONValue(w, decoder, "invalid_request")
}

func (s *Server) writeIdentityMatchError(w http.ResponseWriter, err error) {
	if apiwire.WriteIfContextError(w, err) {
		return
	}
	switch {
	case errors.Is(err, store.ErrIdentityMatchNotFound):
		apiwire.WriteError(w, http.StatusNotFound, "identity_match_not_found",
			"Identity match candidate not found")
	case errors.Is(err, store.ErrIdentityMatchReviewStale):
		apiwire.WriteError(w, http.StatusConflict, "identity_match_review_stale",
			"The identity match changed; read it again before deciding")
	case errors.Is(err, store.ErrIdentityMatchNotAcceptable):
		apiwire.WriteError(w, http.StatusConflict, "identity_match_not_acceptable",
			"This match needs stable provider corroboration or an explicit user decision")
	case errors.Is(err, store.ErrIdentityMatchAlreadyAccepted):
		apiwire.WriteError(w, http.StatusConflict, "identity_match_already_accepted",
			"An accepted identity match cannot be rejected because its participant link is retained")
	case errors.Is(err, store.ErrIdentityMatchAlreadyApplied):
		apiwire.WriteError(w, http.StatusConflict, "identity_match_already_applied",
			"An applied identity match must remain accepted while its participant link is retained")
	case errors.Is(err, store.ErrIdentityMatchNotAccepted):
		apiwire.WriteError(w, http.StatusConflict, "identity_match_state_changed",
			"The identity match changed before its participant link could be applied")
	case errors.Is(err, store.ErrIdentityMatchEndpointUnsupported):
		apiwire.WriteError(w, http.StatusConflict, "identity_match_endpoint_unsupported",
			"Only participant-to-participant matches can be applied")
	case errors.Is(err, store.ErrPersonBindingConflict):
		apiwire.WriteError(w, http.StatusConflict, "person_binding_conflict",
			"The identity clusters belong to different person profiles")
	case errors.Is(err, store.ErrParticipantNotFound), errors.Is(err, store.ErrInvalidParticipantID):
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_participant_id", err.Error())
	case errors.Is(err, store.ErrInvalidIdentityMatchState):
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_identity_match_state", err.Error())
	default:
		s.logger.Error("identity match operation failed", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "identity_match_failed",
			"Identity match operation failed")
	}
}
