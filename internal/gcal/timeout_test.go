package gcal

import (
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
)

// silentServer accepts every request and never answers.
type silentServer struct{ waited []time.Duration }

func (s *silentServer) RoundTrip(r *http.Request) (*http.Response, error) {
	start := time.Now()
	<-r.Context().Done()
	s.waited = append(s.waited, time.Since(start))
	return nil, r.Context().Err()
}

func TestClientGivesUpOnASilentServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		defaultTimeoutBefore := http.DefaultClient.Timeout
		server := &silentServer{}
		client := NewClient(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "synthetic"}),
			WithBaseURL("https://calendar.example.test"))
		client.httpClient.Transport = server

		_, err := client.ListCalendars(t.Context(), "")
		require.Error(t, err)
		require.NotEmpty(t, server.waited)
		assert.Equal(t, requestTimeout, server.waited[0])
		assert.Equal(t, defaultTimeoutBefore, http.DefaultClient.Timeout)
	})
}
