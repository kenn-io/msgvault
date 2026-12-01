package cmd

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
)

func TestArchiveUpgradeResumesWriterAfterFailure(t *testing.T) {
	oldDelay := archiveUpgradeRetryDelay
	archiveUpgradeRetryDelay = 100 * time.Millisecond
	t.Cleanup(func() { archiveUpgradeRetryDelay = oldDelay })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	gate := api.NewSerialOperationGate()
	release, ok := gate.BeginLabeledWorkContext(ctx, "archive upgrade")
	require.True(t, ok)
	var pending atomic.Bool
	pending.Store(true)
	failed, retry, allowRetry := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var attempts atomic.Int32
	done := startArchiveUpgrade(ctx, func(context.Context) error {
		if attempts.Add(1) == 1 {
			close(failed)
			return errors.New("injected failure")
		}
		close(retry)
		<-allowRetry
		return nil
	}, gate, release, nil, &pending, make(chan struct{}), slog.New(slog.DiscardHandler))
	<-failed
	writerReady := make(chan func(), 1)
	go func() {
		if writer, acquired := gate.BeginRequestWorkContext(ctx, "writer"); acquired {
			writerReady <- writer
		}
	}()
	var writer func()
	select {
	case writer = <-writerReady:
	case <-time.After(5 * time.Second):
		t.Fatal("writer remained blocked after failure")
	}
	assert.True(t, pending.Load())
	select {
	case <-retry:
		t.Fatal("retry started while writer held gate")
	case <-time.After(2 * archiveUpgradeRetryDelay):
	}
	writer()
	select {
	case <-retry:
	case <-time.After(5 * time.Second):
		t.Fatal("retry did not start")
	}
	close(allowRetry)
	<-done
	assert.False(t, pending.Load())
}

func TestArchiveUpgradeStopsDuringRetryDelay(t *testing.T) {
	requirements := require.New(t)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	gate := api.NewSerialOperationGate()
	release, ok := gate.BeginLabeledWorkContext(ctx, "archive upgrade")
	requirements.True(ok)
	var pending atomic.Bool
	pending.Store(true)
	failed := make(chan struct{})
	done := startArchiveUpgrade(ctx, func(context.Context) error {
		close(failed)
		return errors.New("injected failure")
	}, gate, release, nil, &pending, make(chan struct{}), slog.New(slog.DiscardHandler))
	<-failed
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		requirements.FailNow("upgrade did not stop")
	}
	assert.True(t, pending.Load())
}
