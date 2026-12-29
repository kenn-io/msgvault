package cmd

import (
	"errors"
	"fmt"
	"io"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/store"
)

var (
	statsSourceID   int64
	statsAccount    string
	statsCollection string
)

var statsCmd = &cobra.Command{
	Use:   "stats",
	Short: "Show archive message, thread, attachment and account totals",
	Long: `Print archive totals: messages, threads, attachments, labels, accounts,
and database size. Messages includes active messages and those deleted at
the source, with separate counts when source-deleted messages exist.
list-labels and cache-stats read the analytics cache, which retains them too.

Use --json for structured counts. For custom counts use query, for example:
  msgvault query "SELECT count(*) AS n FROM messages"`,
	Example: `  msgvault stats
  msgvault stats --account you@example.com`,
	Args: cobra.NoArgs,
	RunE: runStats,
}

type statsJSONOutput struct {
	TotalMessages         int64          `json:"total_messages"`
	ActiveMessages        int64          `json:"active_messages"`
	SourceDeletedMessages int64          `json:"source_deleted_messages"`
	TotalThreads          int64          `json:"total_threads"`
	TotalAttachments      int64          `json:"total_attachments"`
	TotalLabels           int64          `json:"total_labels"`
	TotalAccounts         int64          `json:"total_accounts"`
	Scope                 statsJSONScope `json:"scope"`
	DatabaseSizeBytes     *int64         `json:"database_size_bytes,omitzero"`
	DatabaseSizeScope     string         `json:"database_size_scope,omitempty"`
}

type statsJSONScope struct {
	Kind        string `json:"kind"`
	Label       string `json:"label,omitempty"`
	SourceCount int64  `json:"source_count"`
}

func runStats(cmd *cobra.Command, _ []string) error {
	if cmd.Flags().Changed("source-id") && statsSourceID <= 0 {
		return usageErr(cmd, errors.New("source ID must be positive"))
	}
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil || state.logger == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := state.logger
	out := cmd.OutOrStdout()
	accountScope := statsAccount != "" || statsSourceID != 0
	scoped := accountScope || statsCollection != ""

	s, info, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return fmt.Errorf("open store: %w", err)
	}
	defer func() { _ = s.Close() }()

	resp, err := s.GetCLIStats(cmd.Context(), statsAccount, statsCollection, statsSourceID)
	if err != nil {
		logger.Warn("stats failed", "error", err.Error())
		return fmt.Errorf("get stats: %w", err)
	}
	dbStats := resp.Stats
	// A host that limits an unscoped request to some sources labels the
	// result and withholds the archive's size, which is global.
	hostScoped := !scoped && resp.ScopeLabel != ""
	showSize := !hostScoped && info.Kind != HTTPStoreAgentDelegated
	logger.Info("stats",
		cachebuild.TableMessages, dbStats.MessageCount,
		"threads", dbStats.ThreadCount,
		cachebuild.TableAttachments, dbStats.AttachmentCount,
		cachebuild.TableLabels, dbStats.LabelCount,
		"accounts", dbStats.SourceCount,
		"db_bytes", dbStats.DatabaseSize,
	)

	label := resp.ScopeLabel
	if statsSourceID != 0 {
		// Sources can share an address, so name the one counted.
		label = fmt.Sprintf("%s (source ID %d)", label, statsSourceID)
	}
	if scoped && label == "" {
		if statsAccount != "" {
			label = statsAccount
		} else {
			label = statsCollection
		}
	}
	jsonOutput, _ := cmd.Flags().GetBool("json")
	if jsonOutput {
		scope := statsJSONScope{Kind: "archive", SourceCount: dbStats.SourceCount}
		switch {
		case accountScope:
			scope.Kind = "account"
		case statsCollection != "":
			scope.Kind = "collection"
		case info.Kind == HTTPStoreAgentDelegated:
			scope.Kind = "agent_grant"
		case hostScoped:
			scope.Kind = "authorized_sources"
		}
		if scoped || hostScoped || info.Kind == HTTPStoreAgentDelegated {
			scope.Label = label
		}
		result := statsJSONOutput{
			TotalMessages:         dbStats.MessageCount + dbStats.SourceDeletedCount,
			ActiveMessages:        dbStats.MessageCount,
			SourceDeletedMessages: dbStats.SourceDeletedCount,
			TotalThreads:          dbStats.ThreadCount,
			TotalAttachments:      dbStats.AttachmentCount,
			TotalLabels:           dbStats.LabelCount,
			TotalAccounts:         dbStats.SourceCount,
			Scope:                 scope,
		}
		if showSize {
			result.DatabaseSizeBytes = &dbStats.DatabaseSize
			result.DatabaseSizeScope = "global"
		}
		return clioutput.WriteIndentedJSON(out, result)
	}

	if scoped {
		printScopedStats(out, dbStats, accountScope, label, resp.ScopeSourceCount, showSize)
		return nil
	}

	if info.Kind == HTTPStoreConfiguredRemote || info.Kind == HTTPStoreAgentDelegated {
		_, _ = fmt.Fprintf(out, "Remote: %s\n", info.URL)
	} else {
		_, _ = fmt.Fprintf(out, "Database: %s\n", cfg.DatabaseLabel())
	}
	if hostScoped {
		_, _ = fmt.Fprintf(out, "Scope: %s\n", resp.ScopeLabel)
	}

	printStats(out, dbStats, showSize)
	return nil
}

func printScopedStats(
	w io.Writer,
	s *store.Stats,
	accountScope bool,
	label string,
	sourceCount int,
	showSize bool,
) {
	if accountScope {
		_, _ = fmt.Fprintf(w, "Stats for account %q:\n", label)
	} else {
		suffix := "s"
		if sourceCount == 1 {
			suffix = ""
		}
		_, _ = fmt.Fprintf(w, "Stats for collection %q (%d account%s):\n",
			label, sourceCount, suffix)
	}
	printStats(w, s, showSize)
	if showSize {
		_, _ = fmt.Fprintln(w, "\nNote: Size is global (not scoped).")
	}
}

func printStats(w io.Writer, s *store.Stats, showSize bool) {
	if s.SourceDeletedCount > 0 {
		total := s.MessageCount + s.SourceDeletedCount
		_, _ = fmt.Fprintf(w, "  Messages:    %s (%s active, %s deleted from source)\n",
			clioutput.FormatCount(total), clioutput.FormatCount(s.MessageCount), clioutput.FormatCount(s.SourceDeletedCount))
	} else {
		_, _ = fmt.Fprintf(w, "  Messages:    %s\n", clioutput.FormatCount(s.MessageCount))
	}
	_, _ = fmt.Fprintf(w, "  Threads:     %s\n", clioutput.FormatCount(s.ThreadCount))
	_, _ = fmt.Fprintf(w, "  Attachments: %s\n", clioutput.FormatCount(s.AttachmentCount))
	_, _ = fmt.Fprintf(w, "  Labels:      %s\n", clioutput.FormatCount(s.LabelCount))
	_, _ = fmt.Fprintf(w, "  Accounts:    %s\n", clioutput.FormatCount(s.SourceCount))
	if showSize {
		_, _ = fmt.Fprintf(w, "  Size:        %s\n", export.FormatBytesLong(s.DatabaseSize))
	}
}

func init() {
	rootCmd.AddCommand(statsCmd)
	statsCmd.Flags().StringVar(&statsAccount, "account", "", "Show stats for a specific account")
	statsCmd.Flags().StringVar(&statsCollection, "collection", "",
		"Show stats for all member accounts of one collection")
	statsCmd.Flags().Bool("json", false, "Output as JSON")
	statsCmd.Flags().Int64Var(&statsSourceID, "source-id", 0, "Show stats for one source ID (see msgvault account list)")
	statsCmd.MarkFlagsMutuallyExclusive("account", "collection", "source-id")
}
