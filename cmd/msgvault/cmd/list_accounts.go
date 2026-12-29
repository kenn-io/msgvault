package cmd

import (
	"cmp"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/textutil"
)

const flagIncludeRetired = "include-retired"

var listAccountsJSON bool

var listAccountsCmd = &cobra.Command{
	Use:   "list-accounts",
	Short: "List archive accounts with type, message count, last sync",
	Long: `List archived email, chat, meeting, and file-import sources.
Accounts merged into another source are hidden by default. Use
--include-retired to show them and their successors. Unmerged history-only
accounts remain visible.

JSON rows have id, email, type (gmail, imap, mbox, slack, ...),
display_name, message_count, source_deleted_count, and last_sync.

Pass email to --account or id to --source-id on other commands;
export-messages takes --source <type>:<email>.`,
	Example: `  msgvault list-accounts --json`,
	Args:    cobra.NoArgs,
	RunE: func(cmd *cobra.Command, args []string) error {
		return listHTTPAccounts(cmd)
	},
}

func listHTTPAccounts(cmd *cobra.Command) error {
	s, _, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() { _ = s.Close() }()

	accounts, err := s.GetCLIAccounts(cmd.Context())
	if err != nil {
		return fmt.Errorf("list accounts: %w", err)
	}
	if len(accounts) > 0 && !invocationBoolFlag(cmd.Flags(), flagIncludeRetired) {
		accounts = slices.DeleteFunc(accounts, func(a daemonclient.CLIAccount) bool {
			return a.Retired
		})
		if len(accounts) == 0 && !listAccountsJSON {
			fmt.Println("All accounts are retired. Use --include-retired to show them.")
			return nil
		}
	}
	return outputAccountStats(daemonAccountsToStats(accounts))
}

func outputAccountStats(stats []accountStats) error {
	// JSON mode must stay machine-parseable even with zero results:
	// emit an empty array, never prose.
	if listAccountsJSON {
		return outputAccountsJSON(stats)
	}
	if len(stats) == 0 {
		fmt.Println("No accounts found. Use 'msgvault add-account <email>' to add one.")
		return nil
	}
	outputAccountsTable(stats)
	return nil
}

func daemonAccountsToStats(accounts []daemonclient.CLIAccount) []accountStats {
	stats := make([]accountStats, len(accounts))
	for i, account := range accounts {
		stats[i] = accountStats{
			ID:                 account.ID,
			Identifier:         account.Identifier,
			Alias:              account.Alias,
			HistoryOnly:        account.HistoryOnly,
			Retired:            account.Retired,
			ReanchorRequired:   account.ReanchorRequired,
			MergedIntoSourceID: account.MergedIntoSourceID,
			Email:              account.Email,
			Type:               account.Type,
			DisplayName:        account.DisplayName,
			MessageCount:       account.MessageCount,
			SourceDeletedCount: account.SourceDeletedCount,
			LastSync:           account.LastSync,
		}
	}
	return stats
}

func outputAccountsTable(stats []accountStats) {
	w := newTableWriter(os.Stdout)
	_, _ = fmt.Fprintln(w, "ID\tACCOUNT\tTYPE\tDISPLAY NAME\tMESSAGES\tLAST SYNC\tALIAS\tSTATE")

	names := make(map[int64]string, len(stats))
	label := func(s string) string { return strings.TrimSpace(textutil.SanitizeTerminal(s)) }
	for _, s := range stats {
		names[s.ID] = cmp.Or(label(s.DisplayName), label(s.Email))
	}
	for _, s := range stats {
		displayName := s.DisplayName
		if displayName == "" {
			displayName = "-"
		}
		lastSync := "-"
		if s.LastSync != nil && !s.LastSync.IsZero() {
			lastSync = s.LastSync.Format("2006-01-02 15:04")
		}
		_, _ = fmt.Fprintf(w, "%d\t%s\t%s\t%s\t%s\t%s\t%s\t%s\n", s.ID, s.Email, s.Type, displayName, formatMessagesCell(s), lastSync, s.Alias, accountState(s, names))
	}

	_ = w.Flush()
}

// formatMessagesCell renders the active message count and, when the account
// has archived messages that were deleted from the source, appends the
// deleted count so the primary column keeps its active-only meaning while
// still surfacing the retained-but-source-deleted population.
func formatMessagesCell(s accountStats) string {
	count := clioutput.FormatCount(s.MessageCount)
	if s.SourceDeletedCount > 0 {
		count = fmt.Sprintf("%s (+%s deleted from source)", count, clioutput.FormatCount(s.SourceDeletedCount))
	}
	return count
}

func outputAccountsJSON(stats []accountStats) error {
	output := make([]map[string]any, len(stats))
	for i, s := range stats {
		entry := map[string]any{
			"id":                    s.ID,
			"identifier":            s.Identifier,
			"alias":                 s.Alias,
			"history_only":          s.HistoryOnly,
			"retired":               s.Retired,
			"reanchor_required":     s.ReanchorRequired,
			"merged_into_source_id": s.MergedIntoSourceID,
			keyEmail:                s.Email,
			"type":                  s.Type,
			"display_name":          s.DisplayName,
			"message_count":         s.MessageCount,
			"source_deleted_count":  s.SourceDeletedCount,
		}
		if s.LastSync != nil && !s.LastSync.IsZero() {
			entry["last_sync"] = s.LastSync.Format(time.RFC3339)
		} else {
			entry["last_sync"] = nil
		}
		output[i] = entry
	}

	enc := jsontext.NewEncoder(os.Stdout, jsontext.WithIndentPrefix(""), jsontext.WithIndent("  "))

	return json.MarshalEncode(enc, output, json.Deterministic(true))
}

type accountStats struct {
	Identifier         string
	Alias              string
	HistoryOnly        bool
	Retired            bool
	ReanchorRequired   bool
	MergedIntoSourceID int64
	ID                 int64
	Email              string
	Type               string
	DisplayName        string
	MessageCount       int64
	SourceDeletedCount int64
	LastSync           *time.Time
}

func init() {
	rootCmd.AddCommand(listAccountsCmd)
	listAccountsCmd.Flags().BoolVar(&listAccountsJSON, flagJSON, false, "Output as JSON")
	listAccountsCmd.Flags().Bool(flagIncludeRetired, false, "Include accounts retired by a merge")
}

const accountStateActive = "active"

func accountState(s accountStats, names map[int64]string) string {
	if s.Retired {
		id := s.MergedIntoSourceID
		if name := names[id]; name != "" {
			return fmt.Sprintf("retired (merged into %s, ID %d)", name, id)
		}
		return "retired"
	}
	state := accountStateActive
	if s.HistoryOnly {
		state = "history-only"
	}
	if s.ReanchorRequired {
		state += "; re-anchor required"
	}
	return state
}
