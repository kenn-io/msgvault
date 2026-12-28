package discord

import (
	"bufio"
	"bytes"
	"context"
	"database/sql"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/roomretention"
	"go.kenn.io/msgvault/internal/store"
)

const (
	sourceTypeDiscord = "discord"
	discordPageSize   = 100
)

// ImportOptions controls one guild import. After is an exclusive lower time
// bound; it is converted once to the exact lowest snowflake in that
// millisecond and held fixed for every container in the run.
type ImportOptions struct {
	// SourceID pins an existing source; it is not recreated after a purge.
	SourceID int64
	// PublicChannels selects exact parent IDs and excludes private threads.
	// Nil retains standalone selection; non-nil empty collects nothing.
	// Containers absent from the refreshed catalog pause instead of using
	// historical membership/visibility evidence to fetch them. A selected
	// parent the guild no longer lists is reported as a non-fatal
	// unknown_channel catalog issue.
	PublicChannels   []string
	GuildID          string
	GuildConfig      config.DiscordGuildConfig
	AttachmentsDir   string
	MaxMediaBytes    int64
	MediaPolicy      attachmentpolicy.Policy
	EditRescanWindow time.Duration
	After            time.Time
	Full             bool
	Progress         func(string)
}

// ImportSummary reports automatic archive repair, durable core work, and
// best-effort media outcomes.
type ImportSummary struct {
	Duration                time.Duration
	SourceID                int64
	SyncRunID               int64
	RepairRan               bool
	ContainersProcessed     int64
	Errors                  int64
	MessagesProcessed       int64
	MessagesAdded           int64
	MessagesUpdated         int64
	MessageMetadataRepaired int64
	AttachmentsRetagged     int64
	RepairUndecodable       int64
	RepairErrors            int64
	MediaDownloaded         int64
	MediaPending            int64
	MediaSkipped            int64
	CatalogIssues           []CatalogIssue
	ContainerIssues         []ContainerIssue
	processedMessageIDs     map[string]struct{}
	failedChannels          map[string]struct{}
}

// ContainerIssueKind classifies a message-container scan that was skipped
// without failing the guild import. Values are provider-stable and do not
// retain upstream response text.
type ContainerIssueKind string

const (
	ContainerIssueOwnerIDMissing ContainerIssueKind = "owner_id_missing"
	ContainerIssueAPI            ContainerIssueKind = "api"
	ContainerIssueForbidden      ContainerIssueKind = "forbidden"
	ContainerIssueUnknownChannel ContainerIssueKind = "unknown_channel"
	// ContainerIssueHistoryHidden has no status, because Discord reported no error.
	ContainerIssueHistoryHidden ContainerIssueKind = "history_hidden"
)

// ContainerIssue is the sanitized access diagnostic for one skipped channel,
// thread, or forum post. It intentionally contains no raw error or URL.
type ContainerIssue struct {
	ContainerID string
	Name        string
	Kind        ContainerIssueKind
	StatusCode  int
	DiscordCode int
}

// Importer ingests one Discord guild through the shared store and sync-run
// lifecycle.
type Importer struct {
	store    *store.Store
	api      API
	pageSize int
	now      func() time.Time
	// channelNames holds the current run's guild channel names by ID.
	channelNames map[string]string
	owners       map[string]bool
	retention    conversationpolicy.Tier
	// resumeLoaded is a test hook run after resume state loads and before
	// the run starts, where a concurrent purge must not interleave.
	resumeLoaded func(sourceID int64)
}

// NewImporter constructs the provider orchestration layer.
func NewImporter(st *store.Store, api API) *Importer {
	return &Importer{store: st, api: api, pageSize: discordPageSize, now: time.Now}
}

// Import discovers a guild catalog, resumes independent container cursors,
// persists complete pages, and publishes state only after the whole guild is
// successful.
func (imp *Importer) Import(ctx context.Context, opts ImportOptions) (summary *ImportSummary, retErr error) {
	started := time.Now()
	if imp == nil || imp.store == nil {
		return nil, errors.New("discord importer store is required")
	}
	if imp.api == nil {
		return nil, errors.New("discord importer API is required")
	}
	if opts.GuildID == "" {
		return nil, errors.New("discord guild ID is required")
	}
	if imp.pageSize <= 0 || imp.pageSize > discordPageSize {
		return nil, fmt.Errorf("invalid Discord importer page size %d", imp.pageSize)
	}

	var source *store.Source
	var err error
	if opts.SourceID == 0 {
		source, err = imp.store.GetOrCreateSourceContext(ctx, sourceTypeDiscord, opts.GuildID)
	} else {
		source, err = imp.store.GetSourceByIDContext(ctx, opts.SourceID)
		if err == nil && (source.SourceType != sourceTypeDiscord || source.Identifier != opts.GuildID) {
			err = errors.New("discord source does not match the credential guild")
		}
	}
	if err != nil {
		return nil, fmt.Errorf("get Discord source: %w", err)
	}
	summary = &ImportSummary{
		SourceID:            source.ID,
		processedMessageIDs: make(map[string]struct{}),
		failedChannels:      make(map[string]struct{}),
	}
	if opts.PublicChannels != nil {
		if len(opts.PublicChannels) == 0 {
			return summary, nil
		}
		opts.GuildConfig.Include = slices.Clone(opts.PublicChannels)
	}
	// Own the source before reading resume state: a purge that commits after
	// this read would otherwise be undone by checkpointing the stale state.
	execution, err := imp.store.AcquireSyncExecutionContext(ctx, source.ID)
	if err != nil {
		return summary, fmt.Errorf("acquire Discord sync execution: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, execution.Release()) }()
	lowerBound := ""
	if !opts.After.IsZero() {
		lowerBound, err = SnowflakeFromTimestamp(opts.After)
		if err != nil {
			return nil, fmt.Errorf("convert Discord after bound: %w", err)
		}
	}
	defer func() {
		summary.Duration = time.Since(started)
	}()
	if lowerBound == "" {
		// The automatic pass scans the complete source. Defer it for bounded
		// imports so --after leaves earlier archive rows untouched.
		repairSummary, repairRan, repairErr := rederive.RunIfStale(
			ctx, imp.store, sourceTypeDiscord, opts.GuildID, source.ID, opts.Progress,
		)
		summary.RepairRan = repairRan
		if repairSummary != nil {
			summary.MessageMetadataRepaired = repairSummary.MessageMetadataRewritten
			summary.AttachmentsRetagged = repairSummary.AttachmentsTagged
			summary.RepairUndecodable = repairSummary.Undecodable
			summary.RepairErrors = repairSummary.Errors
		}
		if repairErr != nil {
			return summary, fmt.Errorf("repair Discord derived metadata: %w", repairErr)
		}
	}
	state, hadBaseline, stateErr := imp.initialState(ctx, source.ID, opts.Full, lowerBound)
	if stateErr != nil {
		return summary, stateErr
	}
	if state == nil {
		state = NewSyncState()
		state.Full = opts.Full
		state.LowerBound = lowerBound
	}

	if imp.resumeLoaded != nil {
		imp.resumeLoaded(source.ID)
	}
	syncID, err := execution.StartSyncContext(ctx, sourceTypeDiscord, "")
	if err != nil {
		return summary, fmt.Errorf("start Discord sync: %w", err)
	}
	scoped := *imp
	scoped.store = imp.store.ScopedToSync(source.ID, syncID)
	imp = &scoped
	summary.SyncRunID = syncID
	completed := false
	defer func() {
		if completed || retErr == nil {
			return
		}
		checkpoint := imp.checkpoint(state, summary)
		if failErr := imp.store.InterruptSyncWithCheckpoint(ctx, syncID, retErr, checkpoint); failErr != nil {
			retErr = errors.Join(retErr, fmt.Errorf("finalize Discord sync run: %w", failErr))
		}
	}()
	// Publish inherited retry state before any remote discovery. StartSync makes
	// this run the authoritative resumption candidate, so leaving cursor_before
	// empty here could hide the previous failed checkpoint after a hard exit.
	if err := imp.saveCheckpoint(ctx, syncID, state, summary); err != nil {
		return summary, err
	}
	guild, err := imp.api.Guild(ctx, opts.GuildID)
	if err != nil {
		return summary, fmt.Errorf("discover Discord guild %s: %w", opts.GuildID, err)
	}
	if guild.ID != "" && guild.ID != opts.GuildID {
		return summary, fmt.Errorf("discover Discord guild %s: response identified guild %s", opts.GuildID, guild.ID)
	}
	if guild.Name != "" {
		if err := imp.store.UpdateSourceDisplayNameContext(ctx, source.ID, guild.Name); err != nil {
			if !errors.Is(err, store.ErrSourceSettingsInvalid) {
				return summary, fmt.Errorf("update Discord guild name: %w", err)
			}
			slog.WarnContext(ctx,
				"Discord guild display name conflicts with another source selector; keeping current name",
				"source_id", source.ID,
			)
		}
	}

	knownParents := make(map[string]string)
	if len(opts.GuildConfig.Include) > 0 {
		metadata, err := imp.store.ConversationMetadataBatchContext(ctx, source.ID, opts.GuildConfig.Include)
		if err != nil {
			return summary, fmt.Errorf("load selected Discord container metadata: %w", err)
		}
		for id, value := range metadata {
			if parent, ok := storedContainerParent(value); ok && parent != "" {
				knownParents[id] = parent
			}
		}
	}
	catalog, catalogErr := discoverCatalog(
		ctx, imp.api, opts.GuildID, opts.GuildConfig, state.ThreadCatalog, catalogScan{
			full:         opts.Full || !hadBaseline || opts.PublicChannels != nil,
			publicOnly:   opts.PublicChannels != nil,
			knownParents: knownParents,
		},
	)
	summary.CatalogIssues = append(summary.CatalogIssues, catalog.Issues...)
	for _, issue := range catalog.Issues {
		if !issue.Fatal && issue.Kind == CatalogIssueAPI && issue.Selected {
			if err := imp.recordChannelFailure(ctx, syncID, issue.ParentID, issue.ParentName, issue.Err, summary); err != nil {
				return summary, err
			}
		}
	}
	if catalogErr != nil {
		return summary, fmt.Errorf("discover Discord catalog: %w", catalogErr)
	}
	imp.channelNames = catalog.channelNames
	imp.owners = nil

	var media *MediaArchiver
	if opts.AttachmentsDir != "" {
		media, err = NewMediaArchiver(imp.store, imp.api, opts.AttachmentsDir, opts.MaxMediaBytes)
		if err != nil {
			return summary, fmt.Errorf("configure Discord media archiver: %w", err)
		}
	}
	repairLower, err := imp.repairLowerBound(lowerBound, opts.Full, opts.EditRescanWindow)
	if err != nil {
		return summary, err
	}

	containerState := state
	if opts.PublicChannels != nil {
		// Retain the durable cursors, but do not let missing catalog entries
		// re-enter this run using yesterday's access metadata. Public discovery
		// exhausts the selected parents' archive pages so unfinished backfills
		// and repairs remain reachable with freshly verified thread scope.
		containerState = NewSyncState()
	}
	containers, err := imp.importerContainers(ctx,
		source.ID, catalog.Containers, containerState, opts.GuildID, opts.GuildConfig,
		repairLower, opts.Full,
	)
	if err != nil {
		return summary, err
	}
	// Resolve the floor before staging: the archived catalog has to record the
	// membership this run's media policy is about to be evaluated against, so
	// purge and retry selection later reach the same verdict sync did.
	settings, err := imp.store.ConversationPolicySettingsContext(ctx)
	if err != nil {
		return summary, fmt.Errorf("read Discord conversation policy: %w", err)
	}
	floor := guildFloor{}
	if media != nil || opts.MediaPolicy.MaxParticipants > 0 || settings.MaxParticipants[sourceTypeDiscord] > 0 {
		floorOpts := opts
		if floorOpts.MediaPolicy.MaxParticipants == 0 {
			floorOpts.MediaPolicy.MaxParticipants = settings.MaxParticipants[sourceTypeDiscord]
		}
		floor = imp.guildParticipantFloor(ctx, floorOpts, summary)
		// The floor is guild-wide, so its outcome lands on every conversation of
		// the guild before staging rewrites this run's containers: purge and
		// backfill then see the same resolved (or unresolved) membership.
		if err := imp.archiveGuildFloor(ctx, source.ID, floor); err != nil {
			return summary, err
		}
	}
	staged, err := imp.stageCatalogContainers(ctx, source.ID, containers, state, floor)
	if err != nil {
		return summary, err
	}
	conversationIDs, err := imp.store.ListConversationIDsContext(ctx, source.ID)
	if err != nil {
		return summary, err
	}
	if _, err := imp.store.RefreshConversationPolicyIfNeeded(ctx, conversationIDs, time.Now()); err != nil {
		return summary, err
	}
	state.ThreadCatalog = catalog.ThreadCatalog
	if err := imp.saveCheckpoint(ctx, syncID, state, summary); err != nil {
		return summary, err
	}
	for _, container := range containers {
		if err := ctx.Err(); err != nil {
			return summary, err
		}
		if media != nil {
			media.SetPolicy(opts.MediaPolicy, attachmentpolicy.Conversation{
				Type:             discordConversationType,
				ParticipantCount: max(container.Channel.MemberCount, floor.count),
			})
		}
		issueCount := len(summary.ContainerIssues)
		if err := imp.importContainer(
			ctx, source.ID, syncID, container, staged[container.Channel.ID], lowerBound, state, summary, media,
			repairLower, opts.Full,
		); err != nil {
			return summary, fmt.Errorf("import Discord container %s: %w", container.Channel.ID, err)
		}
		if len(summary.ContainerIssues) == issueCount || summary.ContainerIssues[len(summary.ContainerIssues)-1].Kind != ContainerIssueAPI {
			summary.ContainersProcessed++
		}
		if opts.Progress != nil {
			opts.Progress(fmt.Sprintf("Discord container %s: %d messages", container.Channel.ID, summary.MessagesProcessed))
		}
	}

	if err := imp.resolveDeferredReplies(ctx, source.ID); err != nil {
		return summary, err
	}
	if _, err := imp.store.RefreshConversationPolicyIfNeeded(ctx, conversationIDs, time.Now()); err != nil {
		return summary, err
	}
	if err := imp.store.RecomputeConversationStatsContext(ctx, source.ID); err != nil {
		return summary, fmt.Errorf("recompute Discord conversation stats: %w", err)
	}
	finalState, err := state.Marshal()
	if err != nil {
		return summary, err
	}
	if err := imp.store.CompleteSyncContext(ctx, syncID, finalState); err != nil {
		return summary, fmt.Errorf("complete Discord sync: %w", err)
	}
	completed = true
	return summary, nil
}

// guildFloor is the guild-wide membership one run evaluates every container's
// media against. Known separates a count Discord answered with from the
// fail-closed substitute an unreadable one produces: the substitute governs
// this run's downloads but is not membership, so it is never archived as such;
// unreadable records that the lookup was made and failed, which is archived
// as an unresolved roster. A known zero means no participant limit is
// configured and no floor was requested, which is also nothing to archive.
type guildFloor struct {
	count      int
	known      bool
	unreadable bool
}

// archivable reports whether the floor carries a lookup outcome worth
// recording: a count Discord answered with, or the fact that it did not.
func (f guildFloor) archivable() bool {
	return f.unreadable || (f.known && f.count > 0)
}

// guildFloorFromLookup classifies one guild membership lookup outcome.
func guildFloorFromLookup(count int, lookupErr error) guildFloor {
	if lookupErr != nil {
		return guildFloor{count: count, unreadable: true}
	}
	return guildFloor{count: count, known: true}
}

// guildParticipantFloor resolves the guild membership every container in this
// run evaluates media policy against, once per run rather than once per
// container. An unreadable count restricts media instead of failing the guild
// import: the core message archive is durable work that a media lookup must not
// cost, and the resulting exclusions are retryable by a later run or backfill.
func (imp *Importer) guildParticipantFloor(
	ctx context.Context, opts ImportOptions, summary *ImportSummary,
) guildFloor {
	count, err := GuildParticipantFloor(ctx, imp.api, opts.GuildID, opts.MediaPolicy)
	if err != nil {
		issue := newCatalogIssue(CatalogScopeGuildMembers, opts.GuildID, "", err)
		issue.Fatal = false
		summary.CatalogIssues = append(summary.CatalogIssues, issue)
	}
	return guildFloorFromLookup(count, err)
}

// ArchiveGuildMembership records the outcome of one guild membership lookup on
// every conversation of the source, so purge and later runs evaluate the same
// membership the caller did. The floor is guild-wide, which is why it lands on
// every conversation rather than only those the caller touched. A readable
// count reconciles each conversation's archived floor and clears the unknown
// marker; an unreadable one (lookupErr != nil) marks every roster unresolved
// and keeps the last counts for reference. A count of zero without an error
// means no lookup was made, and nothing is rewritten.
func (imp *Importer) ArchiveGuildMembership(ctx context.Context, sourceID int64, count int, lookupErr error) error {
	return imp.archiveGuildFloor(ctx, sourceID, guildFloorFromLookup(count, lookupErr))
}

type stagedContainer struct {
	conversationID   int64
	hasAccessMarkers bool
}

func (imp *Importer) archiveGuildFloor(ctx context.Context, sourceID int64, floor guildFloor) error {
	if !floor.archivable() {
		return nil
	}
	rows, err := imp.store.ListConversationMetadataContext(ctx, sourceID)
	if err != nil {
		return err
	}
	type metadataUpdate struct {
		conversationID int64
		metadata       sql.NullString
	}
	var updates []metadataUpdate
	for _, row := range rows {
		next, changed, err := reconcileArchivedFloorMetadata(row.Metadata, floor)
		if err != nil {
			return fmt.Errorf("archive guild membership for conversation %d: %w", row.ID, err)
		}
		if changed {
			updates = append(updates, metadataUpdate{conversationID: row.ID, metadata: next})
		}
	}
	if len(updates) == 0 {
		return nil
	}
	return imp.store.WithSourceWriteTxContext(ctx, sourceID, func(ctx context.Context) error {
		for _, update := range updates {
			if err := imp.store.SetConversationMetadataContext(ctx, update.conversationID, update.metadata); err != nil {
				return fmt.Errorf("archive guild membership for conversation %d: %w", update.conversationID, err)
			}
		}
		return nil
	})
}

// stageCatalogContainers makes every discovered container recoverable before
// publishing archive watermarks that can page past it. Conversation metadata
// and an empty per-container state entry together form the durable catalog.
func (imp *Importer) stageCatalogContainers(ctx context.Context,
	sourceID int64, containers []importerContainer, state *SyncState, floor guildFloor,
) (map[string]stagedContainer, error) {
	staged := make(map[string]stagedContainer, len(containers))
	if len(containers) == 0 {
		return staged, nil
	}
	ids := make([]string, len(containers))
	mappedMetadata := make([]jsontext.Value, len(containers))
	for i, container := range containers {
		if container.Channel.ID == "" {
			return nil, errors.New("catalog container has an empty ID")
		}
		ids[i] = container.Channel.ID
		if !container.preserveMetadata {
			mapped, err := mapConversation(&container.Channel)
			if err != nil {
				return nil, fmt.Errorf("stage Discord container %s: %w", container.Channel.ID, err)
			}
			mappedMetadata[i] = mapped.Metadata
		}
	}
	existingMetadata, err := imp.store.ConversationMetadataBatchContext(ctx, sourceID, ids)
	if err != nil {
		return nil, fmt.Errorf("stage Discord catalog metadata: %w", err)
	}
	// A new room gets its first policy tier under the exclusive policy lock,
	// which the source transaction's shared lock would block. Create new
	// rooms first; the transaction then updates every room under the shared
	// lock.
	for _, container := range containers {
		if _, exists := existingMetadata[container.Channel.ID]; exists {
			continue
		}
		if _, err := imp.store.EnsureConversationWithTypeContext(ctx,
			sourceID, container.Channel.ID, discordConversationType, container.Channel.Name,
		); err != nil {
			return nil, fmt.Errorf("stage Discord container %s: create conversation: %w", container.Channel.ID, err)
		}
	}
	if err := imp.store.WithSourceWriteTxContext(ctx, sourceID, func(ctx context.Context) error {
		for i, container := range containers {
			conversationID, err := imp.store.EnsureConversationWithTypeContext(ctx,
				sourceID, container.Channel.ID, discordConversationType, container.Channel.Name,
			)
			if err != nil {
				return fmt.Errorf("stage Discord container %s: ensure conversation: %w", container.Channel.ID, err)
			}
			stored := existingMetadata[container.Channel.ID]
			hasMarkers := metadataHasAccessMarkers(stored)
			// A preserved container keeps its archived metadata; its floor was
			// already reconciled guild-wide before staging.
			if !container.preserveMetadata {
				next, nextHasMarkers, changed, err := mergeCatalogMetadata(mappedMetadata[i], stored, floor)
				if err != nil {
					return fmt.Errorf("stage Discord container %s: %w", container.Channel.ID, err)
				}
				hasMarkers = nextHasMarkers
				if changed {
					if err := imp.store.SetConversationMetadataContext(ctx, conversationID, next); err != nil {
						return fmt.Errorf("stage Discord container %s: %w", container.Channel.ID, err)
					}
				}
			}
			staged[container.Channel.ID] = stagedContainer{
				conversationID:   conversationID,
				hasAccessMarkers: hasMarkers,
			}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	for _, container := range containers {
		if _, exists := state.Containers[container.Channel.ID]; !exists {
			state.Containers[container.Channel.ID] = ContainerState{}
		}
	}
	return staged, nil
}

func (imp *Importer) initialState(ctx context.Context, sourceID int64, full bool, lowerBound string) (*SyncState, bool, error) {
	state := NewSyncState()
	state.Full = full
	state.LowerBound = lowerBound
	hadBaseline := false
	if !full {
		last, err := imp.store.GetLastSuccessfulSyncContext(ctx, sourceID)
		switch {
		case err == nil:
			hadBaseline = true
			if last.CursorAfter.Valid {
				state, err = LoadSyncState(last.CursorAfter.String)
				if err != nil {
					return nil, hadBaseline, fmt.Errorf("load last successful Discord sync state: %w", err)
				}
				state.Full = full
				state.LowerBound = lowerBound
			}
		case errors.Is(err, store.ErrSyncRunNotFound):
		case err != nil:
			return nil, false, fmt.Errorf("load last successful Discord sync: %w", err)
		}
	}

	checkpoint, err := imp.store.GetLatestCheckpointedSyncContext(ctx, sourceID)
	switch {
	case err == nil:
		if checkpoint.CursorBefore.Valid {
			newer, loadErr := LoadSyncState(checkpoint.CursorBefore.String)
			if loadErr != nil {
				if full {
					return state, false, nil
				}
				return nil, hadBaseline, fmt.Errorf("load latest Discord checkpoint: %w", loadErr)
			}
			if newer.CompatibleRun(full, lowerBound) {
				if full {
					state = newer
				} else if mergeErr := state.Merge(newer); mergeErr != nil {
					return nil, hadBaseline, fmt.Errorf("merge latest Discord checkpoint: %w", mergeErr)
				}
			}
		}
	case errors.Is(err, store.ErrSyncRunNotFound):
	case err != nil:
		return nil, hadBaseline, fmt.Errorf("load latest Discord checkpoint: %w", err)
	}
	return state, hadBaseline, nil
}

type importerContainer struct {
	CatalogContainer

	preserveMetadata bool
}

func (imp *Importer) importerContainers(ctx context.Context,
	sourceID int64,
	discovered []CatalogContainer,
	state *SyncState,
	guildID string,
	guildConfig config.DiscordGuildConfig,
	repairLower string,
	full bool,
) ([]importerContainer, error) {
	containers := make([]importerContainer, 0, len(discovered)+len(state.Containers))
	seen := make(map[string]struct{}, len(containers))
	for _, container := range discovered {
		containers = append(containers, importerContainer{CatalogContainer: container})
		seen[container.Channel.ID] = struct{}{}
	}
	storedIDs := make([]string, 0, len(state.Containers))
	for containerID := range state.Containers {
		if _, ok := seen[containerID]; ok {
			continue
		}
		storedIDs = append(storedIDs, containerID)
	}
	storedMetadata, err := imp.store.ConversationMetadataBatchContext(ctx, sourceID, storedIDs)
	if err != nil {
		return nil, fmt.Errorf("load stored Discord container metadata: %w", err)
	}
	storedTitles, err := imp.store.ConversationTitlesBatchContext(ctx, sourceID, storedIDs)
	if err != nil {
		return nil, fmt.Errorf("load stored Discord container titles: %w", err)
	}

	// A thread can disappear from the active/archived catalog while remaining
	// accessible. Recover its archived parent before reapplying today's filters;
	// malformed or absent metadata is included only when filters cannot depend
	// on the unknown parent or explicitly name the container itself.
	for _, containerID := range storedIDs {
		if !StoredContainerIncluded(guildConfig, containerID, storedMetadata[containerID]) {
			continue
		}
		needsImport, err := storedContainerNeedsImport(
			state.Containers[containerID], storedMetadata[containerID], repairLower, full,
			slices.Contains(guildConfig.Include, containerID),
		)
		if err != nil {
			return nil, fmt.Errorf("select stored Discord container %s: %w", containerID, err)
		}
		if !needsImport {
			continue
		}
		containers = append(containers, importerContainer{
			Channel: Channel{
				ID: containerID, GuildID: guildID, Name: storedTitles[containerID],
				MemberCount: storedContainerMemberCount(storedMetadata[containerID]),
			},
			preserveMetadata: true,
		})
	}
	slices.SortStableFunc(containers, func(left, right importerContainer) int {
		return strings.Compare(left.Channel.ID, right.Channel.ID)
	})
	return containers, nil
}

func storedContainerNeedsImport(
	state ContainerState, metadata sql.NullString, repairLower string, full, explicitlyIncluded bool,
) (bool, error) {
	if !state.BackfillComplete || state.RetryRequired || explicitlyIncluded {
		return true, nil
	}
	if !metadata.Valid || strings.TrimSpace(metadata.String) == "" || !jsontext.Value([]byte(metadata.String)).IsValid() {
		return true, nil
	}
	var archived struct {
		DiscordChannelType *int           `json:"discord_channel_type"`
		InaccessibleSince  jsontext.Value `json:"container_inaccessible_since"`
		MissingSince       jsontext.Value `json:"container_missing_since"`
	}
	_ = json.Unmarshal([]byte(metadata.String), &archived)
	if archived.DiscordChannelType == nil {
		return true, nil
	}
	if len(archived.InaccessibleSince) != 0 || len(archived.MissingSince) != 0 ||
		isTopLevelMessageContainer(*archived.DiscordChannelType) {
		return true, nil
	}
	if !isThreadMessageContainer(*archived.DiscordChannelType) {
		return true, nil
	}
	// A complete full catalog already exhausts every accessible archived-thread
	// endpoint. An absent completed thread needs no second message probe.
	if full {
		return false, nil
	}
	if state.HighWater == "" {
		return true, nil
	}
	return snowflakeAfter(state.HighWater, repairLower)
}

// StoredContainerIncluded reports whether an archived channel, thread, or forum
// post passes a guild's filters. A thread's parent comes from its archived
// metadata; when filters depend on a parent that is unknown, it is left out.
func StoredContainerIncluded(
	guildConfig config.DiscordGuildConfig, containerID string, metadata sql.NullString,
) bool {
	if slices.Contains(guildConfig.Exclude, containerID) {
		return false
	}
	if slices.Contains(guildConfig.Include, containerID) {
		return true
	}
	if len(guildConfig.Include) == 0 && len(guildConfig.Exclude) == 0 {
		return true
	}

	parentID, ok := storedContainerParent(metadata)
	if !ok {
		return false
	}
	return ContainerIncluded(guildConfig, containerID, parentID)
}

func storedContainerParent(metadata sql.NullString) (string, bool) {
	if !metadata.Valid || strings.TrimSpace(metadata.String) == "" {
		return "", false
	}
	var archived struct {
		ParentChannelID    string `json:"parent_channel_id"`
		DiscordChannelType *int   `json:"discord_channel_type"`
	}
	if err := json.Unmarshal([]byte(metadata.String), &archived); err != nil || archived.DiscordChannelType == nil {
		return "", false
	}
	if isTopLevelMessageContainer(*archived.DiscordChannelType) {
		return "", true
	}
	parent, err := ParseSnowflake(archived.ParentChannelID)
	if err != nil || parent == 0 {
		return "", false
	}
	return archived.ParentChannelID, true
}

func (imp *Importer) importContainer(
	ctx context.Context,
	sourceID, syncID int64,
	container importerContainer,
	staged stagedContainer,
	lowerBound string,
	state *SyncState,
	summary *ImportSummary,
	media *MediaArchiver,
	repairLower string,
	full bool,
) error {
	if container.Channel.ID == "" {
		return errors.New("catalog container has an empty ID")
	}
	conversationID := staged.conversationID
	if conversationID == 0 {
		var err error
		conversationID, err = imp.store.EnsureConversationWithTypeContext(ctx,
			sourceID, container.Channel.ID, discordConversationType, container.Channel.Name,
		)
		if err != nil {
			return fmt.Errorf("ensure conversation: %w", err)
		}
	}

	var err error
	imp.retention, err = roomretention.Tier(ctx, imp.store, conversationID)
	if err != nil {
		return err
	}
	containerState := state.Containers[container.Channel.ID]
	finish := func() error {
		if staged.hasAccessMarkers {
			if err := imp.clearContainerAccessMarkers(ctx, conversationID); err != nil {
				return err
			}
		}
		containerState.RetryRequired = false
		containerState.RepairLower = ""
		state.Containers[container.Channel.ID] = containerState
		return nil
	}
	if imp.retention == conversationpolicy.Skip {
		return finish()
	}
	// Publish the retry bit before the first remote probe. It survives process
	// interruption and unclassified transient errors, then clears only after
	// forward and repair both complete.
	containerState.RetryRequired = true
	if imp.retention == conversationpolicy.Stub && imp.owners == nil {
		identities, err := roomretention.OwnerIDs(ctx, imp.store, sourceID, discordUserIdentifier)
		if err != nil {
			return err
		}
		imp.owners = map[string]bool{}
		for identity := range identities {
			if id, err := ParseSnowflake(identity); err == nil && id != 0 {
				imp.owners[strconv.FormatUint(id, 10)] = true
			}
		}
	}
	containerState.RepairLower, err = minimumSnowflake(containerState.RepairLower, repairLower)
	if err != nil {
		return fmt.Errorf("pin Discord container repair lower bound: %w", err)
	}
	state.Containers[container.Channel.ID] = containerState
	if err := imp.saveCheckpoint(ctx, syncID, state, summary); err != nil {
		return err
	}
	if imp.retention == conversationpolicy.Stub && len(imp.owners) == 0 {
		summary.ContainerIssues = append(summary.ContainerIssues, ContainerIssue{
			ContainerID: container.Channel.ID, Name: container.Channel.Name, Kind: ContainerIssueOwnerIDMissing,
		})
		err := fmt.Errorf("stub requires your numeric Discord user ID, run msgvault identity add --source-id %d <numeric-discord-user-id>", sourceID)
		return imp.recordChannelFailure(ctx, syncID, container.Channel.ID, container.Channel.Name, err, summary)
	}
	if !containerState.BackfillComplete {
		if err := imp.backfill(
			ctx, sourceID, syncID, conversationID, container.Channel.ID,
			lowerBound, &containerState, state, summary, media,
		); err != nil {
			return imp.handleContainerError(ctx,
				syncID, conversationID, container.Channel.ID, container.Channel.Name, err, state, summary,
			)
		}
	}
	if containerState.HighWater == "0" {
		// Repair checkpoints written by the pre-release importer review build.
		// The container snowflake has the same race-safe ordering property used
		// for a newly empty container and is accepted by Discord's API.
		containerState.HighWater, err = maximumSnowflake(container.Channel.ID, lowerBound)
		if err != nil {
			return fmt.Errorf("repair empty Discord container cursor: %w", err)
		}
		state.Containers[container.Channel.ID] = containerState
	}
	if err := imp.forward(
		ctx, sourceID, syncID, conversationID, container.Channel.ID,
		&containerState, state, summary, media,
	); err != nil {
		return imp.handleContainerError(ctx,
			syncID, conversationID, container.Channel.ID, container.Channel.Name, err, state, summary,
		)
	}
	if err := imp.reconcile(
		ctx, sourceID, conversationID, container.Channel.ID,
		containerState.RepairLower, full, summary, media,
	); err != nil {
		return imp.handleContainerError(ctx,
			syncID, conversationID, container.Channel.ID, container.Channel.Name, err, state, summary,
		)
	}
	return finish()
}

func (imp *Importer) backfill(
	ctx context.Context,
	sourceID, syncID, conversationID int64,
	containerID, lowerBound string,
	containerState *ContainerState,
	state *SyncState,
	summary *ImportSummary,
	media *MediaArchiver,
) error {
	before := containerState.BackfillBefore
	if containerState.BackfillUpper == "" {
		head, err := imp.api.Messages(ctx, containerID, MessageQuery{Limit: 1})
		if err != nil {
			return fmt.Errorf("pin backfill head: %w", err)
		}
		if len(head) == 0 {
			containerState.BackfillComplete = true
			// A container must exist before any message can be created in it, so
			// its own snowflake is a valid nonzero lower cursor after an empty
			// head response. This avoids both a local-clock race and the invalid
			// zero cursor rejected by the production REST client.
			containerState.HighWater, err = maximumSnowflake(containerID, lowerBound)
			if err != nil {
				return fmt.Errorf("pin empty Discord container cursor: %w", err)
			}
			state.Containers[containerID] = *containerState
			return imp.saveCheckpoint(ctx, syncID, state, summary)
		}
		if len(head) != 1 {
			return fmt.Errorf("pin backfill head: expected one message, got %d", len(head))
		}
		if err := validateDiscordMessage(containerID, head[0]); err != nil {
			return fmt.Errorf("pin backfill head: %w", err)
		}
		containerState.BackfillUpper = head[0].ID
		containerState.HighWater, err = maximumSnowflake(
			containerState.HighWater, containerState.BackfillUpper,
		)
		if err != nil {
			return fmt.Errorf("pin backfill high-water: %w", err)
		}
		before, err = snowflakeSuccessor(head[0].ID)
		if err != nil {
			return fmt.Errorf("pin backfill head: %w", err)
		}
		state.Containers[containerID] = *containerState
		if err := imp.saveCheckpoint(ctx, syncID, state, summary); err != nil {
			return err
		}
	} else if before == "" {
		var err error
		before, err = snowflakeSuccessor(containerState.BackfillUpper)
		if err != nil {
			return err
		}
	}

	for {
		page, err := imp.api.Messages(ctx, containerID, MessageQuery{Before: before, Limit: imp.pageSize})
		if err != nil {
			return fmt.Errorf("page backward before %s: %w", before, err)
		}
		eligible, pageMin, pageMax, reachedBound, err := filterBackfillPage(
			containerID, page, before, containerState.BackfillUpper, lowerBound,
		)
		if err != nil {
			return err
		}
		if err := imp.persistPage(ctx, sourceID, conversationID, eligible, summary, media); err != nil {
			return err
		}
		if pageMax != "" {
			containerState.HighWater, err = maximumSnowflake(containerState.HighWater, pageMax)
			if err != nil {
				return err
			}
		}
		if reachedBound && lowerBound != "" {
			containerState.HighWater, err = maximumSnowflake(containerState.HighWater, lowerBound)
			if err != nil {
				return err
			}
		}
		if pageMin != "" {
			containerState.BackfillBefore = pageMin
		}
		containerState.BackfillComplete = reachedBound || len(page) < imp.pageSize
		state.Containers[containerID] = *containerState
		if err := imp.saveCheckpoint(ctx, syncID, state, summary); err != nil {
			return err
		}
		if containerState.BackfillComplete {
			return nil
		}
		if containerState.BackfillBefore == "" || containerState.BackfillBefore == before {
			return errors.New("discord backward pagination cursor did not advance")
		}
		before = containerState.BackfillBefore
	}
}

func (imp *Importer) forward(
	ctx context.Context,
	sourceID, syncID, conversationID int64,
	containerID string,
	containerState *ContainerState,
	state *SyncState,
	summary *ImportSummary,
	media *MediaArchiver,
) error {
	after := containerState.HighWater
	if after == "" {
		return nil
	}
	for {
		page, err := imp.api.Messages(ctx, containerID, MessageQuery{After: after, Limit: imp.pageSize})
		if err != nil {
			return fmt.Errorf("page forward after %s: %w", after, err)
		}
		if len(page) == 0 {
			return nil
		}
		pageMax := ""
		for _, message := range page {
			if err := validateDiscordMessage(containerID, message); err != nil {
				return err
			}
			isAfter, err := snowflakeAfter(message.ID, after)
			if err != nil {
				return err
			}
			if !isAfter {
				return fmt.Errorf("discord forward page returned message %s at or below cursor %s", message.ID, after)
			}
			pageMax, err = maximumSnowflake(pageMax, message.ID)
			if err != nil {
				return err
			}
		}
		if err := imp.persistPage(ctx, sourceID, conversationID, page, summary, media); err != nil {
			return err
		}
		if pageMax != "" {
			containerState.HighWater = pageMax
		}
		state.Containers[containerID] = *containerState
		if err := imp.saveCheckpoint(ctx, syncID, state, summary); err != nil {
			return err
		}
		if len(page) < imp.pageSize {
			return nil
		}
		if pageMax == "" || pageMax == after {
			return errors.New("discord forward pagination cursor did not advance")
		}
		after = pageMax
	}
}

func (imp *Importer) repairLowerBound(
	explicitLower string, full bool, editRescanWindow time.Duration,
) (string, error) {
	if full {
		if explicitLower != "" {
			return explicitLower, nil
		}
		return "0", nil
	}
	if editRescanWindow <= 0 {
		editRescanWindow = config.DefaultDiscordEditRescanWindow
	}
	now := time.Now
	if imp.now != nil {
		now = imp.now
	}
	windowLower, err := SnowflakeFromTimestamp(now().UTC().Add(-editRescanWindow))
	if err != nil {
		return "", fmt.Errorf("convert Discord edit-rescan lower bound: %w", err)
	}
	if explicitLower == "" {
		return windowLower, nil
	}
	return maximumSnowflake(windowLower, explicitLower)
}

// reconcile refreshes and compares one complete, immutable snowflake interval.
// No tombstones are written until every remote page in the interval has been
// validated and durably persisted.
func (imp *Importer) reconcile(
	ctx context.Context,
	sourceID, conversationID int64,
	containerID, lower string,
	full bool,
	summary *ImportSummary,
	media *MediaArchiver,
) error {
	localUpper, err := imp.store.MaxMessageSourceIDInSnowflakeIntervalContext(ctx,
		sourceID, conversationID, lower, strconv.FormatUint(math.MaxUint64, 10),
	)
	if err != nil {
		return fmt.Errorf("pin local Discord repair interval: %w", err)
	}

	head, err := imp.api.Messages(ctx, containerID, MessageQuery{Limit: 1})
	if err != nil {
		return fmt.Errorf("pin repair head: %w", err)
	}
	if len(head) > 1 {
		return fmt.Errorf("pin repair head: expected at most one message, got %d", len(head))
	}

	remoteHead := ""
	if len(head) == 1 {
		if err := validateDiscordMessage(containerID, head[0]); err != nil {
			return fmt.Errorf("pin repair head: %w", err)
		}
		remoteHead = head[0].ID
	}
	if remoteHead == "" && localUpper != "" {
		if err := imp.confirmEmptyHistory(ctx, containerID, localUpper); err != nil {
			return err
		}
	}
	upper := localUpper
	if remoteHead != "" {
		upper, err = maximumSnowflake(upper, remoteHead)
		if err != nil {
			return err
		}
	}
	if upper == "" {
		return nil
	}
	afterLower, err := snowflakeAfter(upper, lower)
	if err != nil {
		return err
	}
	if !afterLower {
		return nil
	}
	stagedRemote, err := os.CreateTemp("", ".msgvault-discord-repair-*")
	if err != nil {
		return fmt.Errorf("stage Discord repair IDs: %w", err)
	}
	stagedPath := stagedRemote.Name()
	defer func() {
		_ = stagedRemote.Close()
		_ = os.Remove(stagedPath)
	}()
	remoteWriter := bufio.NewWriter(stagedRemote)
	stageRemoteID := func(messageID string) error {
		if _, err := remoteWriter.WriteString(messageID + "\n"); err != nil {
			return fmt.Errorf("stage Discord repair ID: %w", err)
		}
		return nil
	}

	before, successorErr := snowflakeSuccessor(upper)
	if successorErr != nil {
		// MaxUint64 has no successor. If it is the remote head, retain that
		// already-fetched object and enumerate the strict remainder below it.
		if remoteHead == upper {
			toPersist := head
			if !full {
				toPersist, err = imp.filterChangedReconcileMessages(ctx, sourceID, conversationID, head)
				if err != nil {
					return err
				}
			}
			if err := imp.persistPage(ctx, sourceID, conversationID, toPersist, summary, media); err != nil {
				return err
			}
			if err := stageRemoteID(remoteHead); err != nil {
				return err
			}
		}
		before = upper
	}

	for {
		page, err := imp.api.Messages(ctx, containerID, MessageQuery{Before: before, Limit: imp.pageSize})
		if err != nil {
			return fmt.Errorf("page repair before %s: %w", before, err)
		}
		eligible, pageMin, reachedLower, err := filterRepairPage(containerID, page, before, lower)
		if err != nil {
			return err
		}
		toPersist := eligible
		if !full && len(eligible) > 0 {
			toPersist, err = imp.filterChangedReconcileMessages(ctx, sourceID, conversationID, eligible)
			if err != nil {
				return err
			}
		}
		if err := imp.persistPage(ctx, sourceID, conversationID, toPersist, summary, media); err != nil {
			return err
		}
		for _, message := range eligible {
			if err := stageRemoteID(message.ID); err != nil {
				return err
			}
		}
		if reachedLower || len(page) < imp.pageSize {
			break
		}
		if pageMin == "" || pageMin == before {
			return errors.New("discord repair pagination cursor did not advance")
		}
		before = pageMin
	}

	if err := remoteWriter.Flush(); err != nil {
		return fmt.Errorf("flush staged Discord repair IDs: %w", err)
	}
	if _, err := stagedRemote.Seek(0, 0); err != nil {
		return fmt.Errorf("rewind staged Discord repair IDs: %w", err)
	}
	remoteScanner := bufio.NewScanner(stagedRemote)
	remoteID, remoteOK := "", remoteScanner.Scan()
	if remoteOK {
		remoteID = remoteScanner.Text()
	}
	advanceRemote := func() {
		remoteOK = remoteScanner.Scan()
		if remoteOK {
			remoteID = remoteScanner.Text()
		}
	}
	stagedMissing, err := os.CreateTemp("", ".msgvault-discord-missing-*")
	if err != nil {
		return fmt.Errorf("stage missing Discord repair IDs: %w", err)
	}
	stagedMissingPath := stagedMissing.Name()
	defer func() {
		_ = stagedMissing.Close()
		_ = os.Remove(stagedMissingPath)
	}()
	missingWriter := bufio.NewWriter(stagedMissing)

	localBefore := ""
	for {
		localIDs, err := imp.store.MessageSourceIDsInSnowflakeIntervalPageContext(ctx,
			sourceID, conversationID, lower, upper, localBefore, imp.pageSize,
		)
		if err != nil {
			return fmt.Errorf("load archived Discord repair interval: %w", err)
		}
		for _, localID := range localIDs {
			for remoteOK {
				remoteAfterLocal, err := snowflakeAfter(remoteID, localID)
				if err != nil {
					return fmt.Errorf("compare staged Discord repair ID: %w", err)
				}
				if !remoteAfterLocal {
					break
				}
				advanceRemote()
			}
			if remoteOK && remoteID == localID {
				advanceRemote()
				continue
			}
			if _, err := missingWriter.WriteString(localID + "\n"); err != nil {
				return fmt.Errorf("stage missing Discord repair ID: %w", err)
			}
		}
		if len(localIDs) < imp.pageSize {
			break
		}
		localBefore = localIDs[len(localIDs)-1]
	}
	for remoteOK {
		advanceRemote()
	}
	if err := remoteScanner.Err(); err != nil {
		return fmt.Errorf("read staged Discord repair IDs: %w", err)
	}
	if err := missingWriter.Flush(); err != nil {
		return fmt.Errorf("flush missing Discord repair IDs: %w", err)
	}
	if _, err := stagedMissing.Seek(0, 0); err != nil {
		return fmt.Errorf("rewind missing Discord repair IDs: %w", err)
	}
	if err := imp.store.MarkMessagesDeletedFromReaderContext(ctx, sourceID, stagedMissing, imp.pageSize); err != nil {
		return fmt.Errorf("mark deleted Discord messages: %w", err)
	}
	return nil
}

func filterRepairPage(
	containerID string, page []Message, before, lower string,
) (eligible []Message, pageMin string, reachedLower bool, retErr error) {
	previous := before
	for _, message := range page {
		if err := validateDiscordMessage(containerID, message); err != nil {
			return nil, "", false, err
		}
		belowCursor, err := snowflakeAfter(previous, message.ID)
		if err != nil || !belowCursor {
			if err == nil {
				err = fmt.Errorf("message is not strictly below prior cursor %s", previous)
			}
			return nil, "", false, fmt.Errorf("discord repair page message %s: %w", message.ID, err)
		}
		previous = message.ID
		pageMin, err = minimumSnowflake(pageMin, message.ID)
		if err != nil {
			return nil, "", false, err
		}
		afterLower, err := snowflakeAfter(message.ID, lower)
		if err != nil {
			return nil, "", false, err
		}
		if !afterLower {
			reachedLower = true
			continue
		}
		eligible = append(eligible, message)
	}
	return eligible, pageMin, reachedLower, nil
}

func (imp *Importer) handleContainerError(ctx context.Context,
	syncID, conversationID int64,
	containerID, name string,
	importErr error,
	state *SyncState,
	summary *ImportSummary,
) error {
	marker, reason, ok := containerAccessMarker(importErr)
	if !ok {
		issue, classified := newContainerIssue(containerID, importErr)
		if !classified {
			return importErr
		}
		issue.Name = name
		summary.ContainerIssues = append(summary.ContainerIssues, issue)
		if err := imp.recordChannelFailure(ctx, syncID, containerID, name, importErr, summary); err != nil {
			return errors.Join(importErr, err)
		}
		return imp.saveCheckpoint(ctx, syncID, state, summary)
	}
	if err := imp.setContainerAccessMarker(ctx, conversationID, marker, reason); err != nil {
		return errors.Join(importErr, err)
	}
	if err := imp.saveCheckpoint(ctx, syncID, state, summary); err != nil {
		return errors.Join(importErr, err)
	}
	issue, classified := newContainerIssue(containerID, importErr)
	if classified {
		summary.ContainerIssues = append(summary.ContainerIssues, issue)
	}
	return nil
}

func channelFetchFailure(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && (apiErr.StatusCode == http.StatusBadRequest || apiErr.StatusCode >= 500 && apiErr.StatusCode <= 599)
}

// recordChannelFailure counts and lists each failed channel once per run.
func (imp *Importer) recordChannelFailure(ctx context.Context, syncID int64, channelID, name string, err error, summary *ImportSummary) error {
	if _, seen := summary.failedChannels[channelID]; seen {
		return nil
	}
	summary.failedChannels[channelID] = struct{}{}
	summary.Errors++
	label := channelID
	if name != "" {
		label = fmt.Sprintf("%s (%s)", name, channelID)
	}
	if recordErr := imp.store.RecordSyncRunItemContext(ctx, store.SyncRunItem{
		SyncRunID: syncID, SourceMessageID: channelID, Phase: "fetch", Status: store.SyncRunItemStatusError,
		ErrorKind: "discord_fetch_error", ErrorMessage: "Discord channel " + label + ": " + err.Error(),
	}); recordErr != nil {
		return fmt.Errorf("record Discord channel failure: %w", recordErr)
	}
	return nil
}

func newContainerIssue(containerID string, err error) (ContainerIssue, bool) {
	if errors.Is(err, errDiscordHistoryUnreadable) {
		return ContainerIssue{ContainerID: containerID, Kind: ContainerIssueHistoryHidden}, true
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return ContainerIssue{}, false
	}
	issue := ContainerIssue{
		ContainerID: containerID,
		StatusCode:  apiErr.StatusCode,
		DiscordCode: apiErr.Code,
	}
	if channelFetchFailure(err) {
		issue.Kind = ContainerIssueAPI
		return issue, true
	}
	switch apiErr.StatusCode {
	case http.StatusForbidden:
		issue.Kind = ContainerIssueForbidden
		return issue, true
	case http.StatusNotFound:
		if apiErr.Code == 10003 {
			issue.Kind = ContainerIssueUnknownChannel
			return issue, true
		}
	}
	return ContainerIssue{}, false
}

// errDiscordHistoryUnreadable reports a channel that lists no messages although
// an archived message is still there.
var errDiscordHistoryUnreadable = errors.New("discord lists no messages, but an archived message still exists")

// confirmEmptyHistory checks that a channel without messages was really emptied.
// If the bot may see a channel but not read its history, Discord lists no
// messages and reports no error. A request for one message is refused then.
func (imp *Importer) confirmEmptyHistory(ctx context.Context, containerID, archivedID string) error {
	_, err := imp.api.Message(ctx, containerID, archivedID)
	if err == nil {
		return errDiscordHistoryUnreadable
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusNotFound && apiErr.Code == discordUnknownMessage {
		return nil
	}
	return fmt.Errorf("confirm empty Discord history: %w", err)
}

const discordUnknownMessage = 10008

func containerAccessMarker(err error) (marker, reason string, ok bool) {
	if errors.Is(err, errDiscordHistoryUnreadable) {
		return "container_inaccessible_since", "", true
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return "", "", false
	}
	switch apiErr.StatusCode {
	case http.StatusForbidden:
		return "container_inaccessible_since", "", true
	case http.StatusNotFound:
		if apiErr.Code == 10003 {
			return "container_missing_since", "unknown_channel", true
		}
	}
	return "", "", false
}

func (imp *Importer) setContainerAccessMarker(ctx context.Context,
	conversationID int64, marker, reason string,
) error {
	metadata, err := imp.containerMetadata(ctx, conversationID)
	if err != nil {
		return err
	}
	now := time.Now
	if imp.now != nil {
		now = imp.now
	}
	if _, exists := metadata[marker]; !exists {
		encodedTime, err := json.Marshal(now().UTC().Format(time.RFC3339Nano), json.Deterministic(true))
		if err != nil {
			return err
		}
		metadata[marker] = encodedTime
	}
	if reason != "" {
		encodedReason, err := json.Marshal(reason, json.Deterministic(true))
		if err != nil {
			return err
		}
		metadata["container_missing_reason"] = encodedReason
	}
	return imp.writeContainerMetadata(ctx, conversationID, metadata)
}

func sameJSON(left, right jsontext.Value) bool {
	if bytes.Equal(left, right) {
		return true
	}
	if len(left) == 0 || len(right) == 0 {
		return false
	}
	ca, cb := slices.Clone(left), slices.Clone(right)
	if ca.Canonicalize() != nil || cb.Canonicalize() != nil {
		return false
	}
	return bytes.Equal(ca, cb)
}

func metadataHasAccessMarkers(stored sql.NullString) bool {
	if !stored.Valid || strings.TrimSpace(stored.String) == "" || !jsontext.Value([]byte(stored.String)).IsValid() {
		return false
	}
	var existing map[string]jsontext.Value
	if err := json.Unmarshal([]byte(stored.String), &existing); err != nil {
		return false
	}
	for _, key := range []string{
		"container_inaccessible_since", "container_missing_since", "container_missing_reason",
	} {
		if _, ok := existing[key]; ok {
			return true
		}
	}
	return false
}

func mergeCatalogMetadata(
	catalogMetadata jsontext.Value, stored sql.NullString, floor guildFloor,
) (next sql.NullString, hasAccessMarkers bool, changed bool, err error) {
	metadata := make(map[string]jsontext.Value)
	if len(catalogMetadata) != 0 {
		if err := json.Unmarshal(catalogMetadata, &metadata); err != nil {
			return sql.NullString{}, false, false, fmt.Errorf("decode mapped Discord conversation metadata: %w", err)
		}
	}
	var existing map[string]jsontext.Value
	if stored.Valid && jsontext.Value([]byte(stored.String)).IsValid() {
		if err := json.Unmarshal([]byte(stored.String), &existing); err != nil {
			return sql.NullString{}, false, false, fmt.Errorf("decode stored Discord conversation metadata: %w", err)
		}
		for _, key := range []string{
			"container_inaccessible_since", "container_missing_since", "container_missing_reason",
		} {
			if value, ok := existing[key]; ok {
				metadata[key] = value
				hasAccessMarkers = true
			}
		}
	}
	applyParticipantFloor(metadata, existing, floor)
	encoded, err := json.Marshal(metadata, json.Deterministic(true))
	if err != nil {
		return sql.NullString{}, false, false, fmt.Errorf("encode Discord conversation metadata: %w", err)
	}
	next = sql.NullString{String: string(encoded), Valid: len(metadata) != 0}
	switch {
	case !stored.Valid && !next.Valid:
		changed = false
	case stored.Valid != next.Valid:
		changed = true
	default:
		changed = !sameJSON(jsontext.Value(stored.String), jsontext.Value(next.String))
	}
	return next, hasAccessMarkers, changed, nil
}

// filterChangedReconcileMessages skips messages that are already archived with
// the exact same raw payload, no attachments on either side, no source
// tombstone, no unlinked reply reference, and no pin notice linked as a reply
// by an earlier version. Callers still stage every remote ID so unchanged
// messages are never tombstoned.
func (imp *Importer) filterChangedReconcileMessages(
	ctx context.Context, sourceID, conversationID int64, eligible []Message,
) ([]Message, error) {
	if len(eligible) == 0 {
		return nil, nil
	}
	ids := make([]string, len(eligible))
	for i := range eligible {
		ids[i] = eligible[i].ID
	}
	archived, err := imp.store.StoredMessagesContext(ctx, sourceID, discordRawFormat, ids)
	if err != nil {
		return nil, fmt.Errorf("load archived Discord messages for repair: %w", err)
	}
	changed := make([]Message, 0, len(eligible))
	for i := range eligible {
		message := &eligible[i]
		prior, ok := archived[message.ID]
		if !ok ||
			prior.ConversationID != conversationID ||
			prior.DeletedFromSourceAt.Valid ||
			len(message.Attachments) > 0 ||
			prior.HasAttachments ||
			(message.MessageReference != nil && message.MessageReference.MessageID != "" &&
				prior.ReplyToMessageID.Valid == (message.Type == store.DiscordPinNoticeType)) {
			changed = append(changed, *message)
			continue
		}
		raw := message.Raw
		if len(raw) == 0 {
			marshaled, err := json.Marshal(message, json.Deterministic(true))
			if err != nil {
				return nil, fmt.Errorf("marshal Discord raw message: %w", err)
			}
			raw = marshaled
		}
		if !sameJSON(prior.Raw, raw) {
			changed = append(changed, *message)
		}
	}
	return changed, nil
}

// applyParticipantFloor records the membership media policy weighed this
// container against, because Discord reports member_count for threads only:
// without the guild floor an ordinary channel archives no membership at all and
// purge and retry selection then re-admit exactly what sync excluded.
//
// The container's own count, when the catalog reports one, is archived beside
// the resolved member_count as container_member_count, so a later run that
// preserves this metadata rather than re-cataloging it can still reconcile the
// resolved count with the guild floor it reads then.
//
// A floor Discord did not answer with is not membership. Rather than archive
// the fail-closed substitute, such a run keeps the larger of the catalog's own
// count and what an earlier run established: a stale count is worth more than
// the zero an ordinary channel would otherwise write back. A floor Discord did
// answer with replaces the archived one outright, so a shrinking guild relaxes
// its exclusions on the next run.
func applyParticipantFloor(metadata, archived map[string]jsontext.Value, floor guildFloor) {
	own := metadataCount(metadata, "member_count")
	if own > 0 {
		metadata["container_member_count"] = jsontext.Value(strconv.Itoa(own))
	}
	count := own
	if floor.known && floor.count > 0 {
		count = max(count, floor.count)
	} else {
		count = max(count, metadataCount(archived, "member_count"))
	}
	applyMembershipMarker(metadata, archived, floor)
	if count <= 0 {
		delete(metadata, "member_count")
		return
	}
	metadata["member_count"] = jsontext.Value(strconv.Itoa(count))
}

// applyMembershipMarker keeps member_count_unknown in step with the lookup
// this run made: an unreadable lookup archives the roster as unresolved, a
// readable one resolves it, and a run that made no lookup leaves whatever an
// earlier run archived. The marker is what keeps purge from trusting a stale
// count and backfill from admitting on it.
func applyMembershipMarker(metadata, archived map[string]jsontext.Value, floor guildFloor) {
	switch {
	case floor.unreadable:
		metadata["member_count_unknown"] = jsontext.Value("true")
	case floor.known && floor.count > 0:
		delete(metadata, "member_count_unknown")
	default:
		if marker, ok := archived["member_count_unknown"]; ok {
			metadata["member_count_unknown"] = marker
		}
	}
}

// reconcileArchivedFloorMetadata computes the updated metadata for a
// conversation whose archived metadata is otherwise left alone: the larger of
// the container's own archived membership and the floor Discord answered with,
// or the unresolved marker when it did not answer. Lowering matters as much as
// raising — a guild that shrank below the limit must relax the exclusions its
// earlier size produced, or retry and purge keep weighing a count no run can
// correct. Every other archived key is left alone.
func reconcileArchivedFloorMetadata(stored sql.NullString, floor guildFloor) (sql.NullString, bool, error) {
	if !floor.archivable() {
		return sql.NullString{}, false, nil
	}
	metadata := make(map[string]jsontext.Value)
	if stored.Valid && strings.TrimSpace(stored.String) != "" {
		// A legacy opaque payload has no mergeable object. Preserving it whole
		// matters more than a floor the next catalog refresh will record anyway.
		if !jsontext.Value([]byte(stored.String)).IsValid() {
			return sql.NullString{}, false, nil
		}
		if err := json.Unmarshal([]byte(stored.String), &metadata); err != nil {
			return sql.NullString{}, false, fmt.Errorf("decode Discord conversation metadata: %w", err)
		}
	}
	reconciled := make(map[string]jsontext.Value, len(metadata)+2)
	maps.Copy(reconciled, metadata)
	if floor.known {
		count := max(metadataCount(metadata, "container_member_count"), floor.count)
		reconciled["member_count"] = jsontext.Value(strconv.Itoa(count))
	}
	applyMembershipMarker(reconciled, metadata, floor)
	unchanged := maps.EqualFunc(metadata, reconciled, sameJSON)
	if unchanged {
		return sql.NullString{}, false, nil
	}
	encoded, err := json.Marshal(reconciled, json.Deterministic(true))
	if err != nil {
		return sql.NullString{}, false, fmt.Errorf("encode Discord conversation metadata: %w", err)
	}
	return sql.NullString{String: string(encoded), Valid: len(reconciled) != 0}, true, nil
}

func metadataCount(metadata map[string]jsontext.Value, key string) int {
	raw, ok := metadata[key]
	if !ok {
		return 0
	}
	var count int
	if err := json.Unmarshal(raw, &count); err != nil {
		return 0
	}
	return count
}

// storedContainerMemberCount reads the container-specific membership an
// earlier catalog archived, so a preserved container's live media policy
// weighs the same count its reconciled metadata records.
func storedContainerMemberCount(metadata sql.NullString) int {
	if !metadata.Valid || !jsontext.Value([]byte(metadata.String)).IsValid() {
		return 0
	}
	var archived map[string]jsontext.Value
	if err := json.Unmarshal([]byte(metadata.String), &archived); err != nil {
		return 0
	}
	return metadataCount(archived, "container_member_count")
}

func (imp *Importer) clearContainerAccessMarkers(ctx context.Context, conversationID int64) error {
	stored, err := imp.store.GetConversationMetadataContext(ctx, conversationID)
	if err != nil {
		return err
	}
	if !stored.Valid || strings.TrimSpace(stored.String) == "" {
		return nil
	}
	metadata := make(map[string]jsontext.Value)
	if !jsontext.Value(stored.String).IsValid() {
		// A legacy opaque metadata payload may still identify an explicitly
		// selected stored container. With no safely mergeable object, preserve it.
		return nil
	}
	if err := json.Unmarshal([]byte(stored.String), &metadata); err != nil {
		return fmt.Errorf("decode Discord conversation metadata: %w", err)
	}
	changed := false
	for _, key := range []string{
		"container_inaccessible_since", "container_missing_since", "container_missing_reason",
	} {
		if _, ok := metadata[key]; ok {
			delete(metadata, key)
			changed = true
		}
	}
	if !changed {
		return nil
	}
	return imp.writeContainerMetadata(ctx, conversationID, metadata)
}

func (imp *Importer) containerMetadata(ctx context.Context, conversationID int64) (map[string]jsontext.Value, error) {
	stored, err := imp.store.GetConversationMetadataContext(ctx, conversationID)
	if err != nil {
		return nil, err
	}
	metadata := make(map[string]jsontext.Value)
	if !stored.Valid || strings.TrimSpace(stored.String) == "" {
		return metadata, nil
	}
	if err := json.Unmarshal([]byte(stored.String), &metadata); err != nil {
		return nil, fmt.Errorf("decode Discord conversation metadata: %w", err)
	}
	return metadata, nil
}

func (imp *Importer) writeContainerMetadata(ctx context.Context,
	conversationID int64, metadata map[string]jsontext.Value,
) error {
	encoded, err := json.Marshal(metadata, json.Deterministic(true))
	if err != nil {
		return fmt.Errorf("encode Discord conversation metadata: %w", err)
	}
	return imp.store.SetConversationMetadataContext(ctx, conversationID, sql.NullString{
		String: string(encoded), Valid: len(metadata) != 0,
	})
}

func filterBackfillPage(
	containerID string,
	page []Message,
	before, upper, lower string,
) (eligible []Message, pageMin, pageMax string, reachedLower bool, retErr error) {
	for _, message := range page {
		if err := validateDiscordMessage(containerID, message); err != nil {
			return nil, "", "", false, err
		}
		belowCursor, err := snowflakeAfter(before, message.ID)
		if err != nil || !belowCursor {
			if err == nil {
				err = fmt.Errorf("message is not below before cursor %s", before)
			}
			return nil, "", "", false, fmt.Errorf("discord backward page message %s: %w", message.ID, err)
		}
		pageMin, err = minimumSnowflake(pageMin, message.ID)
		if err != nil {
			return nil, "", "", false, err
		}
		atOrBelowLower := false
		if lower != "" {
			afterLower, compareErr := snowflakeAfter(message.ID, lower)
			if compareErr != nil {
				return nil, "", "", false, compareErr
			}
			atOrBelowLower = !afterLower
		}
		if atOrBelowLower {
			reachedLower = true
			continue
		}
		atOrBelowUpper, err := snowflakeAtOrBefore(message.ID, upper)
		if err != nil {
			return nil, "", "", false, err
		}
		if !atOrBelowUpper {
			return nil, "", "", false, fmt.Errorf("discord backward page returned message %s above pinned head %s", message.ID, upper)
		}
		eligible = append(eligible, message)
		pageMax, err = maximumSnowflake(pageMax, message.ID)
		if err != nil {
			return nil, "", "", false, err
		}
	}
	return eligible, pageMin, pageMax, reachedLower, nil
}

// persistPage writes one fetched page. Participants resolve first in their
// own short transaction, because creating one takes the archive-wide identity
// lock. Every message write for the page then commits in one transaction, so
// a failure leaves none of the page and the next sync replays it. Attachment
// downloads run after that commit, so no transaction waits on the network.
func (imp *Importer) persistPage(
	ctx context.Context,
	sourceID, conversationID int64,
	page []Message,
	summary *ImportSummary,
	media *MediaArchiver,
) error {
	if len(page) == 0 {
		return nil
	}
	ids := make([]string, 0, len(page))
	mapped := make([]mappedMessage, len(page))
	for i := range page {
		ids = append(ids, page[i].ID)
		var err error
		mapped[i], err = mapMessage(&page[i], conversationID, sourceID, imp.channelNames)
		if err != nil {
			return err
		}
	}
	participants, err := imp.ensurePageParticipants(ctx, conversationID, mapped)
	if err != nil {
		return err
	}

	type messageDownloads struct {
		sourceMessageID string
		plan            attachmentPlan
	}
	var existing map[string]int64
	var downloads []messageDownloads
	seen := make(map[string]struct{}, len(page))
	var mediaPending int64
	err = imp.store.WithSourceWriteTxContext(ctx, sourceID, func(ctx context.Context) error {
		var err error
		existing, err = imp.store.MessageExistsBatchContext(ctx, sourceID, ids)
		if err != nil {
			return fmt.Errorf("load existing Discord messages: %w", err)
		}
		// Ensure every unique participant observed on this page once before
		// persisting messages, so media policy sees the final conversation
		// membership and repeated authors do not re-issue participant upserts.
		seenConversationParticipants := make(map[int64]struct{}, len(participants))
		for i := range mapped {
			for _, recipient := range mapped[i].Recipients {
				participantID := participants[participantIdentifier(recipient.Participant)]
				if participantID == 0 {
					continue
				}
				if _, ok := seenConversationParticipants[participantID]; ok {
					continue
				}
				seenConversationParticipants[participantID] = struct{}{}
				if err := imp.store.EnsureConversationParticipantContext(ctx, conversationID, participantID, "member"); err != nil {
					return fmt.Errorf("persist Discord conversation participant: %w", err)
				}
			}
		}

		mediaPolicyRefreshed := false
		for i := range page {
			message := &page[i]
			current := &mapped[i]
			_, alreadyProcessed := summary.processedMessageIDs[message.ID]
			if _, ok := seen[message.ID]; ok {
				alreadyProcessed = true
			}
			_, existed := existing[message.ID]
			recipients, senderID, fromLabel, mentionLabels := pageRecipients(current.Recipients, participants)
			if imp.retention == conversationpolicy.Stub && !existed && !imp.owners[message.Author.ID] {
				keep := message.Type == 19 && (message.ReferencedMessage == nil || imp.owners[message.ReferencedMessage.Author.ID])
				for _, mention := range message.Mentions {
					keep = keep || imp.owners[mention.ID]
				}
				if !keep {
					continue
				}
			}
			seen[message.ID] = struct{}{}
			if senderID != 0 {
				current.Message.SenderID = sql.NullInt64{Int64: senderID, Valid: true}
			}
			metadata := sql.NullString{String: string(current.Metadata), Valid: len(current.Metadata) != 0}
			messageID, err := imp.store.PersistMessageContext(ctx, &store.MessagePersistData{
				Message:        &current.Message,
				Metadata:       &metadata,
				BodyText:       sql.NullString{String: current.BodyText, Valid: current.BodyText != ""},
				RawMIME:        current.Raw,
				RawFormat:      current.RawFormat,
				Recipients:     recipients,
				PreserveLabels: true,
				FTS: &store.FTSDoc{
					Body: current.BodyText, FromAddr: fromLabel, ToAddrs: strings.Join(mentionLabels, " "),
				},
			})
			if err != nil {
				return fmt.Errorf("persist Discord message %s: %w", message.ID, err)
			}
			if existed {
				if err := imp.store.ClearMessageDeletedFromSourceContext(ctx, sourceID, message.ID); err != nil {
					return fmt.Errorf("clear Discord message %s tombstone: %w", message.ID, err)
				}
			}
			if current.Edited {
				if err := imp.store.SetMessageEditedContext(ctx, messageID); err != nil {
					return fmt.Errorf("mark Discord message %s edited: %w", message.ID, err)
				}
			}
			if existed || alreadyProcessed || len(message.Attachments) > 0 {
				if media != nil {
					if len(message.Attachments) > 0 && !mediaPolicyRefreshed {
						conversation, err := imp.store.AttachmentConversationContext(ctx, messageID)
						if err != nil {
							return fmt.Errorf("load Discord message %s media conversation: %w", message.ID, err)
						}
						if conversation.ParticipantCount < media.conversation.ParticipantCount {
							conversation.ParticipantCount = media.conversation.ParticipantCount
						}
						media.SetPolicy(media.policy, conversation)
						mediaPolicyRefreshed = true
					}
					plan, err := media.prepareAttachments(
						ctx, messageID, message.Attachments, !alreadyProcessed, message.Flags,
					)
					if err != nil {
						return fmt.Errorf("persist Discord message %s media metadata: %w", message.ID, err)
					}
					if len(plan.work) > 0 {
						downloads = append(downloads, messageDownloads{sourceMessageID: message.ID, plan: plan})
					}
				} else {
					// Without an attachments directory nothing downloads, but an earlier
					// run may already have archived these files. Keep their stored state.
					existingAttachments, err := imp.store.MessageDiscordAttachmentsContext(ctx, messageID)
					if err != nil {
						return fmt.Errorf("load Discord message %s attachment metadata: %w", message.ID, err)
					}
					for i := range current.Attachments {
						ref := &current.Attachments[i]
						previous, seen := existingAttachments[ref.SourceAttachmentID]
						stored := false
						if seen {
							stored = keepArchivedAttachment(ref, previous)
							if !stored {
								ref.State = previous.State
								ref.SkipReason = previous.SkipReason
							}
						}
						if !stored && (!alreadyProcessed || !seen) {
							mediaPending++
						}
					}
					if len(existingAttachments) > 0 || len(current.Attachments) > 0 {
						if err := imp.store.ReplaceMessageDiscordAttachmentsContext(ctx, messageID, current.Attachments); err != nil {
							return fmt.Errorf("persist Discord message %s attachment metadata: %w", message.ID, err)
						}
						if err := imp.store.RecomputeMessageAttachmentStatsContext(ctx, messageID); err != nil {
							return fmt.Errorf("recompute Discord message %s attachment metadata: %w", message.ID, err)
						}
					}
				}
			}

			if message.Type == store.DiscordPinNoticeType {
				// The pinned message stays in metadata. Drop the reply link that
				// earlier versions stored for it.
				if err := imp.store.ClearMessageRepliesContext(ctx, sourceID, []int64{messageID}); err != nil {
					return fmt.Errorf("clear Discord pin notice %s reply link: %w", message.ID, err)
				}
			} else if reference := message.MessageReference; reference != nil && reference.MessageID != "" {
				if err := imp.store.SetReplyToContext(ctx, sourceID, message.ID, reference.MessageID); err != nil {
					return fmt.Errorf("link Discord reply %s: %w", message.ID, err)
				}
			}
		}
		return nil
	})
	if err != nil {
		return err
	}

	// Count only after the page commits, so a rolled-back page counts nothing.
	for id := range seen {
		if _, counted := summary.processedMessageIDs[id]; counted {
			continue
		}
		summary.processedMessageIDs[id] = struct{}{}
		summary.MessagesProcessed++
		if _, ok := existing[id]; ok {
			summary.MessagesUpdated++
		} else {
			summary.MessagesAdded++
		}
	}
	summary.MediaPending += mediaPending
	for _, pending := range downloads {
		result, err := media.downloadAttachments(ctx, pending.plan)
		if err != nil {
			return fmt.Errorf("persist Discord message %s media metadata: %w", pending.sourceMessageID, err)
		}
		for _, item := range result.Items {
			switch item.Outcome {
			case MediaDownloaded:
				summary.MediaDownloaded++
			case MediaPending, MediaUnrecoverable:
				summary.MediaPending++
			case MediaSkipped:
				summary.MediaSkipped++
			}
		}
	}
	// Tiers refresh once after the whole walk and deferred reply repair. A
	// refresh per page rescanned the room's stored history every 100
	// messages under the exclusive policy lock. If the import stops early,
	// the activity hints these writes left are drained by the next refresh.
	return nil
}

// ensurePageParticipants resolves every participant a page observes, in the
// order the messages observe them. A Full room records each profile fact
// against the room. When the room's policy refuses that write, the
// participant keeps only its bare identifier, and those resolve in one
// transaction.
func (imp *Importer) ensurePageParticipants(ctx context.Context, conversationID int64,
	mapped []mappedMessage,
) (map[store.ParticipantIdentifier]int64, error) {
	var identifiers []store.ParticipantIdentifier
	seen := make(map[store.ParticipantIdentifier]struct{})
	for i := range mapped {
		for _, recipient := range mapped[i].Recipients {
			identifier := participantIdentifier(recipient.Participant)
			if _, ok := seen[identifier]; ok {
				continue
			}
			seen[identifier] = struct{}{}
			identifiers = append(identifiers, identifier)
		}
	}
	resolved := make(map[store.ParticipantIdentifier]int64, len(identifiers))
	var refused, bare []store.ParticipantIdentifier
	for _, identifier := range identifiers {
		resolution, err := imp.store.ResolveConversationParticipantContext(ctx, conversationID, store.ConversationParticipantIdentity{
			IdentifierType:  identifier.Type,
			IdentifierValue: identifier.Value,
			DisplayName:     identifier.DisplayName,
		})
		if errors.Is(err, store.ErrConversationPolicyStale) || errors.Is(err, store.ErrPersonBindingConflict) {
			// Archive stable identity and per-message presentation even when the
			// originating room no longer admits shared profile writes.
			refused = append(refused, identifier)
			bare = append(bare, store.ParticipantIdentifier{Type: identifier.Type, Value: identifier.Value})
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("resolve Discord participant: %w", err)
		}
		resolved[identifier] = resolution.ParticipantID
	}
	participantIDs, err := imp.store.EnsureParticipantsByIdentifierContext(ctx, bare)
	if err != nil {
		return nil, fmt.Errorf("resolve Discord participant: %w", err)
	}
	for i, identifier := range refused {
		resolved[identifier] = participantIDs[i]
	}
	return resolved, nil
}

func participantIdentifier(observation participantObservation) store.ParticipantIdentifier {
	return store.ParticipantIdentifier{
		Type:        observation.IdentifierType,
		Value:       observation.IdentifierValue,
		DisplayName: observation.ParticipantLabel,
	}
}

func pageRecipients(observations []recipientObservation,
	resolved map[store.ParticipantIdentifier]int64,
) ([]store.RecipientSet, int64, string, []string) {
	sets := map[string]*store.RecipientSet{
		"from":    {Type: "from"},
		"mention": {Type: "mention"},
	}
	var senderID int64
	var fromLabel string
	var mentionLabels []string
	for _, recipient := range observations {
		observation := recipient.Participant
		participantID := resolved[participantIdentifier(observation)]
		set := sets[recipient.Type]
		if set == nil {
			set = &store.RecipientSet{Type: recipient.Type}
			sets[recipient.Type] = set
		}
		set.ParticipantIDs = append(set.ParticipantIDs, participantID)
		label := observation.PresentationDisplayName
		if label == "" {
			label = observation.ParticipantLabel
		}
		set.DisplayNames = append(set.DisplayNames, label)
		switch recipient.Type {
		case "from":
			senderID = participantID
			fromLabel = label
		case "mention":
			mentionLabels = append(mentionLabels, label)
		}
	}
	return []store.RecipientSet{*sets["from"], *sets["mention"]}, senderID, fromLabel, mentionLabels
}

func (imp *Importer) resolveDeferredReplies(ctx context.Context, sourceID int64) error {
	return imp.store.ResolveDeferredMessageRepliesContext(ctx, sourceID, discordMessageType, imp.pageSize)
}

func (imp *Importer) saveCheckpoint(ctx context.Context,
	syncID int64,
	state *SyncState,
	summary *ImportSummary,
) error {
	checkpoint := imp.checkpoint(state, summary)
	if checkpoint == nil {
		return errors.New("marshal Discord checkpoint")
	}
	if err := imp.store.UpdateSyncCheckpointContext(ctx, syncID, checkpoint); err != nil {
		return fmt.Errorf("save Discord checkpoint: %w", err)
	}
	return nil
}

func (imp *Importer) checkpoint(state *SyncState, summary *ImportSummary) *store.Checkpoint {
	if state == nil || summary == nil {
		return nil
	}
	blob, err := state.Marshal()
	if err != nil {
		return nil
	}
	return &store.Checkpoint{
		PageToken:         blob,
		MessagesProcessed: summary.MessagesProcessed,
		MessagesAdded:     summary.MessagesAdded,
		MessagesUpdated:   summary.MessagesUpdated,
		ErrorsCount:       summary.Errors,
	}
}

func validateDiscordMessage(containerID string, message Message) error {
	if message.ID == "" {
		return errors.New("discord message has an empty ID")
	}
	if _, err := ParseSnowflake(message.ID); err != nil {
		return err
	}
	if message.ChannelID != "" && message.ChannelID != containerID {
		return fmt.Errorf("discord message %s belongs to channel %s, expected %s", message.ID, message.ChannelID, containerID)
	}
	return nil
}

func snowflakeSuccessor(value string) (string, error) {
	parsed, err := ParseSnowflake(value)
	if err != nil {
		return "", err
	}
	if parsed == math.MaxUint64 {
		return "", errors.New("discord snowflake has no successor")
	}
	return strconv.FormatUint(parsed+1, 10), nil
}

func snowflakeAtOrBefore(candidate, upper string) (bool, error) {
	after, err := snowflakeAfter(candidate, upper)
	return !after, err
}

func maximumSnowflake(left, right string) (string, error) {
	if left == "" {
		if _, err := ParseSnowflake(right); err != nil {
			return "", err
		}
		return right, nil
	}
	after, err := snowflakeAfter(right, left)
	if err != nil {
		return "", err
	}
	if after {
		return right, nil
	}
	return left, nil
}

func minimumSnowflake(left, right string) (string, error) {
	if left == "" {
		if _, err := ParseSnowflake(right); err != nil {
			return "", err
		}
		return right, nil
	}
	after, err := snowflakeAfter(left, right)
	if err != nil {
		return "", err
	}
	if after {
		return right, nil
	}
	return left, nil
}
