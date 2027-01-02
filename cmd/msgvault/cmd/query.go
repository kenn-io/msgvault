package cmd

import (
	"encoding/csv"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/tui/termtext"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/httpretry"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/textutil"
)

var queryFormat string
var queryFresh bool

var queryCmd = &cobra.Command{
	Use:   "query [sql]",
	Short: "Run a SQL query against the analytics cache",
	Long: `Run arbitrary SQL against the Parquet analytics cache.

The following views are available:
  messages, participants, message_recipients, labels,
  message_labels, attachments, conversations, sources,
  message_records

Convenience views:
  v_messages   - messages with resolved sender and labels
  v_senders    - per-sender aggregates
  v_domains    - per-domain aggregates
  v_labels     - label name with message count and size
  v_threads    - per-conversation aggregates

Output formats:
  json   - JSON object with columns, rows, row_count (default)
  csv    - CSV with header row
  table  - Aligned text table

Columns: run SELECT * FROM <view> LIMIT 1. The analytics cache includes
messages deleted at the source; 'msgvault stats' breaks out active and
source-deleted message counts.`,
	Example: `  msgvault query "SELECT from_email, COUNT(*) AS n FROM v_messages GROUP BY 1 ORDER BY 2 DESC LIMIT 10"
  msgvault query --format csv "SELECT * FROM v_senders ORDER BY message_count DESC"
  msgvault query --format table "SELECT name, message_count FROM v_labels"`,
	Args: cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		return runHTTPQuery(cmd, args[0])
	},
}

func runHTTPQuery(cmd *cobra.Command, sqlStr string) error {
	st, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	var result *query.QueryResult
	fresh := queryFresh
	reportedStartup := false
	for {
		var accepted *daemonclient.CacheBuildAccepted
		result, accepted, err = st.RunSQLQueryWithFresh(cmd.Context(), sqlStr, fresh)
		if err != nil {
			// A missing DuckDB engine also returns engine_unavailable. Only
			// startup rejects the query before the runner can accept a build.
			apiErr, ok := errors.AsType[*daemonclient.APIError](err)
			if !ok || apiErr.Status != http.StatusServiceUnavailable ||
				apiErr.Code != "engine_unavailable" || apiErr.Message != api.AnalyticsInitializingMessage {
				return fmt.Errorf("query: %w", err)
			}
			if !reportedStartup {
				if _, err := fmt.Fprintln(cmd.ErrOrStderr(), "Analytics engine loading; waiting to run query"); err != nil {
					return fmt.Errorf("write startup status: %w", err)
				}
				reportedStartup = true
			}
			if !httpretry.Wait(cmd.Context(), 250*time.Millisecond) {
				return fmt.Errorf("query: %w", cmd.Context().Err())
			}
			continue
		}
		if accepted == nil {
			break
		}
		_, err = fmt.Fprintf(cmd.ErrOrStderr(), "Analytics cache build %s: %s; waiting for completion\n",
			accepted.Status, accepted.JobID)
		if err != nil {
			return fmt.Errorf("write cache build status: %w", err)
		}
		if err := st.WaitForCacheBuild(cmd.Context(), accepted.JobID); err != nil {
			return fmt.Errorf("query: %w", err)
		}
		fresh = false
	}
	if strings.ToLower(strings.TrimSpace(queryFormat)) != outputFormatJSON && result.Cache != nil {
		_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Analytics cache published %s; generation %s",
			result.Cache.PublishedAt.Format(time.RFC3339), textutil.SanitizeTerminal(result.Cache.Generation))
		if result.Cache.StaleReason != "" {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "; stale: %s", textutil.SanitizeTerminal(result.Cache.StaleReason))
		}
		_, _ = fmt.Fprintln(cmd.ErrOrStderr())
	}
	return writeQueryResult(cmd.OutOrStdout(), result, queryFormat)
}

func writeQueryResult(w io.Writer, result *query.QueryResult, format string) error {
	if result == nil {
		return errors.New("nil query result")
	}
	format = strings.ToLower(strings.TrimSpace(format))
	switch format {
	case outputFormatJSON:
		return writeJSON(w, result)
	case "csv":
		return writeCSV(w, result.Columns, result.Rows)
	case "table":
		return writeTable(w, result.Columns, result.Rows)
	default:
		return fmt.Errorf("unknown format %q (use json, csv, or table)", format)
	}
}

func writeJSON(w io.Writer, result *query.QueryResult) error {
	enc := jsontext.NewEncoder(w, jsontext.WithIndentPrefix(""), jsontext.WithIndent("  "))

	return json.MarshalEncode(enc, result, json.Deterministic(true))
}

// displayVal formats a value for CSV/table output. SQL NULLs become
// empty strings; floats use plain decimal notation (fmt's %v switches
// to scientific notation at ~1e6); other values use fmt.Sprintf.
func displayVal(v any) string {
	switch v := v.(type) {
	case nil:
		return ""
	case float64:
		return strconv.FormatFloat(v, 'f', -1, 64)
	case float32:
		return strconv.FormatFloat(float64(v), 'f', -1, 32)
	default:
		return fmt.Sprintf("%v", v)
	}
}

func writeCSV(
	w io.Writer, cols []string, rows [][]any,
) error {
	cw := csv.NewWriter(w)

	if err := cw.Write(cols); err != nil {
		return fmt.Errorf("write csv header: %w", err)
	}

	for _, row := range rows {
		record := make([]string, len(row))
		for i, v := range row {
			record[i] = displayVal(v)
		}
		if err := cw.Write(record); err != nil {
			return fmt.Errorf("write csv row: %w", err)
		}
	}

	cw.Flush()
	return cw.Error()
}

func sanitizeTableCell(s string) string {
	return strings.ReplaceAll(textutil.SanitizeTerminal(s), "\t", " ")
}

// nil error return mirrors writeJSON/writeCSV so the format switch can
// `return writeTable(...)` uniformly; text printing never fails.
func writeTable(
	w io.Writer, cols []string, rows [][]any,
) error {
	cleanCols := make([]string, len(cols))
	for i, col := range cols {
		cleanCols[i] = sanitizeTableCell(col)
	}

	// Convert and sanitize all values for width calculation
	strRows := make([][]string, len(rows))
	for i, row := range rows {
		strRows[i] = make([]string, len(row))
		for j, v := range row {
			strRows[i][j] = sanitizeTableCell(displayVal(v))
		}
	}

	// Calculate column widths (min = header length), measuring each value once
	widths := make([]int, len(cleanCols))
	for i, col := range cleanCols {
		widths[i] = termtext.DisplayWidth(col)
	}
	cellWidths := make([][]int, len(strRows))
	for i, row := range strRows {
		cellWidths[i] = make([]int, len(row))
		for j, val := range row {
			cellWidths[i][j] = termtext.DisplayWidth(val)
			widths[j] = max(widths[j], cellWidths[i][j])
		}
	}

	// Print header
	for i, col := range cleanCols {
		if i > 0 {
			_, _ = fmt.Fprint(w, "  ")
		}
		_, _ = fmt.Fprint(w, padRight(col, widths[i]))
	}
	_, _ = fmt.Fprintln(w)

	// Print separator
	for i, width := range widths {
		if i > 0 {
			_, _ = fmt.Fprint(w, "  ")
		}
		_, _ = fmt.Fprint(w, strings.Repeat("-", width))
	}
	_, _ = fmt.Fprintln(w)

	// Print rows
	for i, row := range strRows {
		for j, val := range row {
			if j > 0 {
				_, _ = fmt.Fprint(w, "  ")
			}
			_, _ = fmt.Fprint(w, val, strings.Repeat(" ", widths[j]-cellWidths[i][j]))
		}
		_, _ = fmt.Fprintln(w)
	}

	// Print row count
	_, _ = fmt.Fprintf(w, "(%d rows)\n", len(rows))
	return nil
}

func init() {
	rootCmd.AddCommand(queryCmd)
	queryCmd.Flags().BoolVar(&queryFresh, "fresh", false, "Wait for analytics to include writes committed before this request, then return rows")
	queryCmd.Flags().StringVar(
		&queryFormat, "format", outputFormatJSON,
		"Output format: json, csv, or table",
	)
}
