package chatsync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/discord"
	"go.kenn.io/msgvault/internal/opserr"
	"go.kenn.io/msgvault/internal/store"
)

const sourceTypeDiscord = "discord"

// DiscordOptions selects a Discord guild and how much of it to sync.
type DiscordOptions struct {
	Guild string // ID, alias or name; empty means every active guild
	Full  bool
	After time.Time // exclusive lower bound
}

// SyncDiscord syncs guilds one after another. One failure does not stop the rest.
func (r Runner) SyncDiscord(ctx context.Context, options DiscordOptions) error {
	sources, err := resolveDiscordSyncSources(ctx, r.Store, options.Guild)
	if err != nil {
		return opserr.Invalid(err)
	}
	return runDiscordSources(ctx, sources, func(ctx context.Context, source *store.Source) error {
		label := discordSourceLabel(source)
		r.printf("Syncing Discord guild: %s\n", label)
		summary, err := r.ImportDiscord(ctx, source, options)
		writeDiscordSyncIssues(r.Out, summary)
		if err != nil {
			return err
		}
		writeDiscordSyncSummary(r.Out, label, summary)
		return nil
	})
}

// ImportDiscord syncs one guild for a manual command or a scheduled job.
func (r Runner) ImportDiscord(ctx context.Context, source *store.Source, options DiscordOptions) (*discord.ImportSummary, error) {
	if err := r.RefreshPolicy(ctx); err != nil {
		return nil, err
	}
	importer, err := r.discordImporter(source)
	if err != nil {
		return nil, err
	}
	return importer.Import(ctx, r.discordImportOptions(source, options))
}

// BackfillDiscordMedia refreshes attachment metadata and retries pending media.
func (r Runner) BackfillDiscordMedia(ctx context.Context, guild string, onlyIncomplete bool) error {
	sources, err := ResolveDiscordSources(ctx, r.Store, guild)
	if err != nil {
		return opserr.Invalid(err)
	}
	return runDiscordSources(ctx, sources, func(ctx context.Context, source *store.Source) error {
		summary, err := r.backfillDiscordSourceMedia(ctx, source, onlyIncomplete)
		r.printf("Discord media backfill: %s\n", discordSourceLabel(source))
		r.printf("  Messages processed: %d\n", summary.MessagesProcessed)
		r.printf("  Downloaded: %d\n", summary.Downloaded)
		r.printf("  Pending: %d\n", summary.Pending)
		r.printf("  Skipped: %d\n", summary.Skipped)
		r.printf("  Unrecoverable: %d\n", summary.Unrecoverable)
		if summary.MembershipUnavailable {
			r.printf("  Guild membership unavailable: participant-limited media stayed skipped\n")
		}
		writeDiscordMediaWarnings(r.Out, summary.Warnings)
		return err
	})
}

func matchesDiscordSourceAliasOrDisplayName(source *store.Source, selector string) bool {
	return (source.Alias != "" && strings.EqualFold(source.Alias, selector)) ||
		(source.DisplayName.Valid && strings.EqualFold(source.DisplayName.String, selector))
}

// ResolveDiscordSources returns the guilds selector names, or every registered
// guild, including retired ones.
func ResolveDiscordSources(ctx context.Context, st *store.Store, selector string) ([]*store.Source, error) {
	sources, err := st.ListSourcesContext(ctx, sourceTypeDiscord)
	if err != nil {
		return nil, fmt.Errorf("list Discord sources: %w", err)
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].ID < sources[j].ID })
	if selector == "" {
		if len(sources) == 0 {
			return nil, errors.New("no Discord guilds are registered; run 'msgvault add-discord' first")
		}
		return sources, nil
	}

	for _, source := range sources {
		if source.Identifier == selector {
			return []*store.Source{source}, nil
		}
	}
	var matches []*store.Source
	for _, source := range sources {
		if matchesDiscordSourceAliasOrDisplayName(source, selector) {
			matches = append(matches, source)
		}
	}
	switch len(matches) {
	case 0:
		return nil, fmt.Errorf("discord guild %q is not registered", selector)
	case 1:
		return matches, nil
	default:
		return nil, fmt.Errorf("discord guild name %q is ambiguous; use a guild ID", selector)
	}
}

// resolveDiscordSyncSources keeps retired archive sources available to
// history-oriented commands while preventing provider sync from reopening
// them.
func resolveDiscordSyncSources(ctx context.Context, st *store.Store, selector string) ([]*store.Source, error) {
	sources, err := st.ListSourcesContext(ctx, sourceTypeDiscord)
	if err != nil {
		return nil, fmt.Errorf("list Discord sources: %w", err)
	}
	sort.Slice(sources, func(i, j int) bool { return sources[i].ID < sources[j].ID })
	if selector == "" {
		if len(sources) == 0 {
			return nil, errors.New("no Discord guilds are registered; run 'msgvault add-discord' first")
		}
		active := activeSources(sources)
		if len(active) == 0 {
			return nil, fmt.Errorf("no active Discord guilds are registered: %w", store.ErrSourceRetired)
		}
		return active, nil
	}

	for _, source := range sources {
		if source.Identifier != selector {
			continue
		}
		if source.MergedIntoSourceID != 0 {
			return nil, fmt.Errorf("discord guild %q is retired: %w", selector, store.ErrSourceRetired)
		}
		return []*store.Source{source}, nil
	}

	var matches, activeMatches []*store.Source
	for _, source := range sources {
		if matchesDiscordSourceAliasOrDisplayName(source, selector) {
			matches = append(matches, source)
			if source.MergedIntoSourceID == 0 {
				activeMatches = append(activeMatches, source)
			}
		}
	}
	switch len(activeMatches) {
	case 0:
		if len(matches) > 0 {
			return nil, fmt.Errorf("discord guild %q is retired: %w", selector, store.ErrSourceRetired)
		}
		return nil, fmt.Errorf("discord guild %q is not registered", selector)
	case 1:
		return activeMatches, nil
	default:
		return nil, fmt.Errorf("discord guild name %q is ambiguous; use a guild ID", selector)
	}
}

func discordSourceLabel(source *store.Source) string {
	if source.DisplayName.Valid && source.DisplayName.String != "" {
		return fmt.Sprintf("%s (%s)", source.DisplayName.String, source.Identifier)
	}
	return source.Identifier
}

func (r Runner) discordClient(source *store.Source) (*discord.Client, error) {
	record, err := discord.NewTokenManager(r.Config.TokensDir()).Resolve(source.OAuthApp.String)
	if err != nil {
		return nil, fmt.Errorf("resolve Discord credential for %s: %w", discordSourceLabel(source), err)
	}
	client, err := discord.NewClient(r.DiscordAPIURL, record.AccessToken())
	if err != nil {
		return nil, fmt.Errorf("configure Discord client for %s: %w", discordSourceLabel(source), err)
	}
	return client, nil
}

func (r Runner) discordImporter(source *store.Source) (*discord.Importer, error) {
	client, err := r.discordClient(source)
	if err != nil {
		return nil, err
	}
	return discord.NewImporter(r.Store, client), nil
}

func (r Runner) discordImportOptions(source *store.Source, options DiscordOptions) discord.ImportOptions {
	provider := r.Config.Discord
	policy := provider.MediaPolicy(source.Identifier)
	return discord.ImportOptions{
		GuildID:          source.Identifier,
		GuildConfig:      provider.Guilds[source.Identifier],
		AttachmentsDir:   r.Config.AttachmentsDir(),
		MaxMediaBytes:    policy.MaxBytes,
		MediaPolicy:      policy,
		EditRescanWindow: provider.EditRescanWindow,
		After:            options.After,
		Full:             options.Full,
		Progress:         func(line string) { r.printf("%s\n", line) },
	}
}

// ParseDiscordAfter reads a YYYY-MM-DD or RFC3339 lower bound.
func ParseDiscordAfter(value string) (time.Time, error) {
	if value == "" {
		return time.Time{}, nil
	}
	if parsed, err := time.Parse(time.RFC3339, value); err == nil {
		return parsed, nil
	}
	parsed, err := time.Parse("2006-01-02", value)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid --after %q (expected YYYY-MM-DD or RFC3339): %w", value, err)
	}
	return parsed, nil
}

func runDiscordSources(
	ctx context.Context,
	sources []*store.Source,
	run func(context.Context, *store.Source) error,
) error {
	var errs []error
	for _, source := range sources {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			break
		}
		if err := run(ctx, source); err != nil {
			errs = append(errs, fmt.Errorf("discord guild %s: %w", source.Identifier, err))
		}
	}
	return errors.Join(errs...)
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

type discordMediaBackfillSummary struct {
	MessagesProcessed int64
	Downloaded        int64
	Pending           int64
	Skipped           int64
	Unrecoverable     int64
	// MembershipUnavailable records that the guild's member count could not be
	// read, so every participant-limited attachment stayed excluded.
	MembershipUnavailable bool
	Warnings              map[discordMediaWarningKind]int64
}

type discordMediaWarningKind string

const (
	discordMediaWarningTooLarge      discordMediaWarningKind = "too_large"
	discordMediaWarningInvalidURL    discordMediaWarningKind = "invalid_url"
	discordMediaWarningDownload      discordMediaWarningKind = "download"
	discordMediaWarningRedirect      discordMediaWarningKind = "redirect"
	discordMediaWarningStorage       discordMediaWarningKind = "storage"
	discordMediaWarningRefresh       discordMediaWarningKind = "refresh"
	discordMediaWarningUnrecoverable discordMediaWarningKind = "unrecoverable"
	discordMediaWarningCanceled      discordMediaWarningKind = "canceled"
	discordMediaWarningOther         discordMediaWarningKind = "other"
)

func (r Runner) backfillDiscordSourceMedia(ctx context.Context, source *store.Source, onlyIncomplete bool) (discordMediaBackfillSummary, error) {
	summary := discordMediaBackfillSummary{Warnings: make(map[discordMediaWarningKind]int64)}
	client, err := r.discordClient(source)
	if err != nil {
		return summary, err
	}
	provider := r.Config.Discord
	policy := provider.MediaPolicy(source.Identifier)
	archiver, err := discord.NewMediaArchiver(r.Store, client, r.Config.AttachmentsDir(), policy.MaxBytes)
	if err != nil {
		return summary, fmt.Errorf("configure Discord media archiver: %w", err)
	}
	archiver.SetPolicy(policy, attachmentpolicy.Conversation{Type: "channel"})
	// Archived channel membership undercounts an ordinary Discord channel: only
	// the message authors seen so far are persisted. Evaluating the guild's own
	// count alongside it keeps the participant threshold from admitting on
	// backfill exactly the media sync excluded.
	guildParticipants, membershipErr := discord.GuildParticipantFloor(ctx, client, source.Identifier, policy)
	if membershipErr != nil {
		summary.MembershipUnavailable = true
	}
	// Archive the lookup outcome before selecting messages: purge must see an
	// unreadable roster as unresolved rather than trust a stale count, and a
	// readable one has to reconcile the archived floor before retry selection
	// decides which skips the current membership releases.
	if err := discord.NewImporter(r.Store, client).ArchiveGuildMembership(ctx,
		source.ID, guildParticipants, membershipErr,
	); err != nil {
		return summary, fmt.Errorf("archive Discord guild membership: %w", err)
	}
	var messages []store.DiscordAttachmentMessage
	if onlyIncomplete {
		messages, err = r.Store.ListDiscordRetryableAttachmentMessages(ctx, source.ID, policy)
	} else {
		messages, err = r.Store.ListDiscordAttachmentMessages(ctx, source.ID)
	}
	if err != nil {
		return summary, fmt.Errorf("list Discord media messages: %w", err)
	}
	messages, err = includedDiscordMediaMessages(ctx, r.Store, source.ID, provider.Guilds[source.Identifier], messages)
	if err != nil {
		return summary, err
	}
	var errs []error
	contextErrorRecorded := false
	for _, message := range messages {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
			contextErrorRecorded = true
			break
		}
		archiver.SetPolicy(policy, attachmentpolicy.Conversation{
			Type:             message.ConversationType,
			ParticipantCount: max(message.ParticipantCount, guildParticipants),
		})
		result, backfillErr := archiver.BackfillMessage(
			ctx, message.MessageID, message.ChatID, message.SourceMessageID,
		)
		summary.MessagesProcessed++
		if backfillErr != nil {
			errs = append(errs, fmt.Errorf("backfill archived message %s: %w", message.SourceMessageID, backfillErr))
			continue
		}
		for _, item := range result.Items {
			switch item.Outcome {
			case discord.MediaDownloaded:
				summary.Downloaded++
			case discord.MediaPending:
				summary.Pending++
			case discord.MediaSkipped:
				summary.Skipped++
			case discord.MediaUnrecoverable:
				summary.Unrecoverable++
			}
			if item.Err != nil {
				summary.Warnings[classifyDiscordMediaWarning(item.Err)]++
			}
		}
	}
	if !contextErrorRecorded {
		if err := ctx.Err(); err != nil {
			errs = append(errs, err)
		}
	}
	return summary, errors.Join(errs...)
}

// includedDiscordMediaMessages keeps the messages whose channel passes the
// guild's include and exclude filters, using the same rules as sync.
func includedDiscordMediaMessages(
	ctx context.Context,
	st *store.Store,
	sourceID int64,
	guild config.DiscordGuildConfig,
	messages []store.DiscordAttachmentMessage,
) ([]store.DiscordAttachmentMessage, error) {
	if len(guild.Include) == 0 && len(guild.Exclude) == 0 {
		return messages, nil
	}
	included := make(map[string]bool)
	for _, message := range messages {
		included[message.ChatID] = false
	}
	metadata, err := st.ConversationMetadataBatchContext(ctx, sourceID, slices.Collect(maps.Keys(included)))
	if err != nil {
		return nil, fmt.Errorf("load Discord channel metadata: %w", err)
	}
	for channelID := range included {
		included[channelID] = discord.StoredContainerIncluded(guild, channelID, metadata[channelID])
	}
	return slices.DeleteFunc(messages, func(message store.DiscordAttachmentMessage) bool {
		return !included[message.ChatID]
	}), nil
}

func classifyDiscordMediaWarning(err error) discordMediaWarningKind {
	switch {
	case errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return discordMediaWarningCanceled
	case errors.Is(err, discord.ErrMediaTooLarge):
		return discordMediaWarningTooLarge
	case errors.Is(err, discord.ErrInvalidMediaURL):
		return discordMediaWarningInvalidURL
	case errors.Is(err, discord.ErrMediaRedirect):
		return discordMediaWarningRedirect
	case errors.Is(err, discord.ErrMediaDownload):
		return discordMediaWarningDownload
	case errors.Is(err, discord.ErrMediaStorage):
		return discordMediaWarningStorage
	case errors.Is(err, discord.ErrMediaRefresh):
		return discordMediaWarningRefresh
	case errors.Is(err, discord.ErrMediaUnrecoverable):
		return discordMediaWarningUnrecoverable
	default:
		return discordMediaWarningOther
	}
}

func writeDiscordMediaWarnings(out io.Writer, warnings map[discordMediaWarningKind]int64) {
	total := int64(0)
	for _, count := range warnings {
		total += count
	}
	if total == 0 {
		return
	}
	_, _ = fmt.Fprintf(out, "  Attachment warnings: %d\n", total)
	for _, item := range []struct {
		kind  discordMediaWarningKind
		label string
	}{
		{discordMediaWarningTooLarge, "Size cap exceeded"},
		{discordMediaWarningInvalidURL, "Invalid source URL"},
		{discordMediaWarningRedirect, "Redirect refused"},
		{discordMediaWarningDownload, "Download failed"},
		{discordMediaWarningStorage, "Storage failed"},
		{discordMediaWarningRefresh, "Refresh unavailable"},
		{discordMediaWarningUnrecoverable, "Attachment unrecoverable"},
		{discordMediaWarningCanceled, "Canceled"},
		{discordMediaWarningOther, "Other attachment error"},
	} {
		if count := warnings[item.kind]; count > 0 {
			_, _ = fmt.Fprintf(out, "    %s: %d\n", item.label, count)
		}
	}
}
