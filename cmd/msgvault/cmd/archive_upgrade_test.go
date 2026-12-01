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

func TestArchiveUpgradeBlocksWriterAcrossRetry(t *testing.T) {
	oldDelay := archiveUpgradeRetryDelay
	archiveUpgradeRetryDelay = time.Millisecond
	t.Cleanup(func() { archiveUpgradeRetryDelay = oldDelay })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	gate := api.NewSerialOperationGate()
	release, ok := gate.BeginLabeledWorkContext(ctx, "archive upgrade")
	require.True(t, ok)
	var pending atomic.Bool
	pending.Store(true)
	failed, retry, allowSuccess := make(chan struct{}), make(chan struct{}), make(chan struct{})
	var attempts atomic.Int32
	ready := make(chan struct{})
	done := startArchiveUpgrade(ctx, func(context.Context) error {
		if attempts.Add(1) == 1 {
			close(failed)
			return errors.New("injected failure")
		}
		close(retry)
		<-allowSuccess
		return nil
	}, release, nil, &pending, ready, slog.New(slog.DiscardHandler))
	<-failed
	writerReady := make(chan func(), 1)
	go func() {
		if writer, acquired := gate.BeginRequestWorkContext(ctx, "writer"); acquired {
			writerReady <- writer
		}
	}()
	<-retry
	assert.True(t, pending.Load())
	select {
	case <-writerReady:
		t.Fatal("writer entered during retry")
	default:
	}
	close(allowSuccess)
	<-done
	select {
	case writer := <-writerReady:
		writer()
	case <-time.After(10 * time.Second):
		t.Fatal("writer remained blocked")
	}
	assert.False(t, pending.Load())
	select {
	case <-ready:
	default:
		t.Fatal("upgrade did not signal completion")
	}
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
	}, release, nil, &pending, make(chan struct{}), slog.New(slog.DiscardHandler))
	<-failed
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		requirements.FailNow("upgrade did not stop")
	}
	assert.True(t, pending.Load())
}
