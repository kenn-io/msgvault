package cmd

import (
	"context"
	"errors"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/profilecmd"
	"go.kenn.io/msgvault/internal/store"
)

func personTierRuntime() profilecmd.TierRuntime {
	return profilecmd.TierRuntime{
		Runtime:            profileRuntime,
		IsDaemonSubprocess: isDaemonCLISubprocess,
		CommandArgs:        daemonCLIArgsFromCobra,
		Proxy: func(cmd *cobra.Command, args []string) error {
			return runDaemonCLICommandHTTPWithEnv(cmd, args, nil, false, false)
		},
		Options: func(ctx context.Context) (store.PersonTierOptions, error) {
			cfg, _ := invocationConfigLogger(invocationFromContext(ctx))
			if cfg == nil {
				return store.PersonTierOptions{}, errors.New("configuration is unavailable")
			}
			if err := cfg.PeopleTiersError(); err != nil {
				return store.PersonTierOptions{}, err
			}
			return store.PersonTierOptions{
				Config:            cfg.People.Tiers,
				ActivityTimezone:  cfg.Activity.Timezone,
				ActivityMaxDirect: cfg.Activity.MaxDirectCounterparts,
			}, nil
		},
		OpenStore: func(ctx context.Context) (profilecmd.TierStore, func(), error) {
			return openInitializedStoreForInvocation(ctx, invocationFromContext(ctx))
		},
	}
}
