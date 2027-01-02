package cmd

import (
	"context"
	"fmt"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/meetingsync"
)

// Each request gets the same flags as the CLI and its own command and writers.
// Remote recorder uploads and the two interactive OAuth registrations use their own paths.
func (a *storeAPIAdapter) meetingCommand(req api.CLIRunRequest) *cobra.Command {
	if len(req.Args) == 0 {
		return nil
	}
	var cmd *cobra.Command
	switch name := req.Args[0]; name {
	case "add-bland":
		cmd = newAddBlandCmd()
		cmd.RunE = a.addBland
	case "add-twilio":
		cmd = newAddTwilioCmd()
		cmd.RunE = a.addTwilio
	case "add-granola":
		cmd = newAddGranolaCmd()
		cmd.RunE = a.addGranola
	case "add-omi":
		cmd = newAddOmiCmd()
		cmd.RunE = a.addOmi
	case "add-hex":
		cmd = newAddHexCmd()
		cmd.RunE = a.addHex
	case "add-muesli":
		cmd = newAddMuesliCmd()
		cmd.RunE = a.addMuesli
	case "add-notion-meetings":
		cmd = newAddNotionMeetingsCmd()
		cmd.RunE = a.addNotionMeetings
	case "add-pocket":
		cmd = newAddPocketCmd()
		cmd.RunE = func(cmd *cobra.Command, args []string) error { return a.addPocket(cmd, args, req.Env) }
	case "sync-granola":
		cmd = newSyncGranolaCmd()
		cmd.RunE = a.syncGranola
	case "sync-omi":
		cmd = newSyncOmiCmd()
		cmd.RunE = a.syncOmi
	case "sync-hex":
		cmd = newSyncHexCmd()
		cmd.RunE = a.syncHex
	case "sync-muesli":
		cmd = newSyncMuesliCmd()
		cmd.RunE = a.syncMuesli
	case "sync-notion-meetings":
		cmd = newSyncNotionMeetingsCmd()
		cmd.RunE = a.syncNotionMeetings
	case "sync-circleback":
		cmd = newSyncCirclebackCmd()
		cmd.RunE = a.syncCircleback
	case "sync-plaud":
		cmd = newSyncPlaudCmd()
		cmd.RunE = a.syncPlaud
	case "sync-pocket":
		cmd = newSyncPocketCmd()
		cmd.RunE = func(cmd *cobra.Command, args []string) error { return a.syncPocket(cmd, args, req.Env) }
	case "sync-bland", "sync-twilio":
		var flags callSyncFlags
		if name == "sync-bland" {
			cmd = newSyncBlandCmd(&flags)
		} else {
			cmd = newSyncTwilioCmd(&flags)
		}
		cmd.RunE = func(cmd *cobra.Command, args []string) error { return a.syncCalls(cmd, flags, args) }
	default:
		return nil
	}
	return cmd
}

func manualMeetingOptions(cmd *cobra.Command) (meetingsync.Options, error) {
	flags := cmd.Flags()
	var opts meetingsync.Options
	opts.Location = dayLocation(invocationFromCommand(cmd))
	opts.Limit, _ = flags.GetInt("limit")
	opts.Full, _ = flags.GetBool("full")
	after, _ := flags.GetString("after")
	if after != "" {
		parsed, err := time.Parse(time.DateOnly, after)
		if err != nil {
			return opts, usageErr(cmd, fmt.Errorf("invalid --after %q (expected YYYY-MM-DD): %w", after, err))
		}
		opts.After = &parsed
	}
	opts.Progress = meetingProgress(cmd)
	return opts, nil
}

func meetingProgress(cmd *cobra.Command) func(string) {
	return func(line string) { _, _ = fmt.Fprintln(cmd.OutOrStdout(), "  "+line) }
}

func (a *storeAPIAdapter) registerMeeting(ctx context.Context, cmd *cobra.Command, kind, identifier, email string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	_, err := registerMeetingSource(ctx, cmd.OutOrStdout(), a.store, kind, identifier, email)
	return err
}

func writeMeetingSyncStart(cmd *cobra.Command, label, identifier string) error {
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Syncing %s for %s\n\n", label, identifier); err != nil {
		return fmt.Errorf("write sync progress: %w", err)
	}
	return nil
}
