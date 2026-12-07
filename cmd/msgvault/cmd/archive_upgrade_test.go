package cmd

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
)

func TestArchiveUpgradeRetriesAfterFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		gate := api.NewSerialOperationGate()
		release, ok := gate.BeginLabeledWorkContext(ctx, "archive upgrade")
		require.True(t, ok)
		var pending, failed atomic.Bool
		pending.Store(true)
		ready := make(chan struct{})
		var attempts atomic.Int32
		retryStarted := make(chan struct{})
		finish := func(context.Context) error {
			if attempts.Add(1) == 1 {
				return errors.New("injected failure")
			}
			close(retryStarted)
			return nil
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			runArchiveUpgrade(ctx, finish, nil, gate, release, nil, &pending, &failed, ready, slog.New(slog.DiscardHandler))
		}()
		synctest.Wait()
		assert.True(t, pending.Load())
		assert.True(t, failed.Load())
		select {
		case <-done:
			require.FailNow(t, "upgrade stopped instead of retrying")
		default:
		}
		time.Sleep(time.Minute - time.Second)
		synctest.Wait()
		assert.Equal(t, int32(1), attempts.Load(), "retry must wait one minute")
		writer, ok := gate.BeginRequestWorkContext(ctx, "writer")
		require.True(t, ok)
		time.Sleep(time.Second)
		synctest.Wait()
		assert.Equal(t, int32(1), attempts.Load(), "retry must wait for the writer")
		select {
		case <-ready:
			assert.Fail(t, "upgrade became ready before retry")
		default:
		}
		writer()
		<-retryStarted
		<-done
		assert.Equal(t, int32(2), attempts.Load())
		assert.False(t, pending.Load())
		assert.False(t, failed.Load())
		writer, ok = gate.BeginRequestWorkContext(ctx, "writer")
		require.True(t, ok, "successful retry did not release the gate")
		writer()
		select {
		case <-ready:
		default:
			assert.Fail(t, "successful retry did not report ready")
		}
	})
}

func TestArchiveUpgradeKeepsGateHeldUntilSchemaWriteReady(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		gate := api.NewSerialOperationGate()
		release, ok := gate.BeginLabeledWorkContext(ctx, "archive upgrade")
		require.True(t, ok)
		var pending, failed, writeReady atomic.Bool
		pending.Store(true)
		ready := make(chan struct{})
		var attempts atomic.Int32
		finish := func(context.Context) error {
			switch attempts.Add(1) {
			case 1:
				// Fail before required uniqueness constraints are installed.
				return errors.New("early uniqueness failure")
			case 2:
				// Uniqueness constraints finish, then a later backfill fails.
				writeReady.Store(true)
				return errors.New("late backfill failure")
			default:
				return nil
			}
		}
		done := make(chan struct{})
		go func() {
			defer close(done)
			runArchiveUpgrade(ctx, finish, writeReady.Load, gate, release, nil, &pending, &failed, ready, slog.New(slog.DiscardHandler))
		}()
		synctest.Wait()
		assert.Equal(t, int32(1), attempts.Load())
		assert.True(t, failed.Load())

		// While writeReady is false, writers must stay blocked across the retry window.
		shortCtx, shortCancel := context.WithTimeout(ctx, 10*time.Millisecond)
		_, gotWriter := gate.BeginRequestWorkContext(shortCtx, "writer")
		shortCancel()
		assert.False(t, gotWriter, "gate must stay held across failed retry while required uniqueness constraints are missing")

		// Advance past the first retry; attempt 2 marks writeReady=true then fails.
		time.Sleep(time.Minute)
		synctest.Wait()
		assert.Equal(t, int32(2), attempts.Load())
		assert.True(t, writeReady.Load())
		assert.True(t, failed.Load())

		// Once writeReady is true, writers can run during the retry window.
		writer, gotWriter := gate.BeginRequestWorkContext(ctx, "writer")
		require.True(t, gotWriter, "gate should release between retries once required uniqueness constraints are installed")
		writer()

		// Advance past the second retry; attempt 3 succeeds and clears pending.
		time.Sleep(time.Minute)
		<-done
		assert.Equal(t, int32(3), attempts.Load())
		assert.False(t, pending.Load())
		assert.False(t, failed.Load())
		select {
		case <-ready:
		default:
			assert.Fail(t, "upgrade did not close ready after success")
		}
	})
}
