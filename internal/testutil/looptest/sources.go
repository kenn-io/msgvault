package looptest

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/loops/freshness"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
)

func RecordSync(t *testing.T, st *store.Store, sourceID int64, kind string, at time.Time) {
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

// BehindSources seeds accounts with and without a sync schedule. It returns the
// config, the scheduler holding those schedules, and the accounts a loop list
// must name.
func BehindSources(t *testing.T, st *store.Store, owner *store.Source, now time.Time) (*config.Config, *scheduler.Scheduler, []freshness.LoopBehindSource) {
	t.Helper()
	ctx := t.Context()
	const cron = "0 6 * * *"
	cfg := config.NewDefaultConfig()
	cfg.Beeper.ExcludeAccounts = []string{"excluded"}
	cfg.Inline.Accounts = []config.InlineAccount{{Identifier: "api.inline.chat:user:42"}}
	cfg.SynctechSMS.Sources = []config.SynctechSMSSource{
		{Enabled: true, Schedule: cron, OwnerPhone: "+12025550101", IncludeSMS: true},
		{Enabled: true, Schedule: cron, OwnerPhone: "+12025550102", IncludeCalls: true},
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
			RecordSync(t, st, src.ID, tc.run, tc.last)
		}
		switch tc.identifier {
		case "old@example.test":
			require.NoError(t, st.UpdateSourceSyncCursor(src.ID, "42"))
			RecordSync(t, st, src.ID, "incremental", never)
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
