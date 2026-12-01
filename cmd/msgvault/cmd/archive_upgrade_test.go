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

func TestArchiveUpgradeReleasesGate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failure bool
	}{{"failure", true}, {"success", false}} {
		t.Run(tc.name, func(t *testing.T) {
			gate := api.NewSerialOperationGate()
			release, ok := gate.BeginLabeledWorkContext(t.Context(), "archive upgrade")
			require.True(t, ok)
			var pending, failed atomic.Bool
			pending.Store(true)
			ready := make(chan struct{})
			var attempts atomic.Int32
			done := startArchiveUpgrade(t.Context(), func(context.Context) error {
				attempts.Add(1)
				if tc.failure {
					return errors.New("injected failure")
				}
				return nil
			}, release, nil, &pending, &failed, ready, slog.New(slog.DiscardHandler))
			<-done
			assert.Equal(t, int32(1), attempts.Load())
			assert.Equal(t, tc.failure, pending.Load())
			assert.Equal(t, tc.failure, failed.Load())
			select {
			case <-ready:
				assert.False(t, tc.failure, "failed upgrade reported ready")
			default:
				assert.True(t, tc.failure, "completed upgrade did not report ready")
			}
			writer, ok := gate.BeginRequestWorkContext(t.Context(), "writer")
			require.True(t, ok)
			writer()
		})
	}
}
