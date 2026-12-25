package cmd

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/textutil"
)

// newTableWriter and padRight align command-line columns by terminal cells.
var newTableWriter, padRight = textutil.NewTableWriter, textutil.PadRight

// Common flag variables used across aggregate commands.
var (
	aggLimit  int
	aggAfter  string
	aggBefore string
	aggJSON   bool
)

// parseCommonFlags converts string flags to AggregateOptions.
func parseCommonFlags(cmd *cobra.Command) (query.AggregateOptions, error) {
	opts := query.DefaultAggregateOptions()

	if aggLimit <= 0 {
		return opts, usageErr(cmd, fmt.Errorf("limit must be a positive integer, got %d", aggLimit))
	}
	opts.Limit = aggLimit

	if aggAfter != "" {
		t, err := time.Parse("2006-01-02", aggAfter)
		if err != nil {
			return opts, validationErr(cmd, fmt.Errorf("invalid after date: %w", err))
		}
		opts.After = &t
	}

	if aggBefore != "" {
		t, err := time.Parse("2006-01-02", aggBefore)
		if err != nil {
			return opts, validationErr(cmd, fmt.Errorf("invalid before date: %w", err))
		}
		opts.Before = &t
	}

	return opts, nil
}

// addCommonAggregateFlags adds shared flags to aggregate commands.
func addCommonAggregateFlags(cmd *cobra.Command) {
	cmd.Flags().IntVarP(
		&aggLimit, "limit", "n", 50, "Maximum number of results",
	)
	cmd.Flags().StringVar(
		&aggAfter, "after", "",
		"Filter to messages after date (YYYY-MM-DD)",
	)
	cmd.Flags().StringVar(
		&aggBefore, "before", "",
		"Filter to messages before date (YYYY-MM-DD)",
	)
	cmd.Flags().BoolVar(
		&aggJSON, flagJSON, false, "Output as JSON",
	)
}

// outputAggregateTable prints aggregate results as a table.
func outputAggregateTable(
	rows []query.AggregateRow, keyHeader string,
) {
	w := newTableWriter(os.Stdout)
	_, _ = fmt.Fprintf(
		w, "%s\tCOUNT\tSIZE\tATT SIZE\n",
		strings.ToUpper(keyHeader),
	)
	_, _ = fmt.Fprintln(
		w,
		strings.Repeat("─", len(keyHeader))+
			"\t─────\t────\t────────",
	)

	for _, row := range rows {
		_, _ = fmt.Fprintf(w, "%s\t%d\t%s\t%s\n",
			truncate(textutil.SanitizeTerminal(row.Key), 40),
			row.Count,
			formatSize(row.TotalSize),
			formatSize(row.AttachmentSize),
		)
	}
	_ = w.Flush()
	fmt.Printf("\n%s\n", formatShowingResults(len(rows)))
}

// formatShowingResults renders the results footer with singular/plural
// agreement ("Showing 1 result" vs "Showing 2 results").
func formatShowingResults(n int) string {
	if n == 1 {
		return "Showing 1 result"
	}
	return fmt.Sprintf("Showing %d results", n)
}

// outputAggregateJSON prints aggregate results as JSON.
func outputAggregateJSON(rows []query.AggregateRow) error {
	output := make([]map[string]any, len(rows))
	for i, row := range rows {
		output[i] = map[string]any{
			"key":             row.Key,
			"count":           row.Count,
			"total_size":      row.TotalSize,
			"attachment_size": row.AttachmentSize,
		}
	}
	return printJSON(output)
}

func formatSize(bytes int64) string {
	const (
		KB = 1024
		MB = 1024 * KB
		GB = 1024 * MB
		TB = 1024 * GB
	)

	switch {
	case float64(bytes) >= 1023.95*GB:
		return fmt.Sprintf("%.1fT", float64(bytes)/float64(TB))
	case float64(bytes) >= 1023.95*MB:
		return fmt.Sprintf("%.1fG", float64(bytes)/float64(GB))
	case float64(bytes) >= 1023.95*KB:
		return fmt.Sprintf("%.1fM", float64(bytes)/float64(MB))
	case bytes >= KB:
		return fmt.Sprintf("%.1fK", float64(bytes)/float64(KB))
	default:
		return fmt.Sprintf("%dB", bytes)
	}
}

// formatCount formats a number with thousand separators.
func formatCount(n int64) string {
	if n < 1000 {
		return strconv.FormatInt(n, 10)
	}

	// Format with commas
	s := strconv.FormatInt(n, 10)
	result := make([]byte, 0, len(s)+(len(s)-1)/3)
	for i := range len(s) {
		if i > 0 && (len(s)-i)%3 == 0 {
			result = append(result, ',')
		}
		result = append(result, s[i]) // s is ASCII decimal digits
	}
	return string(result)
}

func printJSON(v any) error {
	return printJSONTo(os.Stdout, v)
}

func printJSONTo(w io.Writer, value any) error {
	encoder := jsontext.NewEncoder(w, jsontext.WithIndentPrefix(""), jsontext.WithIndent("  "))
	return json.MarshalEncode(encoder, value, json.Deterministic(true))
}
