package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func newInstructionAPIFixture(t *testing.T) (*Server, *store.Store, *store.Person) {
	t.Helper()
	st := testutil.NewTestStore(t)
	participant, err := st.EnsureParticipantByIdentifier("email", "alice@example.com", "alice")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipant(participant)
	require.NoError(t, err)
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Store: st, Logger: testLogger()})
	return srv, st, person
}
func TestPersonInstructionsHTTPOwnerRoundTrip(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	srv, st, person := newInstructionAPIFixture(t)
	path := fmt.Sprintf("/api/v1/people/%d/instructions", person.ID)
	added := doRequest(t, srv.Router(), http.MethodPost, path, []byte(`{"kind":"address_as","text":"call me Vee","value":"Vee"}`), nil)
	require.Equal(http.StatusCreated, added.Code, added.Body.String())
	var row store.PersonInstruction
	require.NoError(json.Unmarshal(added.Body.Bytes(), &row))
	require.Positive(row.ID)
	assert.Equal("no-store", added.Header().Get("Cache-Control"))
	listed := doRequest(t, srv.Router(), http.MethodGet, path, nil, nil)
	require.Equal(http.StatusOK, listed.Code, listed.Body.String())
	var list struct {
		Instructions []store.PersonInstruction `json:"instructions"`
	}
	require.NoError(json.Unmarshal(listed.Body.Bytes(), &list))
	require.Len(list.Instructions, 1)
	assert.Equal(row.ID, list.Instructions[0].ID)
	got := doRequest(t, srv.Router(), http.MethodGet, fmt.Sprintf("/api/v1/person-instructions/%d", row.ID), nil, nil)
	require.Equal(http.StatusOK, got.Code, got.Body.String())
	proposal, err := st.AddPersonInstructionContext(t.Context(), store.PersonInstructionInput{PersonID: person.ID, Kind: personfacts.InstructionKindAddressAs, Text: "Call me Val!", ValueText: "Val", Actor: "owner"})
	require.NoError(err)
	unsure := doRequest(t, srv.Router(), http.MethodPost, fmt.Sprintf("/api/v1/person-instructions/%d/decisions", proposal.ID), []byte(`{"action":"unsure","expected_revision":1}`), nil)
	require.Equal(http.StatusOK, unsure.Code, unsure.Body.String())
	var unsureResult store.PersonInstructionDecisionResult
	require.NoError(json.Unmarshal(unsure.Body.Bytes(), &unsureResult))
	assert.Equal(personfacts.InstructionStatusActive, unsureResult.Instruction.Status)
	assert.Equal(personfacts.InstructionReviewUnsure, unsureResult.Instruction.ReviewState)
	proposalID := proposal.ID
	reviewed := doRequest(t, srv.Router(), http.MethodGet, "/api/v1/person-instructions/review?limit=10", nil, nil)
	require.Equal(http.StatusOK, reviewed.Code, reviewed.Body.String())
	assert.Contains(reviewed.Body.String(), "unsure")
	decided := doRequest(t, srv.Router(), http.MethodPost, fmt.Sprintf("/api/v1/person-instructions/%d/decisions", proposalID), []byte(`{"action":"confirm","expected_revision":2,"edit":{"text":"call me Vale","value":"Vale"}}`), nil)
	require.Equal(http.StatusOK, decided.Code, decided.Body.String())
	var result store.PersonInstructionDecisionResult
	require.NoError(json.Unmarshal(decided.Body.Bytes(), &result))
	assert.Equal(personfacts.InstructionStatusActive, result.Instruction.Status)
	assert.Equal([]store.PersonInstructionFollowOn{{Kind: "save_nickname", Value: "Vale"}}, result.FollowOns)
	rejected := doRequest(t, srv.Router(), http.MethodPost, fmt.Sprintf("/api/v1/person-instructions/%d/decisions", proposalID), []byte(`{"action":"reject","expected_revision":3}`), nil)
	require.Equal(http.StatusOK, rejected.Code, rejected.Body.String())
	var rejectedResult store.PersonInstructionDecisionResult
	require.NoError(json.Unmarshal(rejected.Body.Bytes(), &rejectedResult))
	assert.Equal(personfacts.InstructionStatusRejected, rejectedResult.Instruction.Status)
	// Person-scoped topic instructions have required but empty scope and value fields.
	topic := doRequest(t, srv.Router(), http.MethodPost, path, []byte(`{"kind":"topic","text":"Avoid work discussions"}`), nil)
	require.Equal(http.StatusCreated, topic.Code, topic.Body.String())
	var clientRow generated.PersonInstruction
	require.NoError(json.Unmarshal(topic.Body.Bytes(), &clientRow))
	assert.Empty(clientRow.ScopeKey)
	assert.Empty(clientRow.ValueText)
	require.NoError(clientRow.Validate())
}
func TestPersonInstructionsHTTPMapsErrors(t *testing.T) {
	assert := assert.New(t)
	srv, st, person := newInstructionAPIFixture(t)
	path := fmt.Sprintf("/api/v1/people/%d/instructions", person.ID)
	invalid := doRequest(t, srv.Router(), http.MethodPost, path, []byte(`{"kind":"topic","text":"bad\u0000text"}`), nil)
	assert.Equal(http.StatusBadRequest, invalid.Code, invalid.Body.String())
	assert.Contains(invalid.Body.String(), "instruction_invalid")
	missing := doRequest(t, srv.Router(), http.MethodPost, "/api/v1/people/999999/instructions", []byte(`{"kind":"topic","text":"avoid work"}`), nil)
	assert.Equal(http.StatusNotFound, missing.Code, missing.Body.String())
	row, err := st.AddPersonInstructionContext(t.Context(), store.PersonInstructionInput{PersonID: person.ID, Kind: personfacts.InstructionKindTopic, Text: "avoid work", Actor: "owner"})
	require.NoError(t, err)
	stale := doRequest(t, srv.Router(), http.MethodPost, fmt.Sprintf("/api/v1/person-instructions/%d/decisions", row.ID), []byte(`{"action":"revoke","expected_revision":99}`), nil)
	assert.Equal(http.StatusConflict, stale.Code, stale.Body.String())
	assert.Contains(stale.Body.String(), "instruction_conflict")
	unavailable, _ := newTestServerWithMockStore(t)
	response := doRequest(t, unavailable.Router(), http.MethodGet, "/api/v1/person-instructions/review", nil, nil)
	assert.Equal(http.StatusServiceUnavailable, response.Code, response.Body.String())
}

func TestPersonInstructionsHTTPExplicitExpiredStatus(t *testing.T) {
	srv, st, person := newInstructionAPIFixture(t)
	path := fmt.Sprintf("/api/v1/people/%d/instructions", person.ID)
	input := []byte(`{"kind":"timing","text":"No morning calls"}`)
	added := doRequest(t, srv.Router(), http.MethodPost, path, input, nil)
	require.Equal(t, http.StatusCreated, added.Code, added.Body.String())
	var first store.PersonInstruction
	require.NoError(t, json.Unmarshal(added.Body.Bytes(), &first))
	// Advance the stored deadline to model time passing without a real-time wait.
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE person_instructions SET valid_from=?,valid_until=? WHERE id=?`), time.Now().UTC().Add(-2*time.Hour), time.Now().UTC().Add(-time.Hour), first.ID)
	require.NoError(t, err)
	// Reusing the key invokes the normal lazy-expiry transition.
	added = doRequest(t, srv.Router(), http.MethodPost, path, input, nil)
	require.Equal(t, http.StatusCreated, added.Code, added.Body.String())
	var elapsed store.PersonInstruction
	require.NoError(t, json.Unmarshal(added.Body.Bytes(), &elapsed))
	added = doRequest(t, srv.Router(), http.MethodPost, path, []byte(`{"kind":"timing","text":"No evening calls"}`), nil)
	require.Equal(t, http.StatusCreated, added.Code, added.Body.String())
	var live store.PersonInstruction
	require.NoError(t, json.Unmarshal(added.Body.Bytes(), &live))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE person_instructions SET valid_from=?,valid_until=? WHERE id=?`), time.Now().UTC().Add(-2*time.Hour), time.Now().UTC().Add(-time.Hour), elapsed.ID)
	require.NoError(t, err)
	for _, tc := range []struct {
		query string
		ids   []int64
	}{
		{"status=expired", []int64{first.ID}},
		{"status=active", []int64{live.ID}},
		{"status=active,expired", []int64{first.ID, live.ID}},
		{"status=active&include_expired=true", []int64{elapsed.ID, live.ID}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			listed := doRequest(t, srv.Router(), http.MethodGet, path+"?"+tc.query, nil, nil)
			require.Equal(t, http.StatusOK, listed.Code, listed.Body.String())
			var list struct {
				Instructions []store.PersonInstruction `json:"instructions"`
			}
			require.NoError(t, json.Unmarshal(listed.Body.Bytes(), &list))
			ids := make([]int64, 0, len(list.Instructions))
			for _, row := range list.Instructions {
				ids = append(ids, row.ID)
			}
			assert.Equal(t, tc.ids, ids)
		})
	}
}
