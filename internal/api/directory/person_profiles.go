package directory

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/contactcadence"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/enrichment/ledger"
)

const PeoplePath = "/api/v1/people"

// PersonProfileStore is the feature-local capability for durable curated
// people. The daemon adapter passes these calls directly to *store.Store.
type PersonProfileStore interface {
	CreatePersonFromParticipantWithDisplayNameSourceContext(
		ctx context.Context, participantID int64, displayName *string, source store.Provenance,
	) (*store.Person, bool, error)
	GetPersonContext(ctx context.Context, id int64) (*store.Person, error)
	GetPersonByUIDContext(ctx context.Context, uid string) (*store.Person, error)
	ListPersonsContext(ctx context.Context) ([]store.Person, error)
	DirectoryPeoplePageContext(ctx context.Context, query store.DirectoryPeopleQuery) (*store.DirectoryPeoplePage, error)
	UpdatePersonDisplayNameWithSourceContext(
		ctx context.Context, id, expectedRevision int64, displayName *string, source store.Provenance,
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
	ParticipantID int64            `json:"participant_id"`
	DisplayName   *string          `json:"display_name,omitzero" nullable:"true"`
	Source        store.Provenance `json:"source,omitzero" enum:"user,enrichment" doc:"Provenance of an explicit display_name; defaults to user"`
}

type PatchPersonRequest struct {
	DisplayName *string          `json:"display_name" nullable:"true"`
	Source      store.Provenance `json:"source,omitzero" enum:"user,enrichment" doc:"Provenance of the display_name change; defaults to user"`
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

func (resolve Routes) RegisterPersonProfileRoutes(api huma.API) {
	list := apiwire.NewOperation("listPeople", http.MethodGet, "/people", "List durable person profiles")
	list.Description = "Durable people are curated profiles; /api/v1/participants exposes observed analytical groupings. " +
		"The listing is deliberately unpaginated: persons exist only through explicit promotion, so the set stays small."
	list.Responses = apiwire.JSONResponsesFor[PeopleResponse](api)
	apiwire.AddErrorResponses(api, list.Responses, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, list, resolve.bind((*Handler).handleListPeople))

	directory := apiwire.NewOperation("listDirectoryPeople", http.MethodGet, "/people/directory",
		"Query durable people for the Directory")
	directory.Description = "Returns one stable, non-sensitive page of promoted durable people."
	addDirectoryPeopleParameters(&directory)
	directory.Responses = apiwire.JSONResponsesFor[DirectoryPeopleResponse](api)
	apiwire.AddErrorResponses(api, directory.Responses, http.StatusBadRequest, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, directory, resolve.bind((*Handler).handleDirectoryPeople))

	create := apiwire.NewOperation("createPerson", http.MethodPost, "/people", "Promote a participant cluster to a durable person")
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
	apiwire.RegisterRawRoute(api, create, resolve.bind((*Handler).handleCreatePerson))

	get := apiwire.NewOperation("getPersonProfile", http.MethodGet, "/people/{id}", "Get a durable person profile")
	AddPersonIDParameter(&get)
	get.Responses = apiwire.JSONResponsesFor[store.Person](api)
	addPersonETagHeader(get.Responses[apiwire.HTTPStatusKey(http.StatusOK)])
	apiwire.AddErrorResponses(api, get.Responses, http.StatusNotFound, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, get, resolve.bind((*Handler).handleGetPersonProfile))

	getByUID := apiwire.NewOperation("getPersonByUID", http.MethodGet,
		"/people/by-uid", "Look up a durable person by vCard or CardDAV UID")
	getByUID.Description = "Resolves the person's current vCard UID, a retired UID that still aliases the person, " +
		"or the UID of a CardDAV resource mapped to the person. Returns a conflict when one remote UID maps to " +
		"different people."
	addPersonUIDParameter(&getByUID)
	getByUID.Responses = apiwire.JSONResponsesFor[store.Person](api)
	apiwire.AddErrorResponses(api, getByUID.Responses, http.StatusBadRequest, http.StatusNotFound,
		http.StatusConflict, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, getByUID, resolve.bind((*Handler).handleGetPersonByUID))

	patch := apiwire.NewOperation("patchPerson", http.MethodPatch, "/people/{id}", "Update a durable person's display name")
	AddPersonIDParameter(&patch)
	addPersonIfMatchParameter(&patch)
	patch.RequestBody = apiwire.JSONRequestBodyFor[PatchPersonRequest](api)
	patch.Responses = apiwire.JSONResponsesFor[store.Person](api)
	addPersonETagHeader(patch.Responses[apiwire.HTTPStatusKey(http.StatusOK)])
	apiwire.AddErrorResponses(api, patch.Responses, http.StatusConflict, http.StatusNotFound,
		http.StatusPreconditionRequired, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, patch, resolve.bind((*Handler).handlePatchPerson))

	remove := apiwire.NewOperation("deletePerson", http.MethodDelete, "/people/{id}", "Delete a durable person profile")
	remove.Description = "Deletion is permanent: the person's participant bindings are removed and its vCard UID " +
		"is retired forever. Re-promoting the same cluster afterwards creates a new person with a new UID."
	AddPersonIDParameter(&remove)
	addPersonIfMatchParameter(&remove)
	remove.Responses = apiwire.RawHumaResponses(http.StatusNoContent)
	remove.Responses["default"] = apiwire.ErrorResponseFor(api)
	apiwire.AddErrorResponses(api, remove.Responses, http.StatusBadRequest, http.StatusUnauthorized,
		http.StatusConflict, http.StatusNotFound, http.StatusPreconditionRequired,
		http.StatusInternalServerError, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, remove, resolve.bind((*Handler).handleDeletePerson))
}

func (s *Handler) handleCreatePerson(w http.ResponseWriter, r *http.Request) {
	profiles, ok := s.personProfileStore(w)
	if !ok {
		return
	}
	var request CreatePersonRequest
	if !DecodePersonRequest(w, r, &request) {
		return
	}
	if request.ParticipantID <= 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_participant_id", "participant_id must be a positive integer")
		return
	}
	person, created, err := profiles.CreatePersonFromParticipantWithDisplayNameSourceContext(
		r.Context(), request.ParticipantID, request.DisplayName, request.Source,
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

func (s *Handler) handleDeletePerson(w http.ResponseWriter, r *http.Request) {
	profiles, ok := s.personProfileStore(w)
	if !ok {
		return
	}
	id, ok := PersonProfileID(w, r)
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

func (s *Handler) handleGetPersonProfile(w http.ResponseWriter, r *http.Request) {
	profiles, ok := s.personProfileStore(w)
	if !ok {
		return
	}
	id, ok := PersonProfileID(w, r)
	if !ok {
		return
	}
	person, err := profiles.GetPersonContext(r.Context(), id)
	if err != nil {
		s.writePersonError(w, err)
		return
	}
	s.FillSenderCeiling(r.Context(), person)
	writePerson(w, http.StatusOK, person)
}

func (s *Handler) handleGetPersonByUID(w http.ResponseWriter, r *http.Request) {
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
	s.FillSenderCeiling(r.Context(), person)
	writePerson(w, http.StatusOK, person)
}

func (s *Handler) handleListPeople(w http.ResponseWriter, r *http.Request) {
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

func (s *Handler) handleDirectoryPeople(w http.ResponseWriter, r *http.Request) {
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
		s.WriteDirectoryPeopleError(w, err)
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

func (s *Handler) WriteDirectoryPeopleError(w http.ResponseWriter, err error) {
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
		s.Logger.Error("directory people query failed", "error", err)
		apiwire.WriteError(w, http.StatusServiceUnavailable, "directory_unavailable", "Directory is unavailable")
	}
}

func (s *Handler) handlePatchPerson(w http.ResponseWriter, r *http.Request) {
	profiles, ok := s.personProfileStore(w)
	if !ok {
		return
	}
	id, ok := PersonProfileID(w, r)
	if !ok {
		return
	}
	revision, ok := personIfMatch(w, r, id)
	if !ok {
		return
	}
	var request PatchPersonRequest
	fields, ok := DecodePersonRequestFields(w, r, &request)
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
	person, err := profiles.UpdatePersonDisplayNameWithSourceContext(r.Context(), id, revision, displayName, request.Source)
	if err != nil {
		s.writePersonError(w, err)
		return
	}
	// The rename has committed. Refresh the cache before subsequent people
	// queries, while retaining the mutation result if refresh fails.
	s.RefreshIdentityCache(r.Context())
	writePerson(w, http.StatusOK, person)
}

func (s *Handler) personProfileStore(w http.ResponseWriter) (PersonProfileStore, bool) {
	profiles, ok := s.Store.(PersonProfileStore)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "persons_unavailable", "Person profiles are unavailable")
	}
	return profiles, ok
}

func (s *Handler) writePersonError(w http.ResponseWriter, err error) {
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
		message := "Another profile still references this person"
		if refErr, ok := errors.AsType[*store.PersonReferencedError](err); ok {
			message = refErr.DetailMessage()
		}
		apiwire.WriteError(w, http.StatusConflict, "person_referenced", message)
	case errors.Is(err, store.ErrPersonCardDAVPublished):
		apiwire.WriteError(w, http.StatusConflict, "person_carddav_published",
			"Unpublish this person from CardDAV before deleting it")
	case errors.Is(err, store.ErrPersonMergeActive):
		apiwire.WriteError(w, http.StatusConflict, "person_merge_active",
			"Split the person's active merge lineage before deleting this profile")
	case errors.Is(err, ledger.ErrDispatchInProgress):
		apiwire.WriteError(w, http.StatusConflict, "person_enrichment_dispatch_in_progress",
			"Person enrichment is being sent; retry the change after it finishes")
	case errors.Is(err, store.ErrParticipantNotFound), errors.Is(err, store.ErrInvalidParticipantID):
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_participant_id", err.Error())
	case errors.Is(err, store.ErrInvalidPersonNameText), errors.Is(err, store.ErrInvalidProvenance):
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_profile_value", err.Error())
	default:
		s.Logger.Error("person profile operation failed", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "person_profile_failed", "Person profile operation failed")
	}
}

func writePerson(w http.ResponseWriter, status int, person *store.Person) {
	w.Header().Set(apiwire.ETagHeaderName, PersonETag(*person))
	w.Header().Set("Cache-Control", "no-store")
	if status == http.StatusCreated {
		w.Header().Set("Location", PeoplePath+"/"+strconv.FormatInt(person.ID, 10))
	}
	apiwire.WriteJSON(w, status, person)
}

func AddPersonIDParameter(operation *huma.Operation) {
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

func PersonProfileID(w http.ResponseWriter, r *http.Request) (int64, bool) {
	id, err := strconv.ParseInt(r.PathValue("id"), 10, 64)
	if err != nil || id <= 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_person_id", "Person ID must be a positive integer")
		return 0, false
	}
	return id, true
}

func PersonETag(person store.Person) string {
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

func DecodePersonRequest(w http.ResponseWriter, r *http.Request, target any) bool {
	return apiwire.DecodeEntityRequest(w, r, target, "person")
}

func DecodePersonRequestFields(
	w http.ResponseWriter, r *http.Request, target any,
) (map[string]jsontext.Value, bool) {
	return apiwire.DecodeEntityRequestFields(w, r, target, "person")
}
