package directory

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/store"
)

type CommunicationServiceStore interface {
	ListCommunicationServicesContext(
		ctx context.Context, includeInactive bool,
	) ([]store.CommunicationService, error)
	EnsureCommunicationServiceContext(
		ctx context.Context, input store.CommunicationServiceInput,
	) (*store.CommunicationService, bool, error)
}

type CommunicationServicesResponse struct {
	Services []store.CommunicationService `json:"services"`
}

type CreateCommunicationServiceRequest struct {
	Slug                 string   `json:"slug"`
	DisplayLabel         string   `json:"display_label"`
	Aliases              []string `json:"aliases,omitempty"`
	ScopePolicy          string   `json:"scope_policy" enum:"none,optional,required"`
	DefaultScopeKind     *string  `json:"default_scope_kind,omitzero" nullable:"false"`
	Normalization        string   `json:"normalization" enum:"none,lower,email,phone_e164,strip_at_lower,by_address_kind"`
	NormalizationVersion int      `json:"normalization_version,omitzero"`
	URIScheme            *string  `json:"uri_scheme,omitzero" nullable:"false"`
	ProfileURLTemplate   *string  `json:"profile_url_template,omitzero" nullable:"false"`
}

func (resolve Routes) RegisterCommunicationServiceRoutes(api huma.API) {
	list := apiwire.NewOperation(
		"listCommunicationServices", http.MethodGet, "/communication-services",
		"List communication services",
	)
	list.Description = "Lists the small open service catalog without pagination, including aliases and normalization policy."
	list.Parameters = append(list.Parameters, &huma.Param{
		Name: "include_inactive", In: apiwire.QueryParamLocation,
		Description: "Include inactive catalog entries",
		Schema:      &huma.Schema{Type: huma.TypeBoolean, Default: false},
	})
	list.Responses = apiwire.JSONResponsesFor[CommunicationServicesResponse](api)
	apiwire.AddErrorResponses(api, list.Responses, http.StatusBadRequest, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, list, resolve.bind((*Handler).handleListCommunicationServices))

	create := apiwire.NewOperation(
		"createCommunicationService", http.MethodPost, "/communication-services",
		"Register a communication service",
	)
	create.Description = "Registers an unknown or custom service without a schema migration. Re-registering a slug is idempotent."
	create.RequestBody = apiwire.JSONRequestBodyFor[CreateCommunicationServiceRequest](api)
	create.Responses = apiwire.JSONResponsesFor[store.CommunicationService](api)
	apiwire.AddErrorResponses(api, create.Responses, http.StatusBadRequest, http.StatusConflict,
		http.StatusNotFound, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, create, resolve.bind((*Handler).handleCreateCommunicationService))
}

func (s *Handler) handleListCommunicationServices(w http.ResponseWriter, r *http.Request) {
	servicesStore, ok := s.communicationServiceStore(w)
	if !ok {
		return
	}
	includeInactive, _, err := apiwire.QueryBool(r, "include_inactive")
	if err != nil {
		apiwire.RejectBadParam(w, err)
		return
	}
	services, err := servicesStore.ListCommunicationServicesContext(
		r.Context(), includeInactive,
	)
	if err != nil {
		s.writeCommunicationServiceError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	apiwire.WriteJSON(w, http.StatusOK, CommunicationServicesResponse{Services: services})
}

func (s *Handler) handleCreateCommunicationService(w http.ResponseWriter, r *http.Request) {
	servicesStore, ok := s.communicationServiceStore(w)
	if !ok {
		return
	}
	var request CreateCommunicationServiceRequest
	if !DecodePersonRequest(w, r, &request) {
		return
	}
	if request.NormalizationVersion == 0 {
		request.NormalizationVersion = 1
	}
	service, _, err := servicesStore.EnsureCommunicationServiceContext(
		r.Context(), store.CommunicationServiceInput{
			Slug: request.Slug, DisplayLabel: request.DisplayLabel,
			Aliases: request.Aliases, ScopePolicy: request.ScopePolicy,
			DefaultScopeKind:     request.DefaultScopeKind,
			Normalization:        request.Normalization,
			NormalizationVersion: request.NormalizationVersion,
			URIScheme:            request.URIScheme,
			ProfileURLTemplate:   request.ProfileURLTemplate,
		},
	)
	if err != nil {
		s.writeCommunicationServiceError(w, err)
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, service)
}

func (s *Handler) communicationServiceStore(
	w http.ResponseWriter,
) (CommunicationServiceStore, bool) {
	services, ok := s.Store.(CommunicationServiceStore)
	if !ok {
		apiwire.WriteError(
			w, http.StatusServiceUnavailable, "communication_services_unavailable",
			"Communication services are unavailable",
		)
	}
	return services, ok
}

func (s *Handler) writeCommunicationServiceError(w http.ResponseWriter, err error) {
	if apiwire.WriteIfContextError(w, err) {
		return
	}
	switch {
	case errors.Is(err, store.ErrInvalidServiceSlug),
		errors.Is(err, store.ErrInvalidScopePolicy),
		errors.Is(err, store.ErrInvalidNormalization):
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_communication_service", err.Error())
	case errors.Is(err, store.ErrServiceAliasConflict):
		apiwire.WriteError(w, http.StatusConflict, "service_alias_conflict", err.Error())
	case errors.Is(err, store.ErrServiceNotFound):
		apiwire.WriteError(w, http.StatusNotFound, "communication_service_not_found", err.Error())
	default:
		s.Logger.Error("communication service operation failed", "error", err)
		apiwire.WriteError(w, http.StatusInternalServerError, "communication_service_failed", "Communication service operation failed")
	}
}
