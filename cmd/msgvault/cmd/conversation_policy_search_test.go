package cmd

import (
	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
)

func TestConversationPolicyIncludeColdNeverReranksCold(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	t.Cleanup(srv.Close)
	cfg := testConfigValue()
	cfg.Remote.URL = srv.URL
	cfg.Remote.AllowInsecure = true
	for _, mode := range []string{"vector", "hybrid"} {
		for _, args := range [][]string{{"search", "needle include:cold", "--mode", mode}, {"search", "needle", "--include-cold", "--mode", mode}} {
			resetSearchFlags()
			t.Cleanup(resetSearchFlags)
			root := newTestRootCmd()
			attachSearchCommand(t, root)
			root.SetOut(io.Discard)
			root.SetErr(io.Discard)
			root.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
			root.SetArgs(args)
			require.ErrorContains(t, root.Execute(), "include:cold requires --mode=fts")
		}
	}
	assert.Zero(t, calls.Load())
}

func TestConversationPolicyIncludeColdRemoteRoundTrip(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	resetSearchFlags()
	t.Cleanup(resetSearchFlags)
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v1/health" {
			w.Header().Set("Content-Type", "application/json")
			_, err := w.Write([]byte(`{"status":"ok","api_schema_version":"` + api.APISchemaVersion + `"}`))
			assertions.NoError(err)
			return
		}
		calls.Add(1)
		assertions.Equal("/api/v1/cli/search", r.URL.Path)
		q := search.ParseOR(r.URL.Query().Get("q"))
		assertions.True(q.IncludeCold)
		assertions.Len(q.Alternatives, 2)
		w.Header().Set("Content-Type", "application/json")
		_, err := w.Write([]byte(`{"results":[]}`))
		assertions.NoError(err)
	}))
	t.Cleanup(srv.Close)
	cfg := testConfigValue()
	cfg.Remote.URL = srv.URL
	cfg.Remote.AllowInsecure = true
	root := newTestRootCmd()
	attachSearchCommand(t, root)
	root.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	root.SetArgs([]string{"search", "subject:needle | subject:other", "--include-cold", "--json"})
	requirements.NoError(root.Execute())
	assertions.Equal(int32(1), calls.Load())
}

// attachSearchCommand runs the global search command under a test root. Adding
// a command reparents it, so the cleanup returns it to the real root; otherwise
// later tests that run search through rootCmd inherit this test's root and its
// canceled context.
func attachSearchCommand(t *testing.T, root *cobra.Command) {
	t.Helper()
	root.AddCommand(searchCmd)
	t.Cleanup(func() {
		root.RemoveCommand(searchCmd)
		rootCmd.RemoveCommand(searchCmd)
		rootCmd.AddCommand(searchCmd)
	})
}
