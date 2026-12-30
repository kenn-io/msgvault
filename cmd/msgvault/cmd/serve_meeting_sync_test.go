package cmd

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/notionmeetings"
	"go.kenn.io/msgvault/internal/pocket"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/packcatalog"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/mediafixture"
)

func TestMeetingSyncSourceLockCancellationAndYield(t *testing.T) {
	cfg := callSyncConfig(t)
	src := config.GranolaSource{Identifier: "work", AccountEmail: "owner@example.com", APIKey: "scheduled"}
	cfg.Granola = []config.GranolaSource{src}
	cfg.Granola[0].APIKey = "manual"
	require.NoError(t, cfg.Save())
	cfg.Granola[0] = src
	a := &storeAPIAdapter{config: cfg, store: testutil.NewTestStore(t)}
	ctx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	manual, cancel := context.WithCancel(ctx)
	defer cancel()
	scheduled, yield := context.WithCancelCause(ctx)
	defer yield(nil)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Header.Get("Authorization") {
		case "Bearer manual":
			if r.URL.Query().Get("page_size") == "1" {
				_, _ = w.Write([]byte(`{"notes":[]}`))
				return
			}
			assert.Equal(t, "2026-01-01T00:00:00Z", r.URL.Query().Get("created_after"))
			assert.ErrorIs(t, runConfiguredGranolaSync(ctx, a.store, src), store.ErrSyncAlreadyActive)
			cancel()
		case "Bearer scheduled":
			assert.Empty(t, r.URL.Query().Get("created_after"))
			assert.ErrorIs(t, manual.Err(), context.Canceled)
			yield(jobctx.ErrYieldedToWaiter)
		default:
			w.WriteHeader(http.StatusForbidden)
			return
		}
		<-r.Context().Done()
	}))
	t.Cleanup(srv.Close)
	installGranolaClientFactory(t, srv.URL)
	require.NoError(t, a.RunCLICommand(ctx, api.CLIRunRequest{Args: []string{"add-granola", "work"}}, nil))
	var out, stderr strings.Builder
	err := a.RunCLICommand(manual, api.CLIRunRequest{Args: []string{"sync-granola", "--after=2026-01-01", "--log-sql"}}, func(e api.CLIRunEvent) error {
		if e.Type == "stderr" {
			stderr.WriteString(e.Data)
			return nil
		}
		out.WriteString(e.Data)
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.Contains(t, out.String(), "Interrupted")
	assert.Contains(t, stderr.String(), "UPDATE sync_runs SET status")
	err = runConfiguredGranolaSync(scheduled, a.store, src)
	require.ErrorIs(t, context.Cause(scheduled), jobctx.ErrYieldedToWaiter)
	require.Error(t, err)
	assert.NoError(t, jobctx.ErrorAfterYield(scheduled, err))
}

func TestMeetingSyncStreamFailure(t *testing.T) {
	cfg := callSyncConfig(t)
	cfg.Granola = []config.GranolaSource{{Identifier: "work", AccountEmail: "owner@example.com", APIKey: "synthetic"}}
	require.NoError(t, cfg.Save())
	srv := newGranolaSyncTestServer(t, true, false)
	installGranolaClientFactory(t, srv.URL)
	a := &storeAPIAdapter{config: cfg, store: testutil.NewTestStore(t)}
	req := api.CLIRunRequest{Args: []string{"sync-granola", "work", "--full"}}
	failure := errors.New("closed stream")
	err := a.RunCLICommand(t.Context(), req, func(api.CLIRunEvent) error { return failure })
	require.ErrorIs(t, err, failure)
	sources, err := a.store.ListSources(sourceTypeGranola)
	require.NoError(t, err)
	assert.Empty(t, sources)
	err = a.RunCLICommand(t.Context(), req, func(e api.CLIRunEvent) error {
		if strings.Contains(e.Data, "imported") {
			panic("sensitive payload")
		}
		return nil
	})
	require.EqualError(t, err, "unexpected internal failure")
	out, stderr, err := runMeetingCLI(t, a, req.Args...)
	require.NoError(t, err, "%s", stderr)
	assert.Contains(t, out, "Notes processed: 1")
}

func TestMeetingSyncPocketRequestEnvironment(t *testing.T) {
	cfg := callSyncConfig(t)
	const key = "POCKET_API_KEY"
	t.Setenv(key, "host-key")
	cfg.Pocket = []config.PocketSource{{Identifier: "work", AccountEmail: "owner@example.com", APIKeyEnv: key}}
	require.NoError(t, cfg.Save())
	a := &storeAPIAdapter{config: cfg, store: testutil.NewTestStore(t)}
	for _, command := range []string{"add-pocket", "sync-pocket"} {
		req := api.CLIRunRequest{Args: []string{command, "work"}, Env: map[string]string{key: ""}}
		var stderr strings.Builder
		err := a.RunCLICommand(t.Context(), req, func(e api.CLIRunEvent) error {
			stderr.WriteString(e.Data)
			return nil
		})
		require.EqualError(t, err, cliSubprocessExitSentinel)
		assert.Contains(t, stderr.String(), "POCKET_API_KEY is not set")
		assert.Equal(t, "host-key", os.Getenv(key))
	}
}

func TestMeetingSyncNotionProbeDoesNotRegister(t *testing.T) {
	cfg := callSyncConfig(t)
	cfg.NotionMeetings = []config.NotionMeetingsSource{{Identifier: "work", AccountEmail: "owner@example.com", Token: "synthetic"}}
	a := &storeAPIAdapter{config: cfg, store: testutil.NewTestStore(t)}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal(t, "Bearer synthetic", r.Header.Get("Authorization"))
		assert.Contains(t, []string{"/v1/blocks/meeting_notes/query", "/v1/users"}, r.URL.Path)
		_, _ = w.Write([]byte(`{"object":"list","results":[],"has_more":false,"next_cursor":null}`))
	}))
	t.Cleanup(srv.Close)
	previous := newNotionMeetingsClient
	t.Cleanup(func() { newNotionMeetingsClient = previous })
	newNotionMeetingsClient = func(_, token string) notionmeetings.Source {
		return notionmeetings.NewClient(srv.URL, token)
	}
	out, stderr, err := runMeetingCLI(t, a, "sync-notion-meetings", "--probe")
	require.NoError(t, err, "%s", stderr)
	assert.Contains(t, out, "Returned meetings: 0")
	sources, err := a.store.ListSources(notionmeetings.SourceType)
	require.NoError(t, err)
	assert.Empty(t, sources)
	out, stderr, err = runMeetingCLI(t, a, "add-notion-meetings")
	require.NoError(t, err, "%s", stderr)
	assert.Contains(t, out, "Notion meeting source work registered")
	sources, err = a.store.ListSources(notionmeetings.SourceType)
	require.NoError(t, err)
	assert.Len(t, sources, 1)
}

func granolaMeetingAdapter(t *testing.T) *storeAPIAdapter {
	t.Helper()
	cfg := callSyncConfig(t)
	cfg.Granola = []config.GranolaSource{{Identifier: "work", AccountEmail: "owner@example.com", APIKey: "synthetic"}}
	srv := newGranolaSyncTestServer(t, true, false)
	installGranolaClientFactory(t, srv.URL)
	return &storeAPIAdapter{config: cfg, store: testutil.NewTestStore(t)}
}

func TestMeetingSyncGranolaDiagnostics(t *testing.T) {
	a := granolaMeetingAdapter(t)
	_, stderr, err := runMeetingCLI(t, a, "add-granola", "--log-sql")
	require.NoError(t, err)
	assert.Contains(t, stderr, "FROM sources")
	_, stderr, err = runMeetingCLI(t, a, "sync-granola", "--verbose")
	require.NoError(t, err)
	assert.Contains(t, stderr, "sql tx begin")
	assert.Contains(t, stderr, "UPDATE sync_runs SET cursor_before = NULL")
	_, stderr, err = runMeetingCLI(t, a, "sync-granola")
	require.NoError(t, err)
	assert.NotContains(t, stderr, "sql tx begin")
	srv := newGranolaSyncTestServer(t, false, true)
	installGranolaClientFactory(t, srv.URL)
	_, stderr, err = runMeetingCLI(t, a, "sync-granola", "--full", "--log-sql")
	require.EqualError(t, err, cliSubprocessExitSentinel)
	assert.Contains(t, stderr, "UPDATE sync_runs SET status")
}

func TestMeetingSyncGranolaSQLPanic(t *testing.T) {
	for _, tc := range []struct {
		name, statement string
		failProvider    bool
	}{
		{"acquire", "SELECT EXISTS (SELECT 1 FROM source_settings", false},
		{"ingest", "message_recipients", false},
		{"fail", "UPDATE sync_runs SET status", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a := granolaMeetingAdapter(t)
			_, stderr, err := runMeetingCLI(t, a, "sync-granola")
			require.NoError(t, err, "%s", stderr)
			if tc.failProvider {
				installGranolaClientFactory(t, newGranolaSyncTestServer(t, false, true).URL)
			}
			starting, panicked := false, false
			req := api.CLIRunRequest{Args: []string{"sync-granola", "--full", "--log-sql"}}
			err = a.RunCLICommand(t.Context(), req, func(e api.CLIRunEvent) error {
				// The lifecycle check after the cursor lookup owns the source lock.
				if strings.Contains(e.Data, "status = 'completed' ORDER BY id DESC") {
					starting = true
				}
				if starting && e.Type == "stderr" && strings.Contains(e.Data, tc.statement) {
					panicked = true
					panic("sensitive payload")
				}
				return nil
			})
			require.True(t, panicked)
			require.Error(t, err)
			assert.NotContains(t, err.Error(), "sensitive payload")
			if tc.failProvider {
				installGranolaClientFactory(t, newGranolaSyncTestServer(t, true, false).URL)
			}
			_, stderr, err = runMeetingCLI(t, a, "sync-granola", "--full")
			require.NoError(t, err, "%s", stderr)
		})
	}
}

func TestMeetingSyncRegistrationWarning(t *testing.T) {
	a := granolaMeetingAdapter(t)
	other, err := a.store.GetOrCreateSource("gmail", "other@example.com")
	require.NoError(t, err)
	src, err := a.store.GetOrCreateSource("granola", "work")
	require.NoError(t, err)
	require.NoError(t, a.store.UpdateSourceDisplayName(src.ID, "Saved name"))
	// Reproduce a legacy alias that predates selector conflict checks.
	_, err = a.store.DB().ExecContext(t.Context(), a.store.Rebind("INSERT INTO source_settings (source_id,alias,alias_key) VALUES (?, 'work', 'work')"), other.ID)
	require.NoError(t, err)
	_, stderr, err := runMeetingCLI(t, a, "add-granola")
	require.NoError(t, err, "%s", stderr)
	assert.Contains(t, stderr, "source display name conflicts")
	got, err := a.store.GetSourceByIDContext(t.Context(), src.ID)
	require.NoError(t, err)
	assert.Equal(t, "Saved name", got.DisplayName.String)
}

func TestMeetingSyncHexRecording(t *testing.T) {
	cfg := callSyncConfig(t)
	dir := t.TempDir()
	meeting := filepath.Join(dir, "finished")
	require.NoError(t, os.Mkdir(meeting, 0700))
	audio := mediafixture.VoiceNoteWAV()
	for name, data := range map[string][]byte{
		"manifest.json":     []byte(`{"schema_version":1,"id":"finished","title":"Finished","status":"complete","created_at_ms":1790000000123}`),
		"transcript.ndjson": []byte(`{"source":"system","start_ms":0,"end_ms":1000,"text":"Synthetic transcript"}` + "\n"),
		"active.lock":       nil, "system.wav": audio,
	} {
		require.NoError(t, os.WriteFile(filepath.Join(meeting, name), data, 0600))
	}
	old := time.Now().Add(-time.Minute)
	require.NoError(t, os.Chtimes(filepath.Join(meeting, "system.wav"), old, old))
	on := true
	cfg.Hex = []config.HexSource{{Identifier: "work", AccountEmail: "owner@example.com", MeetingsDir: dir, Recordings: &on}}
	a := &storeAPIAdapter{config: cfg, store: testutil.NewTestStore(t)}
	_, stderr, err := runMeetingCLI(t, a, "add-hex")
	require.NoError(t, err, "%s", stderr)
	next := *cfg
	next.Data.DataDir = filepath.Join(t.TempDir(), "pending")
	require.NoError(t, next.Save())
	require.NoError(t, a.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"sync-hex"}}, nil))
	msgs, _, err := a.store.ListMessages(0, 10)
	require.NoError(t, err)
	require.Len(t, msgs, 1)
	refs, err := a.store.MessageAttachmentsByPartKeyContext(t.Context(), msgs[0].ID, "hex:system")
	require.NoError(t, err)
	require.Len(t, refs, 1)
	blobs, err := attachmentstore.New(packcatalog.New(a.store), cfg.AttachmentsDir())
	require.NoError(t, err)
	got, _, err := blobs.ReadBounded(refs[0].ContentHash, int64(len(audio)))
	require.NoError(t, err)
	assert.Equal(t, audio, got)
	assert.NoDirExists(t, next.Data.DataDir)
}

func TestMeetingSyncPocketProgress(t *testing.T) {
	server := mcp.NewServer(&mcp.Implementation{Name: "pocket-test", Version: "1"}, nil)
	server.AddTool(&mcp.Tool{Name: "get_account_info", InputSchema: map[string]any{"type": "object"}}, func(context.Context, *mcp.CallToolRequest) (*mcp.CallToolResult, error) {
		return &mcp.CallToolResult{Content: []mcp.Content{&mcp.TextContent{Text: `{"success":true,"data":{"email":"owner@example.com","userId":"user-a"}}`}}}, nil
	})
	mux := http.NewServeMux()
	mux.Handle("/mcp", mcp.NewStreamableHTTPHandler(func(*http.Request) *mcp.Server { return server }, &mcp.StreamableHTTPOptions{Stateless: true}))
	mux.HandleFunc("/public/recordings", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":[{"id":"rec-a","title":"Planning","recording_at":"2026-09-01T10:00:00Z","duration":60}],"pagination":{"page":1,"limit":100,"has_more":false,"total":1,"total_pages":1}}`))
	})
	mux.HandleFunc("/public/recordings/rec-a", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"success":true,"data":{"id":"rec-a","transcript":{"segments":[{"speaker":"SPEAKER_00","text":"Plan","start":0,"end":3}]},"duration":60}}`))
	})
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	previous := newPocketClient
	t.Cleanup(func() { newPocketClient = previous })
	newPocketClient = func(_, _, key string) *pocket.Client { return pocket.NewClient(srv.URL, srv.URL+"/mcp", key) }
	cfg := callSyncConfig(t)
	t.Setenv("POCKET_API_KEY", "synthetic")
	cfg.Pocket = []config.PocketSource{{Identifier: "work", AccountEmail: "owner@example.com"}}
	a := &storeAPIAdapter{config: cfg, store: testutil.NewTestStore(t)}
	_, stderr, err := runMeetingCLI(t, a, "add-pocket")
	require.NoError(t, err, "%s", stderr)
	out, stderr, err := runMeetingCLI(t, a, "sync-pocket")
	require.NoError(t, err, "%s", stderr)
	assert.Contains(t, out, "Processed 1 recordings\nPocket work: 1 processed")
}
