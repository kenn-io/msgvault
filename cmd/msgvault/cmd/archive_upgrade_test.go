package cmd

import (
	"context"
	"errors"
	"log/slog"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
)

func TestArchiveUpgradeFailureReleasesGateAndStaysPending(t *testing.T) {
	gate := api.NewSerialOperationGate()
	release, ok := gate.BeginLabeledWorkContext(t.Context(), "archive upgrade")
	require.True(t, ok)
	var pending atomic.Bool
	pending.Store(true)
	ready := make(chan struct{})
	var attempts atomic.Int32
	done := startArchiveUpgrade(t.Context(), func(context.Context) error {
		attempts.Add(1)
		return errors.New("injected failure")
	}, release, nil, &pending, ready, slog.New(slog.DiscardHandler))
	<-done
	assert.Equal(t, int32(1), attempts.Load())
	assert.True(t, pending.Load())
	select {
	case <-ready:
		assert.Fail(t, "failed upgrade reported ready")
	default:
	}
	writer, ok := gate.BeginRequestWorkContext(t.Context(), "writer")
	require.True(t, ok)
	writer()
}

func TestArchiveUpgradeSuccessMarksReady(t *testing.T) {
	gate := api.NewSerialOperationGate()
	release, ok := gate.BeginLabeledWorkContext(t.Context(), "archive upgrade")
	require.True(t, ok)
	var pending atomic.Bool
	pending.Store(true)
	ready := make(chan struct{})
	done := startArchiveUpgrade(t.Context(), func(context.Context) error { return nil }, release, nil, &pending, ready, slog.New(slog.DiscardHandler))
	<-done
	assert.False(t, pending.Load())
	select {
	case <-ready:
	default:
		assert.Fail(t, "completed upgrade did not report ready")
	}
	writer, ok := gate.BeginRequestWorkContext(t.Context(), "writer")
	require.True(t, ok)
	writer()
}
