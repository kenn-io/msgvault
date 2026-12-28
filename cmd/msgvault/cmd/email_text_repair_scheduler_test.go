package cmd

import (
	"context"
	"database/sql"
	"math"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/api/idletrack"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestEmailTextRepairSchedulerRepairsMergedMailBeforeIdleShutdown(t *testing.T) {
	st := testutil.NewTestStore(t)
	path := filepath.Join(t.TempDir(), "archive.mbox")
	mail := "From sender@example.net Mon Jan 1 00:00:00 2024\nMessage-ID: <one@example.net>\nSubject: archived\n\nrepaired\n"
	require.NoError(t, os.WriteFile(path, []byte(mail), 0o600))
	summary, err := importer.ImportMbox(t.Context(), st, path, importer.MboxImportOptions{SourceType: sourceTypeDiscord, Identifier: "old@example.net"})
	require.NoError(t, err)
	item, err := st.ScanArchivedEmailContext(t.Context(), summary.SourceID, 0, math.MaxInt64)
	require.NoError(t, err)
	require.NotNil(t, item)
	require.NoError(t, st.UpsertMessageBody(item.MessageID, sql.NullString{String: "old", Valid: true}, sql.NullString{}))
	dest, err := st.GetOrCreateSource(sourceTypeDiscord, "live@example.net")
	require.NoError(t, err)
	rederive.Heal(t.Context(), testDiscardLogger(), st, dest)
	_, err = st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: summary.SourceID, IntoSourceID: dest.ID})
	require.NoError(t, err)

	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		cfg := testConfigValue()
		cfg.Analytics.AutoBuildCache = false
		timeout := 2 * time.Minute
		fired := make(chan struct{})
		idle := idletrack.New(timeout, func() { close(fired) })
		sched, media := newServeSchedulers(nil, testDiscardLogger(), idle, nil, nil)
		t.Cleanup(func() { <-sched.Stop().Done(); <-media.Stop().Done() })
		require.NoError(registerEmailTextRepairJob(sched, st, testInvocationWithConfig(cfg)))
		go idle.Run(t.Context())
		synctest.Wait()
		time.Sleep(timeout / 4)
		startSyncScheduler(sched, testDiscardLogger())
		synctest.Wait()
		body, err := st.GetMessageBodyText(t.Context(), item.MessageID)
		require.NoError(err)
		assert.Equal(t, "repaired", strings.TrimSpace(body))
		time.Sleep(timeout - timeout/4)
		synctest.Wait()
		select {
		case <-fired:
		default:
			require.FailNow("email repair extended the idle timeout")
		}
	})
}

func TestEmailTextRepairSchedulerYieldsToSync(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		f := storetest.New(t)
		// Keep the repair waiting on the database while it holds the operation gate.
		f.Store.DB().SetMaxOpenConns(1)
		conn, err := f.Store.DB().Conn(t.Context())
		require.NoError(err)
		defer func() { require.NoError(conn.Close()) }()

		gate := api.NewSerialOperationGate()
		started := false
		sched, media := newServeSchedulers(func(context.Context, string) error {
			started = true
			return nil
		}, testDiscardLogger(), nil, gate, nil)
		t.Cleanup(func() { <-sched.Stop().Done(); <-media.Stop().Done() })
		require.NoError(sched.AddAccount(f.Source.Identifier, "0 0 1 1 *"))
		require.NoError(registerEmailTextRepairJob(sched, f.Store, testInvocationWithConfig(testConfigValue())))
		startSyncScheduler(sched, testDiscardLogger())
		synctest.Wait()
		label, _, held := gate.Holder()
		require.True(held)
		require.Equal(emailTextRepairJobName, label)
		require.NoError(sched.TriggerSync(f.Source.Identifier, true))
		synctest.Wait()
		require.False(started)
		time.Sleep(6 * time.Second)
		synctest.Wait()
		assert.True(t, started, "sync should start within a few seconds of the request")
	})
}
