package profilecmd

import (
	"context"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/daemonclient"
)

func testRuntime(url string) Runtime {
	return Runtime{
		Open: func(ctx context.Context) (*daemonclient.Client, error) {
			return daemonclient.New(daemonclient.Config{Context: ctx, URL: url, AllowInsecure: true, RequestMode: daemonclient.RequestModeCLI})
		},
		UsageError: func(cmd *cobra.Command, err error) error {
			cmd.SilenceUsage = true
			return err
		},
	}
}
