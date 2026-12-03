package gcal

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

// unauthorizedTokenSource mimics a service account whose domain-wide
// delegation does not cover the requested scope: Google answers the token
// exchange with 401 unauthorized_client before any API request is made.
type unauthorizedTokenSource struct{ calls int }

func (u *unauthorizedTokenSource) Token() (*oauth2.Token, error) {
	u.calls++
	return nil, &oauth2.RetrieveError{
		Response: &http.Response{StatusCode: http.StatusUnauthorized},
		Body:     []byte(`{"error":"unauthorized_client"}`),
	}
}

// flakyTokenSource mimics Google's token endpoint answering 503 once before
// issuing a token: transient, so the request loop must retry it.
type flakyTokenSource struct{ calls int }

func (f *flakyTokenSource) Token() (*oauth2.Token, error) {
	f.calls++
	if f.calls == 1 {
		return nil, &oauth2.RetrieveError{
			Response: &http.Response{StatusCode: http.StatusServiceUnavailable},
			Body:     []byte(`upstream unavailable`),
		}
	}
	return &oauth2.Token{AccessToken: "t"}, nil
}

func newTokenErrorTestClient(t *testing.T, ts oauth2.TokenSource, srv *httptest.Server) *Client {
	t.Helper()
	c := NewClient(ts, WithBaseURL(srv.URL))
	transport, ok := c.httpClient.Transport.(*oauth2.Transport)
	require.True(t, ok, "expected oauth2.Transport")
	transport.Base = srv.Client().Transport
	return c
}

// A credential failure must surface immediately with Google's error text —
// not be retried as a network error for ten minutes of backoff.
func TestRequest_TokenSourceErrorFailsFast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			assert.Fail(t, "API must not be reached when the token exchange fails")
			w.WriteHeader(http.StatusOK)
		}))

		ts := &unauthorizedTokenSource{}
		c := newTokenErrorTestClient(t, ts, srv)

		start := time.Now()
		_, err := c.ListCalendars(t.Context(), "")
		require.Error(t, err)

		assert := assert.New(t)
		var rerr *oauth2.RetrieveError
		require.ErrorAs(t, err, &rerr, "the oauth2 RetrieveError must be preserved in the chain")
		assert.Contains(err.Error(), "unauthorized_client")
		assert.Equal(1, ts.calls, "no retry on a credential error")
		assert.Zero(time.Since(start), "must not back off")
	})
}

func TestMutation_TokenSourceFailureIsNotUnknownOutcome(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)
		providerCalls := 0
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			providerCalls++
			w.WriteHeader(http.StatusNoContent)
		}))

		ts := &unauthorizedTokenSource{}
		c := newTokenErrorTestClient(t, ts, srv)
		_, err := c.InsertEvent(t.Context(), "team@example.com", EventInput{}, MutationOptions{})
		requirements.Error(err)
		requirements.NotErrorIs(err, ErrOutcomeUnknown)

		var retrieveErr *oauth2.RetrieveError
		requirements.ErrorAs(err, &retrieveErr)
		assertions.Equal(1, ts.calls)
		assertions.Zero(providerCalls)
	})
}

// A 5xx from the token endpoint is not a credential problem and must go
// through the normal retry policy instead of failing fast.
func TestRequest_TransientTokenErrorIsRetried(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(`{"items":[]}`))
		}))

		ts := &flakyTokenSource{}
		c := newTokenErrorTestClient(t, ts, srv)

		_, err := c.ListCalendars(t.Context(), "")
		require.NoError(t, err)
		assert.Equal(t, 2, ts.calls, "token fetch retried after a 503")
	})
}

// "API not enabled in this project" arrives as a 403 in domain usageLimits —
// the same domain as real quota errors — but must not be retried.
func TestRequest_AccessNotConfiguredFailsFast(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		calls := 0
		srv := httptest.NewTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			calls++
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"error":{"code":403,"message":"Google Calendar API has not been used in project 123 before or it is disabled.","errors":[{"message":"...","domain":"usageLimits","reason":"accessNotConfigured"}],"status":"PERMISSION_DENIED"}}`))
		}))

		c := newTokenErrorTestClient(t, oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "t"}), srv)
		start := time.Now()
		_, err := c.ListCalendars(t.Context(), "")
		require.Error(t, err)
		assert := assert.New(t)
		assert.Contains(err.Error(), "has not been used in project")
		assert.Equal(1, calls, "no retry on accessNotConfigured")
		assert.Zero(time.Since(start), "must not back off")
	})
}
