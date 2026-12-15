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

	safe := SafeMCPError(&APIError{Status: http.StatusConflict, Code: "revision_conflict", Message: "internal details"})
	assert.Equal("daemon request failed (409, revision_conflict)", safe.Error())
}
