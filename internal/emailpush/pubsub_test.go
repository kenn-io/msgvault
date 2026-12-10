package emailpush

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json/v2"
	"encoding/pem"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const (
	testSubscription = "projects/example/subscriptions/mail"
	testTopic        = "projects/example/topics/mail"
)

type roundTripFunc func(*http.Request) (*http.Response, error)

func (f roundTripFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func jsonHTTPResponse(r *http.Request, status int, body string) *http.Response {
	return &http.Response{
		StatusCode: status,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(body)),
		Request:    r,
	}
}

func activeSubscriptionJSON() string {
	return `{"name":"` + testSubscription + `","topic":"` + testTopic + `","pushConfig":{}}`
}

func TestPubSubValidatePullAckAndIdleTimeout(t *testing.T) {
	assertions, requirements := assert.New(t), require.New(t)
	var ackBody map[string][]string
	pullCalls := 0
	ps, err := NewPubSub(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/"+testSubscription:
			return jsonHTTPResponse(r, http.StatusOK, activeSubscriptionJSON()), nil
		case r.Method == http.MethodPost && r.URL.Path == "/v1/"+testSubscription+":pull":
			pullCalls++
			if pullCalls == 1 {
				return jsonHTTPResponse(r, http.StatusOK, `{"receivedMessages":[{"ackId":"ack-1","message":{"data":"abc"}}]}`), nil
			}
			// Per-request long-poll timeout while parent ctx is live must look like an empty Pull.
			return nil, context.DeadlineExceeded
		case r.Method == http.MethodPost && r.URL.Path == "/v1/"+testSubscription+":acknowledge":
			requirements.NoError(json.UnmarshalRead(r.Body, &ackBody))
			return jsonHTTPResponse(r, http.StatusOK, `{}`), nil
		default:
			return nil, fmt.Errorf("unexpected request %s %s", r.Method, r.URL.String())
		}
	})}, testSubscription, testTopic)
	requirements.NoError(err)

	requirements.NoError(ps.Validate(t.Context()))
	deliveries, err := ps.Pull(t.Context())
	requirements.NoError(err)
	assertions.Equal([]Delivery{{AckID: "ack-1", Data: "abc"}}, deliveries)

	// Idle long-poll timeout returns nil deliveries and nil error.
	idle, err := ps.Pull(t.Context())
	requirements.NoError(err)
	assertions.Empty(idle)

	requirements.NoError(ps.Acknowledge(t.Context(), []string{"ack-1"}))
	assertions.Equal(map[string][]string{"ackIds": {"ack-1"}}, ackBody)
	requirements.NoError(ps.Acknowledge(t.Context(), nil))
}

func TestPubSubValidationAndBounds(t *testing.T) {
	t.Run("rejects-mismatch-and-push-config", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			body string
		}{
			{"wrong-name", `{"name":"projects/example/subscriptions/other","topic":"` + testTopic + `"}`},
			{"wrong-topic", `{"name":"` + testSubscription + `","topic":"projects/example/topics/other"}`},
			{"push-config", `{"name":"` + testSubscription + `","topic":"` + testTopic + `","pushConfig":{"pushEndpoint":"https://example.com"}}`},
			{"null-json", `null`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				ps, err := NewPubSub(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
					return jsonHTTPResponse(r, http.StatusOK, tc.body), nil
				})}, testSubscription, testTopic)
				require.NoError(t, err)
				var valErr *ValidationError
				require.ErrorAs(t, ps.Validate(t.Context()), &valErr)
				assert.NotContains(t, valErr.Error(), testSubscription)
			})
		}
	})

	t.Run("http-error-redacts-body-and-bounds-valid-json-response", func(t *testing.T) {
		ps, err := NewPubSub(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return jsonHTTPResponse(r, http.StatusForbidden, `{"error":"secret-token-leak"}`), nil
		})}, testSubscription, testTopic)
		require.NoError(t, err)
		err = ps.Validate(t.Context())
		var httpErr *HTTPError
		require.ErrorAs(t, err, &httpErr)
		assert.Equal(t, http.StatusForbidden, httpErr.StatusCode)
		assert.NotContains(t, err.Error(), "secret-token-leak")

		// Oversized but otherwise valid subscription JSON must be rejected by MaxResponseBytes.
		oversized := `{"name":"` + testSubscription + `","topic":"` + testTopic + `","pad":"` + strings.Repeat("a", MaxResponseBytes) + `"}`
		psBig, err := NewPubSub(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return jsonHTTPResponse(r, http.StatusOK, oversized), nil
		})}, testSubscription, testTopic)
		require.NoError(t, err)
		require.ErrorContains(t, psBig.Validate(t.Context()), "size limit")
	})

	t.Run("parent-deadline-exceeded-propagates", func(t *testing.T) {
		ps, err := NewPubSub(&http.Client{Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return nil, r.Context().Err()
		})}, testSubscription, testTopic)
		require.NoError(t, err)
		ctx, cancel := context.WithDeadline(t.Context(), time.Now().Add(-time.Second))
		defer cancel()
		_, err = ps.Pull(ctx)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})

	t.Run("rejected-refresh-credentials-are-terminal-while-503-retries", func(t *testing.T) {
		dir := t.TempDir()
		credPath := filepath.Join(dir, "subscriber.json")
		require.NoError(t, os.WriteFile(credPath, []byte(`{"type":"authorized_user","client_id":"synthetic","client_secret":"synthetic","refresh_token":"synthetic"}`), 0o600))

		origTransport := http.DefaultTransport
		t.Cleanup(func() { http.DefaultTransport = origTransport })

		http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return jsonHTTPResponse(r, http.StatusBadRequest, `{"error":"invalid_grant","error_description":"secret-refresh-token-marker"}`), nil
		})
		ps, err := NewPubSubFromCredentials(t.Context(), credPath, testSubscription, testTopic)
		require.NoError(t, err)
		err = ps.Validate(t.Context())
		require.Error(t, err)
		assert.True(t, IsTerminalSubscriberError(err), "revoked or expired refresh token must be classified as terminal")
		assert.NotContains(t, err.Error(), "secret-refresh-token-marker")

		http.DefaultTransport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
			return jsonHTTPResponse(r, http.StatusServiceUnavailable, `{"error":"temporarily_unavailable"}`), nil
		})
		psTransient, err := NewPubSubFromCredentials(t.Context(), credPath, testSubscription, testTopic)
		require.NoError(t, err)
		err = psTransient.Validate(t.Context())
		require.Error(t, err)
		assert.False(t, IsTerminalSubscriberError(err), "transient token endpoint 503 must remain retryable")
	})
}

func TestPubSubExplicitCredentialsOnly(t *testing.T) {
	dir := t.TempDir()
	validAuthUser := []byte(`{"type":"authorized_user","client_id":"synthetic","client_secret":"synthetic","refresh_token":"synthetic"}`)
	adcPath := filepath.Join(dir, "adc.json")
	require.NoError(t, os.WriteFile(adcPath, validAuthUser, 0o600))
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", adcPath)

	_, err := NewPubSubFromCredentials(t.Context(), "", testSubscription, testTopic)
	require.Error(t, err)
	_, err = NewPubSubFromCredentials(t.Context(), filepath.Join(dir, "missing.json"), testSubscription, testTopic)
	require.Error(t, err)

	// Complete external_account JSON that google.CredentialsFromJSONWithType would accept if type filtering were removed.
	externalPath := filepath.Join(dir, "external.json")
	externalJSON := `{"type":"external_account","audience":"//iam.googleapis.com/projects/1/locations/global/workloadIdentityPools/p/providers/w","subject_token_type":"urn:ietf:params:oauth:token-type:jwt","token_url":"https://sts.googleapis.com/v1/token","credential_source":{"file":"` + filepath.ToSlash(adcPath) + `"}}`
	require.NoError(t, os.WriteFile(externalPath, []byte(externalJSON), 0o600))
	_, err = NewPubSubFromCredentials(t.Context(), externalPath, testSubscription, testTopic)
	require.ErrorContains(t, err, "service-account or authorized-user")

	// Oversized valid authorized_user JSON must fail MaxCredentialsBytes.
	oversizedPath := filepath.Join(dir, "huge.json")
	oversizedAuthUser := `{"type":"authorized_user","client_id":"synthetic","client_secret":"synthetic","refresh_token":"synthetic","pad":"` + strings.Repeat("x", MaxCredentialsBytes) + `"}`
	require.NoError(t, os.WriteFile(oversizedPath, []byte(oversizedAuthUser), 0o600))
	_, err = NewPubSubFromCredentials(t.Context(), oversizedPath, testSubscription, testTopic)
	require.ErrorContains(t, err, "too large")

	// Explicit authorized_user succeeds.
	ps, err := NewPubSubFromCredentials(t.Context(), adcPath, testSubscription, testTopic)
	require.NoError(t, err)
	require.NotNil(t, ps)

	// Explicit service_account succeeds.
	key, err := rsa.GenerateKey(rand.Reader, 2048)
	require.NoError(t, err)
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "RSA PRIVATE KEY", Bytes: x509.MarshalPKCS1PrivateKey(key)})
	saJSON, err := json.Marshal(map[string]string{
		"type":         "service_account",
		"client_email": "subscriber@example.iam.gserviceaccount.com",
		"private_key":  string(keyPEM),
		"token_uri":    "https://oauth2.googleapis.com/token",
	})
	require.NoError(t, err)
	saPath := filepath.Join(dir, "sa.json")
	require.NoError(t, os.WriteFile(saPath, saJSON, 0o600))
	ps, err = NewPubSubFromCredentials(t.Context(), saPath, testSubscription, testTopic)
	require.NoError(t, err)
	require.NotNil(t, ps)
}
