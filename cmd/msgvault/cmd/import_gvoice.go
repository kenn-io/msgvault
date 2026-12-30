package cmd

import (
	"context"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importcmd"
)

func newImportGvoiceCmd(run importRunner) *cobra.Command {
	var opts importcmd.GvoiceOptions
	command := &cobra.Command{
		Use:     "import-gvoice <takeout-voice-dir>",
		PreRunE: refuseBlankFlags("after", "before"),
		Short:   "Import Google Voice history from Takeout export",
		Long: `Import Google Voice texts, calls, and voicemails from a
Google Takeout export.

The directory should be the "Voice" folder inside the Takeout archive,
containing "Calls/" and "Phones.vcf".

Examples:
  msgvault import-gvoice /path/to/Takeout/Voice
  msgvault import-gvoice /path/to/Takeout/Voice --after 2020-01-01
  msgvault import-gvoice /path/to/Takeout/Voice --limit 100`,

		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Dir = args[0]
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.Gvoice(ctx, opts) })
		},
	}
	command.Flags().StringVar(&opts.Before, "before", "", "only messages before this date (YYYY-MM-DD)")
	command.Flags().StringVar(&opts.After, "after", "", "only messages after this date (YYYY-MM-DD)")
	command.Flags().IntVar(&opts.Limit, "limit", 0, "limit number of messages (for testing)")
	command.Flags().BoolVar(&opts.NoDefaultIdentity, "no-default-identity", false, noDefaultIdentityHelp)
	return command
}

func init() { rootCmd.AddCommand(newImportGvoiceCmd(forwardImport)) }
