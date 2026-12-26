package cmd

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/identitycmd/identitytest"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestIdentityDiscoverProviderSourceIDApplyConfirmJSONUsesHTTPAndSuppressesProgress(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	dataDir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/ping" {
			daemon.NewPingHandler(daemon.PingHandlerOptions{Service: daemonService, Version: Version}).ServeHTTP(w, r)
			return
		}
		assertions.Equal("/api/v1/cli/identities/discover", r.URL.Path)
		var req identityops.DiscoverRequest
		if !assertions.NoError(json.NewDecoder(r.Body).Decode(&req), "decode discovery request") {
			http.Error(w, "bad discovery request", http.StatusBadRequest)
			return
		}
		assertions.Equal(identityops.SourceSelector{SourceID: 14}, req.SourceSelector)
		assertions.True(req.Apply)
		assertions.True(req.Provider)
		assertions.Equal([]string{"weak@example.test"}, req.Confirm)
		w.Header().Set("Content-Type", "application/x-ndjson")
		assertions.NoError(json.NewEncoder(w).Encode(identityops.DiscoverEvent{
			Type: "progress", Progress: &identityops.DiscoverProgress{Done: 2, Total: 2, Candidates: 1},
		}))
		result := identitytest.DiscoverResult()
		assertions.NoError(json.NewEncoder(w).Encode(identityops.DiscoverEvent{Type: "result", Result: &result}))
	}))
	t.Cleanup(srv.Close)
	writeStatsHTTPDaemonRuntime(t, dataDir, srv)

	root := localIdentityRoot(t, dataDir)
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs([]string{
		"identity", "discover", "--source-id", "14", "--apply", "--provider",
		"--confirm", "weak@example.test", "--json",
	})

	requirements.NoError(root.Execute())
	assertions.Empty(stderr.String(), "JSON mode suppresses progress")
	var got identityops.DiscoverResult
	requirements.NoError(json.Unmarshal(stdout.Bytes(), &got))
	assertions.Equal(identitytest.DiscoverResult(), got)
}

func TestIdentityImportStdinPreviewShowsHumanStates(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st, root, stdout, stderr := newIdentityCLITest(t)
	_, err := st.GetOrCreateSource("imap", "primary@example.test")
	requirements.NoError(err)
	root.SetIn(strings.NewReader(`{
		"identities":[
			{"identifier":"old@example.test","state":"disabled"},
			{"identifier":"waiting@example.test","state":"pending"}
		]
	}`))
	root.SetArgs([]string{"identity", "import", "primary@example.test", "--stdin"})

	requirements.NoError(root.Execute())
	assertions.Empty(stderr.String())
	text := stdout.String()
	assertions.Contains(text, "Identity import for primary@example.test")
	assertions.Contains(text, "old@example.test")
	assertions.Contains(text, "states: disabled")
	assertions.Contains(text, "waiting@example.test")
	assertions.Contains(text, "states: pending")
	assertions.Contains(text, "Applied 0 identity confirmation(s).")
}

func TestIdentityImportJSONFileApplyUsesSourceIDAndStableOutput(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st, root, stdout, stderr := newIdentityCLITest(t)
	source, err := st.GetOrCreateSource("imap", "primary@example.test")
	requirements.NoError(err)
	inputFile := filepath.Join(t.TempDir(), "aliases")
	requirements.NoError(os.WriteFile(inputFile, []byte(`[
		{"identifier":"Waiting@Example.test","state":"pending"},
		{"identifier":"active@example.test","state":"enabled"}
	]`), 0o600))
	root.SetArgs([]string{
		"identity", "import", "--source-id", strconv.FormatInt(source.ID, 10),
		"--file", inputFile, "--signal", "bulk-import", "--apply", "--json",
	})

	requirements.NoError(root.Execute())
	assertions.Empty(stderr.String())
	var result identityops.ImportResult
	requirements.NoError(json.Unmarshal(stdout.Bytes(), &result))
	assertions.Equal("bulk-import", result.Signal)
	assertions.Equal([]string{"active@example.test", "Waiting@Example.test"}, []string{
		result.Candidates[0].Identifier,
		result.Candidates[1].Identifier,
	})
	assertions.Equal([]store.IdentityConfirmationOutcome{
		{Identifier: "active@example.test", Added: true, Signals: []string{"bulk-import"}},
		{Identifier: "Waiting@Example.test", Added: true, Signals: []string{"bulk-import"}},
	}, result.Applied)
	assertions.Equal(1, strings.Count(strings.TrimSpace(stdout.String()), "\n{")+1,
		"JSON mode emits one stable document")
}

func localIdentityRoot(t *testing.T, dir string) *cobra.Command {
	t.Helper()
	cfg := &config.Config{
		HomeDir: dir,
		Data:    config.DataConfig{DataDir: dir},
		Remote:  config.RemoteConfig{URL: "http://configured-daemonclient.invalid"},
	}
	root := newTestRootCmd()
	root.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{useLocal: true}))
	root.AddCommand(newIdentityCommand())
	return root
}

func newIdentityCLITest(t *testing.T) (*store.Store, *cobra.Command, *bytes.Buffer, *bytes.Buffer) {
	t.Helper()
	dir := t.TempDir()
	st := testutil.NewSQLiteTestStoreAt(t, filepath.Join(dir, "msgvault.db"))
	startStoreAPIDaemon(t, dir, st, nil)
	root := localIdentityRoot(t, dir)
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	return st, root, &stdout, &stderr
}

func TestIdentityListUsesLocalDaemonHTTPAndPreservesOutput(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dataDir := t.TempDir()
	server, requests := identityHTTPDaemon(t)
	writeStatsHTTPDaemonRuntime(t, dataDir, server)

	cmd := localIdentityRoot(t, dataDir)
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"identity", "list"})
	err := cmd.Execute()
	require.NoError(err, "identity list")

	assert.Equal(1, int(requests.Load()), "identity endpoint calls")
	assert.Empty(stderr.String(), "stderr")
	assert.Contains(stdout.String(), "ACCOUNT", "table header")
	assert.Contains(stdout.String(), "alice@example.com", "identity row")
	assert.Contains(stdout.String(), "manual", "signal")
	assert.Contains(stdout.String(), "2024-01-02 03:04", "confirmed timestamp")
	assert.Contains(stdout.String(), "(none)", "none row")
}

func TestIdentityShowUsesLocalDaemonHTTPAndPreservesHint(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dataDir := t.TempDir()
	server, requests := identityHTTPDaemon(t)
	writeStatsHTTPDaemonRuntime(t, dataDir, server)

	cmd := localIdentityRoot(t, dataDir)
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"identity", "show", "empty@example.com"})
	err := cmd.Execute()
	require.NoError(err, "identity show")

	assert.Equal(1, int(requests.Load()), "identity endpoint calls")
	assert.Empty(stderr.String(), "stderr")
	assert.Contains(stdout.String(), "(none)", "none row")
	assert.Contains(stdout.String(), "msgvault identity add empty@example.com <identifier>", "empty identity hint")
}

func TestIdentityAddUsesLocalDaemonHTTPAndPreservesOutput(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dataDir := t.TempDir()
	server, requests := identityHTTPDaemon(t)
	writeStatsHTTPDaemonRuntime(t, dataDir, server)

	cmd := localIdentityRoot(t, dataDir)
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"identity", "add", "alice@example.com", "extra@example.com"})
	err := cmd.Execute()
	require.NoError(err, "identity add")

	assert.Equal(1, int(requests.Load()), "identity endpoint calls")
	assert.Empty(stderr.String(), "stderr")
	assert.Contains(stdout.String(),
		"Added extra@example.com to alice@example.com (signal: manual).",
		"add confirmation")
}

func TestIdentityRemoveUsesLocalDaemonHTTPAndPreservesWarning(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dataDir := t.TempDir()
	server, requests := identityHTTPDaemon(t)
	writeStatsHTTPDaemonRuntime(t, dataDir, server)

	cmd := localIdentityRoot(t, dataDir)
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"identity", "remove", "alice@example.com", "alice@example.com"})
	err := cmd.Execute()
	require.NoError(err, "identity remove")

	assert.Equal(1, int(requests.Load()), "identity endpoint calls")
	assert.Empty(stderr.String(), "stderr")
	assert.Contains(stdout.String(),
		"Removed alice@example.com from alice@example.com.",
		"remove confirmation")
	assert.Contains(stdout.String(), "Warning: alice@example.com now has no confirmed identity.",
		"last-identity warning")
}

func identityHTTPDaemon(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	requests := &atomic.Int32{}
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	mux.HandleFunc("/api/v1/cli/identities", func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		switch r.Method {
		case http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Query().Get("account") {
			case "":
				_, _ = w.Write([]byte(`{
					"rows": [{
						"account": "alice@example.com",
						"source_id": 7,
						"source_type": "gmail",
						"identifier": "alice@example.com",
						"signals": ["manual"],
						"confirmed_at": "2024-01-02T03:04:05Z"
					}, {
						"account": "old-mbox",
						"source_id": 8,
						"source_type": "mbox",
						"signals": [],
						"none": true
					}]
				}`))
			case "empty@example.com":
				assert.Equal(t, "true", r.URL.Query().Get("primary_only"), "identity show primary-only query")
				_, _ = w.Write([]byte(`{
					"rows": [{
						"account": "empty@example.com",
						"source_id": 9,
						"source_type": "gmail",
						"signals": [],
						"none": true
					}]
				}`))
			default:
				http.Error(w, "unexpected account", http.StatusBadRequest)
			}
		case http.MethodPost:
			var req struct {
				Account    string `json:"account"`
				Identifier string `json:"identifier"`
				Signal     string `json:"signal"`
			}
			if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req), "decode add request") {
				http.Error(w, "bad add request", http.StatusBadRequest)
				return
			}
			assert.Equal(t, "alice@example.com", req.Account, "add account")
			assert.Equal(t, "extra@example.com", req.Identifier, "add identifier")
			assert.Equal(t, "manual", req.Signal, "add signal")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"account": "alice@example.com",
				"identifier": "extra@example.com",
				"signal": "manual",
				"outcome": "added"
			}`))
		case http.MethodDelete:
			var req struct {
				Account    string `json:"account"`
				Identifier string `json:"identifier"`
			}
			if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&req), "decode remove request") {
				http.Error(w, "bad remove request", http.StatusBadRequest)
				return
			}
			assert.Equal(t, "alice@example.com", req.Account, "remove account")
			assert.Equal(t, "alice@example.com", req.Identifier, "remove identifier")
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"account": "alice@example.com",
				"identifier": "alice@example.com",
				"removed": 1,
				"no_identity": true
			}`))
		default:
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		}
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, requests
}
