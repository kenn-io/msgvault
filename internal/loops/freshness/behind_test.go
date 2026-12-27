package freshness_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/loops/freshness"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestListLoopsBehindSources(t *testing.T) {
	f := storetest.New(t)
	now := time.Now().UTC().Truncate(time.Second)
	storetest.PersistOpenLoops(f, now)

	newRouter := func(cfg *config.Config, st api.MessageStore, sched api.SyncScheduler) http.Handler {
		t.Helper()
		cfg.HomeDir = t.TempDir()
		cfg.Data.DataDir = cfg.HomeDir
		server := api.NewServerWithOptions(api.ServerOptions{
			Config: cfg, Store: st, Scheduler: sched, Logger: slog.New(slog.DiscardHandler),
		})
		t.Cleanup(func() {
			ctx, cancel := context.WithTimeout(context.WithoutCancel(t.Context()), 10*time.Second)
			defer cancel()
			require.NoError(t, server.Shutdown(ctx))
		})
		return server.Router()
	}
	list := func(router http.Handler, query string) api.LoopListResponse {
		t.Helper()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/loops"+query, nil)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		assert.Equal(t, "no-store", w.Header().Get("Cache-Control"))
		var out api.LoopListResponse
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &out))
		return out
	}

	recordSync(t, f.Store, f.Source.ID, "full", now.Add(-time.Hour))
	cfg, sched, want := seedBehindSources(t, f.Store, f.Source, now)
	none := list(newRouter(config.NewDefaultConfig(), f.Store, scheduler.New(nil)), "")
	assert.Equal(t, []freshness.LoopBehindSource{}, none.BehindSources, "nothing is scheduled")
	assert.False(t, none.BehindSourcesUnknown)
	router := newRouter(cfg, f.Store, sched)
	out := list(router, "")
	assert.Len(t, out.Items, 2)
	assert.ElementsMatch(t, want, out.BehindSources)
	assert.False(t, out.BehindSourcesUnknown)
	empty := list(router, "?person_id=999999")
	assert.Empty(t, empty.Items)
	assert.ElementsMatch(t, want, empty.BehindSources)

	unread := list(newRouter(cfg, unreadableSyncTimes{f.Store}, sched), "")
	assert.Len(t, unread.Items, 2, "a failed sync-time lookup must not hide open loops")
	assert.Equal(t, []freshness.LoopBehindSource{}, unread.BehindSources)
	assert.True(t, unread.BehindSourcesUnknown)
}

type unreadableSyncTimes struct{ *store.Store }

func (unreadableSyncTimes) LastSourceSyncsContext(context.Context) (map[int64]time.Time, error) {
	return nil, errors.New("sync times unavailable")
}

func recordSync(t *testing.T, st *store.Store, sourceID int64, kind string, at time.Time) {
	t.Helper()
	ctx := t.Context()
	id, err := st.StartSyncContext(ctx, sourceID, kind)
	require.NoError(t, err)
	if at.IsZero() {
		require.NoError(t, st.FailSyncContext(ctx, id, "offline"))
		return
	}
	require.NoError(t, st.CompleteSyncContext(ctx, id, ""))
	_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE sync_runs SET completed_at = ? WHERE id = ?"), at, id)
	require.NoError(t, err)
}

// seedBehindSources seeds accounts with and without a sync schedule. It returns the
// config, the scheduler holding those schedules, and the accounts a loop list
// must name.
func seedBehindSources(t *testing.T, st *store.Store, owner *store.Source, now time.Time) (*config.Config, *scheduler.Scheduler, []freshness.LoopBehindSource) {
	t.Helper()
	ctx := t.Context()
	const cron = "0 6 * * *"
	cfg := config.NewDefaultConfig()
	cfg.Beeper.ExcludeAccounts = []string{"excluded"}
	cfg.Inline.Accounts = []config.InlineAccount{
		{Identifier: "api.inline.chat:user:42"}, {Identifier: "api.inline.chat:user:44"}, {Identifier: "api.inline.chat:user:45"},
	}
	cfg.SynctechSMS.Sources = []config.SynctechSMSSource{
		{Enabled: true, Schedule: cron, OwnerPhone: "+12025550101", IncludeSMS: true},
		{Enabled: true, Schedule: cron, OwnerPhone: "+12025550102", IncludeCalls: true},
		{Enabled: true, Schedule: cron, OwnerPhone: "+12025550106", IncludeCalls: true},
	}
	sched := scheduler.New(nil)
	schedule := func(kind, identifier string) {
		t.Helper()
		job, ok := api.SchedulerJobNameForSource(kind, identifier)
		if !ok {
			require.NoError(t, sched.AddAccount(identifier, cron))
		} else if !sched.IsJobScheduled(job) {
			require.NoError(t, sched.AddJob(scheduler.Job{Name: job, Schedule: cron, Run: func(context.Context) error { return nil }}))
		}
	}
	schedule(owner.SourceType, owner.Identifier)

	const web = "Check msgvault's Sources page."
	old, late := now.Add(-72*time.Hour), now.Add(-25*time.Hour)
	var never time.Time
	var want []freshness.LoopBehindSource
	// These schedules have no source, as when the first import cannot start.
	for _, missing := range []struct{ kind, identifier, shown, hint string }{
		{"gmail", "new@example.test", "new@example.test", "Its scheduled sync hasn't saved anything yet."},
		{"telegram_sync", "", "telegram-sync", "Its scheduled sync hasn't saved anything yet."},
		{"synctech_sms", "+12025550106", "", ""}, // Syncs only calls.
		{"granola", "notes", "", ""},
	} {
		schedule(missing.kind, missing.identifier)
		if missing.shown != "" {
			want = append(want, freshness.LoopBehindSource{SourceType: missing.kind, Identifier: missing.shown, Hint: missing.hint})
		}
	}
	for _, failed := range []struct{ kind, identifier string }{
		{"whatsapp", "+12025550105"},
		{"inline", "api.inline.chat:user:45"}, // Other accounts of this job have sources.
	} {
		job, ok := api.SchedulerJobNameForSource(failed.kind, failed.identifier)
		require.True(t, ok)
		require.NoError(t, sched.AddJob(scheduler.Job{Name: job, Schedule: cron, Run: func(context.Context) error { return errors.New("permission denied") }}))
		require.Error(t, sched.TriggerJob(job))
		want = append(want, freshness.LoopBehindSource{SourceType: failed.kind, Identifier: failed.identifier, Hint: "Its scheduled sync failed: permission denied"})
	}
	for _, tc := range []struct {
		kind, identifier string
		scheduled        bool
		run              string
		last             time.Time
		hint             string // Empty when the account must not be named.
	}{
		{"gmail", "old@example.test", true, "full", old, "sync"},
		{"gmail", "nocursor@example.test", true, "full", old, "sync-full"},
		{"gmail", "daily@example.test", true, "full", late, ""},
		{"gmail", "unscheduled@example.test", false, "full", old, ""},
		{"gmail", "merged@example.test", true, "", never, ""},
		{"imap", "failed@example.test", true, "full", never, "sync-full"},
		{"slack", "work", true, "", never, web},
		{"beeper", "chat", true, "beeper", old, web},
		{"beeper", "excluded", true, "beeper", old, ""},
		{"beeper", "history", true, "beeper", old, ""},
		{"inline", "api.inline.chat:user:42", true, "", never, web},
		{"inline", "api.inline.chat:user:43", true, "", never, ""}, // Removed from the config.
		{"inline", "api.inline.chat:user:44", true, "inline", late, ""},
		{"apple_messages", "local", false, "imessage_import", old, ""},
		{"whatsapp", "+12025550103", true, "whatsapp_apple_import", old, web},
		{"whatsapp", "+12025550104", false, "whatsapp_import", old, ""},
		{"synctech_sms", "+12025550101", true, "", never, web},
		{"synctech_sms", "+12025550102", true, "", never, ""},
		{"gcal", "me@example.test/primary", true, "", never, ""},
		{"discord", "guild", true, "", never, ""},
	} {
		src, err := st.GetOrCreateSourceContext(ctx, tc.kind, tc.identifier)
		require.NoError(t, err)
		if tc.scheduled {
			schedule(tc.kind, tc.identifier)
		}
		if tc.run != "" {
			recordSync(t, st, src.ID, tc.run, tc.last)
		}
		switch tc.identifier {
		case "old@example.test":
			require.NoError(t, st.UpdateSourceSyncCursor(src.ID, "42"))
			recordSync(t, st, src.ID, "incremental", never)
		case "history":
			history := true
			_, err = st.UpdateSourceSettingsContext(ctx, src.ID, store.SourceSettingsUpdate{HistoryOnly: &history})
			require.NoError(t, err)
		case "merged@example.test":
			_, err = st.MergeSourcesContext(ctx, store.MergeSourcesRequest{FromSourceID: src.ID, IntoSourceID: owner.ID})
			require.NoError(t, err)
		}
		if tc.hint == "" {
			continue
		}
		item := freshness.LoopBehindSource{SourceID: src.ID, SourceType: tc.kind, Identifier: tc.identifier, Hint: tc.hint}
		if tc.hint != web {
			item.Hint = fmt.Sprintf("Run 'msgvault %s --source-id %d'.", tc.hint, src.ID)
		}
		if !tc.last.IsZero() {
			item.LastSyncedAt = &tc.last
		}
		want = append(want, item)
	}
	return cfg, sched, want
}
