// Package apitest shares HTTP assertions and fixtures between API integration suites.
package apitest

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/store"
)

func MustParticipant(t *testing.T, st *store.Store, email, name, domain string) int64 {
	t.Helper()
	participantID, err := st.EnsureParticipant(email, name, domain)
	require.NoError(t, err)
	return participantID
}

func MustPerson(t *testing.T, st *store.Store, email, name string) *store.Person {
	t.Helper()
	participantID := MustParticipant(t, st, email, name, "example.com")
	person, _, err := st.CreatePersonFromParticipant(participantID)
	require.NoError(t, err)
	return person
}

func MustDirectoryPerson(
	t *testing.T,
	st *store.Store,
	displayName, email, category, organizationName string,
	active bool,
) *store.Person {
	t.Helper()
	participantID, err := st.EnsureParticipantByIdentifier("email", email, displayName)
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipantContext(t.Context(), participantID)
	require.NoError(t, err)
	person, err = st.UpdatePersonDisplayNameContext(t.Context(), person.ID, person.Revision, &displayName)
	require.NoError(t, err)
	_, err = st.AddPersonContactPointContext(t.Context(), person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: email,
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	_, err = st.AddPersonCategoryContext(t.Context(), person.ID, store.PersonCategoryInput{
		OriginalValue: category, Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	organization, err := st.CreateOrganizationContext(t.Context(), store.OrganizationInput{
		Name: organizationName, Kind: store.OrganizationKindCompany,
	})
	require.NoError(t, err)
	_, err = st.AddEmploymentContext(t.Context(), store.EmploymentInput{
		PersonID: person.ID, OrganizationID: organization.ID, Source: store.ProvenanceUser,
	})
	require.NoError(t, err)
	if active {
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO person_contact_state (
			person_id, last_contact_channel, last_contact_at, interaction_count
		) VALUES (?, 'email', CURRENT_TIMESTAMP, 1)`), person.ID)
		require.NoError(t, err)
	}
	return person
}

// DecodeErrorEnvelope decodes a response body as the standard error envelope and
// asserts it carries error+message and no huma $schema field.
func DecodeErrorEnvelope(t *testing.T, w *httptest.ResponseRecorder) apiwire.ErrorResponse {
	t.Helper()
	assert.Contains(t, w.Header().Get("Content-Type"), "application/json",
		"error responses must be JSON")

	var raw map[string]jsontext.Value
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &raw),
		"error body must be JSON object: %s", w.Body.String())
	_, hasSchema := raw["$schema"]
	assert.False(t, hasSchema, "error envelope must not carry $schema: %s", w.Body.String())

	var env apiwire.ErrorResponse
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &env), "decode error envelope")
	assert.NotEmpty(t, env.Error, "error code present")
	assert.NotEmpty(t, env.Message, "error message present")
	return env
}
