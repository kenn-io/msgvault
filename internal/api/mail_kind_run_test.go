package api

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/mailkindworker"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/mailkindfixture"
)

func TestMailKindRunThroughGeneratedClient(t *testing.T) {
	st := testutil.NewTestStore(t)
	_, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "fixture@example.test", "classify-1", "Purchase notice", "Your purchase has been paid.")
	require.NoError(t, err)
	cfg, fingerprint := mailkindfixture.Config(t, st, true)
	gate := NewSerialOperationGate()
	var requests atomic.Int32
	provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		ctx, cancel := context.WithTimeout(t.Context(), time.Second)
		done, admitted := gate.BeginWorkContext(ctx)
		cancel()
		assert.True(t, admitted, "provider I/O must not hold archive mutation admission")
		if admitted {
			done()
		}

		if requests.Load() == 2 {
			gate.StartDrain() // Provider dispatch succeeds; the subsequent local write must be refused.
		}
		_, _ = w.Write([]byte(mailkindfixture.Accepted))
	}))
	defer provider.Close()
	srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: st, Logger: slog.New(slog.DiscardHandler), OperationGate: gate})
	srv.mailKindEndpoint = provider.URL
	server := httptest.NewServer(srv.Router())
	defer server.Close()
	client, err := daemonclient.New(daemonclient.Config{URL: server.URL, AllowInsecure: true, HTTPClient: server.Client()})
	require.NoError(t, err)
	defer func() { assert.NoError(t, client.Close()) }()
	limit := int64(1)
	_, err = client.ClassifyMailKind(t.Context(), "stale-fingerprint", &limit, []int64{id})
	require.Error(t, err)
	assert.Zero(t, requests.Load())
	// Empty or null explicit IDs must not turn into an automatic candidate batch.
	for _, messageIDs := range []any{[]int64{}, nil} {
		body, err := json.Marshal(map[string]any{"disclosure_fingerprint": fingerprint, "message_ids": messageIDs})
		require.NoError(t, err)
		request, err := http.NewRequestWithContext(t.Context(), http.MethodPost, server.URL+"/api/v1/mail/kind/classify", bytes.NewReader(body))
		require.NoError(t, err)
		request.Header.Set("Content-Type", "application/json")
		response, err := server.Client().Do(request)
		require.NoError(t, err)
		require.NoError(t, response.Body.Close())
		assert.Equal(t, http.StatusBadRequest, response.StatusCode)
		assert.Zero(t, requests.Load())
	}
	releaseBatch, err := st.BeginMailKindBatchContext(t.Context())
	require.NoError(t, err)
	busy, err := client.ClassifyMailKind(t.Context(), fingerprint, &limit, []int64{id})
	releaseBatch()
	require.NoError(t, err)
	require.NotNil(t, busy.Blocker)
	assert.Equal(t, "classification_stopped", *busy.Blocker)
	assert.Zero(t, requests.Load())
	result, err := client.ClassifyMailKind(t.Context(), fingerprint, &limit, []int64{id})
	require.NoError(t, err)
	assert.EqualValues(t, 1, result.Labeled)
	assert.EqualValues(t, 1, result.Requests)
	assert.Contains(t, result.Warning, "untrusted")
	assert.Nil(t, result.Blocker)
	assert.EqualValues(t, 1, requests.Load())
	_, nextID, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "fixture@example.test", "classify-2", "Purchase notice", "Your purchase has been paid.")
	require.NoError(t, err)
	stopped, err := client.ClassifyMailKind(t.Context(), fingerprint, &limit, []int64{nextID})
	require.NoError(t, err)
	require.NotNil(t, stopped.Blocker)
	assert.Equal(t, "classification_stopped", *stopped.Blocker)
	assert.EqualValues(t, 1, stopped.Classified)
	assert.Zero(t, stopped.Labeled)
	assert.EqualValues(t, 2, requests.Load())
}

func TestMailKindRunUsesProtectiveDeadline(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := &Server{requestTimeout: 30 * time.Second}
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/mail/kind/classify", nil)
		srv.timeoutMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			deadline, bounded := r.Context().Deadline()
			if !assert.True(t, bounded) {
				return
			}
			assert.Equal(t, time.Now().Add(DaemonLongRequestTimeout), deadline)
		})).ServeHTTP(httptest.NewRecorder(), request)
	})
}

func TestMailKindRunRejectedCredentialFeedback(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusBadRequest} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			st := testutil.NewTestStore(t)
			_, _, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "fixture@example.test", "failed", "Purchase notice", "Your purchase has been paid.")
			require.NoError(t, err)
			cfg, fingerprint := mailkindfixture.Config(t, st, true)
			var requests atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				requests.Add(1)
				w.WriteHeader(status)
				_, _ = w.Write([]byte("Private provider echo: synthetic-key"))
			}))
			defer provider.Close()
			srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: st, Logger: slog.New(slog.DiscardHandler)})
			srv.mailKindEndpoint = provider.URL
			body, err := json.Marshal(MailKindRunRequest{DisclosureFingerprint: fingerprint})
			require.NoError(t, err)
			request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/mail/kind/classify", bytes.NewReader(body))
			request.Header.Set("Content-Type", "application/json")
			response := httptest.NewRecorder()
			srv.Router().ServeHTTP(response, request)
			require.Equal(t, http.StatusOK, response.Code)
			var result MailKindRunResponse
			require.NoError(t, json.Unmarshal(response.Body.Bytes(), &result))
			assert.Equal(t, mailkindworker.Counts{Errors: 1, Requests: 1}, result.Counts)
			assert.Equal(t, "classification_stopped", result.Blocker)
			assert.Contains(t, result.Warning, mailKindWarning)
			if status == http.StatusUnauthorized {
				assert.Contains(t, result.Warning, "Check the provider credential in the daemon environment.")
			} else {
				assert.Equal(t, mailKindWarning, result.Warning)
			}
			assert.NotContains(t, response.Body.String(), "Private provider echo")
			assert.NotContains(t, response.Body.String(), "synthetic-key")
			assert.EqualValues(t, 1, requests.Load())
		})
	}
}
