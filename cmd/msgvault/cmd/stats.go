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

// statsResult holds the counts and what they cover, which each format words
// differently.
type statsResult struct {
	stats            *store.Stats
	store            HTTPStoreInfo
	database         string
	label            string
	scopeLabel       string
	scopeSourceCount int
	accountScope     bool
	scoped           bool
	hostScoped       bool
	showSize         bool
}

func runStats(cmd *cobra.Command, _ []string) (statsResult, error) {
	if cmd.Flags().Changed("source-id") && statsSourceID <= 0 {
		return statsResult{}, usageErr(cmd, errors.New("source ID must be positive"))
	}
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil || state.logger == nil {
		return statsResult{}, errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := state.logger
	accountScope := statsAccount != "" || statsSourceID != 0
	scoped := accountScope || statsCollection != ""

	s, info, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return statsResult{}, fmt.Errorf("open store: %w", err)
	}
	defer func() { _ = s.Close() }()

	resp, err := s.GetCLIStats(cmd.Context(), statsAccount, statsCollection, statsSourceID)
	if err != nil {
		logger.Warn("stats failed", "error", err.Error())
		return statsResult{}, fmt.Errorf("get stats: %w", err)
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
	return statsResult{
		stats: dbStats, store: info, database: cfg.DatabaseLabel(), label: label,
		scopeLabel: resp.ScopeLabel, scopeSourceCount: resp.ScopeSourceCount,
		accountScope: accountScope, scoped: scoped, hostScoped: hostScoped, showSize: showSize,
	}, nil
}

func writeStatsJSON(w io.Writer, r statsResult) error {
	scope := statsJSONScope{Kind: "archive", SourceCount: r.stats.SourceCount}
	switch {
	case r.accountScope:
		scope.Kind = "account"
	case statsCollection != "":
		scope.Kind = "collection"
	case r.store.Kind == HTTPStoreAgentDelegated:
		scope.Kind = "agent_grant"
	case r.hostScoped:
		scope.Kind = "authorized_sources"
	}
	if r.scoped || r.hostScoped || r.store.Kind == HTTPStoreAgentDelegated {
		scope.Label = r.label
	}
	result := statsJSONOutput{
		TotalMessages:         r.stats.MessageCount + r.stats.SourceDeletedCount,
		ActiveMessages:        r.stats.MessageCount,
		SourceDeletedMessages: r.stats.SourceDeletedCount,
		TotalThreads:          r.stats.ThreadCount,
		TotalAttachments:      r.stats.AttachmentCount,
		TotalLabels:           r.stats.LabelCount,
		TotalAccounts:         r.stats.SourceCount,
		Scope:                 scope,
	}
	if r.showSize {
		result.DatabaseSizeBytes = &r.stats.DatabaseSize
		result.DatabaseSizeScope = "global"
	}
	return clioutput.WriteIndentedJSON(w, result)
}

func writeStats(out io.Writer, r statsResult) error {
	if r.scoped {
		printScopedStats(out, r.stats, r.accountScope, r.label, r.scopeSourceCount, r.showSize)
		return nil
	}

	if r.store.Kind == HTTPStoreConfiguredRemote || r.store.Kind == HTTPStoreAgentDelegated {
		_, _ = fmt.Fprintf(out, "Remote: %s\n", r.store.URL)
	} else {
		_, _ = fmt.Fprintf(out, "Database: %s\n", r.database)
	}
	if r.hostScoped {
		_, _ = fmt.Fprintf(out, "Scope: %s\n", r.scopeLabel)
	}

	printStats(out, r.stats, r.showSize)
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
			formatCount(total), formatCount(s.MessageCount), formatCount(s.SourceDeletedCount))
	} else {
		_, _ = fmt.Fprintf(w, "  Messages:    %s\n", formatCount(s.MessageCount))
	}
	_, _ = fmt.Fprintf(w, "  Threads:     %s\n", formatCount(s.ThreadCount))
	_, _ = fmt.Fprintf(w, "  Attachments: %s\n", formatCount(s.AttachmentCount))
	_, _ = fmt.Fprintf(w, "  Labels:      %s\n", formatCount(s.LabelCount))
	_, _ = fmt.Fprintf(w, "  Accounts:    %s\n", formatCount(s.SourceCount))
	if showSize {
		_, _ = fmt.Fprintf(w, "  Size:        %s\n", export.FormatBytesLong(s.DatabaseSize))
	}
}

func init() {
	rootCmd.AddCommand(statsCmd)
	statsCmd.Flags().StringVar(&statsAccount, "account", "", "Show stats for a specific account")
	statsCmd.Flags().StringVar(&statsCollection, "collection", "",
		"Show stats for all member accounts of one collection")
	clioutput.BindResult(statsCmd, runStats, writeStatsJSON, writeStats)
	statsCmd.Flags().Int64Var(&statsSourceID, "source-id", 0, "Show stats for one source ID (see msgvault account list)")
	statsCmd.MarkFlagsMutuallyExclusive("account", "collection", "source-id")
}
