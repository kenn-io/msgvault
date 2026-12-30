package cmd

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/config"
)

func TestAggregateListsUseDaemonHTTPAndPreserveOutput(t *testing.T) {
	savedLimit, savedAfter, savedBefore := aggLimit, aggAfter, aggBefore
	t.Cleanup(func() { aggLimit, aggAfter, aggBefore = savedLimit, savedAfter, savedBefore })
	for _, tc := range []struct {
		command *cobra.Command
		name    string
		total   int
		asJSON  bool
	}{
		{listSendersCmd, "senders", 50, false},
		{listSendersCmd, "senders", 51, false},
		{listSendersCmd, "senders", 51, true},
		{listDomainsCmd, "domains", 51, false},
		{listLabelsCmd, "labels", 51, false},
	} {
		t.Run(fmt.Sprintf("%s/%d/json=%t", tc.name, tc.total, tc.asJSON), func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			dataDir := t.TempDir()
			server, requests := aggregateHTTPDaemon(t, tc.name, tc.total)
			writeStatsHTTPDaemonRuntime(t, dataDir, server)
			cfg := &config.Config{HomeDir: dataDir, Data: config.DataConfig{DataDir: dataDir}, Remote: config.RemoteConfig{URL: "http://configured-daemonclient.invalid"}}
			cmd := &cobra.Command{Use: tc.command.Use, RunE: tc.command.RunE}
			cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{useLocal: true}))
			aggLimit, aggAfter, aggBefore = 50, "", ""
			addJSONFlag(t, cmd, tc.command)
			cmd.SetArgs([]string{fmt.Sprintf("--json=%t", tc.asJSON)})
			var stderr bytes.Buffer
			var stdout bytes.Buffer
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			err := cmd.Execute()
			out := stdout.String()
			require.NoError(err)
			assert.Equal(int32(1), requests.Load())
			if tc.name == "senders" {
				if tc.asJSON {
					var rows []map[string]any
					require.NoError(json.Unmarshal([]byte(out), &rows))
					assert.Len(rows, 50)
				} else {
					assert.Contains(out, "SENDER")
					assert.Contains(out, "alice@example.com")
					assert.Contains(out, "2.0K")
					assert.Contains(out, "Showing 50 results")
				}
			}
			if tc.total == 51 {
				assert.Equal("Hint: more "+tc.name+" exist; raise -n\n", stderr.String())
			} else {
				assert.Empty(stderr.String())
			}
		})
	}
}

func aggregateHTTPDaemon(t *testing.T, viewType string, totalUnique int) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	requests := &atomic.Int32{}
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	mux.HandleFunc("/api/v1/aggregates", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		if r.URL.Query().Get("view_type") != viewType {
			http.Error(w, "wrong view type", http.StatusBadRequest)
			return
		}
		requests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		assert.Equal(t, "50", r.URL.Query().Get("limit"))
		rows := make([]map[string]any, 50)
		for i := range rows {
			key := fmt.Sprintf("sender-%d@example.com", i)
			if i == 0 {
				key = "alice@example.com"
			}
			switch viewType {
			case "domains":
				key = fmt.Sprintf("domain-%d.example.com", i)
				if i == 0 {
					key = "example.com"
				}
			case "labels":
				key = fmt.Sprintf("label-%d", i)
				if i == 0 {
					key = "INBOX"
				}
			}
			rows[i] = map[string]any{"key": key, "count": 3, "total_size": 2048, "attachment_size": 1024, "attachment_count": 1, "total_unique": totalUnique}
		}
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"view_type": viewType, "rows": rows}))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, requests
}
