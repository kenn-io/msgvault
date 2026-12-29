package docbanktest

import (
	"encoding/json/v2"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
)

const MediaKeyEnv = "MSGVAULT_TEST_BEEPER_MEDIA_KEY"

// RetentionServer accepts Docbank supplied-media retention requests.
type RetentionServer struct {
	Mu         sync.Mutex
	requests   int
	Operations []string
	Hang       atomic.Bool
	FailStatus atomic.Int32
	Arrived    chan struct{}
	Release    chan struct{}
}

func NewRetentionServer(t *testing.T) (*RetentionServer, *httptest.Server) {
	t.Helper()
	server := &RetentionServer{Arrived: make(chan struct{}, 10), Release: make(chan struct{})}
	httpServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		server.Mu.Lock()
		server.requests++
		server.Mu.Unlock()
		if status := server.FailStatus.Load(); status != 0 {
			http.Error(w, "secret response body", int(status))
			server.Arrived <- struct{}{}
			return
		}
		if !assert.Equal(t, "synthetic-key", r.Header.Get("X-Api-Key")) {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		reader, err := r.MultipartReader()
		if !assert.NoError(t, err) {
			return
		}
		part, err := reader.NextPart()
		if !assert.NoError(t, err) {
			return
		}
		var metadata struct {
			OperationID string `json:"operation_id"`
		}
		assert.NoError(t, json.UnmarshalRead(part, &metadata))
		server.Arrived <- struct{}{}
		_, _ = io.Copy(io.Discard, r.Body)
		if server.Hang.Load() {
			select {
			case <-r.Context().Done():
				server.Mu.Lock()
				server.Operations = append(server.Operations, metadata.OperationID)
				server.Mu.Unlock()
				return
			case <-server.Release:
			}
		}
		server.Mu.Lock()
		server.Operations = append(server.Operations, metadata.OperationID)
		server.Mu.Unlock()
		data, err := json.Marshal(map[string]string{"vault_uid": "vault", "source_id": "source",
			"source_version_id": "version", "content_version_id": "content", "occurrence_id": "occurrence",
			"operation_id": metadata.OperationID, "operation_state": "succeeded", "coverage_state": "unprocessed"})
		if !assert.NoError(t, err) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(data)
	}))
	t.Cleanup(httpServer.Close)
	return server, httpServer
}

func (s *RetentionServer) RequestCount() int {
	s.Mu.Lock()
	defer s.Mu.Unlock()
	return s.requests
}
