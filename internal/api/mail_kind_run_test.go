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
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/mailkind"
	"go.kenn.io/msgvault/internal/mailkindworker"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestMailKindRunThroughGeneratedClient(t *testing.T) {
	st := testutil.NewTestStore(t)
	_, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "fixture@example.test", "classify-1", "Purchase notice", "Your purchase has been paid.")
	require.NoError(t, err)
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	cfg.Mail.KindClassification.Enabled = true
	cfg.Mail.KindClassification.CredentialEnv = "MSGVAULT_TEST_MAIL_KIND_API_KEY"
	cfg.Mail.KindClassification.RetentionDeclaration = "synthetic provider policy"
	t.Setenv(cfg.Mail.KindClassification.CredentialEnv, "synthetic-key")
	disclosure, err := cfg.Mail.KindClassification.Disclosure()
	require.NoError(t, err)
	fingerprint, err := disclosure.Fingerprint()
	require.NoError(t, err)
	_, _, err = st.GrantMailKindConsentContext(t.Context(), disclosure, "fixture", nil)
	require.NoError(t, err)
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
		var request struct {
			State mailkind.Packet `json:"state"`
		}
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &request)) {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		assert.Equal(t, "[other] purchase [other] paid", request.State.Excerpt)
		if requests.Load() == 2 {
			gate.StartDrain() // Provider dispatch succeeds; the subsequent local write must be refused.
		}
		_, _ = w.Write([]byte(`{"model":"jev-1.13.0","answers":{"transactional":{"type":"noul","noul":0.95},"kind":{"type":"choice","choice":"receipt","confidence":0.2,"probabilities":{"order":0,"shipment":0,"receipt":0.9,"invoice":0.1,"flight":0,"lodging":0,"reservation":0,"event_ticket":0,"subscription":0,"other":0}}}}`))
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
		srv := &Server{requestTimeout: time.Nanosecond}
		request := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/mail/kind/classify", nil)
		srv.timeoutMiddleware(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
			deadline, bounded := r.Context().Deadline()
			if !assert.True(t, bounded) {
				return
			}
			assert.Equal(t, time.Now().Add(DaemonLongRequestTimeout), deadline)
			time.Sleep(2 * time.Nanosecond)
			assert.NoError(t, r.Context().Err())
		})).ServeHTTP(httptest.NewRecorder(), request)
	})
}

func TestMailKindRunRejectedCredentialFeedback(t *testing.T) {
	for _, status := range []int{http.StatusUnauthorized, http.StatusBadRequest} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			st := testutil.NewTestStore(t)
			var ids []int64
			for _, name := range []string{"first", "failed", "tail"} {
				_, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "fixture@example.test", name, "Purchase notice", "Your purchase has been paid.")
				require.NoError(t, err)
				ids = append(ids, id)
			}
			cfg := config.NewDefaultConfig()
			cfg.Data.DataDir = t.TempDir()
			cfg.Mail.KindClassification.Enabled = true
			cfg.Mail.KindClassification.CredentialEnv = "MSGVAULT_TEST_MAIL_KIND_REJECTED_KEY"
			cfg.Mail.KindClassification.RetentionDeclaration = "synthetic provider policy"
			t.Setenv(cfg.Mail.KindClassification.CredentialEnv, "synthetic-rejected-key")
			disclosure, err := cfg.Mail.KindClassification.Disclosure()
			require.NoError(t, err)
			fingerprint, err := disclosure.Fingerprint()
			require.NoError(t, err)
			_, _, err = st.GrantMailKindConsentContext(t.Context(), disclosure, "fixture", nil)
			require.NoError(t, err)
			var requests atomic.Int32
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if requests.Add(1) == 1 {
					_, _ = w.Write([]byte(`{"model":"jev-1.13.0","answers":{"transactional":{"type":"noul","noul":0.95},"kind":{"type":"choice","choice":"receipt","confidence":0.2,"probabilities":{"order":0,"shipment":0,"receipt":0.9,"invoice":0.1,"flight":0,"lodging":0,"reservation":0,"event_ticket":0,"subscription":0,"other":0}}}}`))
					return
				}
				w.WriteHeader(status)
				_, _ = w.Write([]byte("Private provider echo: synthetic-rejected-key"))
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
			assert.Equal(t, mailkindworker.Counts{Classified: 1, Labeled: 1, Errors: 1, Requests: 2}, result.Counts)
			assert.Equal(t, "classification_stopped", result.Blocker)
			assert.Contains(t, result.Warning, mailKindWarning)
			if status == http.StatusUnauthorized {
				assert.Contains(t, result.Warning, "Check the provider credential in the daemon environment.")
			} else {
				assert.Equal(t, mailKindWarning, result.Warning)
			}
			assert.NotContains(t, response.Body.String(), "Private provider echo")
			assert.NotContains(t, response.Body.String(), "synthetic-rejected-key")
			remaining, err := st.NextMailKindCandidatesContext(t.Context(), fingerprint, 3)
			require.NoError(t, err)
			assert.Equal(t, ids[1:], remaining)
			assert.EqualValues(t, 2, requests.Load())
		})
	}
}
