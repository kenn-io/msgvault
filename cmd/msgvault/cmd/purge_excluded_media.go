package cmd

import (
	"context"
	"errors"
	"fmt"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/mediapurge"
	"go.kenn.io/msgvault/internal/store"
)

func openMediaPurgeArchive(ctx context.Context) (*store.Store, *config.Config, func(), error) {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return nil, nil, nil, errors.New("configuration is unavailable")
	}
	st, cleanup, err := openInitializedStoreForInvocation(ctx, state)
	return st, state.cfg, cleanup, err
}

func newPurgeExcludedMediaCmd() *cobra.Command {
	cmd := mediapurge.Runtime{Open: openMediaPurgeArchive}.Command()
	runLocal := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if isDaemonCLISubprocess() {
			return runLocal(cmd, args)
		}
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
