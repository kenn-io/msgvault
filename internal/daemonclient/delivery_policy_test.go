package daemonclient

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

func TestDeliveryPolicyClientRoundTrip(t *testing.T) {
	const read = "/api/v1/people/delivery-policy/read"
	const write = "/api/v1/people/delivery-policy/write"
	type request struct {
		path string
		body json.RawMessage
	}
	var seen []request
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body json.RawMessage
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&body))
		seen = append(seen, request{r.URL.Path, body})
		var input store.DeliveryPolicyWrite
		assert.NoError(t, json.Unmarshal(body, &input))
		w.Header().Set("Content-Type", "application/json")
		if input.SourceID == 99 {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"unknown_source","message":"missing"}`))
			return
		}
		if input.Clear && input.Policy != "" {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":"invalid_policy","message":"invalid clear"}`))
			return
		}
		state := store.DeliveryPolicyState{
			PersonUID: input.PersonUID, Endpoint: input.Endpoint, SourceID: input.SourceID, Domain: input.Domain,
			Revision: 2, EffectivePolicy: store.DeliveryDraftOnly, InheritanceSource: "system_default", Reason: "draft_required",
		}
		if r.URL.Path == read {
			_ = json.NewEncoder(w).Encode(state)
			return
		}
		state.Revision = input.ExpectedRevision + 1
		if !input.Clear {
			state.StoredPolicy, state.EffectivePolicy = &input.Policy, input.Policy
		}
		_ = json.NewEncoder(w).Encode(store.DeliveryPolicyReceipt{After: state})
	}))
	t.Cleanup(server.Close)
	client, err := New(Config{URL: server.URL, APIKey: "test-key", AllowInsecure: true})
	require.NoError(t, err)
	check := func(path, body string) {
		t.Helper()
		require.Len(t, seen, 1)
		assert.Equal(t, path, seen[0].path)
		assert.JSONEq(t, body, string(seen[0].body))
		seen = nil
	}
	for _, tc := range []struct {
		q      store.DeliveryPolicyQuery
		fields string
	}{
		{store.DeliveryPolicyQuery{PersonUID: "uid-1", Endpoint: "alice@example.test"}, `"person_uid":"uid-1","endpoint":"alice@example.test"`},
		{store.DeliveryPolicyQuery{PersonUID: "uid-2"}, `"person_uid":"uid-2"`},
		{store.DeliveryPolicyQuery{SourceID: 42}, `"source_id":42`},
		{store.DeliveryPolicyQuery{Domain: "example.test"}, `"domain":"example.test"`},
	} {
		q := tc.q
		state, err := client.GetDeliveryPolicy(t.Context(), q)
		require.NoError(t, err)
		check(read, "{"+tc.fields+"}")
		assert.Equal(t, q.SourceID, state.SourceID)
		assert.Equal(t, q.Domain, state.Domain)
		assert.Equal(t, q.PersonUID, state.PersonUID)
		assert.Equal(t, q.Endpoint, state.Endpoint)
		assert.Nil(t, state.StoredPolicy)
		w := store.DeliveryPolicyWrite{PersonUID: q.PersonUID, Endpoint: q.Endpoint, SourceID: q.SourceID, Domain: q.Domain,
			ExpectedRevision: state.Revision, Policy: store.DeliverySendAllowed, Reason: "allow"}
		extra := ""
		if q.PersonUID != "" && q.Endpoint == "" {
			w.ScopeAcknowledgement = store.DeliveryPersonAllRoutes
			extra = `,"scope_acknowledgement":"person_all_routes"`
		}
		rec, err := client.SetDeliveryPolicy(t.Context(), w)
		require.NoError(t, err)
		check(write, "{"+tc.fields+extra+`,"expected_revision":2,"policy":"send_allowed","reason":"allow"}`)
		assert.Equal(t, state.Revision+1, rec.After.Revision)
		assert.Equal(t, new(store.DeliverySendAllowed), rec.After.StoredPolicy)
		assert.Equal(t, store.DeliverySendAllowed, rec.After.EffectivePolicy)

		w.ExpectedRevision, w.Policy, w.ScopeAcknowledgement, w.Reason = rec.After.Revision, "", "", "restore"
		cleared, err := client.ClearDeliveryPolicy(t.Context(), w)
		require.NoError(t, err)
		check(write, "{"+tc.fields+`,"expected_revision":3,"clear":true,"reason":"restore"}`)
		assert.Equal(t, rec.After.Revision+1, cleared.After.Revision)
		assert.Nil(t, cleared.After.StoredPolicy)
	}
	_, err = client.ClearDeliveryPolicy(t.Context(), store.DeliveryPolicyWrite{SourceID: 41, ExpectedRevision: 5, Policy: store.DeliveryOff, Reason: "pause"})
	require.Error(t, err)
	check(write, `{"source_id":41,"expected_revision":5,"policy":"off","clear":true,"reason":"pause"}`)
	require.EqualError(t, SafeMCPError(err), "daemon request failed (400, invalid_policy)")
	_, err = client.GetDeliveryPolicy(t.Context(), store.DeliveryPolicyQuery{SourceID: 99})
	require.Error(t, err)
	check(read, `{"source_id":99}`)
	require.EqualError(t, SafeMCPError(err), "daemon request failed (404, unknown_source)")
	require.EqualError(t, SafeMCPError(&APIError{Status: http.StatusBadRequest, Code: "source_retired"}), "daemon request failed (400, source_retired)")
	require.EqualError(t, SafeMCPError(&APIError{Status: http.StatusConflict, Code: "revision_conflict", Message: "internal details"}), "daemon request failed (409, revision_conflict)")
}
