package cmd

import (
	"log/slog"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/repaircmd"
)

func archiveRepairs() repaircmd.Commands {
	return repaircmd.Commands{
		Proxy:           runDaemonCLICommandHTTPFromCobra,
		CheckIdentifier: refuseBlankSelector("identifier"),
		Now:             time.Now,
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
		return runRepairEncodingHTTP(cmd)
	},
}

func init() {
	c := archiveRepairs()
	rootCmd.AddCommand(c.AttachmentRoles(), c.Dates(), c.Labels(), c.ListIDs(), c.Senders(), repairEncodingCmd)
}
