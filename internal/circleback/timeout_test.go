package circleback

import (
	"net/http"
	"testing"
	"testing/synctest"
	"time"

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

func TestConnectGivesUpOnASilentServer(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		server := &silentServer{}
		_, err := connect(t.Context(), "https://mcp.example.test", nil, server)
		require.Error(t, err)
		require.NotEmpty(t, server.waited)
		assert.Equal(t, 2*time.Minute, server.waited[0])
	})
}
