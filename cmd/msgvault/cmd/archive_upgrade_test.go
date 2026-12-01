package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
)

type cancelUpgradeRetryHandler struct {
	slog.Handler

	cancel context.CancelFunc
}

func (h cancelUpgradeRetryHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h cancelUpgradeRetryHandler) Handle(ctx context.Context, record slog.Record) error {
	if record.Message == "archive upgrade incomplete; retrying" {
		h.cancel()
	}
	if err := h.Handler.Handle(ctx, record); err != nil {
		return fmt.Errorf("write retry log: %w", err)
	}
	return nil
}

func TestArchiveUpgradeResumesWriterAfterFailure(t *testing.T) {
	oldDelay := archiveUpgradeRetryDelay
	archiveUpgradeRetryDelay = 100 * time.Millisecond
	t.Cleanup(func() { archiveUpgradeRetryDelay = oldDelay })
	for _, cancelDuringDelay := range []bool{false, true} {
		name := "resume"
		if cancelDuringDelay {
			name = "cancel retry delay"
		}
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				gate := api.NewSerialOperationGate()
				release, ok := gate.BeginLabeledWorkContext(ctx, "archive upgrade")
				require.True(t, ok)
				var pending atomic.Bool
				pending.Store(true)
				failed, retry, allowRetry := make(chan struct{}), make(chan struct{}), make(chan struct{})
				var attempts atomic.Int32
				handler := slog.DiscardHandler
				if cancelDuringDelay {
					handler = cancelUpgradeRetryHandler{Handler: handler, cancel: cancel}
				}
				done := startArchiveUpgrade(ctx, func(context.Context) error {
					if attempts.Add(1) == 1 {
						close(failed)
						return errors.New("injected failure")
					}
					close(retry)
					<-allowRetry
					return nil
				}, gate, release, nil, &pending, make(chan struct{}), slog.New(handler))
				<-failed
				if cancelDuringDelay {
					<-done
					assert.True(t, pending.Load())
					return
				}
				writerReady := make(chan func(), 1)
				go func() {
					if writer, acquired := gate.BeginRequestWorkContext(ctx, "writer"); acquired {
						writerReady <- writer
					}
				}()
				writer := <-writerReady
				assert.True(t, pending.Load())
				synctest.Sleep(2 * archiveUpgradeRetryDelay)
				select {
				case <-retry:
					t.Fatal("retry started while writer held gate")
				default:
				}
				writer()
				<-retry
				close(allowRetry)
				<-done
				assert.False(t, pending.Load())
			})
		})
	}
}
