package cmd

import (
	"errors"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/chatsync"
	"go.kenn.io/msgvault/internal/discordexport"
)

type exportDiscordOptions struct {
	Start  string
	End    string
	Format string
}

func newExportDiscordCmd(deps discordCommandDeps) *cobra.Command {
	cmd := newExportDiscordLocalCmd(deps)
	runLocal := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if sourceRequestFrom(cmd) == nil {
			return runDaemonCLICommandHTTPFromCobra(cmd, args)
		}
		return runLocal(cmd, args)
	}
	return cmd
}

func newExportDiscordLocalCmd(deps discordCommandDeps) *cobra.Command {
	opts := exportDiscordOptions{Format: flagJSON}
	cmd := &cobra.Command{
		Use:   "export-discord <guild-id-or-name>",
		Short: "Export bounded Discord history from the local archive",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if invocationFromContext(cmd.Context()) != nil && deps.bind != nil {
				deps = deps.bind(cmd.Context())
			}
			return runExportDiscord(cmd, deps, args[0], opts)
		},
	}
	cmd.Flags().StringVar(&opts.Start, "start", "", "inclusive RFC3339 lower bound")
	cmd.Flags().StringVar(&opts.End, "end", "", "exclusive RFC3339 upper bound")
	cmd.Flags().StringVar(&opts.Format, "format", flagJSON, "output format (json)")
	return cmd
}

func runExportDiscord(
	cmd *cobra.Command,
	deps discordCommandDeps,
	selector string,
	opts exportDiscordOptions,
) error {
	start, end, err := parseDiscordExportBounds(opts.Start, opts.End)
	if err != nil {
		return usageErr(cmd, err)
	}
	if opts.Format != flagJSON {
		return usageErr(cmd, fmt.Errorf("unsupported --format %q (expected json)", opts.Format))
	}

	st, cleanup, err := deps.openReadOnlyStore()
	if err != nil {
		return err
	}
	defer cleanup()

	ctx, release, err := st.BeginReadSnapshotContext(cmd.Context())
	if err != nil {
		return err
	}
	defer release()

	sources, err := chatsync.ResolveDiscordSources(ctx, st, selector)
	if err != nil {
		return usageErr(cmd, err)
	}
	if len(sources) != 1 {
		return usageErr(cmd, errors.New("discord export requires exactly one guild"))
	}
	request := discordexport.Request{Source: sources[0], Selector: selector, Start: start, End: end}
	return request.Write(ctx, cmd.OutOrStdout(), st, Version)
}

func parseDiscordExportBounds(startValue, endValue string) (time.Time, time.Time, error) {
	start, err := time.Parse(time.RFC3339, startValue)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf(
			"invalid --start %q (expected RFC3339): %w", startValue, err,
		)
	}
	end, err := time.Parse(time.RFC3339, endValue)
	if err != nil {
		return time.Time{}, time.Time{}, fmt.Errorf(
			"invalid --end %q (expected RFC3339): %w", endValue, err,
		)
	}
	start = start.UTC()
	end = end.UTC()
	if !start.Before(end) {
		return time.Time{}, time.Time{}, errors.New("--start must be before --end")
	}
	return start, end, nil
}

func init() {
	rootCmd.AddCommand(newExportDiscordCmd(defaultDiscordCommandDeps()))
}
