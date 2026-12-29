package directory_test

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func TestDeliveryPolicyAPIRoundTripAndErrors(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	home := t.TempDir()
	cfg := &config.Config{
		HomeDir: home,
		Data:    config.DataConfig{DataDir: home},
		Server:  config.ServerConfig{APIPort: 8080, RateLimitBurst: 64},
	}
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError}))
	srv := api.NewServer(cfg, st, nil, logger)
	t.Cleanup(func() { require.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })

	person, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Alice"})
	require.NoError(err)
	_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "alice@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)

	post := func(path string, body any) *httptest.ResponseRecorder {
		raw, err := json.Marshal(body)
		require.NoError(err)
		req := httptest.NewRequestWithContext(ctx, http.MethodPost, path, bytes.NewReader(raw))
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, req)
		return rec
	}

	res := post("/api/v1/people/delivery-policy/read", store.DeliveryPolicyQuery{
		PersonUID: person.VCardUID, Endpoint: "alice@example.test",
	})
	require.Equal(http.StatusOK, res.Code)
	var state store.DeliveryPolicyState
	require.NoError(json.Unmarshal(res.Body.Bytes(), &state))
	assert.Equal(store.DeliveryDraftOnly, state.EffectivePolicy)

	res = post("/api/v1/people/delivery-policy/write", store.DeliveryPolicyWrite{
		PersonUID: person.VCardUID, Endpoint: "alice@example.test", ExpectedRevision: state.Revision,
		Policy: store.DeliverySendAllowed, Reason: "allow sends",
	})
	require.Equal(http.StatusOK, res.Code)
	var receipt store.DeliveryPolicyReceipt
	require.NoError(json.Unmarshal(res.Body.Bytes(), &receipt))
	assert.Equal(store.DeliverySendAllowed, receipt.After.EffectivePolicy)
	require.NotNil(receipt.Audit)
	assert.Equal("owner", receipt.Audit.Actor)

	// Stale revision returns 409 conflict.
	res = post("/api/v1/people/delivery-policy/write", store.DeliveryPolicyWrite{
		PersonUID: person.VCardUID, Endpoint: "alice@example.test", ExpectedRevision: state.Revision,
		Clear: true, Reason: "stale clear",
	})
	assert.Equal(http.StatusConflict, res.Code)

	// Clear restores draft_only.
	res = post("/api/v1/people/delivery-policy/write", store.DeliveryPolicyWrite{
		PersonUID: person.VCardUID, Endpoint: "alice@example.test", ExpectedRevision: receipt.After.Revision,
		Clear: true, Reason: "revoke",
	})
	require.Equal(http.StatusOK, res.Code)
	require.NoError(json.Unmarshal(res.Body.Bytes(), &receipt))
	assert.Equal(store.DeliveryDraftOnly, receipt.After.EffectivePolicy)

	source, err := st.GetOrCreateSourceContext(ctx, "imap", "owner@example.test")
	require.NoError(err)
	for _, body := range []map[string]any{
		{"person_uid": person.VCardUID, "endpoint": ""}, {"source_id": source.ID, "domain": ""}, {"source_id": 0, "domain": "example.test"},
		{"person_uid": person.VCardUID, "source_id": 0}, {"person_uid": person.VCardUID, "domain": ""},
		{"person_uid": person.VCardUID, "source_id": source.ID}, {"source_id": source.ID, "domain": nil},
	} {
		res = post("/api/v1/people/delivery-policy/read", body)
		assert.Equal(http.StatusBadRequest, res.Code, body)
		assert.Contains(res.Body.String(), "invalid_policy")
		body["expected_revision"], body["reason"], body["policy"] = 1, "fixture", "draft_only"
		if _, ok := body["person_uid"]; ok {
			body["expected_revision"] = receipt.After.Revision
		}
		res = post("/api/v1/people/delivery-policy/write", body)
		assert.Equal(http.StatusBadRequest, res.Code, body)
		assert.Contains(res.Body.String(), "invalid_policy")
	}
	// A well-formed target can still fail store validation. Surface that as a 400.
	res = post("/api/v1/people/delivery-policy/write", map[string]any{
		"source_id": source.ID, "clear": true, "policy": "off", "expected_revision": 1, "reason": "fixture",
	})
	assert.Equal(http.StatusBadRequest, res.Code)
	assert.Contains(res.Body.String(), "invalid_policy")
	unchanged, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: person.VCardUID})
	require.NoError(err)
	assert.Equal(receipt.After.Revision, unchanged.Revision)
	// Both broader targets must still accept their initial revision.
	for _, q := range []store.DeliveryPolicyQuery{{SourceID: source.ID}, {Domain: "example.test"}} {
		res = post("/api/v1/people/delivery-policy/write", store.DeliveryPolicyWrite{
			SourceID: q.SourceID, Domain: q.Domain, Policy: store.DeliverySendAllowed, ExpectedRevision: 1, Reason: "allow",
		})
		require.Equal(http.StatusOK, res.Code, res.Body.String())
		assert.NotContains(res.Body.String(), `"person_uid"`)
		var changed store.DeliveryPolicyReceipt
		require.NoError(json.Unmarshal(res.Body.Bytes(), &changed))
		require.NotNil(changed.Audit)
		assert.Equal("owner", changed.Audit.Actor)
		res = post("/api/v1/people/delivery-policy/read", q)
		require.Equal(http.StatusOK, res.Code)
		var wire generated.DeliveryPolicyState
		require.NoError(json.Unmarshal(res.Body.Bytes(), &wire))
		require.NoError(wire.Validate())
		assert.Nil(wire.PersonUID)
		var got store.DeliveryPolicyState
		require.NoError(json.Unmarshal(res.Body.Bytes(), &got))
		assert.Equal(changed.After, got)
		assert.Equal(q.SourceID, got.SourceID)
		assert.Equal(q.Domain, got.Domain)
		assert.Equal(store.DeliverySendAllowed, got.EffectivePolicy)
	}
	res = post("/api/v1/people/delivery-policy/read", store.DeliveryPolicyQuery{SourceID: source.ID + 1})
	assert.Equal(http.StatusNotFound, res.Code)
	assert.Contains(res.Body.String(), "unknown_source")

	// Unknown person returns 404.
	res = post("/api/v1/people/delivery-policy/read", store.DeliveryPolicyQuery{PersonUID: "missing"})
	assert.Equal(http.StatusNotFound, res.Code)
}
