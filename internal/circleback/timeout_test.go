package circleback

import (
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestConnectGivesUpOnASilentServer(t *testing.T) {
	abandoned := make(chan struct{}, 10)
	release := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		// Reading the body lets the server notice that the client has left.
		_, _ = io.Copy(io.Discard, r.Body)
		select {
		case <-r.Context().Done():
			abandoned <- struct{}{}
		case <-release:
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(func() { close(release) })

	_, err := connect(t.Context(), server.URL, nil, 50*time.Millisecond)
	require.Error(t, err)
	<-abandoned
}
