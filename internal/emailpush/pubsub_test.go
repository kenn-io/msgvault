package emailpush

import (
	"context"
	"crypto/rand"
	"crypto/rsa"
	"crypto/x509"
	"encoding/json/v2"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"
)

const subscription = "projects/example/subscriptions/mail"
const topic = "projects/example/topics/mail"

// Rewrites only the remote address; exercises actual HTTP serialization/parsing.
type rewriteTransport struct{ base string }

func (rt rewriteTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	req.URL.Scheme = "http"
	req.URL.Host = strings.TrimPrefix(rt.base, "http://")
	return http.DefaultTransport.RoundTrip(req)
}
func testPubSub(tb testHandle, handler http.HandlerFunc) (*PubSub, func()) {
	tb.Helper()
	server := httptest.NewServer(handler)
	client, err := NewPubSub(&http.Client{Transport: rewriteTransport{server.URL}}, subscription, topic)
	require.NoError(tb, err)
	return client, func() { server.CloseClientConnections(); server.Close() }
}
func activeSubscription(tb testHandle, w http.ResponseWriter, fields map[string]any) {
	tb.Helper()
	body := map[string]any{"name": subscription, "topic": topic, "state": "ACTIVE", "pushConfig": map[string]any{}}
	maps.Copy(body, fields)
	if !assert.NoError(tb, json.MarshalWrite(w, body)) {
		return
	}
}

func TestPubSubPullAndAcknowledge(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	payload := encodedNotification(t, "synthetic@example.com", "42")
	var paths []string
	var pathsMu sync.Mutex
	ps, closeServer := testPubSub(t, func(w http.ResponseWriter, r *http.Request) {
		pathsMu.Lock()
		paths = append(paths, r.URL.Path)
		pathsMu.Unlock()
		if r.Method == http.MethodGet {
			activeSubscription(t, w, nil)
			return
		}
		var body map[string]any
		if !assert.NoError(t, json.UnmarshalRead(r.Body, &body)) {
			return
		}
		switch r.URL.Path {
		case "/v1/" + subscription + ":pull":
			assert.Equal(t, map[string]any{"maxMessages": float64(10)}, body)
			if !assert.NoError(t, json.MarshalWrite(w, map[string]any{"receivedMessages": []any{map[string]any{"ackId": "ack-synthetic", "message": map[string]string{"data": payload}}}})) {
				return
			}
		case "/v1/" + subscription + ":acknowledge":
			assert.Equal(t, map[string]any{"ackIds": []any{"ack-synthetic"}}, body)
			_, err := io.WriteString(w, `{}`)
			assert.NoError(t, err)
		default:
			assert.Fail(t, "unexpected route")
		}
	})
	defer closeServer()
	_, err := ps.Pull(t.Context())
	requirements.ErrorIs(err, ErrNotValidated)
	requirements.ErrorIs(ps.Acknowledge(t.Context(), []string{"ack-synthetic"}), ErrNotValidated)
	pathsMu.Lock()
	assertions.Empty(paths)
	pathsMu.Unlock()
	requirements.NoError(ps.Validate(t.Context()))
	deliveries, err := ps.Pull(t.Context())
	requirements.NoError(err)
	assertions.Equal([]Delivery{{AckID: "ack-synthetic", Data: payload}}, deliveries)
	requirements.NoError(ps.Acknowledge(t.Context(), []string{deliveries[0].AckID}))
	pathsMu.Lock()
	assertions.Equal([]string{"/v1/" + subscription, "/v1/" + subscription + ":pull", "/v1/" + subscription + ":acknowledge"}, paths)
	pathsMu.Unlock()
}

func TestPubSubRejectsUnsupportedSubscription(t *testing.T) {
	for field, value := range map[string]any{
		"name": "projects/example/subscriptions/other", "topic": "projects/example/topics/other",
		"state": "RESOURCE_ERROR", "enableExactlyOnceDelivery": true, "filter": "attributes.x = \"y\"",
		"pushConfig":     map[string]string{"pushEndpoint": "https://example.com/push"},
		"bigqueryConfig": map[string]any{}, "cloudStorageConfig": map[string]any{}, "bigtableConfig": map[string]any{},
		"deadLetterPolicy": map[string]any{}, "messageTransforms": []any{map[string]any{}}, "detached": true,
	} {
		t.Run(field, func(t *testing.T) {
			requirements := require.New(t)
			var requests atomic.Int32
			ps, closeServer := testPubSub(t, func(w http.ResponseWriter, r *http.Request) {
				requests.Add(1)
				activeSubscription(t, w, map[string]any{field: value})
			})
			defer closeServer()
			err := ps.Validate(t.Context())
			var validation *ValidationError
			requirements.ErrorAs(err, &validation)
			_, err = ps.Pull(t.Context())
			requirements.ErrorIs(err, ErrNotValidated)
			requirements.ErrorIs(ps.Acknowledge(t.Context(), []string{"ack"}), ErrNotValidated)
			assert.Equal(t, int32(1), requests.Load())
		})
	}
}

func TestPubSubValidSubscriptionResourceProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		n := rapid.Uint64Range(0, math.MaxUint64).Draw(rt, "n")
		sub := fmt.Sprintf("projects/example/subscriptions/mail-%d", n)
		top := fmt.Sprintf("projects/example/topics/mail-%d", n)
		retention := fmt.Sprintf("%ds", rapid.IntRange(600, 604800).Draw(rt, "retention"))
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			assert.Equal(rt, "/v1/"+sub, r.URL.Path)
			if !assert.NoError(rt, json.MarshalWrite(w, map[string]any{"name": sub, "topic": top, "state": "ACTIVE", "messageRetentionDuration": retention, "enableExactlyOnceDelivery": false, "pushConfig": map[string]any{}})) {
				return
			}
		}))
		defer server.Close()
		ps, err := NewPubSub(&http.Client{Transport: rewriteTransport{server.URL}}, sub, top)
		require.NoError(rt, err)
		require.NoError(rt, ps.Validate(t.Context()))
	})
}

func TestPubSubRejectsFilterProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		text := rapid.StringN(0, 200, -1).Draw(rt, "text")
		ps, closeServer := testPubSub(rt, func(w http.ResponseWriter, r *http.Request) {
			activeSubscription(rt, w, map[string]any{"filter": "x" + text})
		})
		defer closeServer()
		var validation *ValidationError
		require.ErrorAs(rt, ps.Validate(t.Context()), &validation)
	})
}

func TestPubSubRevalidationFailureRevokesAdmission(t *testing.T) {
	var fail atomic.Bool
	ps, closeServer := testPubSub(t, func(w http.ResponseWriter, r *http.Request) {
		if fail.Load() {
			w.WriteHeader(http.StatusForbidden)
			return
		}
		activeSubscription(t, w, nil)
	})
	defer closeServer()
	require.NoError(t, ps.Validate(t.Context()))
	fail.Store(true)
	require.Error(t, ps.Validate(t.Context()))
	_, err := ps.Pull(t.Context())
	require.ErrorIs(t, err, ErrNotValidated)
}

func TestPubSubBoundedMalformedResponses(t *testing.T) {
	for _, body := range []string{`null`, `[]`, `{`, `{"name":"x","name":"y"}`, strings.Repeat("x", MaxResponseBytes+1)} {
		t.Run(fmt.Sprintf("length-%d", len(body)), func(t *testing.T) {
			ps, closeServer := testPubSub(t, func(w http.ResponseWriter, r *http.Request) {
				_, err := io.WriteString(w, body)
				assert.NoError(t, err)
			})
			defer closeServer()
			require.Error(t, ps.Validate(t.Context()))
		})
	}
}

func TestPubSubPullBoundaries(t *testing.T) {
	for name, body := range map[string]string{
		"missing-ack":   `{"receivedMessages":[{"message":{"data":"e30="}}]}`,
		"null-delivery": `{"receivedMessages":[null]}`,
		"oversize-ack":  `{"receivedMessages":[{"ackId":"` + strings.Repeat("a", MaxAckIDBytes+1) + `"}]}`,
		"too-many":      `{"receivedMessages":[` + strings.TrimSuffix(strings.Repeat(`{"ackId":"ack"},`, 11), ",") + `]}`,
		"body":          strings.Repeat("x", MaxResponseBytes+1),
		"duplicate":     `{"receivedMessages":[],"receivedMessages":[]}`,
		"null":          `null`,
	} {
		t.Run(name, func(t *testing.T) {
			ps, closeServer := testPubSub(t, func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet {
					activeSubscription(t, w, nil)
					return
				}
				_, err := io.WriteString(w, body)
				assert.NoError(t, err)
			})
			defer closeServer()
			require.NoError(t, ps.Validate(t.Context()))
			got, err := ps.Pull(t.Context())
			require.Error(t, err)
			assert.Nil(t, got)
		})
	}
}

func TestPubSubEmptyPullAndMalformedPayload(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	var response atomic.Value
	response.Store(`{}`)
	ps, closeServer := testPubSub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			activeSubscription(t, w, nil)
			return
		}
		body, ok := response.Load().(string)
		if !assert.True(t, ok) {
			return
		}
		_, err := io.WriteString(w, body)
		assert.NoError(t, err)
	})
	defer closeServer()
	requirements.NoError(ps.Validate(t.Context()))
	got, err := ps.Pull(t.Context())
	requirements.NoError(err)
	assertions.Empty(got)
	// An ACKable poison notification must reach the lifecycle classifier unchanged.
	response.Store(`{"receivedMessages":[{"ackId":"ack","message":{"data":"!malformed"}}]}`)
	got, err = ps.Pull(t.Context())
	requirements.NoError(err)
	assertions.Equal([]Delivery{{AckID: "ack", Data: "!malformed"}}, got)
}

func TestPubSubAcknowledgeBounds(t *testing.T) {
	requirements := require.New(t)
	var requests atomic.Int32
	ps, closeServer := testPubSub(t, func(w http.ResponseWriter, r *http.Request) { requests.Add(1); activeSubscription(t, w, nil) })
	defer closeServer()
	requirements.NoError(ps.Validate(t.Context()))
	for _, ids := range [][]string{{""}, {strings.Repeat("a", MaxAckIDBytes+1)}, make([]string, 11)} {
		requirements.Error(ps.Acknowledge(t.Context(), ids))
	}
	requirements.NoError(ps.Acknowledge(t.Context(), nil))
	assert.Equal(t, int32(1), requests.Load())
}

type transportFunc func(*http.Request) (*http.Response, error)

func (f transportFunc) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }
func TestPubSubDeadlineCancellationAndRedaction(t *testing.T) {
	requirements := require.New(t)
	ps, err := NewPubSub(&http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		deadline, ok := r.Context().Deadline()
		require.True(t, ok)
		assert.LessOrEqual(t, time.Until(deadline), 30*time.Second)
		<-r.Context().Done()
		return nil, r.Context().Err()
	})}, subscription, topic)
	requirements.NoError(err)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	requirements.ErrorIs(ps.Validate(ctx), context.Canceled)
	ps, err = NewPubSub(&http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) { return nil, errors.New("synthetic-secret-value") })}, subscription, topic)
	requirements.NoError(err)
	err = ps.Validate(t.Context())
	requirements.Error(err)
	assert.NotContains(t, err.Error(), "synthetic-secret-value")
}

func TestPubSubExplicitCredentialsOnly(t *testing.T) {
	requirements := require.New(t)
	// A valid default credential would let a discovery fallback succeed, so
	// each rejection below proves the explicit file alone decides.
	discovered := filepath.Join(t.TempDir(), "discovered.json")
	requirements.NoError(os.WriteFile(discovered, []byte(`{"type":"authorized_user","client_id":"synthetic","client_secret":"synthetic","refresh_token":"synthetic"}`), 0600))
	t.Setenv("GOOGLE_APPLICATION_CREDENTIALS", discovered)
	_, err := NewPubSubFromCredentials(t.Context(), "", subscription, topic)
	requirements.Error(err)
	_, err = NewPubSubFromCredentials(t.Context(), filepath.Join(t.TempDir(), "missing.json"), subscription, topic)
	requirements.Error(err)
	path := filepath.Join(t.TempDir(), "subscriber.json")
	requirements.NoError(os.WriteFile(path, []byte(`{"type":"unexpected"}`), 0600))
	_, err = NewPubSubFromCredentials(t.Context(), path, subscription, topic)
	requirements.Error(err)
	requirements.NoError(os.WriteFile(path, []byte(strings.Repeat("x", MaxCredentialsBytes+1)), 0600))
	_, err = NewPubSubFromCredentials(t.Context(), path, subscription, topic)
	requirements.Error(err)
}

func TestPubSubConstructorRejectsResourceInjection(t *testing.T) {
	for _, bad := range []string{"", "mail", subscription + "?q=1", subscription + "/other", subscription + "%2fother", subscription + "#fragment"} {
		_, err := NewPubSub(http.DefaultClient, bad, topic)
		require.Error(t, err)
	}
	_, err := NewPubSub(nil, subscription, topic)
	require.Error(t, err)
	_, err = NewPubSub(http.DefaultClient, subscription, subscription)
	require.Error(t, err)
}

func TestPubSubExplicitAuthorizedUserCredentials(t *testing.T) {
	requirements := require.New(t)
	path := filepath.Join(t.TempDir(), "subscriber.json")
	requirements.NoError(os.WriteFile(path, []byte(`{"type":"authorized_user","client_id":"synthetic","client_secret":"synthetic","refresh_token":"synthetic"}`), 0600))
	// Parsing explicit credentials never contacts a provider or starts authentication.
	ps, err := NewPubSubFromCredentials(t.Context(), path, subscription, topic)
	requirements.NoError(err)
	requirements.NotNil(ps)
	_, err = ps.Pull(t.Context())
	requirements.ErrorIs(err, ErrNotValidated)
}

func TestPubSubHTTPFailureDoesNotExposeBody(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	var status atomic.Int32
	status.Store(http.StatusOK)
	ps, closeServer := testPubSub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet {
			activeSubscription(t, w, nil)
			return
		}
		w.WriteHeader(int(status.Load()))
		_, err := io.WriteString(w, `synthetic-private-body`)
		assert.NoError(t, err)
	})
	defer closeServer()
	requirements.NoError(ps.Validate(t.Context()))
	for _, code := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		status.Store(int32(code))
		_, err := ps.Pull(t.Context())
		requirements.Error(err)
		assertions.NotContains(err.Error(), "synthetic-private-body")
		err = ps.Acknowledge(t.Context(), []string{"ack"})
		requirements.Error(err)
		assertions.NotContains(err.Error(), "synthetic-private-body")
	}
}

func TestPubSubResponseReadStopsAtLimit(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	reader := &countedBody{remaining: MaxResponseBytes * 10}
	ps, err := NewPubSub(&http.Client{Transport: transportFunc(func(r *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Body: reader, Header: make(http.Header)}, nil
	})}, subscription, topic)
	requirements.NoError(err)
	requirements.Error(ps.Validate(t.Context()))
	assertions.Equal(MaxResponseBytes+1, reader.read)
	assertions.True(reader.closed)
}

type countedBody struct {
	remaining, read int
	closed          bool
}

func (b *countedBody) Read(p []byte) (int, error) {
	if b.remaining == 0 {
		return 0, io.EOF
	}
	n := min(len(p), b.remaining)
	clear(p[:n])
	b.remaining -= n
	b.read += n
	return n, nil
}
func (b *countedBody) Close() error { b.closed = true; return nil }

func TestPubSubRejectsInactiveStateProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		state := "INACTIVE_" + rapid.StringN(0, 200, -1).Draw(rt, "state")
		ps, closeServer := testPubSub(rt, func(w http.ResponseWriter, r *http.Request) {
			activeSubscription(rt, w, map[string]any{"state": state})
		})
		defer closeServer()
		var validation *ValidationError
		require.ErrorAs(rt, ps.Validate(t.Context()), &validation)
	})
}

func TestPubSubBoundedPullBatchProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		count := rapid.IntRange(0, 10).Draw(rt, "count")
		deliveries := make([]Delivery, count)
		envelope := make([]any, count)
		for i := range count {
			id := fmt.Sprintf("ack-%d", i)
			data := encodedNotification(rt, "synthetic@example.com", strconv.Itoa(i+1))
			deliveries[i] = Delivery{AckID: id, Data: data}
			envelope[i] = map[string]any{"ackId": id, "message": map[string]string{"data": data}}
		}
		ps, closeServer := testPubSub(rt, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				activeSubscription(rt, w, nil)
				return
			}
			if !assert.NoError(rt, json.MarshalWrite(w, map[string]any{"receivedMessages": envelope})) {
				return
			}
		})
		defer closeServer()
		require.NoError(rt, ps.Validate(t.Context()))
		got, err := ps.Pull(t.Context())
		require.NoError(rt, err)
		assert.Equal(rt, deliveries, got)
	})
}

func TestPubSubAcknowledgeBatchProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		count := rapid.IntRange(1, 10).Draw(rt, "count")
		seed := rapid.Uint64Range(0, math.MaxUint64).Draw(rt, "seed")
		ids := make([]string, count)
		for i := range count {
			ids[i] = fmt.Sprintf("opaque-%d-%d", seed, i)
		}
		var acknowledged atomic.Bool
		ps, closeServer := testPubSub(rt, func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodGet {
				activeSubscription(rt, w, nil)
				return
			}
			assert.Equal(rt, "/v1/"+subscription+":acknowledge", r.URL.Path)
			var body struct {
				AckIDs []string `json:"ackIds"`
			}
			if !assert.NoError(rt, json.UnmarshalRead(r.Body, &body)) {
				return
			}
			assert.Equal(rt, ids, body.AckIDs)
			acknowledged.Store(true)
			_, err := io.WriteString(w, `{}`)
			assert.NoError(rt, err)
		})
		defer closeServer()
		require.NoError(rt, ps.Validate(t.Context()))
		require.NoError(rt, ps.Acknowledge(t.Context(), ids))
		assert.True(rt, acknowledged.Load())
	})
}

func TestPubSubCanceledCalls(t *testing.T) {
	for _, method := range []string{"Validate", "Pull", "Acknowledge"} {
		t.Run(method, func(t *testing.T) {
			ps, closeServer := testPubSub(t, func(w http.ResponseWriter, r *http.Request) { activeSubscription(t, w, nil) })
			defer closeServer()
			require.NoError(t, ps.Validate(t.Context()))
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			var err error
			switch method {
			case "Validate":
				err = ps.Validate(ctx)
			case "Pull":
				_, err = ps.Pull(ctx)
			case "Acknowledge":
				err = ps.Acknowledge(ctx, []string{"ack"})
			}
			require.ErrorIs(t, err, context.Canceled)
		})
	}
}

func TestPubSubConcurrentValidationCompletionProperty(t *testing.T) {
	rapid.Check(t, func(rt *rapid.T) {
		failureLast := rapid.Bool().Draw(rt, "failureLast")
		failureKind := rapid.SampledFrom([]string{"http", "json", "topic", "name", "state", "exactly-once", "filter", "transforms", "dead-letter", "cancel"}).Draw(rt, "failureKind")
		ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
		defer cancel()
		failureCtx, cancelFailure := context.WithCancel(ctx)
		defer cancelFailure()
		successEntered, failureEntered := make(chan struct{}), make(chan struct{})
		releaseSuccess, releaseFailure := make(chan struct{}), make(chan struct{})
		var validations atomic.Int32
		ps, closeServer := testPubSub(rt, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != http.MethodGet {
				_, err := io.WriteString(w, `{}`)
				assert.NoError(rt, err)
				return
			}
			switch validations.Add(1) {
			case 1:
				close(successEntered)
				select {
				case <-releaseSuccess:
					activeSubscription(rt, w, nil)
				case <-r.Context().Done():
				}
			case 2:
				close(failureEntered)
				select {
				case <-releaseFailure:
					switch failureKind {
					case "http":
						w.WriteHeader(http.StatusForbidden)
					case "json":
						_, writeErr := w.Write([]byte(`{`))
						assert.NoError(rt, writeErr)
					case "topic":
						activeSubscription(rt, w, map[string]any{"topic": "projects/example/topics/other"})
					case "name":
						activeSubscription(rt, w, map[string]any{"name": "projects/example/subscriptions/other"})
					case "state":
						activeSubscription(rt, w, map[string]any{"state": "RESOURCE_ERROR"})
					case "exactly-once":
						activeSubscription(rt, w, map[string]any{"enableExactlyOnceDelivery": true})
					case "filter":
						activeSubscription(rt, w, map[string]any{"filter": "attributes.x = x"})
					case "transforms":
						activeSubscription(rt, w, map[string]any{"messageTransforms": []any{map[string]any{}}})
					case "dead-letter":
						activeSubscription(rt, w, map[string]any{"deadLetterPolicy": map[string]any{}})
					}

				case <-r.Context().Done():
				}
			default:
				w.WriteHeader(http.StatusInternalServerError)
			}
		})
		defer closeServer()
		// Cancel before closing the server even if an assertion fails at a barrier.
		defer cancel()
		successResult, failureResult := make(chan error, 1), make(chan error, 1)
		go func() { successResult <- ps.Validate(ctx) }()
		select {
		case <-successEntered:
		case <-ctx.Done():
			require.NoError(rt, ctx.Err())
		}
		go func() { failureResult <- ps.Validate(failureCtx) }()
		select {
		case <-failureEntered:
		case <-ctx.Done():
			require.NoError(rt, ctx.Err())
		}
		if failureLast {
			close(releaseSuccess)
			require.NoError(rt, <-successResult)
			if failureKind == "cancel" {
				cancelFailure()
			} else {
				close(releaseFailure)
			}
			require.Error(rt, <-failureResult)
		} else {
			if failureKind == "cancel" {
				cancelFailure()
			} else {
				close(releaseFailure)
			}
			require.Error(rt, <-failureResult)
			close(releaseSuccess)
			require.NoError(rt, <-successResult)
		}
		_, pullErr := ps.Pull(ctx)
		ackErr := ps.Acknowledge(ctx, []string{"synthetic-ack"})
		if failureLast {
			require.ErrorIs(rt, pullErr, ErrNotValidated)
			require.ErrorIs(rt, ackErr, ErrNotValidated)
		} else {
			require.NoError(rt, pullErr)
			require.NoError(rt, ackErr)
		}
	})
}

func TestPubSubServiceAccountCredentials(t *testing.T) {
	requirements := require.New(t)
	key, err := rsa.GenerateKey(rand.Reader, 1024)
	requirements.NoError(err)
	der, err := x509.MarshalPKCS8PrivateKey(key)
	requirements.NoError(err)
	privateKey := pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})
	body, err := json.Marshal(map[string]string{"type": "service_account", "project_id": "example", "private_key_id": "synthetic", "private_key": string(privateKey), "client_email": "subscriber@example.com", "client_id": "123", "token_uri": "https://oauth2.googleapis.com/token"})
	requirements.NoError(err)
	path := filepath.Join(t.TempDir(), "subscriber.json")
	requirements.NoError(os.WriteFile(path, body, 0600))
	ps, err := NewPubSubFromCredentials(t.Context(), path, subscription, topic)
	requirements.NoError(err)
	requirements.NotNil(ps)
	_, err = ps.Pull(t.Context())
	requirements.ErrorIs(err, ErrNotValidated)
}

func TestPubSubUnsupportedCredentialTypeProperty(t *testing.T) {
	path := filepath.Join(t.TempDir(), "subscriber.json")
	rapid.Check(t, func(rt *rapid.T) {
		kind := "unsupported_" + rapid.StringN(0, 60, -1).Draw(rt, "kind")
		body, err := json.Marshal(map[string]string{"type": kind, "private_key": "synthetic-private-marker"})
		require.NoError(rt, err)
		require.NoError(rt, os.WriteFile(path, body, 0600))
		ps, err := NewPubSubFromCredentials(t.Context(), path, subscription, topic)
		require.Error(rt, err)
		assert.Nil(rt, ps)
		assert.NotContains(rt, err.Error(), "synthetic-private-marker")
	})
}
