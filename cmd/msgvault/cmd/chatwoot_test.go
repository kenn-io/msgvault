package cmd

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strconv"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/chatwoot"
	"go.kenn.io/msgvault/internal/chatwoot/profile"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/scheduler/attachmentjobs"
	"go.kenn.io/msgvault/internal/telemetry"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/packfixture"
)

func TestChatwootInboxesFailIndependently(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	t.Setenv("EXAMPLE_CHATWOOT_TOKEN", "synthetic-token")
	var failing atomic.Int64
	var enumerations atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/accounts/9/inboxes":
			_, _ = fmt.Fprint(w, `{"payload":[{"id":7},{"id":8}]}`)
		case "/api/v1/accounts/9/agents":
			_, _ = fmt.Fprint(w, `[]`)
		case "/api/v1/accounts/9/conversations":
			enumerations.Add(1)
			if r.URL.Query().Get("inbox_id") == strconv.FormatInt(failing.Load(), 10) {
				http.Error(w, "inbox unavailable", http.StatusForbidden)
				return
			}
			_, _ = fmt.Fprint(w, `{"data":{"payload":[]}}`)
		default:
			assert.Fail("unexpected provider request", r.URL.Path)
		}
	}))
	t.Cleanup(server.Close)
	src := config.ChatwootSource{URL: server.URL, AccountID: 9, APIKeyEnv: "EXAMPLE_CHATWOOT_TOKEN"}
	_, err := chatwootProfile.Register(t.Context(), st, src)
	require.NoError(err)
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Analytics.AutoBuildCache = false
	state := testInvocationWithConfig(cfg)
	events := 0
	state.syncFailures = &telemetry.SyncFailures{Capture: func(event string, props map[string]any) error {
		assert.Equal("sync_failed", event)
		assert.Equal("chatwoot", props["sync_source"])
		events++
		return nil
	}}
	ctx := withInvocation(t.Context(), state)
	for i, id := range []int64{7, 7, 8, 8, 7} {
		failing.Store(id)
		sum, err := chatwootProfile.Import(ctx, st, src, profile.RunOptions{}, cfg)
		require.ErrorContains(err, fmt.Sprintf("inbox %d", id))
		assert.NotContains(err.Error(), fmt.Sprintf("inbox %d", 15-id))
		require.NotNil(sum)
		assert.Equal(2, sum.Sources)
		if i == 0 {
			assert.Equal(int32(3), enumerations.Load(), "healthy inbox is listed by activity and enumerated after the failure")
		}
		assert.Equal([]int{1, 1, 2, 2, 3}[i], events)
	}
}

func TestChatwootPreLoopFailureRecordsOnlySelectedInboxes(t *testing.T) {
	for _, mode := range []string{"authentication rejected", "all excluded", "missing token"} {
		t.Run(mode, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st := testutil.NewTestStore(t)
			t.Setenv("EXAMPLE_CHATWOOT_TOKEN", "synthetic-token")
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal("/api/v1/accounts/9/inboxes", r.URL.Path)
				http.Error(w, "invalid credentials", http.StatusUnauthorized)
			}))
			t.Cleanup(server.Close)
			src := config.ChatwootSource{URL: server.URL, AccountID: 9, APIKeyEnv: "EXAMPLE_CHATWOOT_TOKEN",
				Inboxes: []int64{7, 8}, ExcludeInboxes: []int64{8}}
			want, message := 1, "discover Chatwoot inboxes"
			switch mode {
			case "missing token":
				require.NoError(os.Unsetenv("EXAMPLE_CHATWOOT_TOKEN"))
				message = "needs EXAMPLE_CHATWOOT_TOKEN in the daemon environment"
			case "all excluded":
				src.ExcludeInboxes = []int64{7, 8}
				want, message = 0, "no included Chatwoot inboxes"
			}
			for _, id := range []string{
				chatwoot.SourceIdentifier(src.URL, 9, 7),
				chatwoot.SourceIdentifier(src.URL, 9, 8),
				chatwoot.SourceIdentifier(src.URL, 9, 9),
				chatwoot.SourceIdentifier(src.URL, 10, 7),
			} {
				_, err := st.GetOrCreateSource(chatwoot.SourceType, id)
				require.NoError(err)
			}
			state := testInvocationWithConfig(lifecycleTestConfig(t.TempDir()))
			events := 0
			state.syncFailures = &telemetry.SyncFailures{Capture: func(event string, props map[string]any) error {
				assert.Equal("sync_failed", event)
				assert.Equal("chatwoot", props["sync_source"])
				events++
				return nil
			}}
			ctx := withInvocation(t.Context(), state)

			err := runConfiguredChatwootSync(ctx, st, src)
			require.ErrorContains(err, message)
			assert.Equal(want, events, "only selected inboxes enter failure")
		})
	}
}

func TestChatwootInboxIDsAreDecimal(t *testing.T) {
	require := require.New(t)
	cmd := newSyncChatwootCmd()
	require.NoError(cmd.ParseFlags([]string{"--inbox", "010,08", "--inbox", "9"}))
	values, err := cmd.Flags().GetStringSlice("inbox")
	require.NoError(err)
	ids, err := parseChatwootInboxIDs(values)
	require.NoError(err)
	assert.Equal(t, []int64{10, 8, 9}, ids)
	for _, value := range []string{"0x10", "0", "-1", "9223372036854775808", "invalid"} {
		_, err := parseChatwootInboxIDs([]string{value})
		require.Error(err, value)
	}
}

func TestChatwootSyncRejectsExplicitEmptyInbox(t *testing.T) {
	for _, args := range [][]string{{"--inbox="}, {"--inbox", ""}} {
		cmd := newSyncChatwootCmd()
		require.NoError(t, cmd.ParseFlags(args))
		require.ErrorContains(t, cmd.RunE(cmd, nil), "--inbox IDs must be positive decimal integers")
	}
}

func TestChatwootScheduledJobUsesAccountIdentityAndDefersMediaPacking(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	fixture := packfixture.New(t, attachmentjobs.New, true)
	var hash string
	sched := scheduler.New(func(context.Context, string) error { return nil }).WithLogger(fixture.Logger)
	t.Cleanup(func() { <-sched.Stop().Done() })
	src := config.ChatwootSource{Identifier: "renamed-profile", URL: "https://chatwoot.example.com/support", AccountID: 9, Enabled: true, Schedule: "*/30 * * * *"}
	calls := 0
	require.NoError(registerScheduledChatwootJob(sched, src, fixture.Maintenance, func(context.Context) error {
		calls++
		hash = fixture.IngestLoose(t.Context(), []byte("synthetic Chatwoot scheduled media"))
		return nil
	}))
	job, ok := api.SchedulerJobNameForSource(chatwoot.SourceType, "https://chatwoot.example.com/support/accounts/9/inboxes/7")
	require.True(ok)
	const expectedJob = "chatwoot:https://chatwoot.example.com/support/accounts/9"
	assert.Equal(expectedJob, job)
	require.True(sched.IsJobScheduled(expectedJob))
	require.NoError(sched.TriggerJob(expectedJob))
	assert.Equal(1, calls)
	assert.Nil(fixture.PackedEntry(hash), "scheduled sync defers packing")
	assert.True(fixture.Maintenance.PackPending(), "new media requests a later pack pass")
	require.NoError(fixture.Maintenance.RunPendingPack(t.Context()))
	assert.NotNil(fixture.PackedEntry(hash))
}
