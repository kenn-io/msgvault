package cmd

import (
	"context"
	"errors"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importcmd"
)

func newImportICSCommand(run importRunner) *cobra.Command {
	var opts importcmd.ICSOptions
	cmd := &cobra.Command{
		Use:   "import-ics <file>",
		Short: "Import local ICS events",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if strings.TrimSpace(opts.Identifier) == "" {
				return usageErr(cmd, errors.New("--identifier is required"))
			}
			opts.Path = args[0]
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.ICS(ctx, opts) })
		},
	}
	cmd.Flags().StringVar(&opts.Identifier, "identifier", "", "Stable name for this calendar export (required)")
	return cmd
}

func init() { rootCmd.AddCommand(newImportICSCommand(forwardImport)) }
