package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

var exportAttachmentsOutput string

var exportAttachmentsCmd = &cobra.Command{
	Use:   "export-attachments <message-id>",
	Short: "Export all attachments from a message as individual files",
	Long: `Export all attachments from a message to a directory with original filenames.
<message-id> is the "id" from 'msgvault search --json' or a provider message ID.

Takes a message ID (internal numeric or Gmail ID) and writes each attachment
as a separate file. Filenames are sanitized and deduplicated automatically.
Files are never overwritten — a numeric suffix is appended on conflict.`,
	Example: `  msgvault export-attachments 45                  # all attachments → cwd
  msgvault export-attachments 45 -o ~/Downloads   # all attachments → specific dir
  msgvault export-attachments 18f0abc123def       # by Gmail ID`,
	Args: cobra.ExactArgs(1),
	RunE: runExportAttachments,
}

func runExportAttachments(cmd *cobra.Command, args []string) error {
	idStr, err := resolveMessageIDArg(args[0])
	if err != nil {
		return validationErr(cmd, err)
	}
	return runExportAttachmentsHTTP(cmd, idStr)
}

type cliAttachmentClient interface {
	OpenCLIAttachment(ctx context.Context, contentHash string) (io.ReadCloser, error)
}

func runExportAttachmentsHTTP(cmd *cobra.Command, idStr string) error {
	s, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() { _ = s.Close() }()

	msg, err := s.GetCLIMessageWithOptions(cmd.Context(), idStr, false)
	if errors.Is(err, store.ErrMessageNotFound) {
		return notFoundMessageErr(idStr, err)
	}
	if err != nil {
		return fmt.Errorf("get message: %w", err)
	}
	if msg == nil {
		return notFoundMessageErr(idStr, err)
	}

	if len(msg.Attachments) == 0 {
		fmt.Fprintln(os.Stderr, "No attachments on this message.")
		return nil
	}

	outputDir, err := resolveExportAttachmentsOutputDir()
	if err != nil {
		return err
	}

	result := exportAttachmentsFromHTTP(cmd.Context(), s, outputDir, msg.Attachments)
	return printExportAttachmentsResult(result, len(msg.Attachments), outputDir)
}

func resolveExportAttachmentsOutputDir() (string, error) {
	outputDir := exportAttachmentsOutput
	if outputDir == "" {
		var err error
		outputDir, err = os.Getwd()
		if err != nil {
			return "", fmt.Errorf("get working directory: %w", err)
		}
	}
	var err error
	outputDir, err = filepath.Abs(outputDir)
	if err != nil {
		return "", fmt.Errorf("resolve output path: %w", err)
	}
	info, err := os.Stat(outputDir)
	if errors.Is(err, os.ErrNotExist) {
		// Create the requested output directory (and any parents) so the
		// command behaves like its sibling exporters, which create the file
		// or path they are asked to write to.
		if mkErr := os.MkdirAll(outputDir, 0o755); mkErr != nil {
			return "", fmt.Errorf("create output directory: %w", mkErr)
		}
		info, err = os.Stat(outputDir)
	}
	if err != nil {
		return "", fmt.Errorf("output directory: %w", err)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("not a directory: %s", outputDir)
	}
	tmpFile, err := os.CreateTemp(outputDir, ".msgvault_write_test-*")
	if err != nil {
		return "", fmt.Errorf("output directory not writable: %w", err)
	}
	_ = tmpFile.Close()
	_ = os.Remove(tmpFile.Name())
	return outputDir, nil
}

func exportAttachmentsFromHTTP(
	ctx context.Context,
	client cliAttachmentClient,
	outputDir string,
	attachments []query.AttachmentInfo,
) export.DirExportResult {
	return export.AttachmentsToDirWithOpener(outputDir, attachments, func(contentHash string) (io.ReadCloser, error) {
		return client.OpenCLIAttachment(ctx, contentHash)
	})
}

func printExportAttachmentsResult(result export.DirExportResult, attachmentCount int, outputDir string) error {
	// Print per-file results
	for _, f := range result.Files {
		fmt.Fprintf(os.Stderr, "  %s (%s)\n",
			textutil.SanitizeTerminal(filepath.Base(f.Path)), export.FormatBytesLong(f.Size))
	}

	for _, w := range result.Warnings {
		fmt.Fprintf(os.Stderr, "  warning: %s\n", textutil.SanitizeTerminal(w))
	}

	// Print errors
	for _, e := range result.Errors {
		fmt.Fprintf(os.Stderr, "  error: %s\n", textutil.SanitizeTerminal(e))
	}

	// Summary
	if len(result.Files) > 0 {
		fmt.Fprintf(os.Stderr, "Exported %d attachment(s) (%s) to %s\n",
			len(result.Files), export.FormatBytesLong(result.TotalSize()), textutil.SanitizeTerminal(outputDir))
	}

	if len(result.Errors) > 0 && len(result.Files) == 0 {
		return fmt.Errorf("all %d attachment(s) failed to export", len(result.Errors))
	}
	if len(result.Errors) > 0 {
		return fmt.Errorf("%d of %d attachment(s) failed to export",
			len(result.Errors), attachmentCount)
	}

	return nil
}

func init() {
	rootCmd.AddCommand(exportAttachmentsCmd)
	exportAttachmentsCmd.Flags().StringVarP(&exportAttachmentsOutput, "output", "o", "",
		"Output directory (default: current directory)")
}
