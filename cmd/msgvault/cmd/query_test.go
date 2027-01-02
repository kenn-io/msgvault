package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"encoding/json/jsontext"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
)

func TestQueryCommand_UsesLocalDaemonHTTPAndPreservesJSONOutput(t *testing.T) {
	cfg := testConfigValue()
	logger := testLoggerValue()
	useLocal := false

	require := require.New(t)
	assert := assert.New(t)
	dataDir := t.TempDir()
	server, queryRequests := queryHTTPDaemon(t)
	writeStatsHTTPDaemonRuntime(t, dataDir, server)

	savedCfg := cfg
	savedLogger := logger
	savedUseLocal := useLocal
	savedQueryFormat := queryFormat
	savedQueryFresh := queryFresh
	t.Cleanup(func() {
		cfg = savedCfg
		logger = savedLogger
		useLocal = savedUseLocal
		queryFormat = savedQueryFormat
		queryFresh = savedQueryFresh
	})

	cfg = &config.Config{
		HomeDir: dataDir,
		Data:    config.DataConfig{DataDir: dataDir},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	logger = slog.New(slog.DiscardHandler)
	useLocal = true
	queryFormat = outputFormatJSON
	queryFresh = false

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd := &cobra.Command{
		Use:  "query [sql]",
		Args: queryCmd.Args,
		RunE: queryCmd.RunE,
	}
	cmd.SetContext(testCtx)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{"SELECT subject FROM messages"})

	err := cmd.Execute()
	require.NoError(err, "query command")

	assert.Equal(1, int(queryRequests.Load()), "query endpoint calls")
	assert.Empty(stderr.String(), "stderr")
	assert.JSONEq(`{
		"columns": ["subject"],
		"rows": [["Hello"]],
		"row_count": 1
	}`, stdout.String(), "stdout JSON")
}

type cancelOnQueryStatus struct {
	cancel context.CancelFunc
}

func (w cancelOnQueryStatus) Write(p []byte) (int, error) {
	w.cancel()
	return len(p), nil
}

func TestQueryCommandWaitsForAcceptedBuild(t *testing.T) {
	for _, test := range []struct {
		name            string
		startupAttempts int32
		fresh           bool
		outcome         string
		pending         []string
		wantErr         string
	}{
		{name: "cancel during startup", startupAttempts: 1, outcome: "startup canceled"},
		{name: "missing engine", startupAttempts: 1, outcome: "unavailable", wantErr: api.ErrSQLQueryEngineUnavailable.Error()},
		{name: "plain query", startupAttempts: 1, outcome: "published", pending: []string{"queued"}},
		{name: "fresh query", fresh: true, startupAttempts: 1, outcome: "published"},
		{name: "failed build", fresh: true, outcome: "failed", wantErr: "synthetic build failure"},
		{name: "missing job", outcome: "missing", wantErr: "Analytics cache build not found"},
		{name: "canceled request", fresh: true, outcome: "canceled"},
	} {
		t.Run(test.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			dataDir := t.TempDir()
			var queries, polls atomic.Int32
			mux := http.NewServeMux()
			mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
				Service: daemonService, Version: Version,
			}))
			mux.HandleFunc("POST /api/v1/query", func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					SQL   string `json:"sql"`
					Fresh bool   `json:"fresh"`
				}
				if !assert.NoError(json.NewDecoder(r.Body).Decode(&req)) {
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				assert.Equal("SELECT id FROM messages", req.SQL)
				w.Header().Set("Content-Type", "application/json")
				attempt := queries.Add(1)
				if attempt <= test.startupAttempts {
					assert.Equal(test.fresh, req.Fresh)
					message := api.AnalyticsInitializingMessage
					if test.outcome == "unavailable" {
						message = test.wantErr
					}
					w.WriteHeader(http.StatusServiceUnavailable)
					assert.NoError(json.NewEncoder(w).Encode(apiwire.ErrorResponse{Error: "engine_unavailable", Message: message}))
					return
				}
				if attempt == test.startupAttempts+1 {
					assert.Equal(test.fresh, req.Fresh)
					w.WriteHeader(http.StatusAccepted)
					_, _ = w.Write([]byte(`{"status":"queued","job_id":"synthetic-job"}`))
					return
				}
				assert.False(req.Fresh, "retry must read the completed publication")
				assert.Equal(int32(len(test.pending)+1), polls.Load(), "query must wait for publication")
				_, _ = w.Write([]byte(`{"columns":["id"],"rows":[[9007199254740993]],"row_count":1}`))
			})
			mux.HandleFunc("GET /api/v1/cache-builds/synthetic-job", func(w http.ResponseWriter, r *http.Request) {
				poll := polls.Add(1)
				w.Header().Set("Content-Type", "application/json")
				switch test.outcome {
				case "failed":
					_, _ = w.Write([]byte(`{"job_id":"synthetic-job","status":"failed","error":"synthetic build failure"}`))
				case "missing":
					w.WriteHeader(http.StatusNotFound)
					_, _ = w.Write([]byte(`{"error":"cache_build_not_found","message":"Analytics cache build not found"}`))
				case "canceled":
					cancel()
					<-r.Context().Done()
				default:
					status := "published"
					if int(poll) <= len(test.pending) {
						status = test.pending[poll-1]
					}
					assert.NoError(json.NewEncoder(w).Encode(map[string]string{
						"job_id": "synthetic-job", "status": status,
					}))
				}
			})
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)
			writeStatsHTTPDaemonRuntime(t, dataDir, server)
			savedFormat, savedFresh := queryFormat, queryFresh
			t.Cleanup(func() {
				queryFormat, queryFresh = savedFormat, savedFresh
			})
			cfg := &config.Config{HomeDir: dataDir, Data: config.DataConfig{DataDir: dataDir}}
			testCtx := testInvocationContext(ctx, cfg, invocationOptions{useLocal: true})
			queryFormat, queryFresh = outputFormatJSON, test.fresh
			var stdout, stderr bytes.Buffer
			cmd := &cobra.Command{
				Use: "query", Args: queryCmd.Args, RunE: queryCmd.RunE,
				SilenceErrors: true, SilenceUsage: true,
			}
			cmd.SetOut(&stdout)
			cmd.SetErr(&stderr)
			if test.outcome == "startup canceled" {
				cmd.SetErr(io.MultiWriter(&stderr, cancelOnQueryStatus{cancel}))
			}
			cmd.SetContext(testCtx)
			cmd.SetArgs([]string{"SELECT id FROM messages"})
			err := cmd.Execute()
			if test.outcome == "published" {
				require.NoError(err)
				assert.JSONEq(`{"columns":["id"],"rows":[[9007199254740993]],"row_count":1}`, stdout.String())
				assert.Equal(test.startupAttempts+2, queries.Load())
			} else {
				if test.outcome == "canceled" || test.outcome == "startup canceled" {
					require.ErrorIs(err, context.Canceled)
				} else {
					require.ErrorContains(err, test.wantErr)
				}
				assert.Empty(stdout.String(), "failed queries must not emit a result")
				assert.Equal(int32(1), queries.Load())
			}
			const startup = "Analytics engine loading; waiting to run query\n"
			switch test.outcome {
			case "startup canceled":
				assert.Equal(startup, stderr.String())
			case "unavailable":
				assert.Empty(stderr.String())
			default:
				assert.Contains(stderr.String(), "synthetic-job")
				if test.outcome == "published" {
					assert.Equal(1, bytes.Count(stderr.Bytes(), []byte(startup)))
				}
			}
		})
	}
}

func TestQueryCommandPrintsDuckDBDecimals(t *testing.T) {
	engine, err := query.NewDuckDBEngine(t.Context(), "", "", nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, engine.Close()) })

	dataDir := t.TempDir()
	cfg := &config.Config{HomeDir: dataDir, Data: config.DataConfig{DataDir: dataDir}}
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: cfg, Engine: engine, Logger: slog.New(slog.DiscardHandler),
	})
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService, Version: Version,
	}))
	mux.Handle("/", srv.Router())
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	writeStatsHTTPDaemonRuntime(t, dataDir, server)

	savedFormat, savedFresh := queryFormat, queryFresh
	t.Cleanup(func() { queryFormat, queryFresh = savedFormat, savedFresh })
	queryFresh = false

	const sql = `SELECT 1.5 AS literal, MIN(amount) AS low, SUM(amount) AS total
		FROM (VALUES (12.30::DECIMAL(22,4)), (-0.05), (900719925474099301.25)) t(amount)`
	for format, want := range map[string]string{
		"csv": "literal,low,total\n1.5,-0.05,900719925474099313.5\n",
		"table": "literal  low    total               \n" +
			"-------  -----  --------------------\n" +
			"1.5      -0.05  900719925474099313.5\n(1 rows)\n",
		"json": `{
  "columns": [
    "literal",
    "low",
    "total"
  ],
  "rows": [
    [
      1.5,
      -0.05,
      900719925474099313.5
    ]
  ],
  "row_count": 1
}
`,
	} {
		t.Run(format, func(t *testing.T) {
			queryFormat = format
			var stdout bytes.Buffer
			cmd := &cobra.Command{Use: "query", Args: queryCmd.Args, RunE: queryCmd.RunE}
			cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{useLocal: true}))
			cmd.SetOut(&stdout)
			cmd.SetArgs([]string{sql})
			require.NoError(t, cmd.Execute())
			assert.Equal(t, want, stdout.String())
		})
	}
}

func TestWriteQueryResult_PlainDecimalNumbers(t *testing.T) {
	result := &query.QueryResult{
		Columns: []string{"name", "message_count", "id", "ratio"},
		Rows: [][]any{
			{"UNREAD", float64(1662130), jsontext.Value("9007199254740993"), 2.5},
			{nil, float64(0), jsontext.Value("1722776"), float64(-1234567)},
		},
		RowCount: 2,
	}

	tests := []struct {
		format string
		want   []string
	}{
		{
			format: "table",
			want: []string{
				"1662130", "9007199254740993", "2.5",
				"1722776", "-1234567",
			},
		},
		{
			format: "csv",
			want: []string{
				"UNREAD,1662130,9007199254740993,2.5",
				",0,1722776,-1234567",
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.format, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			var out bytes.Buffer
			require.NoError(writeQueryResult(&out, result, tt.format), "write %s", tt.format)
			got := out.String()
			for _, want := range tt.want {
				assert.Contains(got, want, "%s output", tt.format)
			}
			assert.NotContains(got, "e+06", "%s output must not use scientific notation", tt.format)
			assert.NotContains(got, "e+15", "%s output must not use scientific notation", tt.format)
		})
	}
}

func TestWriteQueryResultIncludesCacheFreshness(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	result := &query.QueryResult{
		Columns: []string{"count"}, Rows: [][]any{{int64(1)}}, RowCount: 1,
		Cache: &query.CacheFreshness{
			Generation: "synthetic-generation", PublishedAt: time.Date(2026, 9, 23, 0, 0, 0, 0, time.UTC),
			StaleReason: "1 new message", PendingAdditions: 1,
		},
	}
	var out bytes.Buffer
	require.NoError(writeQueryResult(&out, result, "json"))
	assert.Contains(out.String(), `"generation": "synthetic-generation"`)
	assert.Contains(out.String(), `"stale_reason": "1 new message"`)
	assert.Contains(out.String(), `"pending_additions": 1`)
}

func TestWriteQueryResult_FormatCaseInsensitive(t *testing.T) {
	result := &query.QueryResult{
		Columns:  []string{"n"},
		Rows:     [][]any{{jsontext.Value("1")}},
		RowCount: 1,
	}
	for _, format := range []string{"JSON", "Json", "CSV", "Table", " table ", "TABLE"} {
		t.Run(format, func(t *testing.T) {
			var out bytes.Buffer
			require.NoError(t, writeQueryResult(&out, result, format),
				"writeQueryResult(%q)", format)
			assert.NotEmpty(t, out.String(), "output for %q", format)
		})
	}

	var out bytes.Buffer
	err := writeQueryResult(&out, result, "xml")
	require.Error(t, err, "unknown format")
	assert.Contains(t, err.Error(), "unknown format", "error text")
}

func queryHTTPDaemon(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	assert := assert.New(t)

	queryRequests := &atomic.Int32{}
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	mux.HandleFunc("/api/v1/query", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			SQL string `json:"sql"`
		}
		body, err := io.ReadAll(r.Body)
		if !assert.NoError(err, "read request body") {
			return
		}
		if !assert.NoError(json.Unmarshal(body, &req), "decode query request") {
			return
		}
		assert.Equal("SELECT subject FROM messages", req.SQL, "sql")

		queryRequests.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"columns": ["subject"],
			"rows": [["Hello"]],
			"row_count": 1
		}`))
	})

	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, queryRequests
}

func TestWriteTableAlignsWideValues(t *testing.T) {
	var out bytes.Buffer
	require.NoError(t, writeTable(&out, []string{"name", "n"}, [][]any{{"山田太郎", 2}, {"Ann", 10}}))

	assert.Equal(t, "name      n \n"+
		"--------  --\n"+
		"山田太郎  2 \n"+
		"Ann       10\n"+
		"(2 rows)\n", out.String())
}

func TestWriteTableSanitizesTerminalEscapes(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	rawCols := []string{"from\x1b]0;title\x07", "subject\x1b[31m"}
	rawRows := [][]any{
		{"\x1b]52;c;cHduZWQ=\x07Alice\tSmith", "\x1b[31mHello\x1b[0m\nWorld\u009b!"},
		{"Bob", "Plain\rText"},
	}
	result := &query.QueryResult{Columns: rawCols, Rows: rawRows, RowCount: len(rawRows)}

	var tableOut bytes.Buffer
	require.NoError(writeQueryResult(&tableOut, result, "table"))
	got := tableOut.String()
	assert.Equal("from         subject     \n"+
		"-----------  ------------\n"+
		"Alice Smith  Hello World!\n"+
		"Bob          Plain Text  \n"+
		"(2 rows)\n", got)
	assert.NotContains(got, "\x1b")
	assert.NotContains(got, "\x07")
	assert.NotContains(got, "\u009b")
	assert.Equal("from\x1b]0;title\x07", rawCols[0], "writeTable must not mutate caller columns")

	// Structured formats stay lossless.
	var csvOut bytes.Buffer
	require.NoError(writeQueryResult(&csvOut, result, "csv"))
	assert.Contains(csvOut.String(), "\x1b[31mHello\x1b[0m")

	var jsonOut bytes.Buffer
	require.NoError(writeQueryResult(&jsonOut, result, "json"))
	var decoded query.QueryResult
	require.NoError(json.Unmarshal(jsonOut.Bytes(), &decoded))
	assert.Equal(rawCols, decoded.Columns)
}

func TestQueryCommandSanitizesCacheStatusStderr(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	dataDir := t.TempDir()
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService, Version: Version,
	}))
	mux.HandleFunc("POST /api/v1/query", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(json.NewEncoder(w).Encode(map[string]any{
			"columns":   []string{"subject"},
			"rows":      [][]any{{"\x1b]0;pwned\x07Hello"}},
			"row_count": 1,
			"cache": map[string]any{
				"generation":   "gen\x1b[31m-1\x1b[0m",
				"published_at": "2026-09-23T00:00:00Z",
				"stale_reason": "pending\x1b]52;c;ZGF0YQ==\x07 sync",
			},
		}))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	writeStatsHTTPDaemonRuntime(t, dataDir, server)

	savedFormat, savedFresh := queryFormat, queryFresh
	t.Cleanup(func() { queryFormat, queryFresh = savedFormat, savedFresh })
	queryFormat, queryFresh = "table", false

	cfg := &config.Config{HomeDir: dataDir, Data: config.DataConfig{DataDir: dataDir}}
	cmd := &cobra.Command{Use: "query", Args: queryCmd.Args, RunE: queryCmd.RunE}
	var stdout, stderr bytes.Buffer
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{useLocal: true}))
	cmd.SetArgs([]string{"SELECT subject FROM messages"})

	require.NoError(cmd.Execute())
	assert.Contains(stdout.String(), "Hello")
	assert.NotContains(stdout.String(), "\x1b")
	assert.Contains(stderr.String(), "generation gen-1; stale: pending sync")
	assert.NotContains(stderr.String(), "\x1b")
	assert.NotContains(stderr.String(), "\x07")
}
