package cmd

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
)

func TestListAccountsUsesLocalDaemonHTTPAndPreservesOutput(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	require := require.New(t)
	assert := assert.New(t)
	dataDir := t.TempDir()
	server, accountRequests := accountsHTTPDaemon(t)
	writeStatsHTTPDaemonRuntime(t, dataDir, server)

	savedCfg := cfg
	savedUseLocal := useLocal
	savedJSON := listAccountsJSON
	defer func() {
		cfg = savedCfg
		useLocal = savedUseLocal
		listAccountsJSON = savedJSON
	}()

	cfg = &config.Config{
		HomeDir: dataDir,
		Data:    config.DataConfig{DataDir: dataDir},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	useLocal = true
	invocationFromContext(testCtx).options.useLocal = true
	listAccountsJSON = false

	done := captureStdout(t)
	cmd := &cobra.Command{Use: "list-accounts", RunE: listAccountsCmd.RunE}
	cmd.SetContext(testCtx)

	err := cmd.Execute()
	out := done()
	require.NoError(err, "list-accounts")

	assert.Equal(1, int(accountRequests.Load()), "accounts endpoint calls")
	assert.Contains(out, "ID  ACCOUNT", "table header")
	assert.Regexp(`ALIAS\s+STATE`, out, "source lifecycle columns")
	assert.Regexp(`(?m)^7\s+alice@example\.com\s+gmail\s+Alice\s+1,234\s+2024-01-02 03:04\s+active$`, out,
		"Gmail account and source type")
	assert.Regexp(`(?m)^8\s+imaps://bob@imap\.example\.com:993\s+imap\s+Bob\s+42\s+-\s+active$`, out,
		"IMAP account and source type")
	assert.Contains(out, "Alice", "display name")
	assert.Contains(out, "1,234", "message count formatting")
	assert.Contains(out, "2024-01-02 03:04", "last sync formatting")
}

func TestListAccountsRetired(t *testing.T) {
	if helpTestSubprocess(t) {
		return
	}
	ensureHelpLayout(rootCmd)
	home := t.TempDir()
	server, _ := accountsHTTPDaemon(t)
	writeStatsHTTPDaemonRuntime(t, home, server)
	run := func(args ...string) string {
		t.Helper()
		done := captureStdout(t)
		output, err := runRootForTest(t, home, append([]string{"--local"}, args...)...)
		out := output + done()
		require.NoError(t, err)
		return out
	}

	table := run("list-accounts")
	assert.NotContains(t, table, "old@example.com")
	assert.NotContains(t, table, "restricted@example.com")
	assert.Contains(t, table, "history@example.com")
	assert.Contains(t, table, "history-only")

	var accounts []daemonclient.CLIAccount
	require.NoError(t, json.Unmarshal([]byte(run("account", "list", "--json")), &accounts))
	require.Len(t, accounts, 3)
	assert.Equal(t, "history@example.com", accounts[2].Email)
	assert.True(t, accounts[2].HistoryOnly)

	table = run("account", "list", "--include-retired")
	assert.Regexp(t, `(?m)^11\s+restricted@example\.com\s+.*\sretired$`, table)
	assert.Regexp(t, `(?m)^9\s+old@example\.com\s+.*retired.*Alice.*7`, table)
	require.NoError(t, json.Unmarshal([]byte(run("list-accounts", "--json", "--include-retired")), &accounts))
	require.Len(t, accounts, 5)
	assert.Equal(t, "restricted@example.com", accounts[4].Email)
	assert.True(t, accounts[4].Retired)
	assert.Equal(t, int64(7), accounts[2].MergedIntoSourceID)
	assert.True(t, accounts[2].HistoryOnly)
}

func TestListAccountsOnlyRetired(t *testing.T) {
	if helpTestSubprocess(t) {
		return
	}
	ensureHelpLayout(rootCmd)
	home := t.TempDir()
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{Service: daemonService, Version: Version}))
	mux.HandleFunc("/api/v1/cli/accounts", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"accounts":[{"id":11,"retired":true}]}`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	writeStatsHTTPDaemonRuntime(t, home, server)

	done := captureStdout(t)
	output, err := runRootForTest(t, home, "--local", "list-accounts")
	out := output + done()
	require.NoError(t, err)
	assert.Contains(t, out, "--include-retired")
	assert.NotContains(t, out, "add-account")

	done = captureStdout(t)
	output, err = runRootForTest(t, home, "--local", "list-accounts", "--json")
	out = output + done()
	require.NoError(t, err)
	assert.JSONEq(t, "[]", out)
}

func TestListAccountsRetiredFallsBackToSuccessorEmail(t *testing.T) {
	done := captureStdout(t)
	outputAccountsTable([]accountStats{
		{ID: 6, Email: "old@example.com", Retired: true, MergedIntoSourceID: 7},
		{ID: 7, Email: "current@example.com", DisplayName: "\x1b[0m"},
	})
	assert.Contains(t, done(), "retired (merged into current@example.com, ID 7)")
}

func accountsHTTPDaemon(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	requests := &atomic.Int32{}
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	mux.HandleFunc("/api/v1/cli/accounts", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"accounts": [{
				"id": 7,
				"email": "alice@example.com",
				"type": "gmail",
				"display_name": "Alice",
				"message_count": 1234,
				"last_sync": "2024-01-02T03:04:05Z"
			}, {
				"id": 8,
				"email": "imaps://bob@imap.example.com:993",
				"type": "imap",
				"display_name": "Bob",
				"message_count": 42,
				"last_sync": null
			}, {
				"id": 9,
				"email": "old@example.com",
				"type": "gmail",
				"history_only": true,
				"retired": true,
				"merged_into_source_id": 7
			}, {
				"id": 10,
				"email": "history@example.com",
				"type": "beeper",
				"history_only": true,
				"merged_into_source_id": 0
			}, {
				"id": 11,
				"email": "restricted@example.com",
				"type": "beeper",
				"history_only": true,
				"retired": true,
				"merged_into_source_id": 0
			}]
		}`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, requests
}

func TestListAccountsCounts(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	account := daemonclient.CLIAccount{ID: 7, Email: "counts@example.test", Type: "gmail", MessageCount: 1234, SourceDeletedCount: 2}
	stats := daemonAccountsToStats([]daemonclient.CLIAccount{account})
	done := captureStdout(t)
	outputAccountsTable(stats)
	assert.Contains(done(), "1,234 (+2 deleted from source)")
	done = captureStdout(t)
	require.NoError(outputAccountsJSON(stats))
	var rows []map[string]any
	require.NoError(json.Unmarshal([]byte(done()), &rows))
	require.Len(rows, 1)
	assert.InDelta(1234, rows[0]["message_count"], 0)
	assert.InDelta(2, rows[0]["source_deleted_count"], 0)
	assert.Equal("0", formatMessagesCell(accountStats{}), "empty accounts show zero")
}
