package cmd

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/repaircmd"
	"go.kenn.io/msgvault/internal/store"
)

func archiveRepairs() repaircmd.Commands {
	return repaircmd.Commands{
		IsSubprocess:    isDaemonCLISubprocess,
		Proxy:           runDaemonCLICommandHTTPFromCobra,
		CheckIdentifier: refuseBlankSelector("identifier"),
		Local:           localRepair,
		Now:             time.Now,
	}
}

func localRepair(cmd *cobra.Command) (repaircmd.Runtime, error) {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return repaircmd.Runtime{}, errors.New("configuration is unavailable")
	}
	rt := repairRuntime(state)
	rt.Logger = repairLogger(rt.Logger)
	return rt, nil
}

func repairRuntime(state *invocation) repaircmd.Runtime {
	cfg, logger := invocationConfigLogger(state)
	return repaircmd.Runtime{
		Config: cfg,
		Logger: logger,
		OpenWritable: func(ctx context.Context) (*store.Store, func(), error) {
			return openWritableStoreAndInitForInvocation(ctx, state)
		},
		Refresh: func(ctx context.Context) error {
			if cfg == nil {
				return errors.New("configuration is unavailable")
			}
			return rebuildCacheAfterWrite(ctx, cfg.DatabaseDSN(), state)
		},
	}
}

func repairLogger(logger *slog.Logger) *slog.Logger {
	if logger != nil {
		return logger
	}
	return slog.New(slog.DiscardHandler)
}

var repairEncodingCmd = &cobra.Command{
	Use:   "repair-encoding",
	Short: "Repair invalid UTF-8 encoding in message text fields",
	Long: `Scan for messages with invalid UTF-8 and repair them.

This command repairs invalid UTF-8 in:
- Subject
- Body text
- Body HTML
- Snippet
- Participant display names, email addresses, and domains
- Conversation titles and source IDs
- Label names and attachment filenames

For each invalid field, it:
1. Re-parses the raw MIME data to extract text with proper charset handling
2. If re-parsing fails, attempts charset detection (Windows-1252, Latin-1, etc.)
3. As a last resort, replaces invalid bytes with the replacement character

Invalid RFC 822 Message-ID values are reported and left unchanged because
replacing bytes could make distinct identifiers collide. Recover their
original values separately from a verified source. The analytics cache
exports invalid Message-IDs as NULL.

This is useful after a sync that may have produced invalid UTF-8 due to
charset detection issues in the MIME parser.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		if isDaemonCLISubprocess() {
			return runRepairEncodingLocal(cmd)
		}
		return runRepairEncodingHTTP(cmd)
	},
}

func runRepairEncodingLocal(cmd *cobra.Command) error {
	rt, err := localRepair(cmd)
	if err != nil {
		return err
	}
	return rt.RepairEncoding(cmd.Context())
}

func init() {
	c := archiveRepairs()
	rootCmd.AddCommand(c.AttachmentRoles(), c.Dates(), c.Labels(), c.ListIDs(), c.Senders(), repairEncodingCmd)
}
