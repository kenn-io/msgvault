package cmd

import (
	"context"
	"errors"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/enrichmentcmd"
	"go.kenn.io/msgvault/internal/store"
)

func personEnrichmentRuntime() enrichmentcmd.Runtime {
	return enrichmentcmd.Runtime{
		Config: func(ctx context.Context) *config.Config {
			if state := invocationFromContext(ctx); state != nil {
				return state.cfg
			}
			return nil
		},
		OpenStore: func(ctx context.Context) (*store.Store, func(), error) {
			state := invocationFromContext(ctx)
			if state == nil {
				return nil, nil, errors.New("configuration is unavailable")
			}
			return openWritableStoreAndInitForInvocation(ctx, state)
		},
		IsDaemonSubprocess: isDaemonCLISubprocess,
		ProxyCommand:       runDaemonCLICommandHTTPFromCobraWithEnv,
		ProxyDigest: func(command *cobra.Command, args []string) error {
			return runDaemonCLICommandHTTPWithEnv(command, args, nil, false, false)
		},
	}
}
