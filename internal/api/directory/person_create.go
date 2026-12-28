package directory

import (
	"context"
	"errors"
	"net/http"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/store"
)

// StandalonePersonStore creates curated people independently of participants.
type StandalonePersonStore interface {
	CreateStandalonePersonContext(ctx context.Context, input store.PersonCreateInput) (*store.Person, error)
}

func (resolve Routes) RegisterStandalonePersonRoute(api huma.API) {
	op := apiwire.NewOperation("createStandalonePerson", http.MethodPost, "/people/create",
		"Create a person without message participants")
	op.Description = "Creates a durable profile with a new vCard UID and user-curated contact data. " +
		"With if_exists=return, returns a single matching person without updating it; otherwise refuses existing contacts. " +
		"A title requires an organization. Does not publish to CardDAV."
	op.RequestBody = apiwire.JSONRequestBodyFor[store.PersonCreateInput](api)
	op.Responses = apiwire.JSONResponsesFor[store.Person](api, http.StatusCreated, http.StatusOK)
	addPersonETagHeader(op.Responses[apiwire.HTTPStatusKey(http.StatusOK)])
	addPersonETagHeader(op.Responses[apiwire.HTTPStatusKey(http.StatusCreated)])
	apiwire.AddErrorResponses(api, op.Responses, http.StatusBadRequest, http.StatusConflict, http.StatusServiceUnavailable)
	op.Responses[apiwire.HTTPStatusKey(http.StatusConflict)] = apiwire.JSONResponsesFor[PersonCreateErrorResponse](api, http.StatusConflict)[apiwire.HTTPStatusKey(http.StatusConflict)]
	apiwire.RegisterRawRoute(api, op, resolve.bind((*Handler).handleCreateStandalonePerson))
}

func (s *Handler) handleCreateStandalonePerson(w http.ResponseWriter, r *http.Request) {
	creator, ok := s.Store.(StandalonePersonStore)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "person_profiles_unavailable", "Person creation is unavailable")
		return
	}
	var input store.PersonCreateInput
	if !DecodePersonRequest(w, r, &input) {
		return
	}
	person, err := creator.CreateStandalonePersonContext(r.Context(), input)
	var ambiguous *store.PersonAmbiguousError
	var participant *store.PersonMatchesParticipantError
	switch {
	case errors.Is(err, store.ErrPersonCreateInvalid):
		apiwire.WriteError(w, http.StatusBadRequest, "invalid_person", err.Error())
	case errors.As(err, &ambiguous):
		apiwire.WriteJSON(w, http.StatusConflict, PersonCreateErrorResponse{Error: store.PersonCreateCodeAmbiguous, Message: err.Error(), Details: ambiguous})
	case errors.As(err, &participant):
		apiwire.WriteJSON(w, http.StatusConflict, PersonCreateErrorResponse{Error: store.PersonCreateCodeMatchesParticipant, Message: err.Error(), Details: participant})
	case errors.Is(err, store.ErrPersonContactExists):
		apiwire.WriteError(w, http.StatusConflict, "person_contact_exists", err.Error())
	case err != nil:
		s.writePersonError(w, err)
	default:
		status := http.StatusCreated
		if person.Ensure != nil && person.Ensure.Status == store.PersonEnsureMatchedExisting {
			status = http.StatusOK
		}
		writePerson(w, status, person)
	}
}

// PersonCreateErrorResponse preserves the existing error body and adds
// resolution details only for return-mode conflicts.
type PersonCreateErrorResponse struct {
	Error   string `json:"error"`
	Message string `json:"message,omitempty"`
	Details any    `json:"details,omitempty"`
}
