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
	assert, require := assert.New(t), require.New(t)
	var seen []struct {
		path string
		body map[string]any
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		assert.NoError(json.NewDecoder(r.Body).Decode(&body))
		seen = append(seen, struct {
			path string
			body map[string]any
		}{r.URL.Path, body})
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/people/delivery-policy/read" {
			_ = json.NewEncoder(w).Encode(store.DeliveryPolicyState{
				PersonUID: "uid-1", Endpoint: "alice@example.test", Revision: 2,
				EffectivePolicy: store.DeliveryDraftOnly, InheritanceSource: "system_default", Reason: "draft_required",
			})
			return
		}
		_ = json.NewEncoder(w).Encode(store.DeliveryPolicyReceipt{
			After: store.DeliveryPolicyState{
				PersonUID: "uid-1", Endpoint: "alice@example.test", Revision: 3,
				EffectivePolicy: store.DeliverySendAllowed, InheritanceSource: "contact_method", Reason: "explicit_approval",
			},
		})
	}))
	t.Cleanup(server.Close)

	client, err := New(Config{URL: server.URL, APIKey: "secret", AllowInsecure: true})
	require.NoError(err)

	state, err := client.GetDeliveryPolicy(t.Context(), store.DeliveryPolicyQuery{PersonUID: "uid-1", Endpoint: "alice@example.test"})
	require.NoError(err)
	assert.Equal(int64(2), state.Revision)

	rec, err := client.SetDeliveryPolicy(t.Context(), store.DeliveryPolicyWrite{
		PersonUID: "uid-1", Endpoint: "alice@example.test", ExpectedRevision: 2,
		Policy: store.DeliverySendAllowed, Reason: "allow",
	})
	require.NoError(err)
	assert.Equal(int64(3), rec.After.Revision)

	_, err = client.ClearDeliveryPolicy(t.Context(), store.DeliveryPolicyWrite{
		PersonUID: "uid-1", Endpoint: "alice@example.test", ExpectedRevision: 3, Reason: "clear",
	})
	require.NoError(err)

	require.Len(seen, 3)
	assert.Equal("/api/v1/people/delivery-policy/read", seen[0].path)
	assert.Equal("/api/v1/people/delivery-policy/write", seen[1].path)
	assert.Equal("send_allowed", seen[1].body["policy"])
	assert.Nil(seen[1].body["clear"])
	assert.Equal("/api/v1/people/delivery-policy/write", seen[2].path)
	assert.Equal(true, seen[2].body["clear"])
	assert.Nil(seen[2].body["policy"])

	assert.Equal("uid-1", seen[0].body["person_uid"])
	assert.Equal("uid-1", seen[1].body["person_uid"])
	assert.NotContains(seen[0].body, "source_id")
	assert.NotContains(seen[1].body, "domain")

	safe := SafeMCPError(&APIError{Status: http.StatusConflict, Code: "revision_conflict", Message: "internal details"})
	assert.Equal("daemon request failed (409, revision_conflict)", safe.Error())
}

func TestDeliveryPolicyClientScopes(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var input store.DeliveryPolicyWrite
		assert.NoError(t, json.NewDecoder(r.Body).Decode(&input))
		w.Header().Set("Content-Type", "application/json")
		if input.SourceID == 99 {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"unknown_source","message":"missing"}`))
			return
		}
		state := store.DeliveryPolicyState{SourceID: input.SourceID, Domain: input.Domain, Revision: 1, EffectivePolicy: store.DeliveryDraftOnly, Reason: "draft_required", InheritanceSource: "system_default"}
		if r.URL.Path == "/api/v1/people/delivery-policy/read" {
			_ = json.NewEncoder(w).Encode(state)
			return
		}
		assert.Equal(t, store.DeliverySendAllowed, input.Policy)
		_ = json.NewEncoder(w).Encode(store.DeliveryPolicyReceipt{After: state})
	}))
	t.Cleanup(server.Close)
	client, err := New(Config{URL: server.URL, APIKey: "test-key", AllowInsecure: true})
	require.NoError(t, err)
	for _, q := range []store.DeliveryPolicyQuery{{SourceID: 42}, {Domain: "example.test"}} {
		state, err := client.GetDeliveryPolicy(t.Context(), q)
		require.NoError(t, err)
		assert.Equal(t, q.SourceID, state.SourceID)
		assert.Equal(t, q.Domain, state.Domain)
		write, err := client.SetDeliveryPolicy(t.Context(), store.DeliveryPolicyWrite{SourceID: q.SourceID, Domain: q.Domain, Policy: store.DeliverySendAllowed, Reason: "allow", ExpectedRevision: state.Revision})
		require.NoError(t, err)
		assert.Equal(t, *state, write.After)
	}
	_, err = client.GetDeliveryPolicy(t.Context(), store.DeliveryPolicyQuery{SourceID: 99})
	require.Error(t, err)
	require.EqualError(t, SafeMCPError(err), "daemon request failed (404, unknown_source)")
	require.EqualError(t, SafeMCPError(&APIError{Status: http.StatusBadRequest, Code: "source_retired"}), "daemon request failed (400, source_retired)")
}
