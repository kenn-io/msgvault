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

func TestArchiveUpgradeReleasesGate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure bool
	}{{"failure", true}, {"success", false}} {
		t.Run(tc.name, func(t *testing.T) {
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
				done := startArchiveUpgrade(ctx, func(context.Context) error {
					attempts.Add(1)
					if tc.failure {
						return errors.New("injected failure")
					}
					return nil
				}, gate, release, nil, &pending, &failed, ready, slog.New(slog.DiscardHandler))
				synctest.Wait()
				assert.Equal(t, int32(1), attempts.Load())
				assert.Equal(t, tc.failure, pending.Load())
				assert.Equal(t, tc.failure, failed.Load())
				select {
				case <-ready:
					assert.False(t, tc.failure, "failed upgrade reported ready")
				default:
					assert.True(t, tc.failure, "completed upgrade did not report ready")
				}
				writer, ok := gate.BeginRequestWorkContext(ctx, "writer")
				require.True(t, ok)
				writer()
				cancel()
				<-done
			})
		})
	}
}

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
		done := startArchiveUpgrade(ctx, finish, gate, release, nil, &pending, &failed, ready, slog.New(slog.DiscardHandler))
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
		select {
		case <-ready:
		default:
			assert.Fail(t, "successful retry did not report ready")
		}
	})
}
