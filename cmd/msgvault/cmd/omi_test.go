package cmd

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonanalytics"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/omi"
	"go.kenn.io/msgvault/internal/query/cachepub"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/scheduler/daemonjobs"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/telemetry"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestScheduledOmiContinuesFullScanForOlderEdits(t *testing.T) {
	unpacedOmiClients(t)
	for _, mode := range []string{"scheduled", "manual", "limit zero", "full false", "cache"} {
		t.Run(mode, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			cfg := lifecycleTestConfig(t.TempDir())
			st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
			src, err := st.GetOrCreateSource(omi.SourceType, "work")
			require.NoError(err)
			changed := false
			var pause context.CancelCauseFunc
			var fullCeiling string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if pause != nil {
					var snippet string
					err := st.DB().QueryRowContext(t.Context(), `SELECT snippet FROM messages WHERE source_id = ? AND source_message_id = 'recent'`, src.ID).Scan(&snippet)
					if err == nil && strings.Contains(snippet, "Revised recent") {
						pause(jobctx.ErrRunBudgetExceeded)
						<-r.Context().Done()
						return
					}
					fullCeiling = r.URL.Query().Get("end_date")
				}
				offset := r.URL.Query().Get("offset")
				id, created := "recent", "2026-01-10T12:00:00Z"
				if offset == "200" {
					id, created = "older", "2026-01-01T12:00:00Z"
					if mode == "cache" {
						created = "2026-01-10T12:00:00Z"
					}
				} else if offset != "0" {
					_, _ = w.Write([]byte("[]"))
					return
				}
				if lower := r.URL.Query().Get("start_date"); lower != "" && lower > created {
					_, _ = w.Write([]byte("[]"))
					return
				}
				summary, speech := "Original "+id, "Original speech"
				if changed && (id == "recent" || mode != "cache") {
					summary, speech = "Revised "+id, "Revised speech"
				}
				_, _ = fmt.Fprintf(w, `[{"id":%q,"created_at":%q,"structured":{"title":"Synthetic meeting","overview":%q,"action_items":[]},"transcript_segments":[{"text":%q,"start":0,"end":60}]}]`, id, created, summary, speech)
			}))
			t.Cleanup(server.Close)
			imp := omi.NewImporter(st, omi.NewPacedClient(server.URL, "omi_dev_synthetic", t.TempDir()))
			opts := omi.ImportOptions{Identifier: "work", AccountEmail: "owner@example.com"}
			_, err = imp.Import(t.Context(), opts)
			require.NoError(err)
			ids, err := st.MessageExistsBatch(src.ID, []string{"recent", "older"})
			require.NoError(err)
			analyticsDir := filepath.Join(cfg.Data.DataDir, "analytics")
			var before cachepub.CacheSyncState
			cachedSnippet := func() string {
				duck, err := sql.Open("duckdb", "")
				require.NoError(err)
				defer func() { require.NoError(duck.Close()) }()
				var snippet string
				require.NoError(duck.QueryRowContext(t.Context(), `SELECT snippet FROM read_parquet(?, hive_partitioning=true) WHERE source_message_id = 'recent'`, filepath.Join(analyticsDir, "messages", "**", "*.parquet")).Scan(&snippet))
				return snippet
			}
			if mode == "cache" {
				_, err = cachebuild.Build(t.Context(), cfg.DatabaseDSN(), analyticsDir, false)
				require.NoError(err)
				before, err = cachepub.ReadCacheSyncState(analyticsDir)
				require.NoError(err)
			}
			changed = true
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			pause, opts.Full = cancel, mode != "cache"
			sum, err := imp.Import(ctx, opts)
			require.NoError(err)
			require.ErrorIs(sum.PauseReason, jobctx.ErrRunBudgetExceeded)
			assert.Equal(int64(1), sum.MeetingsUpdated)
			oldRaw, err := st.GetMessageRaw(ids["older"])
			require.NoError(err)
			assert.Contains(string(oldRaw), "Original older")
			pause = nil
			originalRefresh := rebuildOmiCacheAfterScheduledSync
			rebuildOmiCacheAfterScheduledSync = func(context.Context, string) error { return nil }
			t.Cleanup(func() { rebuildOmiCacheAfterScheduledSync = originalRefresh })
			source := config.OmiSource{Identifier: "work", AccountEmail: "owner@example.com", APIKey: "omi_dev_synthetic", BaseURL: server.URL}
			switch mode {
			case "cache":
				var pausedUpdates int64
				require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT messages_updated FROM sync_runs WHERE status = 'paused'`).Scan(&pausedUpdates))
				assert.Equal(int64(1), pausedUpdates)
				assert.Contains(cachedSnippet(), "Original recent")
				sum, err = imp.Import(t.Context(), omi.ImportOptions{Identifier: "work", AccountEmail: "owner@example.com"})
				require.NoError(err)
				assert.Zero(sum.MeetingsAdded)
				assert.Zero(sum.MeetingsUpdated)
				freshness := cachebuild.NeedsBuild(cfg.DatabaseDSN(), analyticsDir)
				require.True(freshness.NeedsBuild)
				require.True(freshness.FullRebuild)
				assert.False(freshness.HasNew)
				assert.True(freshness.HasDerivedDataDrift)
				result, err := cachebuild.Build(t.Context(), cfg.DatabaseDSN(), analyticsDir, false)
				require.NoError(err)
				assert.Equal(int64(2), result.ExportedCount)
				assert.Contains(cachedSnippet(), "Revised recent")
				after, err := cachepub.ReadCacheSyncState(analyticsDir)
				require.NoError(err)
				var completedID int64
				require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT MAX(id) FROM sync_runs WHERE status = 'completed'`).Scan(&completedID))
				assert.Equal(completedID, after.LastCompletedSyncRunID)
				assert.Greater(after.LastCompletedSyncRunID, before.LastCompletedSyncRunID)
				assert.Equal(before.DerivedDataRevision, after.DerivedDataRevision)
				assert.False(cachebuild.NeedsBuild(cfg.DatabaseDSN(), analyticsDir).NeedsBuild)
				return
			case "scheduled":
				require.NoError(runConfiguredOmiSync(t.Context(), st, t.TempDir(), source))
			default:
				cfg.Omi = []config.OmiSource{source}
				args := []string{"sync-omi", "work"}
				switch mode {
				case "limit zero":
					args = append(args, "--limit=0")
				case "full false":
					args = append(args, "--full=false")
				}
				output, stderr, err := runMeetingCLI(t, &storeAPIAdapter{config: cfg, store: st}, args...)
				require.NoError(err, "%s", stderr)
				if mode != "manual" {
					assert.Contains(output, "replace the unfinished Omi scan")
					raw, err := st.GetMessageRaw(ids["older"])
					require.NoError(err)
					assert.Contains(string(raw), "Original older")
					return
				}
			}
			raw, err := st.GetMessageRaw(ids["older"])
			require.NoError(err)
			assert.Contains(string(raw), "Revised older")
			body, err := st.GetMessageBodyText(t.Context(), ids["older"])
			require.NoError(err)
			assert.Contains(body, "Revised speech")
			latest, err := st.GetLastSuccessfulSync(src.ID)
			require.NoError(err)
			var checkpoint struct {
				Full    bool      `json:"full"`
				Ceiling time.Time `json:"ceiling"`
			}
			require.NoError(json.Unmarshal([]byte(latest.CursorBefore.String), &checkpoint))
			assert.True(checkpoint.Full)
			assert.Equal(fullCeiling, checkpoint.Ceiling.Format(time.RFC3339Nano))
		})
	}
}

func TestConfiguredOmiSyncAndCacheRefresh(t *testing.T) {
	unpacedOmiClients(t)
	for _, failing := range []bool{false, true} {
		t.Run(map[bool]string{false: "success", true: "partial error"}[failing], func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewTestStore(t)
			_, err := st.GetOrCreateSource(omi.SourceType, "work")
			require.NoError(err)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				offset := r.URL.Query().Get("offset")
				if offset == "400" {
					if failing {
						w.WriteHeader(http.StatusBadRequest)
					} else {
						_, _ = w.Write([]byte("[]"))
					}
					return
				}
				_, _ = fmt.Fprintf(w, `[{"id":"meeting-%s","created_at":"2026-01-01T12:00:00Z","structured":{"title":"Synthetic meeting","overview":"Synthetic summary","action_items":[]},"transcript_segments":[]}]`, offset) // #nosec G705 -- Synthetic response uses application/json; the analyzer does not model response headers.
			}))
			defer server.Close()
			refreshes := 0
			original := rebuildOmiCacheAfterScheduledSync
			rebuildOmiCacheAfterScheduledSync = func(ctx context.Context, job string) error {
				refreshes++
				require.NoError(ctx.Err())
				assert.Equal("omi:work", job)
				return nil
			}
			defer func() { rebuildOmiCacheAfterScheduledSync = original }()

			err = runConfiguredOmiSync(t.Context(), st, t.TempDir(), config.OmiSource{Identifier: "work", AccountEmail: "owner@example.com", APIKey: "omi_dev_synthetic", BaseURL: server.URL})
			if failing {
				require.Error(err)
			} else {
				require.NoError(err)
			}
			assert.Equal(1, refreshes)
		})
	}
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	err := runConfiguredOmiSync(t.Context(), st, t.TempDir(), config.OmiSource{Identifier: "missing", AccountEmail: "owner@example.com", APIKey: "test"})
	require.ErrorContains(err, "add-omi missing")
	sources, err := st.ListSources(omi.SourceType)
	require.NoError(err)
	assert.Empty(sources)
}

func TestManualOmiUsesInvocationConfiguration(t *testing.T) {
	unpacedOmiClients(t)
	require := require.New(t)
	assert := assert.New(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("Bearer omi_dev_synthetic", r.Header.Get("Authorization"))
		_, _ = w.Write([]byte(`[{"id":"meeting-1","structured":{"title":"Synthetic meeting","overview":"Synthetic summary","action_items":[]},"transcript_segments":[]}]`))
	}))
	t.Cleanup(server.Close)
	for _, identifier := range []string{"work", "personal"} {
		cfg := callSyncConfig(t)
		cfg.Omi = []config.OmiSource{{Identifier: identifier, AccountEmail: "owner@example.com", APIKey: "omi_dev_synthetic", BaseURL: server.URL}}
		st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
		a := &storeAPIAdapter{store: st, config: cfg}
		_, stderr, err := runMeetingCLI(t, a, "add-omi", identifier)
		require.NoError(err, "%s", stderr)
		_, stderr, err = runMeetingCLI(t, a, "sync-omi", identifier, "--limit=1")
		require.NoError(err, "%s", stderr)
		sources, err := st.ListSources(omi.SourceType)
		require.NoError(err)
		require.Len(sources, 1)
		assert.Equal(identifier, sources[0].Identifier)
		var count int
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE source_id = ?`, sources[0].ID).Scan(&count))
		assert.Equal(1, count)
		require.NoError(st.Close())
	}
}

func TestDaemonManualOmiQueuesCacheRefreshAfterRealImport(t *testing.T) {
	unpacedOmiClients(t)

	for _, tc := range []struct {
		name      string
		auto      bool
		flag      string
		wantQueue bool
		wantMode  daemonanalytics.RefreshMode
	}{
		{name: "automatic", auto: true, wantQueue: true, wantMode: daemonanalytics.RefreshScheduled},
		{name: "forced", flag: "--build-cache", wantQueue: true, wantMode: daemonanalytics.RefreshAuto},
		{name: "skipped", auto: true, flag: "--no-build-cache"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			cfg := lifecycleTestConfig(t.TempDir())
			cfg.Analytics.AutoBuildCache = tc.auto
			st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
			_, err := st.GetOrCreateSource(omi.SourceType, "work")
			require.NoError(err)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("offset") != "0" {
					_, _ = w.Write([]byte("[]"))
					return
				}
				_, _ = w.Write([]byte(`[{"id":"manual-meeting","structured":{"title":"Synthetic meeting","overview":"Synthetic summary","action_items":[]},"transcript_segments":[]}]`))
			}))
			t.Cleanup(server.Close)
			cfg.Omi = []config.OmiSource{{Identifier: "work", AccountEmail: "owner@example.com", APIKey: "omi_dev_synthetic", BaseURL: server.URL}}
			testCtx := withStoreResolverConfig(t, cfg)
			queued := make(chan daemonanalytics.RefreshMode, 1)
			jobs := daemonanalytics.NewJobs(testCtx, nil, nil, func(_ context.Context, mode daemonanalytics.RefreshMode) error {
				queued <- mode
				return nil
			})
			// Cleanup runs after t.Context() is canceled.
			t.Cleanup(func() {
				waitCtx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), serveLifecycleTestTimeout)
				defer cancel()
				require.True(jobs.WaitContext(waitCtx))
			})
			adapter := &storeAPIAdapter{store: st, config: cfg, cacheJobs: jobs}
			args := []string{"sync-omi", "work"}
			if tc.flag != "" {
				args = append(args, tc.flag)
			}
			require.NoError(cfg.Save())
			err = adapter.RunCLICommand(testCtx, api.CLIRunRequest{Args: args}, nil)
			require.NoError(err)
			waitCtx, cancel := context.WithTimeout(t.Context(), serveLifecycleTestTimeout)
			defer cancel()
			require.True(jobs.WaitContext(waitCtx))
			var gotMode daemonanalytics.RefreshMode
			var gotQueue bool
			select {
			case gotMode = <-queued:
				gotQueue = true
			default:
			}
			assert.Equal(tc.wantQueue, gotQueue)
			if tc.wantQueue {
				assert.Equal(tc.wantMode, gotMode)
			}
			var count int
			require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
			assert.Equal(1, count)
		})
	}
}

// unpacedOmiClients lifts Omi's hourly pacing for fake servers.
func unpacedOmiClients(t *testing.T) {
	t.Helper()
	previous := omi.RequestInterval
	omi.RequestInterval = 0
	t.Cleanup(func() { omi.RequestInterval = previous })
}

// Scheduled runs, aliases, and manual commands sharing one key must
// share its pacing, or a frequent schedule spends a fresh token on every run.
// A provider cooldown saved by the first run is the observable shared state:
// every later caller must wait on it instead of sending its own request.
func TestOmiPacingSpansScheduledRunsAliasesAndManualCommands(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	unpacedOmiClients(t)

	originalScheduledRefresh := rebuildOmiCacheAfterScheduledSync
	rebuildOmiCacheAfterScheduledSync = func(context.Context, string) error { return nil }
	t.Cleanup(func() { rebuildOmiCacheAfterScheduledSync = originalScheduledRefresh })
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.Header().Set("Retry-After", "3600")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	t.Cleanup(server.Close)

	cfg := lifecycleTestConfig(t.TempDir())
	// A trailing slash still names the same backend and key.
	aliasURL, err := omi.NormalizeBaseURL(server.URL + "/")
	require.NoError(err)
	cfg.Omi = []config.OmiSource{
		{Identifier: "work", AccountEmail: "owner@example.com", APIKey: "omi_dev_synthetic", BaseURL: server.URL, Enabled: true, Schedule: "* * * * *"},
		{Identifier: "alias", AccountEmail: "owner@example.com", APIKey: "omi_dev_synthetic", BaseURL: aliasURL, Enabled: true, Schedule: "* * * * *"},
	}
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	state := testInvocationWithConfig(cfg)
	sched := scheduler.New(nil).WithLogger(testDiscardLogger())
	for _, source := range cfg.Omi {
		_, err := st.GetOrCreateSource(omi.SourceType, source.Identifier)
		require.NoError(err)
		require.NoError(registerScheduledOmiJob(sched, state, st, source))
	}
	for _, job := range []string{"omi:work", "omi:work", "omi:alias"} {
		require.NoError(sched.TriggerJob(job))
	}
	<-sched.Stop().Done()
	for _, status := range sched.JobStatus() {
		assert.Empty(status.LastError, status.Name)
	}
	output := runPausedOmi(t, &storeAPIAdapter{config: cfg, store: st}, "alias")
	assert.Contains(output, "Omi sync for alias paused")
	assert.Contains(output, "Omi provider cooldown until")
	assert.Equal(int64(1), requests.Load(), "only the first run reaches the provider")
}

func TestScheduledOmiYieldsWhileWaitingWithCheckpoint(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource(omi.SourceType, "work")
	require.NoError(err)
	cfg := lifecycleTestConfig(t.TempDir())
	state := testInvocationWithConfig(cfg)
	oldInterval := omi.RequestInterval
	omi.RequestInterval = time.Hour
	t.Cleanup(func() { omi.RequestInterval = oldInterval })
	oldRefresh := rebuildOmiCacheAfterScheduledSync
	rebuildOmiCacheAfterScheduledSync = func(context.Context, string) error { return nil }
	t.Cleanup(func() { rebuildOmiCacheAfterScheduledSync = oldRefresh })
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`[{"id":"synthetic-meeting","created_at":"2026-01-01T12:00:00Z","structured":{"overview":"Summary","action_items":[]},"transcript_segments":[]}]`))
	}))
	t.Cleanup(server.Close)
	gate := api.NewSerialOperationGate()
	sched := scheduler.New(nil).WithWorkTracker(daemonjobs.Label(gate, "omi")).WithYieldPollInterval(10 * time.Millisecond).WithLogger(testDiscardLogger())
	t.Cleanup(func() { <-sched.Stop().Done() })
	require.NoError(registerScheduledOmiJob(sched, state, st, config.OmiSource{Identifier: "work", AccountEmail: "owner@example.com", APIKey: "omi_dev_synthetic", BaseURL: server.URL, Schedule: "0 0 1 1 *"}))
	_, err = sched.StartJob("omi:work", false)
	require.NoError(err)
	require.Eventually(func() bool {
		checkpoint, err := st.GetLatestCheckpointedSyncByType(t.Context(), src.ID, omi.SourceType)
		return err == nil && checkpoint.MessagesAdded == 0
	}, 10*time.Second, 10*time.Millisecond)
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	release, ok := gate.BeginRequestWorkContext(ctx, "synthetic request")
	require.True(ok, "an archive request acquires coordination while Omi is waiting")
	defer release()
	checkpoint, err := st.GetLatestCheckpointedSyncByType(t.Context(), src.ID, omi.SourceType)
	require.NoError(err)
	var saved struct {
		Ahead []string `json:"ahead"`
	}
	require.NoError(json.Unmarshal([]byte(checkpoint.CursorBefore.String), &saved))
	assert.Equal([]string{"synthetic-meeting"}, saved.Ahead)
	assert.Equal(store.SyncStatusPaused, checkpoint.Status)
	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_id = ?`), src.ID).Scan(&count))
	assert.Equal(0, count)
}

func runPausedOmi(t *testing.T, a *storeAPIAdapter, args ...string) string {
	t.Helper()
	require.NoError(t, a.config.Save())
	var output strings.Builder
	var outcomes []string
	err := a.RunCLICommand(t.Context(), api.CLIRunRequest{Args: append([]string{"sync-omi"}, args...)}, func(event api.CLIRunEvent) error {
		if event.Type == "outcome" {
			outcomes = append(outcomes, event.Data)
		} else {
			output.WriteString(event.Data)
		}
		return nil
	})
	require.NoError(t, err, "%s", output.String())
	assert.Equal(t, []string{"paused"}, outcomes)
	return output.String()
}

func TestManualOmiContinuesAfterSourceCooldown(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	unpacedOmiClients(t)

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") == "Bearer omi_dev_deferred" {
			w.Header().Set("Retry-After", "7200")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		_, _ = w.Write([]byte(`[{"id":"synthetic-meeting","created_at":"2026-01-01T12:00:00Z","structured":{"overview":"Summary","action_items":[]},"transcript_segments":[]}]`))
	}))
	t.Cleanup(server.Close)
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Omi = []config.OmiSource{
		{Identifier: "deferred", AccountEmail: "owner@example.com", APIKey: "omi_dev_deferred", BaseURL: server.URL},
		{Identifier: "ready", AccountEmail: "owner@example.com", APIKey: "omi_dev_ready", BaseURL: server.URL},
	}
	st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
	for _, source := range cfg.Omi {
		_, err := st.GetOrCreateSource(omi.SourceType, source.Identifier)
		require.NoError(err)
	}
	output := runPausedOmi(t, &storeAPIAdapter{config: cfg, store: st}, "--limit=1")
	assert.Contains(output, "Omi sync for deferred paused")
	assert.Contains(output, "Syncing Omi for ready")
	source, err := st.GetSourceByTypeAndIdentifier(t.Context(), omi.SourceType, "ready")
	require.NoError(err)
	ids, err := st.MessageExistsBatch(source.ID, []string{"synthetic-meeting"})
	require.NoError(err)
	assert.Len(ids, 1)
}

func TestAddOmiProbeHonorsProviderCooldown(t *testing.T) {
	unpacedOmiClients(t)

	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.Header().Set("Retry-After", "7200")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	cfg := lifecycleTestConfig(t.TempDir())
	cfg.Omi = []config.OmiSource{{Identifier: "work", AccountEmail: "owner@example.com", APIKey: "omi_dev_synthetic", BaseURL: server.URL}}
	_, stderr, err := runMeetingCLI(t, &storeAPIAdapter{config: cfg, store: testutil.NewTestStore(t)}, "add-omi")
	require.EqualError(t, err, cliSubprocessExitSentinel)
	assert.Contains(t, stderr, "provider cooldown until")
	assert.Equal(t, 1, requests)
}

func TestManualOmiKeepsFinalizationErrors(t *testing.T) {
	unpacedOmiClients(t)

	for _, cause := range []string{"deadline", "cooldown", "interrupt", "HTTP timeout"} {
		t.Run(cause, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			ctx, cancel := context.WithCancelCause(t.Context())
			defer cancel(nil)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if cause == "cooldown" {
					w.Header().Set("Retry-After", "7200")
					w.WriteHeader(http.StatusTooManyRequests)
					return
				}
				if cause == "deadline" || cause == "HTTP timeout" {
					cancel(context.DeadlineExceeded)
				} else {
					cancel(context.Canceled)
				}
				<-r.Context().Done()
			}))
			defer server.Close()
			baseURL := server.URL
			if cause == "HTTP timeout" {
				baseURL = "https://omi.example.com"
				previous := http.DefaultTransport
				t.Cleanup(func() { http.DefaultTransport = previous })
				http.DefaultTransport = testTransport(func(req *http.Request) (*http.Response, error) {
					if err := req.Context().Err(); !assert.NoError(err) {
						return nil, err
					}
					return nil, &url.Error{Op: "Get", URL: req.URL.String(), Err: context.DeadlineExceeded}
				})
			}
			cfg := lifecycleTestConfig(t.TempDir())
			cfg.Omi = []config.OmiSource{{Identifier: "work", AccountEmail: "owner@example.com", APIKey: "omi_dev_synthetic", BaseURL: baseURL}}
			st := testutil.NewSQLiteTestStoreAt(t, cfg.DatabaseDSN())
			_, err := st.GetOrCreateSource(omi.SourceType, "work")
			require.NoError(err)
			if cause != "HTTP timeout" {
				_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER synthetic_finalize BEFORE UPDATE OF status ON sync_runs WHEN NEW.status IN ('failed', 'paused') BEGIN SELECT RAISE(ABORT, 'synthetic finalization failure'); END`)
				require.NoError(err)
			}
			output := &bytes.Buffer{}
			adapter := &storeAPIAdapter{config: cfg, store: st}
			command := adapter.meetingCommand("sync-omi", nil)
			command.SetContext(testInvocationContext(ctx, cfg, invocationOptions{}))
			command.SetOut(output)
			err = command.RunE(command, nil)
			if cause != "HTTP timeout" {
				require.ErrorContains(err, "synthetic finalization failure")
			}
			if cause == "deadline" || cause == "HTTP timeout" {
				require.ErrorIs(err, context.DeadlineExceeded)
			}
			if cause == "interrupt" {
				require.ErrorIs(err, context.Canceled)
			}
			if cause == "cooldown" {
				var cooldown *omi.CooldownError
				require.ErrorAs(err, &cooldown)
			}
			assert.NotContains(output.String(), "paused")
			assert.NotContains(output.String(), "saved scan")
			assert.NotContains(output.String(), "resume")
		})
	}
}

func TestScheduledOmiCooldownDefersWithoutFailure(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	unpacedOmiClients(t)
	previous := rebuildOmiCacheAfterScheduledSync
	rebuildOmiCacheAfterScheduledSync = func(context.Context, string) error { return nil }
	t.Cleanup(func() { rebuildOmiCacheAfterScheduledSync = previous })
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource(omi.SourceType, "work")
	require.NoError(err)
	requests := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		if requests == 1 {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		w.Header().Set("Retry-After", "7200")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer server.Close()
	cfg := lifecycleTestConfig(t.TempDir())
	state := testInvocationWithConfig(cfg)
	events := 0
	state.syncFailures = &telemetry.SyncFailures{Capture: func(string, map[string]any) error { events++; return nil }}
	sched := scheduler.New(nil).WithLogger(testDiscardLogger())
	defer func() { <-sched.Stop().Done() }()
	require.NoError(registerScheduledOmiJob(sched, state, st, config.OmiSource{Identifier: "work", AccountEmail: "owner@example.com", APIKey: "omi_dev_synthetic", BaseURL: server.URL, Enabled: true, Schedule: "0 0 1 1 *"}))
	require.Error(sched.TriggerJob("omi:work"))
	assert.Equal(1, events)
	require.NotEmpty(sched.JobStatus()[0].LastError)
	require.NoError(sched.TriggerJob("omi:work"))
	assert.Equal(2, requests)
	state.syncFailures.Record(t.Context(), omi.SourceType, "work", errors.New("still failing"))
	assert.Equal(1, events, "a paused import must preserve the existing outage")
	latest, err := st.GetLatestCheckpointedSyncByType(t.Context(), src.ID, omi.SourceType)
	require.NoError(err)
	assert.Equal(store.SyncStatusPaused, latest.Status)
	rebuildOmiCacheAfterScheduledSync = func(context.Context, string) error { return errors.New("synthetic cache finalization failure") }
	require.NoError(registerScheduledOmiJob(sched, state, st, config.OmiSource{Identifier: "work", AccountEmail: "owner@example.com", APIKey: "omi_dev_synthetic_cache_failure", BaseURL: server.URL, Enabled: true, Schedule: "0 0 1 1 *"}))
	require.ErrorContains(sched.TriggerJob("omi:work"), "synthetic cache finalization failure")
	assert.Contains(sched.JobStatus()[0].LastError, "synthetic cache finalization failure")
}
