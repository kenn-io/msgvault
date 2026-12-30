package cmd

import (
	"context"
	"errors"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importcmd"
	"go.kenn.io/msgvault/internal/signalandroid"
)

func newImportSignalExportCmd(run importRunner) *cobra.Command {
	var opts importcmd.SignalExportOptions
	cmd := &cobra.Command{
		Use:   "signal-export <export-dir>",
		Short: "Import a Signal readable export",
		Long: `Import standard messages and available local media from a native Signal
readable directory (metadata.json version 1, main.jsonl, optional files/).

Re-running adds missing history and retries missing media; first archived
text is kept. Unsupported items and missing media are counted.

Example:
  msgvault import signal-export ./signal-export --phone "+447700900000"`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if signalandroid.NormalizePhone(opts.Phone) == "" {
				return usageErr(cmd, errors.New("--phone must be an E.164 phone number (e.g., +447700900000)"))
			}
			opts.Dir = args[0]
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.SignalExport(ctx, opts) })
		},
	}
	cmd.Flags().StringVar(&opts.Phone, "phone", "", "your Signal phone number in E.164 format (required)")
	cmd.Flags().BoolVar(&opts.NoDefaultIdentity, "no-default-identity", false, noDefaultIdentityHelp)
	_ = cmd.MarkFlagRequired("phone")
	return cmd
}

func init() {
	importCmd.AddCommand(newImportSignalExportCmd(forwardImport))
}
