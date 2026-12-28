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
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestEmailTextRepairSchedulerResumesWithoutExtendingIdleTimeout(t *testing.T) {
	f := storetest.New(t)
	first, last := f.CreateMessage("first"), f.CreateMessage("last")
	for _, id := range []int64{first, last} {
		require.NoError(t, f.Store.UpsertMessageRaw(id, []byte("Subject: archived\r\n\r\nrepaired")))
		require.NoError(t, f.Store.UpsertMessageBody(id, sql.NullString{String: "old", Valid: true}, sql.NullString{}))
	}
	synctest.Test(t, func(t *testing.T) {
		require := require.New(t)
		cfg := testConfigValue()
		cfg.Analytics.AutoBuildCache = false
		timeout := 2 * time.Minute
		fired := make(chan struct{})
		idle := idletrack.New(timeout, func() { close(fired) })
		sched, media := newServeSchedulers(nil, testDiscardLogger(), idle, nil, nil)
		t.Cleanup(func() { <-sched.Stop().Done(); <-media.Stop().Done() })
		require.NoError(registerEmailTextRepairJob(sched, f.Store, testInvocationWithConfig(cfg)))
		ctx, cancel := context.WithCancel(jobctx.WithProgress(t.Context()))
		defer cancel()
		_, err := rederive.Run(ctx, f.Store, f.Source.SourceType, f.Source.Identifier, f.Source.ID, func(string) { cancel() })
		require.ErrorIs(err, context.Canceled)
		require.True(jobctx.HasProgress(ctx))
		require.NoError(f.Store.UpsertMessageBody(first, sql.NullString{String: "after checkpoint", Valid: true}, sql.NullString{}))

		go idle.Run(t.Context())
		synctest.Wait()
		time.Sleep(timeout / 4)
		startSyncScheduler(sched, testDiscardLogger())
		synctest.Wait()
		body, err := f.Store.GetMessageBodyText(t.Context(), first)
		require.NoError(err)
		assert.Equal(t, "after checkpoint", body)
		body, err = f.Store.GetMessageBodyText(t.Context(), last)
		require.NoError(err)
		assert.Equal(t, "repaired", body)
		time.Sleep(timeout - timeout/4)
		synctest.Wait()
		select {
		case <-fired:
		default:
			require.FailNow("email repair extended the idle timeout")
		}
	})
}

func TestEmailTextRepairSchedulerRebuildsMergedMail(t *testing.T) {
	for _, label := range []string{"mbox", sourceTypeDiscord} {
		t.Run(label, func(t *testing.T) {
			require := require.New(t)
			f := storetest.New(t)
			path := filepath.Join(t.TempDir(), "archive.mbox")
			mail := "From sender@example.net Mon Jan 1 00:00:00 2024\nMessage-ID: <one@example.net>\nSubject: archived\n\nrepaired\n"
			require.NoError(os.WriteFile(path, []byte(mail), 0o600))
			summary, err := importer.ImportMbox(t.Context(), f.Store, path, importer.MboxImportOptions{SourceType: label, Identifier: "old@example.net"})
			require.NoError(err)
			item, err := f.Store.ScanArchivedEmailContext(t.Context(), summary.SourceID, 0, math.MaxInt64)
			require.NoError(err)
			require.NotNil(item)
			require.NoError(f.Store.UpsertMessageBody(item.MessageID, sql.NullString{String: "old", Valid: true}, sql.NullString{}))
			dest, err := f.Store.GetOrCreateSource(label, "live@example.net")
			require.NoError(err)
			rederive.Heal(t.Context(), testDiscardLogger(), f.Store, dest)
			_, err = f.Store.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: summary.SourceID, IntoSourceID: dest.ID})
			require.NoError(err)

			cfg := testConfigValue()
			cfg.Analytics.AutoBuildCache = false
			sched, media := newServeSchedulers(nil, testDiscardLogger(), nil, nil, nil)
			t.Cleanup(func() { <-sched.Stop().Done(); <-media.Stop().Done() })
			require.NoError(registerEmailTextRepairJob(sched, f.Store, testInvocationWithConfig(cfg)))
			require.NoError(sched.TriggerJob(emailTextRepairJobName))
			body, err := f.Store.GetMessageBodyText(t.Context(), item.MessageID)
			require.NoError(err)
			assert.Equal(t, "repaired", strings.TrimSpace(body))
		})
	}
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
