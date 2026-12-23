package cmd

import (
	"bytes"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// TestStatsCommand_EmptyCollectionRejected verifies that
// `stats --collection <name>` errors out when the named collection
// has zero member sources, instead of silently falling through to
// archive-wide stats. Regression test for iter13 codex Medium:
// previously, an empty collection produced a non-IsEmpty Scope but
// SourceIDs() returned an empty slice, and GetStatsForScope treats
// an empty slice as unscoped/global.
func TestStatsCommand_EmptyCollectionRejected(t *testing.T) {
	cfg := testConfigValue()
	logger := testLoggerValue()
	useLocal := false

	require := require.New(t)
	dataDir := t.TempDir()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err, "create source")
	_, err = st.CreateCollection("empty", "test", []int64{src.ID})
	require.NoError(err, "create collection")
	require.NoError(st.RemoveSourcesFromCollection("empty", []int64{src.ID}), "remove source from collection")
	startStoreAPIDaemon(t, dataDir, st, nil)

	savedCfg := cfg
	savedLogger := logger
	savedUseLocal := useLocal
	savedStatsAccount := statsAccount
	savedStatsCollection := statsCollection
	defer func() {
		cfg = savedCfg
		logger = savedLogger
		useLocal = savedUseLocal
		statsAccount = savedStatsAccount
		statsCollection = savedStatsCollection
	}()

	cfg = &config.Config{
		HomeDir: dataDir,
		Data:    config.DataConfig{DataDir: dataDir},
		Remote:  config.RemoteConfig{URL: "http://configured-daemonclient.invalid"},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	logger = slog.New(slog.NewTextHandler(os.Stderr, nil))
	useLocal = true
	invocationFromContext(testCtx).options.useLocal = true
	statsCollection = "empty"

	testCmd := &cobra.Command{Use: "stats", RunE: statsCmd.RunE}
	testCmd.Flags().StringVar(&statsAccount, "account", "", "")
	testCmd.Flags().StringVar(&statsCollection, "collection", "empty", "")

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(testCmd)
	root.SetArgs([]string{"stats", "--collection", "empty"})

	err = root.Execute()
	require.Error(err, "expected error for empty collection")
	assert.Contains(t, err.Error(), "no member accounts")
}

func TestStatsCommand_ScopedUsesLocalDaemonHTTPAndPreservesLocalOutput(t *testing.T) {
	cfg := testConfigValue()
	logger := testLoggerValue()
	useLocal := false

	require := require.New(t)
	assertions := assert.New(t)
	dataDir := t.TempDir()
	testCfg := &config.Config{
		HomeDir: dataDir,
		Data:    config.DataConfig{DataDir: dataDir},
	}
	server, statsRequests := statsHTTPDaemon(t)
	writeStatsHTTPDaemonRuntime(t, dataDir, server)

	savedCfg := cfg
	savedLogger := logger
	savedUseLocal := useLocal
	savedStatsAccount := statsAccount
	savedStatsCollection := statsCollection
	defer func() {
		cfg = savedCfg
		logger = savedLogger
		useLocal = savedUseLocal
		statsAccount = savedStatsAccount
		statsCollection = savedStatsCollection
	}()

	cfg = testCfg
	logger = slog.New(slog.DiscardHandler)
	useLocal = true
	testCtx := testInvocationContext(t.Context(), testCfg, invocationOptions{useLocal: true})
	statsAccount = ""
	statsCollection = "Important"

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd := &cobra.Command{Use: "stats", RunE: runStats}
	cmd.SetContext(testCtx)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	err := cmd.Execute()
	require.NoError(err, "stats command")

	assert.Equal(t, int32(1), statsRequests.Load(), "exactly one CLI stats request")
	assertions.Empty(stderr.String(), "stderr")
	assertions.Equal(`Stats for collection "Important" (2 accounts):
  Messages:    8
  Threads:     6
  Attachments: 3
  Labels:      9
  Accounts:    2
  Size:        2.00 MB

Note: Size is global (not scoped).
`, stdout.String())
}

func TestStatsCommand_UnscopedUsesLocalDaemonHTTPAndPreservesLocalOutput(t *testing.T) {
	cfg := testConfigValue()
	logger := testLoggerValue()
	useLocal := false

	require := require.New(t)
	assertions := assert.New(t)
	dataDir := t.TempDir()
	testCfg := &config.Config{
		HomeDir: dataDir,
		Data:    config.DataConfig{DataDir: dataDir},
	}
	server, statsRequests := statsHTTPDaemon(t)
	writeStatsHTTPDaemonRuntime(t, dataDir, server)

	savedCfg := cfg
	savedLogger := logger
	savedUseLocal := useLocal
	savedStatsAccount := statsAccount
	savedStatsCollection := statsCollection
	defer func() {
		cfg = savedCfg
		logger = savedLogger
		useLocal = savedUseLocal
		statsAccount = savedStatsAccount
		statsCollection = savedStatsCollection
	}()

	cfg = testCfg
	logger = slog.New(slog.DiscardHandler)
	useLocal = true
	testCtx := testInvocationContext(t.Context(), testCfg, invocationOptions{useLocal: true})
	statsAccount = ""
	statsCollection = ""

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd := &cobra.Command{Use: "stats", RunE: runStats}
	cmd.SetContext(testCtx)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)

	err := cmd.Execute()
	require.NoError(err, "stats command")

	assert.Equal(t, int32(1), statsRequests.Load(), "exactly one CLI stats request")
	assertions.Empty(stderr.String(), "stderr")
	assertions.Equal("Database: "+testCfg.DatabaseDSN()+`
  Messages:    3
  Threads:     2
  Attachments: 5
  Labels:      4
  Accounts:    1
  Size:        1.00 MB
`, stdout.String())
}

func statsHTTPDaemon(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	statsRequests := &atomic.Int32{}
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	mux.HandleFunc("/api/v1/stats", func(w http.ResponseWriter, _ *http.Request) {
		assert.Fail(t, "stats command must not use the general statistics route")
		http.Error(w, "use /api/v1/cli/stats", http.StatusInternalServerError)
	})
	mux.HandleFunc("/api/v1/cli/stats", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		statsRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("source_id") == "42" {
			_, _ = w.Write([]byte(`{"stats":{"total_messages":7},"scope_label":"alice@example.com","scope_source_count":1}`))
			return
		}
		if r.URL.Query().Get("collection") == "Important" {
			_, _ = w.Write([]byte(`{
				"stats": {
					"total_messages": 8,
					"total_threads": 6,
					"total_accounts": 2,
					"total_labels": 9,
					"total_attachments": 3,
					"database_size_bytes": 2097152
				},
				"scope_label": "Important",
				"scope_source_count": 2
			}`))
			return
		}
		if r.URL.Query().Get("account") != "" || r.URL.Query().Get("collection") != "" {
			http.Error(w, "unexpected scope", http.StatusBadRequest)
			return
		}
		_, _ = w.Write([]byte(`{
			"stats": {
				"total_messages": 3,
				"total_threads": 2,
				"total_accounts": 1,
				"total_labels": 4,
				"total_attachments": 5,
				"database_size_bytes": 1048576
			}
		}`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, statsRequests
}

func registerStatsProbeHandler(mux *http.ServeMux) {
	mux.HandleFunc("/api/v1/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"status":"ok"}`))
	})
}

func writeStatsHTTPDaemonRuntime(t *testing.T, dataDir string, server *httptest.Server) {
	t.Helper()
	host, portText, err := net.SplitHostPort(server.Listener.Addr().String())
	require.NoError(t, err, "split listener address")
	_, err = strconv.Atoi(portText)
	require.NoError(t, err, "parse listener port")

	_, err = daemonRuntimeStore(dataDir).Write(daemon.RuntimeRecord{
		PID:     os.Getpid(),
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(host, portText),
		Service: daemonService,
		Version: Version,
		Metadata: map[string]string{
			runtimeHost:             host,
			runtimePort:             portText,
			runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
			runtimeAPISchemaVersion: api.APISchemaVersion,
			runtimeAuthFingerprint:  daemonAPIKeyFingerprint(""),
			runtimeCreateTime:       matchingProcessCreateTime(t),
		},
	})
	require.NoError(t, err, "write daemon runtime")
}

// TestPrintStats_ThousandsGroupingUniform verifies every count in the stats
// output uses the same thousands-grouping so Messages/Threads/Attachments/
// Labels/Accounts are formatted consistently.
func TestPrintStats_ThousandsGroupingUniform(t *testing.T) {
	assert := assert.New(t)
	var out bytes.Buffer
	printStats(&out, &store.Stats{
		MessageCount:    2470176,
		ThreadCount:     561070,
		AttachmentCount: 202662,
		LabelCount:      1183,
		SourceCount:     12345,
		DatabaseSize:    1024 * 1024,
	}, true)
	var zero bytes.Buffer
	printStats(&zero, &store.Stats{}, true)
	assert.Contains(zero.String(), "Size:        0.00 MB")
	got := out.String()
	assert.Contains(got, "Messages:    2,470,176", "messages grouped")
	assert.Contains(got, "Threads:     561,070", "threads grouped")
	assert.Contains(got, "Attachments: 202,662", "attachments grouped")
	assert.Contains(got, "Labels:      1,183", "labels grouped")
	assert.Contains(got, "Accounts:    12,345", "accounts grouped")
	assert.NotContains(got, "561070", "no bare thread count")
	assert.NotContains(got, "202662", "no bare attachment count")
}

func TestStatsCommand_SourceID(t *testing.T) {
	server, _ := statsHTTPDaemon(t)
	dataDir := t.TempDir()
	writeStatsHTTPDaemonRuntime(t, dataDir, server)
	cfg := &config.Config{HomeDir: dataDir, Data: config.DataConfig{DataDir: dataDir}}
	saved := statsSourceID
	defer func() { statsSourceID = saved }()
	for _, id := range []string{"42", "43"} {
		t.Run(id, func(t *testing.T) {
			var out bytes.Buffer
			cmd := &cobra.Command{Use: "stats", RunE: runStats, SilenceUsage: true, SilenceErrors: true}
			cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{useLocal: true}))
			cmd.Flags().Int64Var(&statsSourceID, "source-id", 0, "")
			cmd.SetArgs([]string{"--source-id", id})
			cmd.SetOut(&out)
			err := cmd.Execute()
			if id == "43" {
				// An older server ignores source_id and returns archive totals.
				require.ErrorContains(t, err, "update the server")
				assert.Empty(t, out.String())
				return
			}
			require.NoError(t, err)
			assert.Contains(t, out.String(), `Stats for account "alice@example.com":`)
			assert.Contains(t, out.String(), "Messages:    7")
		})
	}
}
