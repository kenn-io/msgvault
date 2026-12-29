package cmd

import (
	"context"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/collectioncmd"
	"go.kenn.io/msgvault/internal/daemonclient"
)

func newCollectionCommand() *cobra.Command {
	return collectioncmd.New(collectioncmd.Runtime{
		Open: func(ctx context.Context) (*daemonclient.Client, error) {
			client, _, err := OpenHTTPStore(ctx)
			return client, err
		},
		UsageError: usageErr,
	})
}

func init() {
	rootCmd.AddCommand(newCollectionCommand())
}
