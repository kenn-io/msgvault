package cmd

import (
	"context"
	"fmt"
	"io"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/importcmd"
	"go.kenn.io/msgvault/internal/tiktokexport"
)

func newImportTikTokCmd(run importRunner) *cobra.Command {
	command := &cobra.Command{
		Use:   "import-tiktok <identifier> <archive>",
		Short: "Import TikTok DMs and your own comments from a data export",
		Long: `Import a TikTok "Download your data" ZIP or extracted folder.

Include Profile Information in the export so your own messages count as sent
by you. JSON sections take precedence; TXT fills sections and links JSON lacks.
Shared post and media URLs are kept as links. Repeat an interrupted import to
continue. See the TikTok export guide for accepted layouts.

Examples:
  msgvault import-tiktok tiktok ./tiktok-export.zip
  msgvault import-tiktok tiktok ./tiktok-export --json`,
		Args: cobra.ExactArgs(2),
	}
	bindImportResult(command, run, func(ctx context.Context, archive importcmd.Archive, args []string) (*tiktokexport.Summary, error) {
		return archive.TikTok(ctx, args[0], args[1])
	}, writeImportTikTok)
	return command
}

func writeImportTikTok(w io.Writer, summary *tiktokexport.Summary) error {
	_, err := fmt.Fprintf(w, "Messages: %d added, %d processed\nConversations: %d\nFrom you: %d\n",
		summary.MessagesAdded, summary.MessagesProcessed, summary.Conversations, summary.FromMe)
	if err != nil {
		return fmt.Errorf("write TikTok import summary: %w", err)
	}
	return nil
}

func init() { rootCmd.AddCommand(newImportTikTokCmd(forwardImport)) }
