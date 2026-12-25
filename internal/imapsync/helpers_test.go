package imapsync

import (
	"context"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/remoteimage"
	"go.kenn.io/msgvault/internal/store"
	msgsync "go.kenn.io/msgvault/internal/sync"
)

type testConfigKey struct{}

// withTestConfig carries cfg to the scripted sync helpers.
func withTestConfig(ctx context.Context, cfg *config.Config) context.Context {
	return context.WithValue(ctx, testConfigKey{}, cfg)
}

func testConfigFrom(ctx context.Context) *config.Config {
	cfg, _ := ctx.Value(testConfigKey{}).(*config.Config)
	return cfg
}

// newTestSyncer applies the sync options a command takes from configuration.
func newTestSyncer(client gmail.API, st *store.Store, opts *msgsync.Options, cfg *config.Config) *msgsync.Syncer {
	configured := *opts
	configured.RelayedSenders = cfg.RelayedSenders
	if cfg.Sync.ArchiveRemoteImages {
		configured.RemoteImages = remoteimage.NewFetcher()
	}
	return msgsync.New(client, st, &configured)
}
