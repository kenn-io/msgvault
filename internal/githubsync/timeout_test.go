package githubsync

import (
	"net/http"
	"testing"
	"testing/synctest"
	"time"

	"github.com/google/go-github/v93/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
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
		server := &silentServer{}
		base := "https://api.github.example.test/"
		client, err := newClient("synthetic", server, github.WithURLs(&base, nil))
		require.NoError(t, err)

		_, _, _, err = client.getRaw(t.Context(), "user", "")
		require.Error(t, err)
		require.NotEmpty(t, server.waited)
		assert.Equal(t, requestTimeout, server.waited[0])
	})
}
