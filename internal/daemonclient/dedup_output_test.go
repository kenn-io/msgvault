package daemonclient

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDedupUndoOutputAcknowledgedAfterWrite(t *testing.T) {
	for _, fail := range []bool{false, true} {
		t.Run(fmt.Sprintf("write failure=%t", fail), func(t *testing.T) {
			ack := make(chan struct{}, 1)
			received := make(chan struct{}, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path == "/api/v1/cli/output-ack" {
					received <- struct{}{}
					ack <- struct{}{}
					w.WriteHeader(http.StatusOK)
					return
				}
				_, _ = fmt.Fprintln(w, `{"type":"dedup-undo","data":"To undo: example\n","ack_token":"test-token"}`)
				flusher, ok := w.(http.Flusher)
				if !assert.True(t, ok) {
					return
				}
				flusher.Flush()
				select {
				case <-ack:
					_, _ = fmt.Fprintln(w, `{"type":"complete"}`)
				case <-r.Context().Done():
				}
			}))
			defer server.Close()
			client, err := New(Config{URL: server.URL, AllowInsecure: true, RequestMode: RequestModeCLI})
			require.NoError(t, err)
			defer func() { _ = client.Close() }()
			writeErr := errors.New("output failed")
			err = client.RunCLICommand(t.Context(), CLIRunRequest{Args: []string{"deduplicate", "--delete-dups-from-source-server"}}, func(stream, data string) error {
				assert.Equal(t, "stdout", stream)
				assert.Contains(t, data, "To undo:")
				select {
				case <-ack:
					assert.Fail(t, "acknowledged before output")
				default:
				}
				if fail {
					return writeErr
				}
				return nil
			})
			if fail {
				require.ErrorIs(t, err, writeErr)
				select {
				case <-received:
					assert.Fail(t, "acknowledged failed output")
				default:
				}
			} else {
				require.NoError(t, err)
			}
		})
	}
}
