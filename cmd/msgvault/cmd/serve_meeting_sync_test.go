package cmd

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/notionmeetings"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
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
	var out strings.Builder
	err := a.RunCLICommand(manual, api.CLIRunRequest{Args: []string{"sync-granola", "--after=2026-01-01"}}, func(e api.CLIRunEvent) error {
		out.WriteString(e.Data)
		return nil
	})
	require.ErrorIs(t, err, context.Canceled)
	assert.Contains(t, out.String(), "Interrupted")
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
	require.EqualError(t, err, cliSubprocessExitSentinel)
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
