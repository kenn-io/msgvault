package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/discord"
	"go.kenn.io/msgvault/internal/store"
)

type syncDiscordOptions struct {
	Full  bool
	After string
}

func newSyncDiscordCmd(deps discordCommandDeps) *cobra.Command {
	cmd := newSyncDiscordLocalCmd(deps)
	runLocal := cmd.RunE
	cmd.RunE = func(cmd *cobra.Command, args []string) error {
		if !isDaemonCLISubprocess() {
			return runDaemonCLICommandHTTPFromCobra(cmd, args)
		}
		return runLocal(cmd, args)
	}
	return cmd
}

func newSyncDiscordLocalCmd(deps discordCommandDeps) *cobra.Command {
	opts := syncDiscordOptions{}
	cmd := &cobra.Command{
		Use:     "sync-discord [guild-id-or-name]",
		PreRunE: refuseBlankSelector("guild", "after"),
		Short:   "Sync registered Discord guild history",
		Long: `Sync one registered Discord guild, or every registered guild when no
argument is supplied. Guilds run sequentially in stable source order, and one
guild failure does not prevent later guilds from running.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if invocationFromContext(cmd.Context()) != nil && deps.bind != nil {
				deps = deps.bind(cmd.Context())
			}
			selector := ""
			if len(args) == 1 {
				selector = args[0]
			}
			return runSyncDiscord(cmd, deps, selector, opts)
		},
	}
	cmd.Flags().BoolVar(&opts.Full, "full", false, "ignore stored cursors and re-fetch all available history")
	cmd.Flags().StringVar(&opts.After, "after", "", "exclusive lower bound (YYYY-MM-DD or RFC3339)")
	addManualSyncCacheFlags(cmd)
	return cmd
}

func runSyncDiscord(cmd *cobra.Command, deps discordCommandDeps, selector string, opts syncDiscordOptions) error {
	after, err := parseDiscordAfter(opts.After)
	if err != nil {
		return usageErr(cmd, err)
	}
	st, cleanup, err := deps.openStore()
	if err != nil {
		return err
	}
	defer cleanup()
	sources, err := resolveDiscordSyncSources(st, selector)
	if err != nil {
		return usageErr(cmd, err)
	}
	var anyWrites bool
	runErr := runDiscordSources(cmd.Context(), sources, func(ctx context.Context, source *store.Source) error {
		label := discordSourceLabel(source)
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Syncing Discord guild: %s\n", label)
		summary, importErr := importDiscordSource(
			ctx, st, source, deps, opts.Full, after, writeDiscordProgress(cmd.OutOrStdout()),
		)
		writeDiscordSyncIssues(cmd.OutOrStdout(), summary)
		// A re-derivation pass runs before sync creation and can commit archive
		// changes before cancellation or a fatal repair error. Either that pass
		// or a sync run requires cache maintenance.
		// Participants, earlier pages, and attachment downloads can commit
		// before a later failure, so MessagesProcessed is not a safe write
		// indicator.
		if discordSummaryNeedsCacheRefresh(summary) {
			anyWrites = true
		}
		if importErr != nil {
			return importErr
		}
		writeDiscordSyncSummary(cmd.OutOrStdout(), label, summary)
		return nil
	})
	if anyWrites {
		if cacheErr := deps.rebuildCache(deps.databaseDSN()); cacheErr != nil {
			runErr = errors.Join(runErr, cacheErr)
		}
	}
	return runErr
}

func discordSummaryNeedsCacheRefresh(summary *discord.ImportSummary) bool {
	return summary != nil && (summary.RepairRan || summary.SyncRunID != 0)
}

func writeDiscordSyncSummary(out io.Writer, label string, summary *discord.ImportSummary) {
	_, _ = fmt.Fprintf(out, "Discord sync complete: %s\n", label)
	_, _ = fmt.Fprintf(out, "  Containers processed: %d\n", summary.ContainersProcessed)
	_, _ = fmt.Fprintf(out, "  Messages added: %d\n", summary.MessagesAdded)
	_, _ = fmt.Fprintf(out, "  Messages updated: %d\n", summary.MessagesUpdated)
	if summary.Errors > 0 {
		_, _ = fmt.Fprintf(out, "  Errors: %d\n", summary.Errors)
	}
	if summary.RepairRan {
		_, _ = fmt.Fprintf(out, "  Message metadata repaired: %d\n", summary.MessageMetadataRepaired)
		_, _ = fmt.Fprintf(out, "  Attachments retagged from archive: %d\n", summary.AttachmentsRetagged)
		_, _ = fmt.Fprintf(out, "  Archived payloads not decoded: %d\n", summary.RepairUndecodable)
		_, _ = fmt.Fprintf(out, "  Derived metadata repair errors: %d\n", summary.RepairErrors)
	}
	_, _ = fmt.Fprintf(out, "  Media downloaded: %d\n", summary.MediaDownloaded)
	_, _ = fmt.Fprintf(out, "  Media pending: %d\n", summary.MediaPending)
	_, _ = fmt.Fprintf(out, "  Media skipped by policy: %d\n", summary.MediaSkipped)
}

func writeDiscordSyncIssues(out io.Writer, summary *discord.ImportSummary) {
	if summary == nil {
		return
	}
	for _, issue := range summary.CatalogIssues {
		label := "Discord catalog unavailable"
		switch issue.Scope {
		case discord.CatalogScopeGuildChannels:
			label = "Guild channel catalog unavailable"
		case discord.CatalogScopeGuildMembers:
			label = "Guild membership unavailable"
		case discord.CatalogScopeActiveThreads:
			label = "Active thread catalog unavailable"
		case discord.CatalogScopePublicArchive:
			label = "Public archived threads unavailable"
		case discord.CatalogScopePrivateArchive:
			label = "Private archived threads unavailable"
		}
		target := issue.GuildID
		if issue.ParentID != "" {
			target = issue.ParentID
			if issue.ParentName != "" {
				target = fmt.Sprintf("%s (%s)", issue.ParentName, issue.ParentID)
			}
		}
		_, _ = fmt.Fprintf(out, "  Warning: %s for %s (%s)\n", label, target, discordIssueStatus(issue.StatusCode, issue.DiscordCode, string(issue.Kind)))
	}
	for _, issue := range summary.ContainerIssues {
		target := issue.ContainerID
		if issue.Name != "" {
			target = fmt.Sprintf("%s (%s)", issue.Name, issue.ContainerID)
		}
		label := "Container unavailable"
		switch issue.Kind {
		case discord.ContainerIssueOwnerIDMissing:
			_, _ = fmt.Fprintf(out, "  Warning: Stub room requires your Discord user ID: %s: msgvault identity add --source-id %d <numeric-discord-user-id>\n", target, summary.SourceID)
			continue
		case discord.ContainerIssueAPI:
			label = "Container sync failed"
		case discord.ContainerIssueForbidden:
			label = "Container inaccessible"
		case discord.ContainerIssueUnknownChannel:
			label = "Container missing upstream"
		case discord.ContainerIssueHistoryHidden:
			label = "Container lists no messages, but archived ones still exist"
		}
		_, _ = fmt.Fprintf(out, "  Warning: %s: %s (%s)\n", label, target, discordIssueStatus(issue.StatusCode, issue.DiscordCode, string(issue.Kind)))
	}
}

func discordIssueStatus(statusCode, discordCode int, fallback string) string {
	parts := make([]string, 0, 2)
	if statusCode != 0 {
		parts = append(parts, fmt.Sprintf("HTTP %d", statusCode))
	}
	if discordCode != 0 {
		parts = append(parts, fmt.Sprintf("Discord code %d", discordCode))
	}
	if len(parts) == 0 {
		return fallback
	}
	return strings.Join(parts, ", ")
}

// importDiscordSource is the shared manual/scheduler production path. Task 11's
// daemon dispatcher calls this helper after applying its operation gate.
func importDiscordSource(
	ctx context.Context,
	st *store.Store,
	source *store.Source,
	deps discordCommandDeps,
	full bool,
	after time.Time,
	progress func(string),
) (*discord.ImportSummary, error) {
	if deps.conversationPolicySettings != nil {
		if err := refreshConversationPolicyForSync(ctx, st, deps.conversationPolicySettings, time.Now()); err != nil {
			return nil, err
		}
	}
	importer, err := newDiscordImporterForSource(st, source, deps)
	if err != nil {
		return nil, err
	}
	return importer.Import(ctx, discordImportOptions(source, deps, full, after, progress))
}

func init() {
	rootCmd.AddCommand(newSyncDiscordCmd(defaultDiscordCommandDeps()))
}
