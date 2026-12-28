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

func MustPerson(t *testing.T, st *store.Store, email, name string) *store.Person {
	t.Helper()
	participantID, err := st.EnsureParticipant(email, name, "example.com")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipant(participantID)
	require.NoError(t, err)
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
