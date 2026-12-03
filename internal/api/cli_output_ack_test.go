package api

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestCLIOutputWithoutAckContinues(t *testing.T) {
	s, _ := newDelegatedTestServerWithGate(t, NewSerialOperationGate())
	stub, ok := s.store.(*stubSourceStore)
	require.True(t, ok)
	stub.runFunc = func(_ context.Context, _ CLIRunRequest, emit func(CLIRunEvent) error) error {
		return emit(CLIRunEvent{Type: "dedup-undo", Data: "To undo: example\n"})
	}
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/cli/run", bytes.NewBufferString(`{"args":["deduplicate"]}`))
	req.Header.Set("Authorization", "Bearer test-owner-key")
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.Router().ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
	decoder := json.NewDecoder(w.Body)
	var event CLIRunEvent
	require.NoError(t, decoder.Decode(&event))
	assert.Equal(t, "dedup-undo", event.Type)
	assert.Equal(t, "To undo: example\n", event.Data)
	assert.Empty(t, event.AckToken)
	require.NoError(t, decoder.Decode(&event))
	assert.Equal(t, cliStreamEventTypeComplete, event.Type)
}

func TestCLIOutputAckWaitsForClient(t *testing.T) {
	released := make(chan error, 1)
	s, _ := newDelegatedTestServerWithGate(t, NewSerialOperationGate())
	stub, ok := s.store.(*stubSourceStore)
	require.True(t, ok)
	stub.runFunc = func(_ context.Context, _ CLIRunRequest, emit func(CLIRunEvent) error) error {
		err := emit(CLIRunEvent{Type: "dedup-undo", Data: "To undo: example\n"})
		released <- err
		return err
	}
	srv := httptest.NewServer(s.Router())
	defer srv.Close()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/v1/cli/run", bytes.NewBufferString(`{"args":["deduplicate"],"output_ack":true}`))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer test-owner-key")
	req.Header.Set("Content-Type", "application/json")
	resp, err := srv.Client().Do(req)
	require.NoError(t, err)
	defer func() { _ = resp.Body.Close() }()
	line, err := bufio.NewReader(resp.Body).ReadBytes('\n')
	require.NoError(t, err)
	var event CLIRunEvent
	require.NoError(t, json.Unmarshal(line, &event))
	require.NotEmpty(t, event.AckToken)
	premature := false
	select {
	case <-released:
		premature = true
	default:
	}
	assert.False(t, premature, "runner resumed before acknowledgement")
	body, err := json.Marshal(cliOutputAckRequest{Token: event.AckToken})
	require.NoError(t, err)
	ackReq, err := http.NewRequestWithContext(ctx, http.MethodPost, srv.URL+"/api/v1/cli/output-ack", bytes.NewReader(body))
	require.NoError(t, err)
	ackReq.Header.Set("Authorization", "Bearer test-owner-key")
	ackReq.Header.Set("Content-Type", "application/json")
	ackResp, err := srv.Client().Do(ackReq)
	require.NoError(t, err)
	defer func() { _ = ackResp.Body.Close() }()
	assert.Equal(t, http.StatusOK, ackResp.StatusCode)
	if !premature {
		select {
		case err := <-released:
			require.NoError(t, err)
		case <-ctx.Done():
			require.NoError(t, ctx.Err())
		}
	}
}
