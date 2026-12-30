package cmd

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A canceled command holds the archive while it publishes its last changes, so
// that work gets a time limit. An uncanceled one has none.
func TestCacheRefreshStopsAfterCancelGrace(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		parent, cancelParent := context.WithCancel(t.Context())
		ctx, stop := withCancelGrace(parent, canceledRefreshGrace)
		defer stop()
		time.Sleep(time.Hour)
		require.NoError(t, ctx.Err(), "a running command has no limit")

		cancelParent()
		time.Sleep(canceledRefreshGrace - time.Second)
		require.NoError(t, ctx.Err(), "a canceled command can still publish")
		time.Sleep(2 * time.Second)
		assert.ErrorIs(t, ctx.Err(), context.Canceled)
	})
}
