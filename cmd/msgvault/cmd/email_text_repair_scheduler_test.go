package cmd

import (
	"context"
	"database/sql"
	"math"
	"net/http"
	"net/http/httptest"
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
	"go.kenn.io/msgvault/internal/scheduler/daemonjobs"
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
		sched, media := daemonjobs.New(nil, testDiscardLogger(), idle, nil, nil)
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
		id := f.CreateMessage("archived")
		require.NoError(f.Store.UpsertMessageRaw(id, []byte("Subject: archived\r\n\r\nrepaired")))
		cfg := testConfigValue()
		cfg.Analytics.AutoBuildCache = false
		gate := api.NewSerialOperationGate()
		started := false
		sched, media := daemonjobs.New(func(context.Context, string) error {
			started = true
			return nil
		}, testDiscardLogger(), nil, gate, nil)
		t.Cleanup(func() { <-sched.Stop().Done(); <-media.Stop().Done() })
		require.NoError(sched.AddAccount(f.Source.Identifier, "0 0 1 1 *"))
		require.NoError(registerEmailTextRepairJob(sched, f.Store, testInvocationWithConfig(cfg)))
		// Model a backlog that uses the entire first turn and its follow-up.
		sched.WithRunWrapper(func(run func(context.Context) error) func(context.Context) error {
			return func(ctx context.Context) error {
				err := run(ctx)
				if err == nil && (jobctx.HasProgress(ctx) || jobctx.Continuation(ctx)) {
					<-ctx.Done()
					return ctx.Err()
				}
				return err
			}
		})
		srv := api.NewServerWithOptions(api.ServerOptions{Config: cfg, Scheduler: sched, Logger: testDiscardLogger(), OperationGate: gate})
		t.Cleanup(func() { require.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })
		startSyncScheduler(sched, testDiscardLogger())
		synctest.Wait()
		label, _, held := gate.Holder()
		require.True(held)
		require.Equal(daemonjobs.EmailTextRepairJobName, label)
		resp := httptest.NewRecorder()
		req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/sync/"+f.Source.Identifier+"?source_type=gmail", nil)
		go srv.Router().ServeHTTP(resp, req)
		synctest.Wait()
		require.True(gate.HasRequestWaiters())
		time.Sleep(3 * time.Second)
		synctest.Wait()
		assert.True(t, started, "Sync now should start within a few seconds even with a repair follow-up")
		assert.Equal(t, http.StatusAccepted, resp.Code)
	})
}
