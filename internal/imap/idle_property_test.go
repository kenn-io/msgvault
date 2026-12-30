//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package imap

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"
)

func TestWatchInboxCancellationPhasesProperty(t *testing.T) {
	hegel.Test(t, func(ht *hegel.T) {
		requirements := require.New(ht)
		phase := hegel.Draw(ht, hegel.Integers(0, 2))
		hints := hegel.Draw(ht, hegel.Integers(0, 16))
		mode := ""
		if phase == 1 {
			mode = "stall-continuation"
		}
		wire := startIdleWire(t, "IDLE", mode)
		client := wire.client(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer func() { cancel(); wire.stop() }()
		if phase == 0 {
			cancel()
			err := client.WatchInbox(ctx, func() { requirements.FailNow("canceled watcher emitted hint") })
			requirements.ErrorIs(err, context.Canceled)
			return
		}
		wake, result := make(chan struct{}, 2), make(chan error, 1)
		go func() { result <- client.WatchInbox(ctx, func() { wake <- struct{}{} }) }()
		<-wire.idling
		if phase == 2 {
			<-wake
			for range hints {
				wire.updates <- "* 2 EXISTS"
				<-wake
			}
		}
		cancel()
		requirements.ErrorIs(<-result, context.Canceled)
		requirements.NoError(client.Close())
	})
}
