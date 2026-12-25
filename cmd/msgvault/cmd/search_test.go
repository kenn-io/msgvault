package cmd

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestSummaryTableText(t *testing.T) {
	assert.Equal(t, "Group chat", summaryTableText("  ", "Group\nchat", "Body"))

	tests := []struct {
		name, subject, snippet, want string
	}{
		{"subject wins", "Quarterly review", "When: tomorrow", "Quarterly review"},
		{"chat uses snippet", "", "are we still on for Friday", "are we still on for Friday"},
		{"blank subject uses snippet", "   ", "see attached", "see attached"},
		{"escape-only subject uses snippet", "\x1b[31m", "line one\n\tline two", "line one line two"},
		{"control-only subject uses snippet", "\x00\x07", "see attached", "see attached"},
		{"whitespace collapses", "", "line one\n\tline two  ", "line one line two"},
		{"terminal controls removed", "", "hi\x1b]0;bad title\a there\x1b[31m!", "hi there!"},
		{"empty", "", "", ""},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, summaryTableText(tt.subject, tt.snippet))
		})
	}
}

func TestFormatSummarySize(t *testing.T) {
	assert.Equal(t, "-", formatSummarySize(0))
	assert.Equal(t, "-", formatSummarySize(-1))
	assert.Equal(t, "1.0K", formatSummarySize(1043))
}

func TestWriteSearchResultsTableShowsChatSnippetAndUnknownSize(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	results := []query.MessageSummary{
		{ID: 101, SentAt: time.Date(2026, 11, 5, 17, 0, 0, 0, time.UTC), FromEmail: "alice@example.com", Subject: "Concert tickets", Snippet: "When: Nov 5", SizeEstimate: 1043},
		{ID: 102, SentAt: time.Date(2026, 8, 11, 15, 46, 5, 0, time.UTC), FromName: "Bob\x1b[31m Example", Snippet: "this is the\nband", HasAttachments: true, AttachmentCount: 1},
	}
	var buf bytes.Buffer
	require.NoError(writeSearchResultsTable(&buf, results))
	lines := strings.Split(buf.String(), "\n")
	require.GreaterOrEqual(len(lines), 4)
	assert.Contains(lines[2], "Concert tickets")
	assert.Contains(lines[2], "1.0K")
	assert.Contains(lines[3], "this is the band")
	assert.Contains(lines[3], "Bob Example")
	assert.NotContains(lines[3], "0B")
	assert.NotContains(buf.String(), "\x1b")
	assert.True(strings.HasSuffix(strings.TrimRight(lines[3], " "), " -"))
	assert.Contains(buf.String(), "Showing 2 results")
}

// These entry points write to a real pipe, so terminal-only limits must not apply.
func TestSearchTableFullTextInPipe(t *testing.T) {
	assert := assert.New(t)
	from := strings.Repeat("sender", 10) + "@example.com"
	subject := strings.Repeat("long subject ", 10) + "final words"
	snippet := strings.Repeat("chat snippet ", 10) + "last words"
	done := captureStdout(t)
	err := outputSearchResultsTable([]query.MessageSummary{
		{ID: 1, FromEmail: from, Subject: "\x1b[31m" + subject + "\n"},
		{ID: 2, FromName: from, Snippet: "\t" + snippet + "\x1b[0m"},
	})
	output := done()
	require.NoError(t, err)
	assert.Contains(output, from)
	assert.Contains(output, subject)
	assert.Contains(output, snippet)
	assert.NotContains(output, "\x1b")
}

type failingSearchWriter struct{}

func (failingSearchWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }

func TestWriteSearchResultsTableReturnsWriterError(t *testing.T) {
	err := writeSearchResultsTable(failingSearchWriter{}, []query.MessageSummary{{ID: 1}})
	require.ErrorIs(t, err, io.ErrClosedPipe)
}

// captureStdout redirects os.Stdout to a pipe and returns a function
// that restores the original stdout and returns captured output.
// The pipe is drained concurrently to avoid deadlock if the command
// fills the OS pipe buffer.
func captureStdout(t *testing.T) func() string {
	t.Helper()
	origStdout := os.Stdout
	r, w, err := os.Pipe()
	require.NoError(t, err, "create pipe")
	os.Stdout = w

	// Drain the read side concurrently so writers never block.
	type result struct {
		data []byte
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		data, readErr := io.ReadAll(r)
		ch <- result{data, readErr}
	}()

	return func() string {
		_ = w.Close()
		os.Stdout = origStdout
		res := <-ch
		_ = r.Close()
		require.NoError(t, res.err, "read captured stdout")
		return string(res.data)
	}
}

func captureStderr(t *testing.T) func() string {
	t.Helper()
	origStderr := os.Stderr
	r, w, err := os.Pipe()
	require.NoError(t, err, "create pipe")
	os.Stderr = w

	type result struct {
		data []byte
		err  error
	}
	ch := make(chan result, 1)
	go func() {
		data, readErr := io.ReadAll(r)
		ch <- result{data, readErr}
	}()

	return func() string {
		_ = w.Close()
		os.Stderr = origStderr
		res := <-ch
		_ = r.Close()
		require.NoError(t, res.err, "read captured stderr")
		return string(res.data)
	}
}

func resetSearchFlags() {
	searchSourceID = 0
	searchGroupBy = ""
	searchShowSnippet = false
	searchSort = ""
	searchAccount = ""
	searchCollection = ""
	searchLimit = 50
	searchOffset = 0
	searchJSON = false
	searchMode = "fts"
	searchExplain = false
	searchIncludeCold = false
	searchDeletionScope = "active"
	searchMessageTypes = nil
	// Cobra remembers per-flag `Changed` state on the global searchCmd
	// across test invocations. Without clearing it, mutually-exclusive
	// pairs (--account / --collection) trip when a subsequent test only
	// passes one of them.
	searchCmd.Flags().VisitAll(func(f *pflag.Flag) { f.Changed = false })
}

func TestSummaryFromDisplayFallsBackForPhoneMessages(t *testing.T) {
	tests := []struct {
		name string
		msg  query.MessageSummary
		want string
	}{
		{
			name: "email first",
			msg:  query.MessageSummary{FromEmail: "alice@example.com", FromName: "Alice", FromPhone: "+15551234567"},
			want: "alice@example.com",
		},
		{
			name: "display name fallback",
			msg:  query.MessageSummary{FromName: "Alice", FromPhone: "+15551234567"},
			want: "Alice",
		},
		{
			name: "phone fallback",
			msg:  query.MessageSummary{FromPhone: "+15551234567"},
			want: "+15551234567",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := summaryFromDisplay(tt.msg)
			require.Equal(t, tt.want, got, "summaryFromDisplay()")
		})
	}
}

func TestSearchCmd_SourceIDWithoutQuery(t *testing.T) {
	resetSearchFlags()
	t.Cleanup(resetSearchFlags)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "42", r.URL.Query().Get("source_id"))
		assert.Empty(t, r.URL.Query().Get("account"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[],"scope_source_count":1}`))
	}))
	defer srv.Close()
	cfg := &config.Config{}
	cfg.Remote.URL = srv.URL
	cfg.Remote.AllowInsecure = true
	root := newTestRootCmd()
	root.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	root.AddCommand(searchCmd)
	root.SetArgs([]string{"search", "--source-id", "42"})
	require.NoError(t, root.Execute())
}

func TestSearchCmd_AccountFlagForwardsToRemoteHTTP(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	require := require.New(t)
	assert := assert.New(t)
	savedCfg := cfg
	savedUseLocal := useLocal
	defer func() {
		cfg = savedCfg
		useLocal = savedUseLocal
		resetSearchFlags()
	}()

	requests := &atomic.Int32{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		assert.Equal("/api/v1/cli/search", r.URL.Path, "path")
		assert.Equal("alice@example.com", r.URL.Query().Get("account"), "account query")
		assert.Equal("hello", r.URL.Query().Get("q"), "query")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[],"scope_label":"alice@example.com","scope_source_count":1}`))
	}))
	defer srv.Close()

	cfg = &config.Config{}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	cfg.Remote.URL = srv.URL
	cfg.Remote.AllowInsecure = true
	useLocal = false

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(searchCmd)
	root.SetArgs([]string{"search", "--account", "alice@example.com", "hello"})

	err := root.Execute()
	require.NoError(err, "search with account should work over HTTP")
	assert.Equal(1, int(requests.Load()), "search endpoint calls")
}

func TestSearchCmd_MessageTypeFlagForwardsToRemoteMode(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	savedCfg := cfg
	savedUseLocal := useLocal
	defer func() {
		cfg = savedCfg
		useLocal = savedUseLocal
		resetSearchFlags()
	}()

	var gotQuery string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "/api/v1/cli/search", r.URL.Path, "path")
		gotQuery = r.URL.Query().Get("q")
		assert.Equal(t, "sms", r.URL.Query().Get("message_type"), "message_type query")
		w.Header().Set("Content-Type", "application/json")
		err := json.NewEncoder(w).Encode(map[string]any{
			"results": []map[string]any{},
		})
		assert.NoError(t, err, "write response")
	}))
	defer srv.Close()

	cfg = &config.Config{}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	cfg.Remote.URL = srv.URL
	cfg.Remote.AllowInsecure = true
	useLocal = false

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(searchCmd)
	root.SetArgs([]string{"search", "--message-type", "sms", "lunch"})

	err := root.Execute()
	require.NoError(t, err, "message-type remote search should be forwarded")
	assert.Equal(t, "lunch", gotQuery, "remote query should keep search terms")
}

func TestSearchCmd_MessageTypeFlagAcceptsImportedTypes(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	defer resetSearchFlags()

	var gotType string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotType = r.URL.Query().Get("message_type")
		w.Header().Set("Content-Type", "application/json")
		assert.NoError(json.NewEncoder(w).Encode(map[string]any{"results": []map[string]any{}}), "write response")
	}))
	defer srv.Close()

	run := func(messageType string) error {
		resetSearchFlags()
		cfg := &config.Config{}
		cfg.Remote.URL = srv.URL
		cfg.Remote.AllowInsecure = true
		root := newTestRootCmd()
		root.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
		root.AddCommand(searchCmd)
		root.SetArgs([]string{"search", "--message-type", messageType, "release"})
		return root.Execute()
	}

	// A type no list in msgvault knows: imports choose their own.
	require.NoError(run("bookmark"), "an imported type should be forwarded")
	assert.Equal("bookmark", gotType, "message_type query")

	gotType = ""
	err := run("Feed-Item")
	require.Error(err, "a malformed type should fail before the request")
	assert.Contains(err.Error(), `invalid --message-type: "Feed-Item"`)
	assert.Empty(gotType, "no request for a malformed type")
}

func TestSearchCmd_DeletionScopeForwardsToRemoteFTS(t *testing.T) {
	for _, order := range []string{"date", "relevance"} {
		t.Run(order, func(t *testing.T) {
			cfg := testConfigValue()
			useLocal := false

			savedCfg := cfg
			savedUseLocal := useLocal
			defer func() {
				cfg = savedCfg
				useLocal = savedUseLocal
				resetSearchFlags()
			}()

			searchRequests := &atomic.Int32{}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/v1/health" {
					_, _ = w.Write([]byte(`{"status":"ok","api_schema_version":"5.154.0"}`))
					return
				}
				searchRequests.Add(1)
				assert.Equal(t, "/api/v1/cli/search", r.URL.Path, "path")
				assert.Equal(t, "deleted", r.URL.Query().Get("deletion_scope"), "deletion_scope query")
				assert.Equal(t, order, r.URL.Query().Get("sort"))
				_, _ = w.Write([]byte(`{"results":[]}`))
			}))
			defer srv.Close()

			cfg = &config.Config{}
			testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
			_ = testCtx
			cfg.Remote.URL = srv.URL
			cfg.Remote.AllowInsecure = true
			useLocal = false

			root := newTestRootCmd()
			root.SetContext(testCtx)
			root.AddCommand(searchCmd)
			root.SetArgs([]string{"search", "--deletion-scope", "deleted", "--sort", order, "statement"})

			err := root.Execute()
			require.NoError(t, err, "source-deleted FTS search")
			assert.Equal(t, int32(1), searchRequests.Load(), "search endpoint calls")
		})
	}
}

func TestSearchCmd_ConfiguredDeletionScopeDefault(t *testing.T) {
	tests := []struct {
		name       string
		configured string
		args       []string
		wantScope  string
		wantSent   bool
	}{
		{name: "config default applies", configured: "any", args: []string{"statement"}, wantScope: "any", wantSent: true},
		{name: "deleted config default applies", configured: "deleted", args: []string{"statement"}, wantScope: "deleted", wantSent: true},
		{name: "active config keeps daemon default", configured: "active", args: []string{"statement"}},
		{name: "explicit flag wins", configured: "any", args: []string{"--deletion-scope", "active", "statement"}, wantScope: "active", wantSent: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			defer resetSearchFlags()
			resetSearchFlags()

			searchRequests := &atomic.Int32{}
			var gotScope string
			var gotSent bool
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/api/v1/health" {
					_, _ = w.Write([]byte(`{"status":"ok","api_schema_version":"2.12.0"}`))
					return
				}
				searchRequests.Add(1)
				assert.Equal(t, "/api/v1/cli/search", r.URL.Path, "path")
				gotSent = r.URL.Query().Has("deletion_scope")
				gotScope = r.URL.Query().Get("deletion_scope")
				_, _ = w.Write([]byte(`{"results":[]}`))
			}))
			defer srv.Close()

			cfg := &config.Config{Search: config.SearchConfig{DefaultDeletionScope: tt.configured}}
			cfg.Remote.URL = srv.URL
			cfg.Remote.AllowInsecure = true

			root := newTestRootCmd()
			root.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
			root.AddCommand(searchCmd)
			root.SetArgs(append([]string{"search"}, tt.args...))

			require.NoError(t, root.Execute(), "full-text search")
			assert.Equal(t, int32(1), searchRequests.Load(), "search endpoint calls")
			assert.Equal(t, tt.wantSent, gotSent, "deletion_scope sent")
			assert.Equal(t, tt.wantScope, gotScope, "deletion_scope query")
		})
	}
}

func TestSearchCmd_DeletionScopeRejectsInvalidValue(t *testing.T) {
	defer resetSearchFlags()

	root := newTestRootCmd()
	root.AddCommand(searchCmd)
	root.SetArgs([]string{"search", "--deletion-scope", "trash", "statement"})

	err := root.Execute()
	require.Error(t, err, "invalid deletion scope")
	assert.ErrorContains(t, err, `invalid --deletion-scope: "trash" (want active|deleted|any)`)
}

func TestSearchCmd_DeletionScopeRejectsVectorAndHybrid(t *testing.T) {
	for _, mode := range []string{"vector", "hybrid"} {
		t.Run(mode, func(t *testing.T) {
			defer resetSearchFlags()

			root := newTestRootCmd()
			root.AddCommand(searchCmd)
			root.SetArgs([]string{
				"search", "--mode", mode,
				"--deletion-scope", "any", "statement",
			})

			err := root.Execute()
			require.Error(t, err, "non-active semantic deletion scope")
			assert.ErrorContains(t, err,
				"--deletion-scope=any is only supported with --mode=fts; vector and hybrid indexes cover active messages only")
		})
	}
}

func TestSearchCmd_FTSUsesLocalDaemonHTTPAndPreservesJSONOutput(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	require := require.New(t)
	assert := assert.New(t)
	dataDir := t.TempDir()
	server, searchRequests := searchHTTPDaemon(t)
	writeStatsHTTPDaemonRuntime(t, dataDir, server)

	savedCfg := cfg
	savedUseLocal := useLocal
	defer func() {
		cfg = savedCfg
		useLocal = savedUseLocal
		resetSearchFlags()
	}()

	cfg = &config.Config{
		HomeDir: dataDir,
		Data:    config.DataConfig{DataDir: dataDir},
		Remote:  config.RemoteConfig{URL: "http://configured-daemonclient.invalid"},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{useLocal: true})
	useLocal = true

	done := captureStdout(t)
	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(searchCmd)
	root.SetArgs([]string{"search", "--json", "lunch"})

	err := root.Execute()
	out := done()
	require.NoError(err, "search command")

	assert.Equal(1, int(searchRequests.Load()), "search endpoint calls")
	assert.Contains(out, `"subject": "Lunch"`, "JSON output should preserve local result shape")
	assert.Contains(out, `"match_snippet": "Lunch plans"`)
	assert.Contains(out, `"hidden_text_present": true`)
	assert.NotContains(out, `"total"`, "local JSON search output is a bare result array")
}

func TestSearchCmd_FTSCollectionSearchUsesDaemonHTTPAndPreservesBanner(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	require := require.New(t)
	assert := assert.New(t)
	dataDir := t.TempDir()
	server, searchRequests := searchHTTPDaemon(t)
	writeStatsHTTPDaemonRuntime(t, dataDir, server)

	savedCfg := cfg
	savedUseLocal := useLocal
	defer func() {
		cfg = savedCfg
		useLocal = savedUseLocal
		resetSearchFlags()
	}()

	cfg = &config.Config{
		HomeDir: dataDir,
		Data:    config.DataConfig{DataDir: dataDir},
		Remote:  config.RemoteConfig{URL: "http://configured-daemonclient.invalid"},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	useLocal = true
	invocationFromContext(testCtx).options.useLocal = true

	doneOut := captureStdout(t)
	doneErr := captureStderr(t)
	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(searchCmd)
	root.SetArgs([]string{"search", "--collection", "Important", "--json"})

	err := root.Execute()
	out := doneOut()
	errOut := doneErr()
	require.NoError(err, "collection search command")

	assert.Equal(1, int(searchRequests.Load()), "search endpoint calls")
	assert.Contains(out, `"subject": "Lunch"`, "JSON output")
	assert.Contains(errOut, `Searching collection "Important" (2 accounts)`, "collection banner")
}

func searchHTTPDaemon(t *testing.T) (*httptest.Server, *atomic.Int32) {
	t.Helper()
	searchRequests := &atomic.Int32{}
	mux := http.NewServeMux()
	mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
		Service: daemonService,
		Version: Version,
	}))
	mux.HandleFunc("/api/v1/cli/search", func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		searchRequests.Add(1)
		if r.URL.Query().Get("collection") == "Important" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{
				"results": [{
					"id": 42,
					"source_message_id": "remote-42",
					"conversation_id": 7,
					"subject": "Lunch",
					"snippet": "see you there",
					"from_email": "alice@example.com",
					"sent_at": "2024-01-02T03:04:05Z",
					"size_estimate": 123,
					"has_attachments": true,
					"attachment_count": 1,
					"labels": ["INBOX"]
				}],
				"scope_label": "Important",
				"scope_source_count": 2
			}`))
			return
		}
		if r.URL.Query().Get("q") != "lunch" {
			http.Error(w, "missing query", http.StatusBadRequest)
			return
		}
		assert.Equal(t, "true", r.URL.Query().Get("include_snippet"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"results": [{
				"id": 42,
				"source_message_id": "remote-42",
				"conversation_id": 7,
				"subject": "Lunch",
				"match_snippet": "Lunch plans",
				"snippet": "see you there",
				"hidden_text_present": true,
				"from_email": "alice@example.com",
				"sent_at": "2024-01-02T03:04:05Z",
				"size_estimate": 123,
				"has_attachments": true,
				"attachment_count": 1,
				"labels": ["INBOX"]
			}]
		}`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	return server, searchRequests
}

// TestSearchCmd_PrintsBackgroundIndexNote keeps index advice separate from JSON results.
func TestSearchCmd_PrintsBackgroundIndexNote(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	tests := []struct {
		name       string
		indexState string
		wantNote   string
	}{
		{
			name:       "awaiting owner warns",
			indexState: "awaiting_owner",
			wantNote:   "run rebuild-fts with owner access",
		},
		{
			name:       "unverified check warns",
			indexState: "unverified",
			wantNote:   "couldn't check the text-search index, so results may miss messages. Search again or run msgvault rebuild-fts.",
		},
		{
			name:       "building warns about rebuilding or awaiting rebuild",
			indexState: "building",
			wantNote:   "the search index is rebuilding or awaiting a rebuild in the background; results may be incomplete",
		},
		{
			name:       "checking alone prints no note",
			indexState: "checking",
			wantNote:   "",
		},
		{
			name:       "complete index prints no note",
			indexState: "",
			wantNote:   "",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			dataDir := t.TempDir()

			mux := http.NewServeMux()
			mux.Handle("/api/ping", daemon.NewPingHandler(daemon.PingHandlerOptions{
				Service: daemonService,
				Version: Version,
			}))
			mux.HandleFunc("/api/v1/cli/search", func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = fmt.Fprintf(w, `{
					"results": [{
						"id": 42,
						"subject": "Lunch",
						"from_email": "alice@example.com",
						"sent_at": "2024-01-02T03:04:05Z"
					}],
					"index_state": %q
				}`, tt.indexState)
			})
			server := httptest.NewServer(mux)
			t.Cleanup(server.Close)
			writeStatsHTTPDaemonRuntime(t, dataDir, server)

			savedCfg := cfg
			savedUseLocal := useLocal
			defer func() {
				cfg = savedCfg
				useLocal = savedUseLocal
				resetSearchFlags()
			}()

			cfg = &config.Config{
				HomeDir: dataDir,
				Data:    config.DataConfig{DataDir: dataDir},
			}
			testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
			invocationFromContext(testCtx).options.useLocal = true
			useLocal = true

			doneOut := captureStdout(t)
			doneErr := captureStderr(t)
			root := newTestRootCmd()
			root.SetContext(testCtx)
			root.AddCommand(searchCmd)
			root.SetArgs([]string{"search", "lunch", "--json"})

			err := root.Execute()
			out := doneOut()
			errOut := doneErr()
			require.NoError(err, "search command")

			assert.Contains(out, "Lunch", "results still print")
			assert.True(strings.HasPrefix(strings.TrimSpace(out), "["), "JSON remains an array")
			assert.NotContains(out, "Note:")
			assert.NotContains(errOut, "Searching", "no transient status on a pipe")
			assert.NotContains(errOut, "\r", "no terminal erasure on a pipe")
			if tt.wantNote == "" {
				assert.NotContains(errOut, "Note:", "no index note without a known gap")
			} else {
				assert.Contains(errOut, tt.wantNote, "index state note")
			}
		})
	}
}

func TestSearchCmd_SlowSearchRedirectedStderr(t *testing.T) {
	origQuiet, origTick := searchStatusQuietWindow, searchStatusTick
	searchStatusQuietWindow, searchStatusTick = 0, 5*time.Millisecond
	t.Cleanup(func() { searchStatusQuietWindow, searchStatusTick = origQuiet, origTick })
	t.Cleanup(resetSearchFlags)

	var healthRequests atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("/health", func(w http.ResponseWriter, _ *http.Request) {
		healthRequests.Add(1)
		_, _ = io.WriteString(w, `{"operation":{"busy":true,"label":"indexing"}}`)
	})
	mux.HandleFunc("/api/v1/cli/search", func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(100 * time.Millisecond): //nolint:kennlint // deadlinetest: keep the search pending across status ticks
		case <-r.Context().Done():
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"results":[{"id":42,"subject":"Lunch"}],"index_state":"building"}`)
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	cfg := &config.Config{}
	cfg.Remote.URL = server.URL
	cfg.Remote.AllowInsecure = true
	root := newTestRootCmd()
	root.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	root.AddCommand(searchCmd)
	root.SetArgs([]string{"search", "lunch", "--json"})

	doneOut, doneErr := captureStdout(t), captureStderr(t)
	err := root.Execute()
	out, errOut := doneOut(), doneErr()
	require.NoError(t, err)
	assert.Contains(t, out, "Lunch")
	assert.True(t, strings.HasPrefix(strings.TrimSpace(out), "["), "JSON remains an array")
	assert.Contains(t, errOut, "the search index is rebuilding or awaiting a rebuild in the background")
	assert.NotContains(t, errOut, "Searching")
	assert.NotContains(t, errOut, "\r")
	assert.NotContains(t, errOut, "Search still running")
	assert.NotContains(t, errOut, "daemon also running")
	assert.Zero(t, healthRequests.Load())
}

func TestSearchCmd_AccountFlagWithoutQuery(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	dbPath := tmpDir + "/msgvault.db"

	s := testutil.NewSQLiteTestStoreAt(t, dbPath)

	// Seed two accounts with one message each.
	src1, err := s.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err, "create source 1")
	src2, err := s.GetOrCreateSource("gmail", "bob@example.com")
	require.NoError(err, "create source 2")
	conv1, err := s.EnsureConversation(t.Context(), src1.ID, "c1", "")
	require.NoError(err, "create conv 1")
	conv2, err := s.EnsureConversation(t.Context(), src2.ID, "c2", "")
	require.NoError(err, "create conv 2")
	_, err = s.UpsertMessage(&store.Message{
		SourceID: src1.ID, ConversationID: conv1,
		SourceMessageID: "m1", MessageType: "email",
		Subject:      sql.NullString{String: "Alice msg", Valid: true},
		SizeEstimate: 100,
	})
	require.NoError(err, "insert msg 1")
	_, err = s.UpsertMessage(&store.Message{
		SourceID: src2.ID, ConversationID: conv2,
		SourceMessageID: "m2", MessageType: "email",
		Subject:      sql.NullString{String: "Bob msg", Valid: true},
		SizeEstimate: 200,
	})
	require.NoError(err, "insert msg 2")
	startStoreQueryAPIDaemon(t, tmpDir, s)

	savedCfg := cfg
	savedUseLocal := useLocal
	defer func() {
		cfg = savedCfg
		useLocal = savedUseLocal
		resetSearchFlags()
	}()

	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
		Remote:  config.RemoteConfig{URL: "http://configured-daemonclient.invalid"},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	useLocal = true
	invocationFromContext(testCtx).options.useLocal = true

	// Search with --account only (no query terms) — must succeed.
	done := captureStdout(t)

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(searchCmd)
	root.SetArgs([]string{
		"search", "--account", "alice@example.com", "--json",
	})

	err = root.Execute()
	out := done()
	require.NoError(err, "account-only search failed")

	assert.Contains(out, "Alice msg", "expected Alice's message in output")
	assert.NotContains(out, "Bob msg", "Bob's message should be filtered out")
}

func TestSearchCmd_MessageTypeFlagScopesResults(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	dbPath := tmpDir + "/msgvault.db"

	s := testutil.NewSQLiteTestStoreAt(t, dbPath)
	src, err := s.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err, "create source")
	emailConv, err := s.EnsureConversation(t.Context(), src.ID, "email-thread", "")
	require.NoError(err, "create email conversation")
	calendarConv, err := s.EnsureConversationWithType(src.ID, "calendar-thread", "calendar_event", "")
	require.NoError(err, "create calendar conversation")
	_, err = s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: emailConv,
		SourceMessageID: "email-1", MessageType: "email",
		Subject: sql.NullString{String: "Email hello", Valid: true},
		SentAt:  sql.NullTime{Time: time.Date(2024, 5, 1, 12, 0, 0, 0, time.UTC), Valid: true},
	})
	require.NoError(err, "insert email")
	_, err = s.UpsertMessage(&store.Message{
		SourceID: src.ID, ConversationID: calendarConv,
		SourceMessageID: "calendar-1", MessageType: "calendar_event",
		Subject: sql.NullString{String: "Calendar planning", Valid: true},
		SentAt:  sql.NullTime{Time: time.Date(2024, 5, 2, 12, 0, 0, 0, time.UTC), Valid: true},
	})
	require.NoError(err, "insert calendar event")
	startStoreQueryAPIDaemon(t, tmpDir, s)

	savedCfg := cfg
	savedUseLocal := useLocal
	defer func() {
		cfg = savedCfg
		useLocal = savedUseLocal
		resetSearchFlags()
	}()

	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
		Remote:  config.RemoteConfig{URL: "http://configured-daemonclient.invalid"},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	useLocal = true
	invocationFromContext(testCtx).options.useLocal = true

	done := captureStdout(t)
	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(searchCmd)
	root.SetArgs([]string{
		"search", "--message-type", "calendar_event", "--json",
	})
	err = root.Execute()
	out := done()
	require.NoError(err, "message-type search failed")
	assert.Contains(out, "Calendar planning", "expected calendar event in output")
	assert.NotContains(out, "Email hello", "email message must be filtered out")
}

func TestSearchCmd_InvalidQueryFailsFastWithoutDB(t *testing.T) {
	cfg := testConfigValue()

	savedCfg := cfg
	defer func() { cfg = savedCfg; resetSearchFlags() }()

	// Point at a non-existent directory so store.Open would fail
	// if the code reaches it.
	cfg = &config.Config{
		HomeDir: "/nonexistent",
		Data:    config.DataConfig{DataDir: "/nonexistent"},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(searchCmd)
	root.SetArgs([]string{"search", "before:not-a-date"})

	err := root.Execute()
	require.Error(t, err, "expected error for invalid query")
	// A known operator with an unparseable value must fail fast, naming the
	// bad value — not silently drop the filter and report "empty search
	// query", and not reach the (nonexistent) DB.
	require.ErrorContains(t, err, "not-a-date", "error names the invalid value")
	require.ErrorContains(t, err, "before:", "error names the operator")
}

func TestSearchCmd_AccountFlagDoesNotLeakAcrossInvocations(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	require := require.New(t)
	tmpDir := t.TempDir()
	dbPath := tmpDir + "/msgvault.db"

	s := testutil.NewSQLiteTestStoreAt(t, dbPath)
	for _, account := range []string{"alice", "bob"} {
		src, err := s.GetOrCreateSource("gmail", account+"@example.com")
		require.NoError(err, "create source")
		conv, err := s.EnsureConversation(t.Context(), src.ID, account, "")
		require.NoError(err, "create conv")
		_, err = s.UpsertMessage(&store.Message{
			SourceID: src.ID, ConversationID: conv,
			SourceMessageID: account, MessageType: "email",
			Subject:      sql.NullString{String: "test msg from " + account, Valid: true},
			SizeEstimate: 100,
		})
		require.NoError(err, "insert msg")
	}
	// Index the messages up front: the daemon backfills the FTS index in the
	// background now, and this test is about flag leakage, not backfill
	// timing — the text query below must match deterministically.
	_, err := s.BackfillFTS(nil)
	require.NoError(err, "backfill FTS")
	startStoreQueryAPIDaemon(t, tmpDir, s)

	savedCfg := cfg
	savedUseLocal := useLocal
	defer func() {
		cfg = savedCfg
		useLocal = savedUseLocal
		resetSearchFlags()
	}()

	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
		Remote:  config.RemoteConfig{URL: "http://configured-daemonclient.invalid"},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	useLocal = true
	invocationFromContext(testCtx).options.useLocal = true

	// First invocation: search with --account.
	done := captureStdout(t)
	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(searchCmd)
	root.SetArgs([]string{
		"search", "--account", "alice@example.com", "--json",
	})
	err = root.Execute()
	scoped := done()
	require.NoError(err, "first search failed")
	assert.Contains(t, scoped, "test msg from alice")
	assert.NotContains(t, scoped, "test msg from bob")

	// Second invocation: search WITHOUT --account.
	// Must not carry over the previous account filter. pflag keeps flag
	// values between in-process runs, so clear them as a new process would.
	resetSearchFlags()
	done = captureStdout(t)
	testCtx2 := testInvocationContext(t.Context(), cfg, invocationOptions{useLocal: true})
	root2 := newTestRootCmd()
	root2.SetContext(testCtx2)
	root2.AddCommand(searchCmd)
	root2.SetArgs([]string{
		"search", "--json", "test msg",
	})
	err = root2.Execute()
	out := done()
	require.NoError(err, "second search failed")
	assert.Contains(t, out, "test msg from alice")
	assert.Contains(t, out, "test msg from bob",
		"second search should cover every account")
}

func TestSearchCmd_NoQueryNoAccount(t *testing.T) {
	cfg := testConfigValue()

	savedCfg := cfg
	defer func() { cfg = savedCfg; resetSearchFlags() }()

	cfg = &config.Config{}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(searchCmd)
	root.SetArgs([]string{"search"})

	err := root.Execute()
	require.Error(t, err, "expected error for search with no query and no --account")
	assert.ErrorContains(t, err, "provide a search query")
}

// TestSearchCmd_CollectionFlagScopesResults seeds two accounts and one
// collection containing only the first, then runs FTS search with
// --collection. Only the first account's message must come back.
func TestSearchCmd_CollectionFlagScopesResults(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	dbPath := tmpDir + "/msgvault.db"

	s := testutil.NewSQLiteTestStoreAt(t, dbPath)
	src1, err := s.GetOrCreateSource("gmail", "alice@example.com")
	require.NoError(err, "create source 1")
	src2, err := s.GetOrCreateSource("gmail", "bob@example.com")
	require.NoError(err, "create source 2")
	conv1, err := s.EnsureConversation(t.Context(), src1.ID, "c1", "")
	require.NoError(err, "create conv 1")
	conv2, err := s.EnsureConversation(t.Context(), src2.ID, "c2", "")
	require.NoError(err, "create conv 2")
	_, err = s.UpsertMessage(&store.Message{
		SourceID: src1.ID, ConversationID: conv1,
		SourceMessageID: "m1", MessageType: "email",
		Subject:      sql.NullString{String: "Alice msg", Valid: true},
		SizeEstimate: 100,
	})
	require.NoError(err, "insert msg 1")
	_, err = s.UpsertMessage(&store.Message{
		SourceID: src2.ID, ConversationID: conv2,
		SourceMessageID: "m2", MessageType: "email",
		Subject:      sql.NullString{String: "Bob msg", Valid: true},
		SizeEstimate: 200,
	})
	require.NoError(err, "insert msg 2")
	_, err = s.CreateCollection("alice-only", "", []int64{src1.ID})
	require.NoError(err, "create collection")
	startStoreQueryAPIDaemon(t, tmpDir, s)

	savedCfg := cfg
	savedUseLocal := useLocal
	defer func() {
		cfg = savedCfg
		useLocal = savedUseLocal
		resetSearchFlags()
	}()

	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
		Remote:  config.RemoteConfig{URL: "http://configured-daemonclient.invalid"},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	useLocal = true
	invocationFromContext(testCtx).options.useLocal = true

	done := captureStdout(t)
	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(searchCmd)
	root.SetArgs([]string{
		"search", "--collection", "alice-only", "--json",
	})
	err = root.Execute()
	out := done()
	require.NoError(err, "collection-only search failed")
	assert.Contains(out, "Alice msg", "expected Alice's message in output")
	assert.NotContains(out, "Bob msg", "Bob's message must be filtered out")
}

// TestSearchCmd_CollectionFlagUnknown returns a clear error when the
// named collection does not exist.
func TestSearchCmd_CollectionFlagUnknown(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	require := require.New(t)
	tmpDir := t.TempDir()
	dbPath := tmpDir + "/msgvault.db"
	s := testutil.NewSQLiteTestStoreAt(t, dbPath)
	startStoreQueryAPIDaemon(t, tmpDir, s)

	savedCfg := cfg
	savedUseLocal := useLocal
	defer func() {
		cfg = savedCfg
		useLocal = savedUseLocal
		resetSearchFlags()
	}()
	cfg = &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
		Remote:  config.RemoteConfig{URL: "http://configured-daemonclient.invalid"},
	}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	useLocal = true
	invocationFromContext(testCtx).options.useLocal = true

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(searchCmd)
	root.SetArgs([]string{
		"search", "--collection", "does-not-exist", "anything",
	})
	err := root.Execute()
	require.Error(err, "expected error for unknown collection")
	assert.ErrorContains(t, err, "no collection")
}

// TestSearchCmd_VectorOrHybridRequireQueryText rejects empty-query
// vector/hybrid invocations even when scope flags are supplied.
// FTS allows queryless scoped searches; vector/hybrid don't, because
// the embeddings client needs text to vectorize.
func TestSearchCmd_VectorOrHybridRequireQueryText(t *testing.T) {
	cfg := testConfigValue()

	for _, mode := range []string{"vector", "hybrid"} {
		t.Run(mode, func(t *testing.T) {
			savedCfg := cfg
			defer func() { cfg = savedCfg; resetSearchFlags() }()

			cfg = &config.Config{}

			root := newTestRootCmd()
			root.AddCommand(searchCmd)
			root.SetArgs([]string{
				"search", "--mode", mode,
				"--account", "alice@example.com",
			})
			err := root.Execute()
			require.Error(t, err, "expected error for queryless --mode=%s", mode)
			assert.ErrorContains(t, err, "requires query text")
		})
	}
}

// TestSearchCmd_VectorOrHybridRejectFilterOnlyQuery rejects vector/
// hybrid invocations whose query parses to filter terms only (no
// free-text). The embed client needs text to vectorize, so a query
// like `from:alice` would fail at the engine layer; reject it at the
// CLI surface instead.
func TestSearchCmd_VectorOrHybridRejectFilterOnlyQuery(t *testing.T) {
	cfg := testConfigValue()

	for _, mode := range []string{"vector", "hybrid"} {
		t.Run(mode, func(t *testing.T) {
			savedCfg := cfg
			defer func() { cfg = savedCfg; resetSearchFlags() }()

			cfg = &config.Config{}

			root := newTestRootCmd()
			root.AddCommand(searchCmd)
			root.SetArgs([]string{
				"search", "--mode", mode, "from:alice",
			})
			err := root.Execute()
			require.Error(t, err, "expected error for filter-only --mode=%s query", mode)
			assert.ErrorContains(t, err, "free-text terms")
		})
	}
}

func TestOutputSearchResultsJSONShowsDeletedFromSourceOnlyWhenPresent(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	deletedAt := time.Date(2026, time.August, 17, 20, 19, 46, 0, time.FixedZone("UTC+2", 2*60*60))
	done := captureStdout(t)
	require.NoError(outputSearchResultsJSON([]query.MessageSummary{
		{ID: 1, DeletedAt: &deletedAt},
		{ID: 2},
	}))
	var got []map[string]any
	require.NoError(json.Unmarshal([]byte(done()), &got))
	require.Len(got, 2)
	assert.Equal("2026-08-17T18:19:46Z", got[0]["deleted_from_source_at"])
	assert.NotContains(got[1], "deleted_from_source_at")
}

func TestOutputSearchResultsJSONHiddenTextPresent(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	done := captureStdout(t)
	require.NoError(outputSearchResultsJSON([]query.MessageSummary{
		{ID: 1, HiddenTextPresent: true, IsDraft: true},
		{ID: 2},
	}))
	var rows []map[string]any
	require.NoError(json.Unmarshal([]byte(done()), &rows))
	require.Len(rows, 2)
	assert.Equal(true, rows[0]["hidden_text_present"])
	assert.Equal(true, rows[0]["is_draft"])
	assert.Equal(false, rows[1]["is_draft"])
	assert.Equal(false, rows[1]["hidden_text_present"])
}

func TestOutputSearchResultsJSONIncludesPhoneSender(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	done := captureStdout(t)
	require.NoError(outputSearchResultsJSON([]query.MessageSummary{
		{ID: 1, SourceMessageID: "sms-1", FromPhone: "+12025550123"},
		{ID: 2, FromEmail: "alice@example.com"},
	}))
	var rows []map[string]any
	require.NoError(json.Unmarshal([]byte(done()), &rows))
	require.Len(rows, 2)
	assert.Equal("+12025550123", rows[0]["from_phone"])
	assert.Equal("alice@example.com", rows[1]["from_email"])
	assert.NotContains(rows[1], "from_phone")
}

// Zero-match searches in --json mode must emit a valid empty JSON
// array, never the "No messages found." prose — agents pipe this
// straight into jq.
func TestSearchCmd_JSONEmptyResultsEmitEmptyArray(t *testing.T) {
	cfg := testConfigValue()
	useLocal := false

	assert := assert.New(t)
	require := require.New(t)
	savedCfg := cfg
	savedUseLocal := useLocal
	defer func() {
		cfg = savedCfg
		useLocal = savedUseLocal
		resetSearchFlags()
	}()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"results":[]}`))
	}))
	defer srv.Close()

	cfg = &config.Config{}
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	cfg.Remote.URL = srv.URL
	cfg.Remote.AllowInsecure = true
	useLocal = false

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(searchCmd)
	root.SetArgs([]string{"search", "--json", "nothing-matches"})

	done := captureStdout(t)
	err := root.Execute()
	out := done()
	require.NoError(err, "empty search should succeed")

	var results []map[string]any
	require.NoError(json.Unmarshal([]byte(out), &results),
		"--json output must be valid JSON with zero results, got: %q", out)
	assert.Empty(results)
}

func TestOutputSearchResultsJSONIncludesBrowserURL(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	done := captureStdout(t)
	require.NoError(outputSearchResultsJSON([]query.MessageSummary{{ID: 42, WebURL: "https://archive.example/messages/42"}}))
	var result []map[string]any
	require.NoError(json.Unmarshal([]byte(done()), &result))
	require.Len(result, 1)
	assert.Equal("https://archive.example/messages/42", result[0]["web_url"])
}

func TestSearchCmdConversation(t *testing.T) {
	defer resetSearchFlags()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Path == "/api/v1/health" {
			_, _ = w.Write([]byte(`{"status":"ok","api_schema_version":"` + api.APISchemaVersion + `"}`))
			return
		}
		assert.Equal(t, "/api/v1/cli/search", r.URL.Path)
		assert.Equal(t, "conversation", r.URL.Query().Get("group_by"))
		assert.Equal(t, "2", r.URL.Query().Get("offset"))
		_, _ = w.Write([]byte(`{"results":[],"conversations":[{"newest_at":"2026-01-03T00:00:00.0003Z","message":{"id":42,"conversation_id":9,"source_conversation_id":"thread","subject":"","conversation_title":"Project chat","match_snippet":"estimated cost","sent_at":"2026-01-02T03:04:05.123456789Z"},"message_count":12,"participants":["writer@example.org","reader@example.org"]}],"has_more":true,"hybrid_available":true}`))
	}))
	t.Cleanup(srv.Close)
	cfg := &config.Config{HomeDir: t.TempDir()}
	cfg.Data.DataDir = cfg.HomeDir
	cfg.Remote.URL = srv.URL
	cfg.Remote.AllowInsecure = true
	root := newTestRootCmd()
	root.SetContext(testInvocationContext(t.Context(), cfg, invocationOptions{}))
	root.AddCommand(searchCmd)
	var stderr bytes.Buffer
	root.SetErr(&stderr)
	root.SetArgs([]string{"search", "--group-by", "conversation", "--offset", "2", "--json", "project"})
	done := captureStdout(t)
	err := root.Execute()
	out := done()
	require.NoError(t, err)
	var rows []map[string]any
	require.NoError(t, json.Unmarshal([]byte(out), &rows))
	require.Len(t, rows, 1)
	assert.InDelta(t, 42, rows[0]["id"], 0)
	assert.Equal(t, "2026-01-03T00:00:00.0003Z", rows[0]["newest_at"])
	assert.Equal(t, "2026-01-02T03:04:05.123456789Z", rows[0]["sent_at"])
	assert.Equal(t, "thread", rows[0]["source_conversation_id"])
	assert.Empty(t, rows[0]["subject"])
	assert.Equal(t, "Project chat", rows[0]["conversation_title"])
	assert.InDelta(t, 12, rows[0]["message_count"], 0)
	assert.Equal(t, []any{"writer@example.org", "reader@example.org"}, rows[0]["participants"])
	assert.Equal(t, "estimated cost", rows[0]["match_snippet"])
	assert.Contains(t, stderr.String(), "more conversations match; use --offset 3")
	assert.NotContains(t, stderr.String(), "--mode hybrid")
}

func TestOutputConversationSearchJSONEmpty(t *testing.T) {
	done := captureStdout(t)
	require.NoError(t, outputConversationSearchJSON(nil))
	assert.JSONEq(t, "[]", done())
}

func TestSearchCmdConversationUsageErrors(t *testing.T) {
	for _, tc := range []struct{ name, value, mode, want string }{
		{"empty group", "", "fts", "invalid --group-by"},
		{"unknown group", "subject", "fts", "invalid --group-by"},
		{"hybrid mode", "conversation", "hybrid", "requires --mode=fts"},
		{"vector mode", "conversation", "vector", "requires --mode=fts"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			defer resetSearchFlags()
			root := newTestRootCmd()
			root.AddCommand(searchCmd)
			root.SetArgs([]string{"search", "--group-by=" + tc.value, "--mode", tc.mode, "project"})
			require.ErrorContains(t, root.Execute(), tc.want)
		})
	}
}
