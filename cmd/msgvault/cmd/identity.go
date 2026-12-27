package cmd

import (
	"context"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/identitycmd"
)

func init() {
	rootCmd.AddCommand(newIdentityCommand())
}

func newIdentityCommand() *cobra.Command {
	command := identitycmd.New(func(ctx context.Context) (*daemonclient.Client, error) {
		client, _, err := OpenHTTPStore(ctx)
		return client, err
	}, usageErr)
	command.AddCommand(newIdentityMatchesCommand())
	return command
}
