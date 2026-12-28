package api

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/contactcadence"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/personsearch"
)

const (
	peoplePath               = "/api/v1/people"
	defaultPersonSearchLimit = 20
	maximumPersonSearchLimit = 100
)

// PersonProfileStore is the feature-local capability for durable curated
// people. The daemon adapter passes these calls directly to *store.Store.
type PersonProfileStore interface {
	CreatePersonFromParticipantWithDisplayNameContext(
		ctx context.Context, participantID int64, displayName *string,
	) (*store.Person, bool, error)
	GetPersonContext(ctx context.Context, id int64) (*store.Person, error)
	GetPersonByUIDContext(ctx context.Context, uid string) (*store.Person, error)
	ListPersonsContext(ctx context.Context) ([]store.Person, error)
	DirectoryPeoplePageContext(ctx context.Context, query store.DirectoryPeopleQuery) (*store.DirectoryPeoplePage, error)
	UpdatePersonDisplayNameContext(
		ctx context.Context, id, expectedRevision int64, displayName *string,
	) (*store.Person, error)
	DeletePersonContext(ctx context.Context, id, expectedRevision int64) error
	PersonForParticipantsContext(ctx context.Context, participantIDs []int64) (*store.Person, error)
	MergePersonsContext(ctx context.Context, request store.PersonMergeRequest) (*store.PersonMergeResult, error)
	SplitPersonMergeContext(ctx context.Context, request store.PersonSplitRequest) (*store.PersonSplitResult, error)
	ListPersonMergesPageContext(
		ctx context.Context, personID int64, limit, offset int,
	) ([]store.PersonMergeSummary, error)
	GetPersonMergeContext(ctx context.Context, mergeID int64) (*store.PersonMergeDetail, error)
	GetPersonMergeSnapshotContext(ctx context.Context, mergeID int64) (*store.PersonMergeSnapshotResponse, error)
	DecidePersonMergeCandidateContext(
		ctx context.Context, request store.PersonMergeCandidateDecisionRequest,
	) (*store.PersonMergeCandidateDecisionResult, error)
}

type CreatePersonRequest struct {
	ParticipantID int64   `json:"participant_id"`
	DisplayName   *string `json:"display_name,omitzero" nullable:"true"`
}

type PatchPersonRequest struct {
	DisplayName *string `json:"display_name" nullable:"true"`
}

type PeopleResponse struct {
	People []store.Person `json:"people"`
}

// DirectoryPeopleResponse is the non-sensitive, paginated Directory view of
// durable person roots.
type DirectoryPeopleResponse struct {
	CadencePresets  []contactcadence.Preset         `json:"cadence_presets,omitempty" nullable:"false"`
	CadenceCoverage *store.DirectoryCadenceCoverage `json:"cadence_coverage,omitempty" doc:"People matching the other filters, counted by cadence before the cadence filter. Present only when the request uses a cadence filter or sort."`
	People          []store.DirectoryPersonSummary  `json:"people"`
	NextCursor      string                          `json:"next_cursor,omitempty"`
}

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

func registerPersonProfileRoutes(api huma.API) {
	registerStandalonePersonRoute(api)
	search := rawAPIV1Operation("searchPeople", http.MethodPost, "/people/search",
		"Search durable people semantically")
	search.Description = "Ranks supported current searchable non-sensitive profile fields, excluding private Notes and observations. Sends query text to the configured embedding provider under separate people consent. Optional organization_id restricts results to current employment at an active canonical organization. Ranking is not exhaustive."
	search.RequestBody = apiwire.JSONRequestBodyFor[PersonSearchRequest](api)
	search.Responses = apiwire.JSONResponsesFor[PersonSearchResponse](api)
	apiwire.AddErrorResponses(api, search.Responses, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, search, withServer((*Server).handleSemanticPersonSearch))

	list := rawAPIV1Operation("listPeople", http.MethodGet, "/people", "List durable person profiles")
	list.Description = "Durable people are curated profiles; /api/v1/participants exposes observed analytical groupings. " +
		"The listing is deliberately unpaginated: persons exist only through explicit promotion, so the set stays small."
	list.Responses = apiwire.JSONResponsesFor[PeopleResponse](api)
	apiwire.AddErrorResponses(api, list.Responses, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, list, withServer((*Server).handleListPeople))

	directory := rawAPIV1Operation("listDirectoryPeople", http.MethodGet, "/people/directory",
		"Query durable people for the Directory")
	directory.Description = "Returns one stable, non-sensitive page of promoted durable people."
	addDirectoryPeopleParameters(&directory)
	directory.Responses = apiwire.JSONResponsesFor[DirectoryPeopleResponse](api)
	apiwire.AddErrorResponses(api, directory.Responses, http.StatusBadRequest, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, directory, withServer((*Server).handleDirectoryPeople))

	create := rawAPIV1Operation("createPerson", http.MethodPost, "/people", "Promote a participant cluster to a durable person")
	create.Description = "Returns 201 when a new person is created, or 200 when the cluster is already " +
		"represented by a person (idempotent re-promotion, which also binds any unbound cluster members). " +
		"New profiles default to the first nonblank observed cluster name by participant ID. " +
		"An explicit display_name takes precedence; an empty or whitespace-only string leaves the name unset. " +
		"Omitted or null uses the default. Re-promotion preserves the existing name, including a cleared name."
	create.RequestBody = apiwire.JSONRequestBodyFor[CreatePersonRequest](api)
	create.Responses = apiwire.JSONResponsesFor[store.Person](api, http.StatusOK, http.StatusCreated)
	addPersonETagHeader(create.Responses[apiwire.HTTPStatusKey(http.StatusOK)])
	addPersonETagHeader(create.Responses[apiwire.HTTPStatusKey(http.StatusCreated)])
	apiwire.AddErrorResponses(api, create.Responses, http.StatusConflict, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, create, withServer((*Server).handleCreatePerson))

	get := rawAPIV1Operation("getPersonProfile", http.MethodGet, "/people/{id}", "Get a durable person profile")
	addPersonIDParameter(&get)
	get.Responses = apiwire.JSONResponsesFor[store.Person](api)
	addPersonETagHeader(get.Responses[apiwire.HTTPStatusKey(http.StatusOK)])
	apiwire.AddErrorResponses(api, get.Responses, http.StatusNotFound, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, get, withServer((*Server).handleGetPersonProfile))

	getByUID := rawAPIV1Operation("getPersonByUID", http.MethodGet,
		"/people/by-uid", "Look up a durable person by vCard or CardDAV UID")
	getByUID.Description = "Resolves the person's current vCard UID, a retired UID that still aliases the person, " +
		"or the UID of a CardDAV resource mapped to the person. Returns a conflict when one remote UID maps to " +
		"different people."
	addPersonUIDParameter(&getByUID)
	getByUID.Responses = apiwire.JSONResponsesFor[store.Person](api)
	apiwire.AddErrorResponses(api, getByUID.Responses, http.StatusBadRequest, http.StatusNotFound,
		http.StatusConflict, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, getByUID, withServer((*Server).handleGetPersonByUID))

	patch := rawAPIV1Operation("patchPerson", http.MethodPatch, "/people/{id}", "Update a durable person's display name")
	addPersonIDParameter(&patch)
	addPersonIfMatchParameter(&patch)
	patch.RequestBody = apiwire.JSONRequestBodyFor[PatchPersonRequest](api)
	patch.Responses = apiwire.JSONResponsesFor[store.Person](api)
	addPersonETagHeader(patch.Responses[apiwire.HTTPStatusKey(http.StatusOK)])
	apiwire.AddErrorResponses(api, patch.Responses, http.StatusConflict, http.StatusNotFound,
		http.StatusPreconditionRequired, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, patch, withServer((*Server).handlePatchPerson))

	remove := rawAPIV1Operation("deletePerson", http.MethodDelete, "/people/{id}", "Delete a durable person profile")
	remove.Description = "Deletion is permanent: the person's participant bindings are removed and its vCard UID " +
		"is retired forever. Re-promoting the same cluster afterwards creates a new person with a new UID."
	addPersonIDParameter(&remove)
	addPersonIfMatchParameter(&remove)
	remove.Responses = apiwire.RawHumaResponses(http.StatusNoContent)
	remove.Responses["default"] = apiwire.ErrorResponseFor(api)
	apiwire.AddErrorResponses(api, remove.Responses, http.StatusBadRequest, http.StatusUnauthorized,
		http.StatusConflict, http.StatusNotFound, http.StatusPreconditionRequired,
		http.StatusInternalServerError, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, remove, withServer((*Server).handleDeletePerson))
}

func (s *Server) handleSemanticPersonSearch(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	var request PersonSearchRequest
	if !decodePersonRequest(w, r, &request) {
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

func (s *Server) handleCreatePerson(w http.ResponseWriter, r *http.Request) {
	profiles, ok := s.personProfileStore(w)
	if !ok {
		return
	}
	var request CreatePersonRequest
	if !decodePersonRequest(w, r, &request) {
		return
	}
	if request.ParticipantID <= 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_participant_id", "participant_id must be a positive integer")
		return
	}
	person, created, err := profiles.CreatePersonFromParticipantWithDisplayNameContext(
		r.Context(), request.ParticipantID, request.DisplayName,
	)
	if err != nil {
		s.writePersonError(w, err)
		return
	}
	status := http.StatusOK
	if created {
		status = http.StatusCreated
	}
	writePerson(w, status, person)
}

func (s *Server) handleDeletePerson(w http.ResponseWriter, r *http.Request) {
	profiles, ok := s.personProfileStore(w)
	if !ok {
		return
	}
	id, ok := personProfileID(w, r)
	if !ok {
		return
	}
	revision, ok := personIfMatch(w, r, id)
	if !ok {
		return
	}
	if err := profiles.DeletePersonContext(r.Context(), id, revision); err != nil {
		s.writePersonError(w, err)
		return
	}
	w.WriteHeader(http.StatusNoContent)
}

func (s *Server) handleGetPersonProfile(w http.ResponseWriter, r *http.Request) {
	profiles, ok := s.personProfileStore(w)
	if !ok {
		return
	}
	id, ok := personProfileID(w, r)
	if !ok {
		return
	}
	person, err := profiles.GetPersonContext(r.Context(), id)
	if err != nil {
		s.writePersonError(w, err)
		return
	}
	s.fillPersonSenderCeiling(r.Context(), person)
	writePerson(w, http.StatusOK, person)
}

func (s *Server) handleGetPersonByUID(w http.ResponseWriter, r *http.Request) {
	profiles, ok := s.personProfileStore(w)
	if !ok {
		return
	}
	uid := strings.TrimSpace(r.URL.Query().Get("uid"))
	if uid == "" {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_person_uid", "vCard UID must not be empty")
		return
	}
	person, err := profiles.GetPersonByUIDContext(r.Context(), uid)
	if err != nil {
		s.writePersonError(w, err)
		return
	}
	s.fillPersonSenderCeiling(r.Context(), person)
	writePerson(w, http.StatusOK, person)
}

func (s *Server) handleListPeople(w http.ResponseWriter, r *http.Request) {
	profiles, ok := s.personProfileStore(w)
	if !ok {
		return
	}
	persons, err := profiles.ListPersonsContext(r.Context())
	if err != nil {
		s.writePersonError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	apiwire.WriteJSON(w, http.StatusOK, PeopleResponse{People: persons})
}

func (s *Server) handleDirectoryPeople(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Cache-Control", "no-store")
	query, err := directoryPeopleQuery(r.URL.Query())
	if err != nil {
		apiwire.RejectBadParam(w, err)
		return
	}
	profiles, ok := s.personProfileStore(w)
	if !ok {
		return
	}
	page, err := profiles.DirectoryPeoplePageContext(r.Context(), query)
	if err != nil {
		s.writeDirectoryPeopleError(w, err)
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, DirectoryPeopleResponse{People: page.People, NextCursor: page.NextCursor, CadencePresets: page.CadencePresets, CadenceCoverage: page.CadenceCoverage})
}

// directoryPeopleQuery reads each Directory query parameter once so the route
// has one canonical request representation for validation and pagination.
func directoryPeopleQuery(values url.Values) (store.DirectoryPeopleQuery, error) {
	query := store.DirectoryPeopleQuery{
		Query:          values.Get("q"),
		Address:        values.Get("address"),
		Cursor:         values.Get("cursor"),
		ContactState:   values.Get("contact_state"),
		Category:       values.Get("category"),
		Organization:   values.Get("organization"),
		PrimaryChannel: values.Get("primary_channel"),
		Sort:           values.Get("sort"),
		Cadence:        values.Get("cadence"),
	}
	if values.Has("due_within_days") {
		days, err := strconv.Atoi(strings.TrimSpace(values.Get("due_within_days")))
		if err != nil {
			return store.DirectoryPeopleQuery{}, fmt.Errorf("%w: due_within_days must be an integer", store.ErrInvalidDirectoryQuery)
		}
		query.DueWithinDays = &days
	}
	if value := strings.TrimSpace(values.Get("organization_id")); value != "" {
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil {
			return store.DirectoryPeopleQuery{}, fmt.Errorf("%w: organization_id must be a nonnegative integer", store.ErrInvalidDirectoryQuery)
		}
		query.OrganizationID = id
	}
	for _, field := range []struct {
		name   string
		target **time.Time
	}{
		{name: "last_contact_after", target: &query.LastContactAfter},
		{name: "last_contact_before", target: &query.LastContactBefore},
	} {
		value := strings.TrimSpace(values.Get(field.name))
		if value == "" {
			continue
		}
		parsed, err := time.Parse(time.RFC3339, value)
		if err != nil {
			return store.DirectoryPeopleQuery{}, fmt.Errorf("%w: %s must be RFC3339", store.ErrInvalidDirectoryQuery, field.name)
		}
		*field.target = &parsed
	}
	limit := strings.TrimSpace(values.Get("limit"))
	if limit == "" {
		return query, nil
	}
	parsed, err := strconv.Atoi(limit)
	if err != nil {
		return store.DirectoryPeopleQuery{}, apiwire.NewParamError("limit",
			fmt.Sprintf("query parameter %q must be an integer, got %q", "limit", limit))
	}
	query.Limit = parsed
	return query, nil
}

func (s *Server) writeDirectoryPeopleError(w http.ResponseWriter, err error) {
	if apiwire.WriteIfContextError(w, err) {
		return
	}
	switch {
	case errors.Is(err, store.ErrInvalidDirectoryCursor):
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_cursor", "Directory cursor is invalid")
	case errors.Is(err, store.ErrInvalidDirectoryQuery):
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_query", "Directory query is invalid")
	case errors.Is(err, store.ErrDirectoryProjectionStale):
		apiwire.WriteError(w, http.StatusServiceUnavailable, "directory_projection_stale",
			"Directory data is refreshing; retry shortly")
	default:
		s.logger.Error("directory people query failed", "error", err)
		apiwire.WriteError(w, http.StatusServiceUnavailable, "directory_unavailable", "Directory is unavailable")
	}
}

func (s *Server) handlePatchPerson(w http.ResponseWriter, r *http.Request) {
	profiles, ok := s.personProfileStore(w)
	if !ok {
		return
	}
	id, ok := personProfileID(w, r)
	if !ok {
		return
	}
	revision, ok := personIfMatch(w, r, id)
	if !ok {
		return
	}
	var request PatchPersonRequest
	fields, ok := decodePersonRequestFields(w, r, &request)
	if !ok {
		return
	}
	raw, present := fields["display_name"]
	if !present {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "display_name is required")
		return
	}
	displayName := request.DisplayName
	if bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		displayName = nil
	}
	person, err := profiles.UpdatePersonDisplayNameContext(r.Context(), id, revision, displayName)
	if err != nil {
		s.writePersonError(w, err)
		return
	}
	// The rename has committed. Refresh the cache before subsequent people
	// queries, while retaining the mutation result if refresh fails.
	s.refreshIdentityCacheState(r.Context())
	writePerson(w, http.StatusOK, person)
}

func (s *Server) personProfileStore(w http.ResponseWriter) (PersonProfileStore, bool) {
	profiles, ok := s.store.(PersonProfileStore)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "persons_unavailable", "Person profiles are unavailable")
	}
	return profiles, ok
}

func (s *Server) writePersonError(w http.ResponseWriter, err error) {
	if apiwire.WriteIfContextError(w, err) {
		return
	}
	switch {
	case errors.Is(err, store.ErrPersonNotFound):
		apiwire.WriteError(w, http.StatusNotFound, "person_profile_not_found", "Person profile not found")
	case errors.Is(err, store.ErrPersonUIDAmbiguous):
		apiwire.WriteError(w, http.StatusConflict, "person_uid_ambiguous", "UID is bound to multiple person profiles")
	case errors.Is(err, store.ErrPersonRevisionConflict):
		apiwire.WriteError(w, http.StatusConflict, "person_revision_conflict", "Person profile changed; reload and retry")
	case errors.Is(err, store.ErrPersonBindingConflict):
		apiwire.WriteError(w, http.StatusConflict, "person_binding_conflict", "The identity clusters belong to different person profiles")
	case errors.Is(err, store.ErrPersonReferenced):
		apiwire.WriteError(w, http.StatusConflict, "person_referenced",
			"Another profile still references this person")
	case errors.Is(err, store.ErrPersonCardDAVPublished):
		apiwire.WriteError(w, http.StatusConflict, "person_carddav_published",
			"Unpublish this person from CardDAV before deleting it")
	case errors.Is(err, store.ErrPersonMergeActive):
		apiwire.WriteError(w, http.StatusConflict, "person_merge_active",
			"Split the person's active merge lineage before deleting this profile")
	case errors.Is(err, store.ErrPersonEnrichmentDispatchInProgress):
		apiwire.WriteError(w, http.StatusConflict, "person_enrichment_dispatch_in_progress",
			"Person enrichment is being sent; retry the change after it finishes")
	case errors.Is(err, store.ErrParticipantNotFound), errors.Is(err, store.ErrInvalidParticipantID):
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_participant_id", err.Error())
	case errors.Is(err, store.ErrInvalidPersonNameText):
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_profile_value", err.Error())
	default:
		s.logger.Error("person profile operation failed", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "person_profile_failed", "Person profile operation failed")
	}
}

func writePerson(w http.ResponseWriter, status int, person *store.Person) {
	w.Header().Set(apiwire.ETagHeaderName, personETag(*person))
	w.Header().Set("Cache-Control", "no-store")
	if status == http.StatusCreated {
		w.Header().Set("Location", peoplePath+"/"+strconv.FormatInt(person.ID, 10))
	}
	apiwire.WriteJSON(w, status, person)
}

func addPersonIDParameter(operation *huma.Operation) {
	operation.Parameters = append(operation.Parameters, &huma.Param{
		Name: "id", In: apiwire.PathKey, Required: true, Description: "Durable person ID",
		Schema: &huma.Schema{Type: huma.TypeInteger, Format: apiwire.FormatInt64},
	})
}

func addPersonUIDParameter(operation *huma.Operation) {
	minimumLength := 1
	operation.Parameters = append(operation.Parameters, &huma.Param{
		Name: "uid", In: apiwire.QueryParamLocation, Required: true,
		Description: "Exact vCard UID or CardDAV resource UID",
		Schema:      &huma.Schema{Type: huma.TypeString, MinLength: &minimumLength},
	})
}

func addDirectoryPeopleParameters(operation *huma.Operation) {
	lastContactAfter := apiwire.QueryStringParam("last_contact_after", "Return people contacted at or after this RFC3339 timestamp", false)
	lastContactAfter.Schema.Format = "date-time"
	lastContactBefore := apiwire.QueryStringParam("last_contact_before", "Return people contacted at or before this RFC3339 timestamp", false)
	lastContactBefore.Schema.Format = "date-time"
	sortParam := apiwire.QueryStringParam("sort", "Directory order: name, last_contact_desc, last_contact_asc, most_overdue, or next_due", false)
	sortParam.Schema.Enum = []any{
		store.DirectoryPeopleSortName,
		store.DirectoryPeopleSortLastContactDesc,
		store.DirectoryPeopleSortLastContactAsc,
		store.DirectoryPeopleSortMostOverdue, store.DirectoryPeopleSortNextDue,
	}
	operation.Parameters = append(operation.Parameters,
		apiwire.QueryStringParam("q", "Lexical query over person names, contact points, and organizations", false),
		apiwire.QueryStringParam("address", "Literal case-insensitive substring of current bound participant identities or curated contact points", false),
		apiwire.QueryStringParam("cursor", "Opaque cursor returned by the previous Directory page", false),
		apiwire.QueryIntegerParam("limit", "Maximum rows to return (default 50, max 100)"),
		apiwire.QueryStringParam("contact_state", "Current contact state: active or inactive", false),
		apiwire.QueryStringParam("category", "Current person category", false),
		apiwire.QueryStringParam("organization", "Current canonical organization name", false),
		apiwire.QueryIntegerParam("organization_id", "Exact active canonical organization ID; current employment only, zero omits scope"),
		apiwire.QueryStringParam("primary_channel", "Primary communication channel", false),
		lastContactAfter,
		lastContactBefore,
		apiwire.QueryStringParam("cadence", "Cadence filter: overdue, due (includes overdue), no_list, or unknown", false),
		apiwire.QueryIntegerParam("due_within_days", "UTC days ahead for cadence=due, 0..3660 (default 0)"),
		sortParam,
	)
}

func addPersonIfMatchParameter(operation *huma.Operation) {
	operation.Parameters = append(operation.Parameters, &huma.Param{
		Name: apiwire.IfMatchHeaderName, In: apiwire.HeaderParamLocation, Required: true,
		Description: "Strong ETag returned by the latest person profile read. " +
			"Must be the exact single tag from that read; the RFC 7232 forms `*` " +
			"and comma-separated tag lists are not supported.",
		Schema: &huma.Schema{Type: huma.TypeString},
	})
}

func addPersonETagHeader(response *huma.Response) {
	response.Headers = map[string]*huma.Param{
		apiwire.ETagHeaderName: {
			Description: "Strong person profile revision tag for optimistic concurrency",
			Schema:      &huma.Schema{Type: huma.TypeString},
		},
	}
}

func personProfileID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_person_id", "Person ID must be a positive integer")
		return 0, false
	}
	return id, true
}

func personETag(person store.Person) string {
	return personRevisionETag(person.ID, person.Revision)
}

func personRevisionETag(personID, revision int64) string {
	return fmt.Sprintf(`"person-%d-r%d"`, personID, revision)
}

func personIfMatch(w http.ResponseWriter, r *http.Request, id int64) (int64, bool) {
	values := r.Header.Values(apiwire.IfMatchHeaderName)
	if len(values) == 0 || (len(values) == 1 && strings.TrimSpace(values[0]) == "") {
		apiwire.WriteError(w, http.StatusPreconditionRequired, "if_match_required", "If-Match is required")
		return 0, false
	}
	if len(values) != 1 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_if_match", "If-Match must contain exactly one revision tag")
		return 0, false
	}
	prefix := fmt.Sprintf(`"person-%d-r`, id)
	value := strings.TrimSpace(values[0])
	if !strings.HasPrefix(value, prefix) || !strings.HasSuffix(value, `"`) {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_if_match", "If-Match is not a person revision tag")
		return 0, false
	}
	revision, err := strconv.ParseInt(strings.TrimSuffix(strings.TrimPrefix(value, prefix), `"`), 10, 64)
	if err != nil || revision <= 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_if_match", "If-Match is not a person revision tag")
		return 0, false
	}
	return revision, true
}

func decodePersonRequest(w http.ResponseWriter, r *http.Request, target any) bool {
	return decodeEntityRequest(w, r, target, "person")
}

func decodePersonRequestFields(
	w http.ResponseWriter, r *http.Request, target any,
) (map[string]jsontext.Value, bool) {
	return decodeEntityRequestFields(w, r, target, "person")
}

// decodeEntityRequest decodes a strict single-object JSON body, labelling
// errors with the entity kind so an organization request never reports a
// person decoding failure.
func decodeEntityRequest(w http.ResponseWriter, r *http.Request, target any, entity string) bool {
	_, ok := decodeEntityRequestFields(w, r, target, entity)
	return ok
}

func decodeEntityRequestFields(
	w http.ResponseWriter, r *http.Request, target any, entity string,
) (map[string]jsontext.Value, bool) {
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid "+entity+" request")
		return nil, false
	}
	decoder := jsontext.NewDecoder(bytes.NewReader(body), json.RejectUnknownMembers(true))

	if err := json.UnmarshalDecode(decoder, target); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid "+entity+" request: "+err.Error())
		return nil, false
	}
	if err := json.UnmarshalDecode(decoder, &struct{}{}); !errors.Is(err, io.EOF) {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request",
			capitalizeASCII(entity)+" request must contain one JSON object")
		return nil, false
	}
	var fields map[string]jsontext.Value
	if err := json.Unmarshal(body, &fields); err != nil || fields == nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid "+entity+" request")
		return nil, false
	}
	return fields, true
}

func capitalizeASCII(s string) string {
	if s == "" || s[0] < 'a' || s[0] > 'z' {
		return s
	}
	return string(s[0]-'a'+'A') + s[1:]
}
