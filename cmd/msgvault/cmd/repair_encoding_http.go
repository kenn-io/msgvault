package cmd

import (
	"context"
	"fmt"

	"github.com/spf13/cobra"
)

func runRepairEncodingHTTP(cmd *cobra.Command) error {
	return withDaemon(cmd.Context(), func(_ context.Context, call daemonCall) error {
		st := call.client

		return st.RunCLIRepairEncoding(cmd.Context(), func(stream, data string) error {
			switch stream {
			case cliStreamStdout:
				if _, err := fmt.Fprint(cmd.OutOrStdout(), data); err != nil {
					return fmt.Errorf("write repair-encoding stdout: %w", err)
				}
			case cliStreamStderr:
				if _, err := fmt.Fprint(cmd.ErrOrStderr(), data); err != nil {
					return fmt.Errorf("write repair-encoding stderr: %w", err)
				}
			}
			return nil
		})
	})
}
