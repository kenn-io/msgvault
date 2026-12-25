package looptest

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/loops/freshness"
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

// BehindSources seeds the live and imported accounts used by the loop route test.
func BehindSources(t *testing.T, st *store.Store, ownerID int64, old, recent time.Time) (*config.Config, []freshness.LoopBehindSource) {
	t.Helper()
	ctx := t.Context()
	cfg := config.NewDefaultConfig()
	cfg.WhatsAppApple = []config.WhatsAppAppleSource{
		{Enabled: true, Phone: "+12025550103", Schedule: "0 * * * *"},
		{Enabled: true, Phone: "+12025550104"},
	}
	cfg.SynctechSMS.Sources = []config.SynctechSMSSource{
		{Enabled: true, OwnerPhone: "+12025550101", IncludeSMS: true},
		{Enabled: true, OwnerPhone: "+12025550105", IncludeSMS: true},
		{Enabled: true, OwnerPhone: "+12025550102", IncludeCalls: true},
	}
	const web = "Check msgvault's Sources page."
	var want []freshness.LoopBehindSource
	for _, tc := range []struct {
		kind, identifier, run string
		last                  time.Time
		hint                  string
	}{
		{"gmail", "old@example.test", "full", old, "sync"},
		{"gmail", "nocursor@example.test", "full", old, "sync-full"},
		{"imap", "failed@example.test", "full", time.Time{}, "sync-full"},
		{"slack", "work", "", time.Time{}, web},
		{"beeper", "chat", "beeper", old, web},
		{"whatsapp", "apple", "whatsapp_apple_import", old, ""},
		{"whatsapp", "bridge", "whatsapp_matrix_bridge", time.Time{}, web},
		{"synctech_sms", "+12025550101", "", time.Time{}, web},
		{"synctech_sms", "+12025550105", "import-synctech-sms", recent, web},
		{"synctech_sms", "+12025550102", "", time.Time{}, ""},
		{"whatsapp", "android", "whatsapp_import", old, ""},
		{"whatsapp", "+12025550103", "whatsapp_apple_import", old, web},
		{"whatsapp", "+12025550104", "whatsapp_import", recent, web},
		{"gmail", "import@example.test", "import-emlx", old, ""},
		{"beeper", "history", "", time.Time{}, ""},
		{"gmail", "merged@example.test", "", time.Time{}, ""},
		{"gcal", "me@example.test/primary", "", time.Time{}, ""},
		{"granola", "meeting", "", time.Time{}, ""},
		{"discord", "guild", "", time.Time{}, ""},
	} {
		src, err := st.GetOrCreateSourceContext(ctx, tc.kind, tc.identifier)
		require.NoError(t, err)
		if tc.run != "" {
			RecordSync(t, st, src.ID, tc.run, tc.last)
		}
		switch tc.identifier {
		case "old@example.test":
			require.NoError(t, st.UpdateSourceSyncCursor(src.ID, "42"))
			RecordSync(t, st, src.ID, "incremental", time.Time{})
		case "history":
			history := true
			_, err = st.UpdateSourceSettingsContext(ctx, src.ID, store.SourceSettingsUpdate{HistoryOnly: &history})
			require.NoError(t, err)
		case "merged@example.test":
			_, err = st.MergeSourcesContext(ctx, store.MergeSourcesRequest{FromSourceID: src.ID, IntoSourceID: ownerID})
			require.NoError(t, err)
		}
		if tc.hint == "" {
			continue
		}
		item := freshness.LoopBehindSource{SourceID: src.ID, SourceType: tc.kind, Identifier: tc.identifier, Hint: tc.hint}
		if tc.hint != web {
			item.Hint = fmt.Sprintf("Run 'msgvault %s --source-id %d'.", tc.hint, src.ID)
		}
		if !tc.last.IsZero() && tc.run != "whatsapp_import" && tc.run != "import-synctech-sms" {
			item.LastSyncedAt = &tc.last
		}
		want = append(want, item)
	}
	return cfg, want
}
