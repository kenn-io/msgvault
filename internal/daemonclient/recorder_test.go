package daemonclient

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/hex"
	"go.kenn.io/msgvault/internal/meetingimport"
	"go.kenn.io/msgvault/internal/muesli"
)

var recorderContractCases = []struct {
	name, path string
	send       func(context.Context, *Client) (int64, error)
}{
	{"Hex", "/api/v1/import/hex", func(ctx context.Context, c *Client) (int64, error) {
		r, err := c.ImportHex(ctx, hex.RemoteRequest{Action: "register", Source: meetingimport.Source{Identifier: "recorder", AccountEmail: "user@example.com"}})
		return r.SourceID, err
	}},
	{"Muesli", "/api/v1/import/muesli", func(ctx context.Context, c *Client) (int64, error) {
		r, err := c.ImportMuesli(ctx, muesli.RemoteRequest{Action: "register", Source: meetingimport.Source{Identifier: "recorder", AccountEmail: "user@example.com"}})
		return r.SourceID, err
	}},
}

func TestRecorderImportRetriesImmutableAuthenticatedBody(t *testing.T) {
	for _, tc := range recorderContractCases {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			var bodies []string
			server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal("test-owner-key", r.Header.Get("X-Api-Key"))
				assert.Equal(tc.path, r.URL.Path)
				body, err := io.ReadAll(r.Body)
				if !assert.NoError(err) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				bodies = append(bodies, string(body))
				w.Header().Set("Content-Type", "application/json")
				if len(bodies) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(`{"error":"operation_in_progress","message":"import busy"}`))
					return
				}
				_, _ = w.Write([]byte(`{"status":"registered","source_id":1,"changed":false}`))
			}))
			defer server.Close()
			client, err := New(Config{URL: server.URL, APIKey: "test-owner-key"})
			require.NoError(err)
			client.httpClient = server.Client()
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			sourceID, err := tc.send(ctx, client)
			require.NoError(err)
			assert.Equal(int64(1), sourceID)
			require.Len(bodies, 2)
			assert.Equal(bodies[0], bodies[1])
		})
	}
}

func TestRecorderImportWaitsOutRateLimit(t *testing.T) {
	// A short default delay makes the virtual-clock check fail unless the
	// client waits for the server's requested Retry-After.
	oldDelay := operationBusyRetryDelay
	operationBusyRetryDelay = time.Millisecond
	t.Cleanup(func() { operationBusyRetryDelay = oldDelay })
	synctest.Test(t, func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		var attempts []time.Time
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts = append(attempts, time.Now())
			w.Header().Set("Content-Type", "application/json")
			if len(attempts) == 1 {
				w.Header().Set("Retry-After", "5")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = w.Write([]byte(`{"error":"rate_limit_exceeded","message":"Too many requests. Please slow down."}`))
				return
			}
			_, _ = w.Write([]byte(`{"status":"registered","source_id":1,"changed":false}`))
		}))
		client, err := New(Config{URL: "http://127.0.0.1", AllowInsecure: true, APIKey: "test-owner-key", HTTPClient: server.Client()})
		require.NoError(err)
		result, err := client.ImportHex(t.Context(), hex.RemoteRequest{Action: "register", Source: meetingimport.Source{Identifier: "recorder", AccountEmail: "user@example.com"}})
		require.NoError(err, "a rate-limited upload resumes instead of ending the scan")
		assert.Equal(int64(1), result.SourceID)
		require.Len(attempts, 2)
		assert.Equal(5*time.Second, attempts[1].Sub(attempts[0]), "the retry honors Retry-After")
	})
}

func TestRecorderImportRateLimitStopsWhenCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		attempts := 0
		server := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			attempts++
			w.Header().Set("Retry-After", "3600")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		client, err := New(Config{URL: "http://127.0.0.1", AllowInsecure: true, APIKey: "test-owner-key", HTTPClient: server.Client()})
		require.NoError(err)
		done := make(chan error, 1)
		go func() {
			_, err := client.ImportHex(ctx, hex.RemoteRequest{Action: "register", Source: meetingimport.Source{Identifier: "recorder", AccountEmail: "user@example.com"}})
			done <- err
		}()
		// In-memory I/O finishes before Wait observes the goroutine blocked on Retry-After.
		synctest.Wait()
		require.Equal(1, attempts)
		require.Empty(done)
		cancel()
		synctest.Wait()
		require.Len(done, 1, "cancellation interrupts Retry-After before its timer fires")
		require.ErrorIs(<-done, context.Canceled)
		assert.Equal(t, 1, attempts, "cancellation prevents another request")
	})
}

var recorderResponseCases = []struct {
	name        string
	decode      func(*http.Response) error
	recordError error
}{
	{"Hex", func(response *http.Response) error {
		_, err := decodeRecorderResponse[hex.RemoteResult](response, hexRecorderErrors)
		return err
	}, hex.ErrRemoteValidation},
	{"Muesli", func(response *http.Response) error {
		_, err := decodeRecorderResponse[muesli.RemoteResult](response, muesliRecorderErrors)
		return err
	}, muesli.ErrRemoteValidation},
}

func TestRecorderRemoteValidationIsFatal(t *testing.T) {
	for _, tc := range recorderResponseCases {
		t.Run(tc.name, func(t *testing.T) {
			response := &http.Response{StatusCode: http.StatusUnprocessableEntity, Body: io.NopCloser(strings.NewReader(`{"error":"validation_failed"}`))}
			err := tc.decode(response)
			require.Error(t, err)
			assert.NotErrorIs(t, err, tc.recordError, "server rejection can be a source mismatch and must abort")
		})
	}
}

func TestRecorderRemoteRecordValidationCanContinue(t *testing.T) {
	for _, tc := range recorderResponseCases {
		t.Run(tc.name, func(t *testing.T) {
			response := &http.Response{StatusCode: http.StatusUnprocessableEntity, Body: io.NopCloser(strings.NewReader(`{"error":"record_validation_failed","message":"attendee@example.com"}`))}
			err := tc.decode(response)
			require.ErrorIs(t, err, tc.recordError)
			assert.NotContains(t, err.Error(), "attendee@example.com")
		})
	}
}
