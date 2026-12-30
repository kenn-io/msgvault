package cmd

import (
	"context"
	"errors"
	"math"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importcmd"
)

func newImportSlackdumpCmd(run importRunner) *cobra.Command {
	var opts importcmd.SlackdumpOptions
	cmd := &cobra.Command{
		Use:   "import-slackdump <export-dir-or-zip>",
		Short: "Import a Slackdump export",
		Args:  cobra.ExactArgs(1),
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			if opts.Limit < 0 {
				return usageErr(cmd, errors.New("--limit must be non-negative"))
			}
			if opts.MaxMediaMB < 0 {
				return usageErr(cmd, errors.New("--max-media-mb must be non-negative"))
			}
			if opts.MaxMediaMB > math.MaxInt64>>20 {
				return usageErr(cmd, errors.New("--max-media-mb is too large"))
			}
			return nil
		},
		RunE: func(cmd *cobra.Command, args []string) error {
			opts.Path = args[0]
			return run(cmd, args, func(ctx context.Context, archive importcmd.Archive) error { return archive.Slackdump(ctx, opts) })
		},
	}
	cmd.Flags().StringVar(&opts.Me, "me", "", "your Slack user ID or profile email (required)")
	cmd.Flags().IntVar(&opts.Limit, "limit", 0, "maximum messages per conversation (0 = unlimited)")
	cmd.Flags().Int64Var(&opts.MaxMediaMB, "max-media-mb", 0, "maximum exported file size in MiB (0 = configured/default limit)")
	cmd.Flags().BoolVar(&opts.NoDefaultIdentity, "no-default-identity", false, noDefaultIdentityHelp)
	_ = cmd.MarkFlagRequired("me")
	return cmd
}

func init() {
	rootCmd.AddCommand(newImportSlackdumpCmd(forwardImport))
}
