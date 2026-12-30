package cmd

import (
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/mediapurge"
)

func newPurgeExcludedMediaCmd() *cobra.Command {
	cmd := mediapurge.Runtime{}.Command()
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		dryRun, err := cmd.Flags().GetBool("dry-run")
		if err != nil {
			return fmt.Errorf("read --dry-run flag: %w", err)
		}
		yes, err := cmd.Flags().GetBool("yes")
		if err != nil {
			return fmt.Errorf("read --yes flag: %w", err)
		}
		if !dryRun && !yes {
			confirmed, err := mediapurge.Confirm(cmd.InOrStdin(), cmd.OutOrStdout())
			if err != nil {
				return err
			}
			if !confirmed {
				return nil
			}
			if err := cmd.Flags().Set(mediapurge.ConfirmedFlag, "true"); err != nil {
				return fmt.Errorf("record purge confirmation: %w", err)
			}
		}
		return runDaemonCLICommandHTTPFromCobra(cmd, args)
	}
	return cmd
}

func init() {
	rootCmd.AddCommand(newPurgeExcludedMediaCmd())
}
