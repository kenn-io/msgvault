package cmd

import (
	"context"
	"database/sql"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api/idletrack"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/rederive"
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
		timeout := 100 * time.Millisecond
		fired := make(chan struct{})
		idle := idletrack.New(timeout, func() { close(fired) })
		sched, media := newServeSchedulers(nil, testDiscardLogger(), idle, nil, nil)
		t.Cleanup(func() { <-sched.Stop().Done(); <-media.Stop().Done() })
		require.NoError(registerEmailTextRepairJob(sched, f.Store, testInvocationWithConfig(cfg)))
		require.NoError(sched.TriggerJob(emailTextRepairJobName))
		body, err := f.Store.GetMessageBodyText(t.Context(), first)
		require.NoError(err)
		require.Equal("old", body, "skip sources with no repair history")

		ctx, cancel := context.WithCancel(jobctx.WithProgress(t.Context()))
		defer cancel()
		_, err = rederive.Run(ctx, f.Store, f.Source.SourceType, f.Source.Identifier, f.Source.ID, func(string) { cancel() })
		require.ErrorIs(err, context.Canceled)
		require.True(jobctx.HasProgress(ctx))
		require.NoError(f.Store.UpsertMessageBody(first, sql.NullString{String: "after checkpoint", Valid: true}, sql.NullString{}))

		go idle.Run(t.Context())
		synctest.Wait()
		time.Sleep(timeout / 4)
		require.NoError(sched.TriggerJob(emailTextRepairJobName))
		body, err = f.Store.GetMessageBodyText(t.Context(), first)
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
