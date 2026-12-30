package cmd

import (
	"context"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/enrichmentcmd"
	"go.kenn.io/msgvault/internal/personenrichment"
)

func personEnrichmentRuntime() enrichmentcmd.Runtime {
	return enrichmentcmd.Runtime{
		Config: func(ctx context.Context) *config.Config {
			if state := invocationFromContext(ctx); state != nil {
				return state.cfg
			}
			return nil
		},
		OpenStore:    requestStore,
		LookupEnv:    func(ctx context.Context) personenrichment.CredentialLookup { return sourceRequestIn(ctx).lookup },
		InDaemon:     inDaemon,
		ProxyCommand: runDaemonCLICommandHTTPFromCobraWithEnv,
		ProxyDigest: func(command *cobra.Command, args []string) error {
			return runDaemonCLICommandHTTPWithEnv(command, args, nil, false, false)
		},
	}
}
