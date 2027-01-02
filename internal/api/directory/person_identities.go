package directory

import (
	"context"
	"net/http"

	"github.com/danielgtaylor/huma/v2"

	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/store"
)

// PersonIdentityStore lists the archived participant identities currently
// bound to a durable person.
type PersonIdentityStore interface {
	ListPersonIdentitiesContext(ctx context.Context, personID int64) ([]PersonIdentity, error)
}

// PersonIdentity is one archived identity of a person. Only email addresses
// are supported draft recipients.
type PersonIdentity struct {
	ParticipantID int64  `json:"participant_id" doc:"Bound participant ID holding this identity"`
	Kind          string `json:"kind" doc:"Identity kind, such as email, phone, or a chat service"`
	Value         string `json:"value" doc:"Archived value; a supported email is ready to pass as a draft recipient"`
	Supported     bool   `json:"supported" doc:"Whether the value can be a draft recipient"`
}

type PersonIdentitiesResponse struct {
	PersonID   int64            `json:"person_id"`
	Identities []PersonIdentity `json:"identities"`
}

func (resolve Routes) RegisterPersonIdentityRoutes(api huma.API) {
	list := apiwire.NewOperation("listPersonIdentities", http.MethodGet, "/people/{id}/identities",
		"List a durable person's archived identities")
	list.Description = "Lists the identities of the person's current participants. Email addresses are " +
		"supported draft recipients; phone numbers and chat identifiers are not. " +
		"Curated contact points and postal addresses are not listed."
	AddPersonIDParameter(&list)
	list.Responses = apiwire.JSONResponsesFor[PersonIdentitiesResponse](api)
	apiwire.AddErrorResponses(api, list.Responses, http.StatusBadRequest, http.StatusNotFound, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, list, resolve.bind((*Handler).handleListPersonIdentities))

	unbind := apiwire.NewOperation("unbindPersonIdentity", http.MethodDelete, "/people/{id}/identities/{participant_id}",
		"Unbind an archived participant from a durable person")
	unbind.Description = "Detaches one participant from the person profile, cuts its identity links to the " +
		"remaining participants without splitting the remaining cluster, and rejects accepted match candidates " +
		"across the cut so future sweeps do not re-link it automatically."
	AddPersonIDParameter(&unbind)
	unbind.Parameters = append(unbind.Parameters, &huma.Param{
		Name: "participant_id", In: apiwire.PathKey, Required: true, Description: "Bound participant ID",
		Schema: &huma.Schema{Type: huma.TypeInteger, Format: apiwire.FormatInt64},
	})
	addPersonIfMatchParameter(&unbind)
	unbind.Responses = apiwire.JSONResponsesFor[store.Person](api)
	addPersonETagHeader(unbind.Responses[apiwire.HTTPStatusKey(http.StatusOK)])
	apiwire.AddErrorResponses(api, unbind.Responses, http.StatusBadRequest, http.StatusConflict,
		http.StatusNotFound, http.StatusPreconditionRequired, http.StatusInternalServerError,
		http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, unbind, resolve.bind((*Handler).handleUnbindPersonIdentity))
}

func (s *Handler) handleListPersonIdentities(w http.ResponseWriter, r *http.Request) {
	identities, ok := s.Store.(PersonIdentityStore)
	if !ok {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "persons_unavailable", "Person profiles are unavailable")
		return
	}
	id, ok := PersonProfileID(w, r)
	if !ok {
		return
	}
	rows, err := identities.ListPersonIdentitiesContext(r.Context(), id)
	if err != nil {
		s.writePersonError(w, err)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	apiwire.WriteJSON(w, http.StatusOK, PersonIdentitiesResponse{PersonID: id, Identities: rows})
}

func (s *Handler) handleUnbindPersonIdentity(w http.ResponseWriter, r *http.Request) {
	profiles, ok := s.personProfileStore(w)
	if !ok {
		return
	}
	personID, ok := PersonProfileID(w, r)
	if !ok {
		return
	}
	participantID, ok := personMergePositivePathID(
		w, r, "participant_id", "invalid_participant_id", "Participant ID",
	)
	if !ok {
		return
	}
	revision, ok := personIfMatch(w, r, personID)
	if !ok {
		return
	}
	person, err := profiles.UnbindPersonParticipantContext(r.Context(), personID, participantID, revision)
	if err != nil {
		s.writePersonError(w, err)
		return
	}
	s.RefreshIdentityCache(r.Context())
	writePerson(w, http.StatusOK, person)
}
