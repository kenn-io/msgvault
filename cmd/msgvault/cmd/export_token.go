package cmd

import (
	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/cliauth"
	"go.kenn.io/msgvault/internal/config"
)

func exportTokenConfig(cmd *cobra.Command) (*config.Config, string) {
	state := invocationFromCommand(cmd)
	if state == nil {
		return nil, ""
	}
	return state.cfg, state.options.remoteName
}

func init() {
	rootCmd.AddCommand(cliauth.NewExportTokenCommand(exportTokenConfig))
}
