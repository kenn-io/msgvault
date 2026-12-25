package syncstatus_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/syncstatus"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestLastSourceSyncsContext(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	old := time.Now().UTC().Truncate(time.Second).Add(-72 * time.Hour)
	recent := old.Add(71 * time.Hour)
	source := func(kind, name string) int64 {
		t.Helper()
		src, err := st.GetOrCreateSourceContext(ctx, kind, name)
		require.NoError(t, err)
		return src.ID
	}
	run := func(id int64, kind string, at time.Time, fingerprint string) {
		t.Helper()
		runID, err := st.StartSyncContext(ctx, id, kind)
		require.NoError(t, err)
		require.NoError(t, st.CompleteSyncContext(ctx, runID, ""))
		_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE sync_runs SET completed_at = ?, request_fingerprint = ? WHERE id = ?"), at, fingerprint, runID)
		require.NoError(t, err)
	}
	chat := source("beeper", "chat")
	run(chat, "beeper", old.Add(-time.Hour), "")
	run(chat, "beeper", old, "")
	run(chat, "beeper_media", recent, "")
	run(chat, store.SyncTypeWebhook, recent, "")
	mail := source("gmail", "mail@example.test")
	run(mail, "full", old, "")
	run(mail, "full", recent, "version"+syncstatus.RefreshLabelsMarker+"v1:0123abcd")
	run(mail, "import-mbox", recent, "")
	files := source("whatsapp", "files")
	run(files, "whatsapp_import", recent, "")
	run(files, "full", recent, "")
	run(files, "", recent, "")
	apple := source("whatsapp", "apple")
	run(apple, "whatsapp_apple_import", old, "")
	run(apple, "full", recent, "")
	got, err := st.LastSourceSyncsContext(ctx)
	require.NoError(t, err)
	for _, id := range []int64{chat, mail} {
		assert.True(t, got[id].HasRun)
		assert.True(t, old.Equal(got[id].LastSuccessAt), "source %d: %v", id, got[id])
	}
	assert.False(t, got[apple].HasRun)
	assert.True(t, old.Equal(got[apple].LastSuccessAt))
	assert.Contains(t, got, files)
	assert.Equal(t, store.SourceSync{}, got[files])
}
