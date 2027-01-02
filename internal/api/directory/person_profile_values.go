package directory

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"io"
	"mime"
	"net/http"
	"strconv"
	"strings"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/enrichment/ledger"
)

const MaxPersonProfilePatchBytes = 12 << 20

type PersonProfileValueStore interface {
	GetPersonProfileContext(ctx context.Context, personID int64) (*store.PersonProfile, error)
	ApplyPersonProfilePatchContext(
		ctx context.Context,
		personID, expectedRevision int64,
		patch store.PersonProfilePatch,
	) (*store.PersonProfile, error)
	GetPersonProfileHistoryContext(
		ctx context.Context, personID int64,
	) (*store.PersonProfileHistory, error)
	ReadPersonMediaDataContext(
		ctx context.Context, personID, mediaID int64,
	) ([]byte, string, error)
}

// StructuredPersonProfile gives the aggregate store model a distinct OpenAPI
// component name. The query package already exports an unrelated
// PersonProfile, and huma component names are package-agnostic.
type StructuredPersonProfile store.PersonProfile

// ValueEnvelopeInput is the client-writable part of store.ValueEnvelope.
// Database IDs and transaction timestamps are response-only fields, so the
// PATCH schema must not require clients to fabricate them.
type ValueEnvelopeInput store.ValueEnvelopeInput

type PersonProfilePatchRequest struct {
	Source        store.Provenance                `json:"source,omitzero" enum:"user,enrichment" doc:"Provenance of profile removals; defaults to user"`
	Names         *PersonNamePatchRequest         `json:"names,omitzero" nullable:"false"`
	ContactPoints *PersonContactPointPatchRequest `json:"contact_points,omitzero" nullable:"false"`
	Addresses     *PersonAddressPatchRequest      `json:"addresses,omitzero" nullable:"false"`
	Dates         *PersonDatePatchRequest         `json:"dates,omitzero" nullable:"false"`
	Categories    *PersonCategoryPatchRequest     `json:"categories,omitzero" nullable:"false"`
	Media         *PersonMediaPatchRequest        `json:"media,omitzero" nullable:"false"`
}

type PersonNamePatchRequest struct {
	Add       []PersonNameInputRequest `json:"add,omitempty"`
	Supersede []int64                  `json:"supersede,omitempty"`
}

type PersonNameInputRequest struct {
	NameKind          store.PersonNameKind `json:"name_kind"`
	Formatted         *string              `json:"formatted,omitzero" nullable:"false"`
	FamilyName        *string              `json:"family_name,omitzero" nullable:"false"`
	GivenName         *string              `json:"given_name,omitzero" nullable:"false"`
	AdditionalNames   *string              `json:"additional_names,omitzero" nullable:"false"`
	HonorificPrefixes *string              `json:"honorific_prefixes,omitzero" nullable:"false"`
	HonorificSuffixes *string              `json:"honorific_suffixes,omitzero" nullable:"false"`
	SecondarySurname  *string              `json:"secondary_surname,omitzero" nullable:"false"`
	Generation        *string              `json:"generation,omitzero" nullable:"false"`
	Language          *string              `json:"language,omitzero" nullable:"false"`
	Script            *string              `json:"script,omitzero" nullable:"false"`
	PhoneticSystem    *string              `json:"phonetic_system,omitzero" nullable:"false"`
	PhoneticScript    *string              `json:"phonetic_script,omitzero" nullable:"false"`
	SortAs            *string              `json:"sort_as,omitzero" nullable:"false"`
	IsDerived         bool                 `json:"is_derived,omitzero"`
	OriginalValue     string               `json:"original_value,omitempty"`
	Envelope          ValueEnvelopeInput   `json:"envelope"`
}

type PersonContactPointPatchRequest struct {
	Add       []PersonContactPointInputRequest `json:"add,omitempty"`
	Supersede []int64                          `json:"supersede,omitempty"`
}

type PersonContactPointInputRequest struct {
	AddressKind   store.ContactAddressKind `json:"address_kind"`
	ServiceSlug   *string                  `json:"service_slug,omitzero" nullable:"false"`
	ScopeKind     *string                  `json:"scope_kind,omitzero" nullable:"false"`
	ScopeValue    *string                  `json:"scope_value,omitzero" nullable:"false"`
	OriginalValue string                   `json:"original_value"`
	URI           *string                  `json:"uri,omitzero" nullable:"false"`
	Envelope      ValueEnvelopeInput       `json:"envelope"`
}

type PersonAddressPatchRequest struct {
	Add       []PersonAddressInputRequest `json:"add,omitempty"`
	Supersede []int64                     `json:"supersede,omitempty"`
}

type PersonAddressInputRequest struct {
	AddressKind        store.PersonAddressKind `json:"address_kind"`
	PostOfficeBox      *string                 `json:"post_office_box,omitzero" nullable:"false"`
	ExtendedAddress    *string                 `json:"extended_address,omitzero" nullable:"false"`
	StreetAddress      *string                 `json:"street_address,omitzero" nullable:"false"`
	Locality           *string                 `json:"locality,omitzero" nullable:"false"`
	Region             *string                 `json:"region,omitzero" nullable:"false"`
	PostalCode         *string                 `json:"postal_code,omitzero" nullable:"false"`
	CountryName        *string                 `json:"country_name,omitzero" nullable:"false"`
	ExtendedComponents *string                 `json:"extended_components,omitzero" nullable:"false"`
	FreeText           *string                 `json:"free_text,omitzero" nullable:"false"`
	Label              *string                 `json:"label,omitzero" nullable:"false"`
	GeoURI             *string                 `json:"geo_uri,omitzero" nullable:"false"`
	Timezone           *string                 `json:"timezone,omitzero" nullable:"false"`
	CountryCode        *string                 `json:"country_code,omitzero" nullable:"false"`
	PlaceURI           *string                 `json:"place_uri,omitzero" nullable:"false"`
	OriginalValue      string                  `json:"original_value,omitempty"`
	Envelope           ValueEnvelopeInput      `json:"envelope"`
}

type PersonDatePatchRequest struct {
	Add       []PersonDateInputRequest `json:"add,omitempty"`
	Supersede []int64                  `json:"supersede,omitempty"`
}

type PersonDateInputRequest struct {
	DateKind      store.PersonDateKind `json:"date_kind"`
	Label         *string              `json:"label,omitzero" nullable:"false"`
	Date          store.PartialDate    `json:"date,omitzero"`
	DateText      *string              `json:"date_text,omitzero" nullable:"false"`
	CalendarScale *string              `json:"calendar_scale,omitzero" nullable:"false"`
	OriginalValue string               `json:"original_value,omitempty"`
	Envelope      ValueEnvelopeInput   `json:"envelope"`
}

type PersonCategoryPatchRequest struct {
	Add       []PersonCategoryInputRequest `json:"add,omitempty"`
	Supersede []int64                      `json:"supersede,omitempty"`
}

type PersonCategoryInputRequest struct {
	OriginalValue string             `json:"original_value"`
	Envelope      ValueEnvelopeInput `json:"envelope"`
}

type PersonMediaPatchRequest struct {
	Add       []PersonMediaInputRequest `json:"add,omitempty"`
	Supersede []int64                   `json:"supersede,omitempty"`
}

type PersonMediaInputRequest struct {
	MediaKind     store.PersonMediaKind `json:"media_kind"`
	MediaType     *string               `json:"media_type,omitzero" nullable:"false"`
	URI           *string               `json:"uri,omitzero" nullable:"false"`
	Data          []byte                `json:"data,omitempty"`
	OriginalValue string                `json:"original_value,omitempty"`
	Envelope      ValueEnvelopeInput    `json:"envelope"`
}

func (resolve Routes) RegisterPersonProfileValueRoutes(api huma.API) {
	get := apiwire.NewOperation(
		"getPersonStructuredProfile", http.MethodGet, "/people/{id}/profile",
		"Get a person's current structured profile",
	)
	get.Description = "Returns only current structured values at one person revision. " +
		"Superseded values and archive observations are available from the separate history endpoint."
	AddPersonIDParameter(&get)
	get.Responses = apiwire.JSONResponsesFor[StructuredPersonProfile](api)
	addPersonETagHeader(get.Responses[apiwire.HTTPStatusKey(http.StatusOK)])
	apiwire.AddErrorResponses(api, get.Responses, http.StatusBadRequest, http.StatusNotFound,
		http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, get, resolve.bind((*Handler).handleGetPersonStructuredProfile))

	patch := apiwire.NewOperation(
		"patchPersonStructuredProfile", http.MethodPatch, "/people/{id}/profile",
		"Atomically patch a person's structured profile",
	)
	patch.Description = "Applies up to 200 explicit adds and supersedes atomically under If-Match. " +
		"One patch advances the person revision once. Superseding closes world and transaction time without deletion."
	AddPersonIDParameter(&patch)
	addPersonIfMatchParameter(&patch)
	patch.RequestBody = apiwire.JSONRequestBodyFor[PersonProfilePatchRequest](api)
	patch.Responses = apiwire.JSONResponsesFor[StructuredPersonProfile](api)
	addPersonETagHeader(patch.Responses[apiwire.HTTPStatusKey(http.StatusOK)])
	apiwire.AddErrorResponses(api, patch.Responses, http.StatusBadRequest, http.StatusConflict,
		http.StatusNotFound, http.StatusPreconditionRequired, http.StatusRequestEntityTooLarge,
		http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, patch, resolve.bind((*Handler).handlePatchPersonStructuredProfile))

	history := apiwire.NewOperation(
		"getPersonProfileHistory", http.MethodGet, "/people/{id}/profile/history",
		"Get a person's structured profile history",
	)
	history.Description = "Returns current and superseded structured values plus source-linked observations " +
		"for every participant bound to the person."
	AddPersonIDParameter(&history)
	history.Responses = apiwire.JSONResponsesFor[store.PersonProfileHistory](api)
	apiwire.AddErrorResponses(api, history.Responses, http.StatusBadRequest, http.StatusNotFound,
		http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, history, resolve.bind((*Handler).handleGetPersonProfileHistory))

	mediaContent := apiwire.NewOperation(
		"getPersonProfileMediaContent", http.MethodGet,
		"/people/{id}/profile/media/{media_id}/content",
		"Download stored inline content for one person profile media value",
	)
	mediaContent.Description = "Returns the exact inline bytes stored for one media value. " +
		"URI-only values have no local content and return 404."
	AddPersonIDParameter(&mediaContent)
	mediaContent.Parameters = append(mediaContent.Parameters, apiwire.PathNamedIntegerParam(
		"media_id", "Structured person profile media value ID",
	))
	mediaContent.Responses = apiwire.BinaryResponsesFor(api, "*/*",
		http.StatusBadRequest, http.StatusUnauthorized, http.StatusNotFound,
		http.StatusInternalServerError, http.StatusServiceUnavailable,
	)
	apiwire.RegisterRawRoute(api, mediaContent, resolve.bind((*Handler).handleGetPersonProfileMediaContent))
}

func (s *Handler) handleGetPersonStructuredProfile(w http.ResponseWriter, r *http.Request) {
	profiles, ok := s.personProfileValueStore(w)
	if !ok {
		return
	}
	id, ok := PersonProfileID(w, r)
	if !ok {
		return
	}
	profile, err := profiles.GetPersonProfileContext(r.Context(), id)
	if err != nil {
		s.writePersonProfileValueError(w, err)
		return
	}
	writePersonStructuredProfile(w, http.StatusOK, profile)
}

func (s *Handler) handlePatchPersonStructuredProfile(w http.ResponseWriter, r *http.Request) {
	profiles, ok := s.personProfileValueStore(w)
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
	patch, ok := decodeProfilePatchRequest(w, r)
	if !ok {
		return
	}
	profile, err := profiles.ApplyPersonProfilePatchContext(
		r.Context(), id, revision, patch,
	)
	if err != nil {
		s.writePersonProfileValueError(w, err)
		return
	}
	writePersonStructuredProfile(w, http.StatusOK, profile)
}

func (s *Handler) handleGetPersonProfileHistory(w http.ResponseWriter, r *http.Request) {
	profiles, ok := s.personProfileValueStore(w)
	if !ok {
		return
	}
	id, ok := PersonProfileID(w, r)
	if !ok {
		return
	}
	history, err := profiles.GetPersonProfileHistoryContext(r.Context(), id)
	if err != nil {
		s.writePersonProfileValueError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	apiwire.WriteJSON(w, http.StatusOK, history)
}

func (s *Handler) handleGetPersonProfileMediaContent(w http.ResponseWriter, r *http.Request) {
	profiles, ok := s.personProfileValueStore(w)
	if !ok {
		return
	}
	personID, ok := PersonProfileID(w, r)
	if !ok {
		return
	}
	mediaID, err := strconv.ParseInt(r.PathValue("media_id"), 10, 64)
	if err != nil || mediaID <= 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_profile_media_id",
			"Person profile media ID must be a positive integer")
		return
	}
	data, mediaType, err := profiles.ReadPersonMediaDataContext(
		r.Context(), personID, mediaID,
	)
	if err != nil {
		switch {
		case apiwire.WriteIfContextError(w, err):
			return
		case errors.Is(err, store.ErrProfileValueNotFound):
			apiwire.WriteError(w, http.StatusNotFound, "profile_media_not_found",
				"Person profile media value not found")
		case errors.Is(err, store.ErrPersonMediaNoData):
			apiwire.WriteError(w, http.StatusNotFound, "profile_media_content_unavailable",
				"Person profile media content is not available")
		default:
			s.Logger.Error("person profile media read failed", "error", err,
				"person_id", personID, "media_id", mediaID)
			apiwire.WriteError(w, http.StatusInternalServerError, "person_profile_media_failed",
				"Person profile media content could not be read")
		}
		return
	}
	mediaType = strings.TrimSpace(mediaType)
	if _, _, parseErr := mime.ParseMediaType(mediaType); mediaType == "" || parseErr != nil {
		mediaType = "application/octet-stream"
	}
	w.Header().Set("Content-Type", mediaType)
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	w.Header().Set("Content-Disposition", "attachment")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("Cache-Control", "no-store")
	// #nosec G705 -- Profile media is downloaded as an attachment with MIME sniffing disabled.
	if _, err := w.Write(data); err != nil {
		s.Logger.Error("person profile media write failed", "error", err,
			"person_id", personID, "media_id", mediaID)
	}
}

func (s *Handler) personProfileValueStore(
	w http.ResponseWriter,
) (PersonProfileValueStore, bool) {
	profiles, ok := s.Store.(PersonProfileValueStore)
	if !ok {
		apiwire.WriteError(
			w, http.StatusServiceUnavailable, "profile_values_unavailable",
			"Structured person profile values are unavailable",
		)
	}
	return profiles, ok
}

func (s *Handler) writePersonProfileValueError(w http.ResponseWriter, err error) {
	if apiwire.WriteIfContextError(w, err) {
		return
	}
	switch {
	case errors.Is(err, store.ErrPersonNotFound):
		apiwire.WriteError(w, http.StatusNotFound, "person_profile_not_found", "Person profile not found")
	case errors.Is(err, store.ErrPersonRevisionConflict):
		apiwire.WriteError(w, http.StatusConflict, "person_revision_conflict", "Person profile changed; reload and retry")
	case errors.Is(err, ledger.ErrDispatchInProgress):
		apiwire.WriteError(w, http.StatusConflict, "person_enrichment_dispatch_in_progress",
			"Person enrichment is being sent; retry the profile change after it finishes")
	case errors.Is(err, store.ErrServiceAliasConflict):
		apiwire.WriteError(w, http.StatusConflict, "service_alias_conflict", err.Error())
	case errors.Is(err, store.ErrPersonCategoryDuplicate):
		apiwire.WriteError(w, http.StatusConflict, "person_category_duplicate", err.Error())
	case errors.Is(err, store.ErrPersonProfilePatchTooLarge):
		apiwire.WriteError(w, http.StatusRequestEntityTooLarge, "profile_patch_too_large", err.Error())
	case isPersonProfileValidationError(err):
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_profile_value", err.Error())
	case errors.Is(err, store.ErrProfileValueNotFound):
		apiwire.WriteError(w, http.StatusNotFound, "profile_value_not_found", err.Error())
	default:
		s.Logger.Error("structured person profile operation failed", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "person_profile_failed", "Person profile operation failed")
	}
}

func isPersonProfileValidationError(err error) bool {
	for _, target := range []error{
		store.ErrInvalidProvenance, store.ErrConfidenceScope,
		store.ErrInvalidProfilePref, store.ErrInvalidProfileOrdinal, store.ErrInvalidPartialDate,
		store.ErrInvalidPersonNameKind, store.ErrInvalidPersonNameText, store.ErrPersonNameValueMissing,
		store.ErrInvalidContactAddressKind, store.ErrContactPointValueMissing,
		store.ErrProviderIdentityNotExportable,
		store.ErrInvalidPersonAddressKind, store.ErrPersonAddressValueMissing,
		store.ErrInvalidPersonAddressExtendedComponents,
		store.ErrInvalidPersonDateKind, store.ErrPersonDateValueMissing,
		store.ErrPersonCategoryEmpty, store.ErrInvalidPersonMediaKind,
		store.ErrPersonMediaEmpty, store.ErrPersonMediaTooLarge,
		store.ErrServiceNotFound, store.ErrServiceScopeRequired,
		store.ErrServiceScopeForbidden, store.ErrServiceScopeIncomplete,
		store.ErrNormalizationRejected,
		store.ErrPersonProfilePatchEmpty, store.ErrProfileValueCloseBeforeActive,
	} {
		if errors.Is(err, target) {
			return true
		}
	}
	return false
}

func writePersonStructuredProfile(
	w http.ResponseWriter, status int, profile *store.PersonProfile,
) {
	w.Header().Set(apiwire.ETagHeaderName, PersonETag(profile.Person))
	w.Header().Set("Cache-Control", "no-store")
	apiwire.WriteJSON(w, status, profile)
}

// A patch may contain one 8 MiB inline media value. Base64 expansion plus
// surrounding JSON fits under 12 MiB without raising the shared person cap.
func decodeProfilePatchRequest(
	w http.ResponseWriter, r *http.Request,
) (store.PersonProfilePatch, bool) {
	var patch store.PersonProfilePatch
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, MaxPersonProfilePatchBytes))
	if err != nil {
		if _, ok := errors.AsType[*http.MaxBytesError](err); ok {
			apiwire.WriteError(w, http.StatusRequestEntityTooLarge, "profile_patch_too_large",
				"Person profile patch is too large")
			return patch, false
		}
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid person profile patch")
		return patch, false
	}
	var request PersonProfilePatchRequest
	decoder := jsontext.NewDecoder(bytes.NewReader(body), json.RejectUnknownMembers(true))

	if err := json.UnmarshalDecode(decoder, &request); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid person profile patch: "+err.Error())
		return patch, false
	}
	if err := json.UnmarshalDecode(decoder, &struct{}{}); !errors.Is(err, io.EOF) {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Person profile patch must contain one JSON object")
		return patch, false
	}
	// The request DTO is the OpenAPI allowlist. Transcoding that validated
	// subset keeps runtime acceptance identical to the generated contract
	// while the store retains its response-oriented envelope model.
	encoded, err := json.Marshal(request, json.Deterministic(true))
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid person profile patch")
		return patch, false
	}
	if err := json.Unmarshal(encoded, &patch); err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid person profile patch")
		return patch, false
	}
	return patch, true
}
