package slack

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/namematch"
	"go.kenn.io/msgvault/internal/roomretention"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

const sourceTypeSlack = "slack"

// SplitIdentifier parses a slack source identifier ("<team>:<user>").
func SplitIdentifier(identifier string) (teamID, userID string, ok bool) {
	teamID, userID, ok = strings.Cut(identifier, ":")
	return teamID, userID, ok && teamID != "" && userID != ""
}

// defaultCheckpointMinInterval throttles checkpoint flushes: the state blob is
// O(conversations + tracked threads) JSON.
const defaultCheckpointMinInterval = 15 * time.Second

const (
	// checkpointPageInterval flushes the sync checkpoint every N pages inside
	// a single conversation backfill (a busy channel can hold years of pages).
	checkpointPageInterval = 10
	// maintenanceRescanWindow bounds the explicit --maintenance rescan.
	maintenanceRescanWindow = 30 * 24 * time.Hour
	// maxRescanPages caps the rescan walk for pathologically busy channels;
	// busier windows are only fully repaired by --full runs.
	maxRescanPages = 10
)

// convScope carries per-conversation state through the persist call chain.
type convScope struct {
	present         map[string]struct{} // nil unless this walk can cover the entire channel
	retention       conversationpolicy.Tier
	owners          map[string]bool
	channelID       string
	title           string
	convID          int64
	sourceID        int64
	syncID          int64
	opts            ImportOptions
	cs              *ConvState
	toRecipients    []messageRecipient
	membershipReady bool
	// filesHandledExternally lets the offline Slackdump importer preserve the
	// shared message mapping while replacing file rows from exported bytes.
	filesHandledExternally bool
	// indexStoredRows builds search entries from the saved rows. It suits the
	// Slackdump importer, which writes one message at a time and may keep saved
	// recipients that the export omits. API pages leave it unset, because it
	// disables their PostgreSQL batch writes.
	indexStoredRows bool
	mediaQueue      *[]pageMedia
	batchProcessed  *[]string
	budgetUsed      int
	// channelUnreadable is set when a reply fetch finds the conversation
	// unreadable. A walk that sees it must stop without certifying
	// coverage, because the threads it queued were dropped unfetched.
	channelUnreadable bool
	refusedRecorded   bool
}

type messageRecipient struct {
	id     int64
	name   string
	userID string
}

// committed is the run's total committed work for this conversation:
// messages actually processed plus the reply forecasts of recorded-but-
// undrained thread debt. Charging the forecast at recording time keeps the
// root walk loosely aligned with thread progress — a --limit budget bounds
// what a run commits to, not just what it has retrieved so far.
func (cc *convScope) committed() int {
	n := cc.budgetUsed
	if cc.cs != nil {
		n += cc.cs.PendingForecast()
	}
	return n
}

func (cc *convScope) limitReached() bool {
	return cc.opts.Limit > 0 && cc.committed() >= cc.opts.Limit
}

// actualsExhausted reports the budget spent on work actually performed. The
// thread drain gates on this rather than limitReached: draining converts
// forecast into actuals (roughly budget-neutral), so outstanding forecast
// must not block paying the very debt it accounts for.
func (cc *convScope) actualsExhausted() bool {
	return cc.opts.Limit > 0 && cc.budgetUsed >= cc.opts.Limit
}

// pageBudget sizes history page requests to the remaining --limit budget
// (net of committed thread debt), so a small limit cannot be overshot by an
// entire 999-message page.
func (cc *convScope) pageBudget() int {
	if cc.opts.Limit <= 0 {
		return historyPageLimit
	}
	remaining := max(cc.opts.Limit-cc.committed(), 1)
	return min(remaining, historyPageLimit)
}

// drainPageBudget sizes thread-drain page requests to the remaining actual
// budget (see actualsExhausted), floored at 2: the response may lead with
// the already-archived parent, and a one-message page holding only the
// parent would advance nothing. The floor bounds the overshoot at one
// message per drain visit.
func (cc *convScope) drainPageBudget() int {
	if cc.opts.Limit <= 0 {
		return historyPageLimit
	}
	remaining := max(cc.opts.Limit-cc.budgetUsed, 2)
	return min(remaining, historyPageLimit)
}

// Importer ingests one Slack workspace user's conversations into the
// msgvault store. One Import run covers one workspace (= one source).
type Importer struct {
	store          *store.Store
	client         *Client
	res            *participantResolver
	channelNames   map[string]string
	lastCheckpoint time.Time
	// checkpointMinInterval throttles checkpoint flushes; tests set it to 0 to disable the throttle.
	checkpointMinInterval time.Duration
	// now is a clock hook for tests.
	now func() time.Time
	// resumeLoaded is a test hook run after resume state loads and before
	// the run starts, where a concurrent purge must not interleave.
	resumeLoaded func(sourceID int64)
	// opts/sourceID scope the current run (the importer is single-threaded;
	// set at the top of Import/BackfillMedia).
	opts     ImportOptions
	sourceID int64
	// ownerID is the source owner's Slack user ID, which may differ from
	// opts.UserID after a credential replacement.
	ownerID string
	rosters map[int64][]string
}

// NewImporter creates an Importer backed by the given store and Slack client.
func NewImporter(s *store.Store, c *Client, teamID string) *Importer {
	return &Importer{store: s, client: c, res: newParticipantResolver(s, teamID), now: time.Now, checkpointMinInterval: defaultCheckpointMinInterval, rosters: make(map[int64][]string)}
}

func (imp *Importer) mentionName(mention string) string {
	if mention[0] == '#' {
		return imp.channelNames[mention[1:]]
	}
	return imp.res.displayName(mention[1:])
}

func (imp *Importer) scopedToSync(sourceID, syncID int64) *Importer {
	scoped := *imp
	scoped.store = imp.store.ScopedToSync(sourceID, syncID)
	teamID := ""
	if imp.res != nil {
		teamID = imp.res.teamID
	}
	scoped.res = newParticipantResolver(scoped.store, teamID)
	scoped.rosters = make(map[int64][]string)
	return &scoped
}

// errInvalidResumeState distinguishes an unreadable durable state blob from a
// failure to read the store itself. A full repair may discard the former, but
// must continue to fail closed on the latter.
var errInvalidResumeState = errors.New("invalid Slack resume state")

// loadResumeState rebuilds the sync state for a source: NEWEST BLOB WINS,
// wholesale. Every run's first act is to checkpoint its merged resume
// state, so a checkpoint blob is by construction a superset of the success
// blob it was seeded from — and GetLatestCheckpointedSync only returns
// checkpoints from runs newer than the last success. Field-wise blending
// across runs is therefore pure risk with zero benefit: it resurrected
// cleared phase state (a completed window's cleared page cursor re-paired
// with an advanced Cursor = invalid pagination against a foreign bound).
//
// Under CONCURRENT runs on one source (unsupported: daemon plus manual CLI
// simultaneously) newest-wins can drop the older run's tail progress — the
// safe direction: lower boundaries only re-fetch into idempotent upserts.
func (imp *Importer) loadResumeState(ctx context.Context, sourceID int64) (*SyncState, error) {
	cp, err := imp.store.GetLatestCheckpointedSyncContext(ctx, sourceID)
	if err == nil {
		if cp == nil || !cp.CursorBefore.Valid {
			return nil, fmt.Errorf("latest Slack checkpoint has no resume state: %w", errInvalidResumeState)
		}
		state, loadErr := LoadSyncState(cp.CursorBefore.String)
		if loadErr != nil {
			return nil, fmt.Errorf("decode latest Slack checkpoint: %w: %w", loadErr, errInvalidResumeState)
		}
		return state, nil
	}
	if !errors.Is(err, store.ErrSyncRunNotFound) {
		return nil, fmt.Errorf("read latest Slack checkpoint: %w", err)
	}

	prev, err := imp.store.GetLastSuccessfulSyncContext(ctx, sourceID)
	if err == nil {
		if prev == nil || !prev.CursorAfter.Valid {
			return nil, fmt.Errorf("last successful Slack sync has no resume state: %w", errInvalidResumeState)
		}
		state, loadErr := LoadSyncState(prev.CursorAfter.String)
		if loadErr != nil {
			return nil, fmt.Errorf("decode last successful Slack resume state: %w: %w", loadErr, errInvalidResumeState)
		}
		return state, nil
	}
	if !errors.Is(err, store.ErrSyncRunNotFound) {
		return nil, fmt.Errorf("read last successful Slack sync: %w", err)
	}
	return NewSyncState(), nil
}

// Import runs a backfill-then-incremental sync of the workspace user's
// conversations. New conversations backfill their full history (resumable
// across interrupted runs); completed ones fetch only messages newer than
// the stored cursor, then discover late replies with search plus periodic
// canonical thread audits.
func (imp *Importer) Import(ctx context.Context, opts ImportOptions) (_ *ImportSummary, retErr error) {
	start := imp.now()
	if opts.TeamID == "" || opts.UserID == "" {
		return nil, errors.New("slack team and user IDs required")
	}
	src, err := imp.bindSource(ctx, opts)
	if err != nil {
		return nil, err
	}
	sum := &ImportSummary{SourceID: src.ID}

	// Own the source before reading resume state: a purge that commits after
	// this read would otherwise be undone by checkpointing the stale state.
	execution, err := imp.store.AcquireSyncExecutionContext(ctx, src.ID)
	if err != nil {
		return nil, fmt.Errorf("acquire Slack sync execution: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, execution.Release()) }()

	state, err := imp.loadResumeState(ctx, src.ID)
	if err != nil {
		if !opts.Full || !errors.Is(err, errInvalidResumeState) {
			return nil, fmt.Errorf("load Slack resume state: %w", err)
		}
		state = NewSyncState()
	}
	// Checkpoints from before principal tracking were written by the
	// source's own user; only a different credential user needs a re-walk.
	if state.PrincipalID == "" {
		state.PrincipalID = imp.ownerID
	}
	if opts.RevalidatePrincipal && state.PrincipalID != opts.UserID {
		state = state.resetForRepair()
	}
	if opts.Full {
		// --full starts a repair SESSION, not a one-shot: the reset is
		// checkpointed as this run's first act, making it the newest state
		// blob (which resume selection takes wholesale), and the session
		// persists until every eligible conversation's walk completes and
		// all thread debt is paid. A --full while a repair is already in
		// flight therefore CONTINUES it — interrupted and --limit-scoped
		// repairs converge across runs of any kind instead of restarting
		// at the newest page forever.
		if !state.RepairPending {
			state = state.resetForRepair()
		}
	}

	state.PrincipalID = opts.UserID
	if imp.resumeLoaded != nil {
		imp.resumeLoaded(src.ID)
	}
	syncID, err := execution.StartSyncContext(ctx, sourceTypeSlack, "")
	if err != nil {
		return nil, err
	}
	imp = imp.scopedToSync(src.ID, syncID)
	// Save the final in-memory state on interruption, including errors
	// returned before the next throttled checkpoint. Scheduler handoffs
	// remain resumable without being reported as provider failures.
	defer func() {
		if retErr != nil {
			if state.HistoryPass != nil && state.HistoryPass.FetchErrors > 0 && sum.FetchErrors == 0 {
				retErr = errors.Join(retErr, fmt.Errorf("partial Slack sync: earlier attempts had %d fetch error(s)", state.HistoryPass.FetchErrors))
			}
			retErr = errors.Join(retErr, imp.store.InterruptSyncWithCheckpoint(ctx, syncID, retErr, imp.failCheckpoint(state, sum)))
		}
	}()

	// Persist the merged resume state immediately: if this run fails before
	// its first checkpoint, the next run must still find the prior progress.
	// Load-bearing for newest-wins resume and the --full reset — fatal on
	// failure, never silent.
	if err = imp.checkpointNow(ctx, syncID, state, sum); err != nil {
		return sum, err
	}

	// Identity resolution is load-bearing for cross-archive dedup: without
	// the member cache every sender would resolve as a bare ID, splitting
	// people from their mail identities.
	if err = imp.res.loadUsers(ctx, imp.client); err != nil {
		return sum, fmt.Errorf("refresh slack users: %w", err)
	}
	searchReplies := imp.client.canRead("search:read")
	if searchReplies {
		state.HistoryPass = nil
	} else if state.HistoryPass == nil || state.HistoryPass.NoThreads != opts.NoThreads ||
		state.HistoryPass.Maintenance != opts.Maintenance || state.HistoryPass.Limit != opts.Limit {
		state.HistoryPass = &HistoryPass{
			Visited: map[string]bool{}, NoThreads: opts.NoThreads,
			Maintenance: opts.Maintenance, Limit: opts.Limit,
		}
	}
	// File metadata still arrives with channel messages. Without files:read,
	// keep it pending rather than attempting downloads the token cannot make.
	if !imp.client.canRead("files:read") {
		opts.NoMedia = true
		imp.opts.NoMedia = true
	}

	var allConvs []Conversation
	imp.channelNames = make(map[string]string)
	err = imp.client.AllConversations(ctx, func(c Conversation) error {
		imp.channelNames[c.ID] = c.Name
		allConvs = append(allConvs, c)
		return nil
	})
	if err != nil {
		return sum, fmt.Errorf("enumerate slack conversations: %w", err)
	}
	severalWorkspaces, err := imp.store.HasSeveralAccounts(ctx, sourceTypeSlack)
	if err != nil {
		return sum, fmt.Errorf("list Slack workspaces: %w", err)
	}
	convs, err := resolveConversationSelection(ctx, allConvs, &opts, state, severalWorkspaces)
	if err != nil {
		return sum, err
	}
	for _, id := range opts.ChannelIDs {
		if _, listed := imp.channelNames[id]; !listed {
			// The credential user no longer sees this conversation: it was
			// deleted, archived away, or the user left it.
			sum.UnavailableChannels = append(sum.UnavailableChannels, id)
			imp.recordItem(ctx, syncID, id, "selection", store.SyncRunItemStatusSkipped, "slack_channel_unavailable", nil)
		}
	}

	// Spend interrupted runs on the oldest uncovered history first. In
	// enumeration order, already-refreshed channels can consume every run's
	// budget auditing old threads while later channels never get a turn.
	// A recent skip also yields its turn without claiming history coverage.
	// Both markers persist across daemon restarts.
	schedulingTime := func(c Conversation) time.Time {
		cs := state.EnsureConv(c.ID)
		if tsLess(cs.Cursor, cs.LastSkippedAt) {
			return tsTime(cs.LastSkippedAt)
		}
		return tsTime(cs.Cursor)
	}
	slices.SortStableFunc(convs, func(a, b Conversation) int {
		return schedulingTime(a).Compare(schedulingTime(b))
	})

	pass := cmp.Or(state.HistoryPass, &HistoryPass{})
	if pass.Skipped == nil {
		pass.Skipped = map[string]bool{}
	}
	targets := map[string]sweepTarget{}
	for idx := range convs {
		c := &convs[idx]
		if pass.Visited[c.ID] {
			continue
		}
		if err = ctx.Err(); err != nil {
			return sum, err
		}
		before := sum.MessagesProcessed
		fetchErrors := sum.FetchErrors - sum.refusedFetches
		if !opts.NoThreads && (!searchReplies || (opts.ChannelIDs != nil && !strings.HasPrefix(c.ID, "C"))) {
			cs := state.EnsureConv(c.ID)
			// Without usable search, revisit old roots for new replies on every
			// sync. Resume an existing walk intact. Finish the incremental
			// window after each audit before starting another, so limited
			// runs cannot starve new top-level messages.
			if cs.Done && !cs.ThreadsPending && len(cs.PendingThreads) == 0 &&
				cs.BackfillLatest == "" && !tsLess(cs.Cursor, cs.auditSettledAt()) {
				cs.ThreadsPending = true
				cs.AuditPending = true
			}
		}
		var cc *convScope
		cc, err = imp.syncConversation(ctx, syncID, src.ID, c, opts, state, sum)
		pass.FetchErrors += sum.FetchErrors - sum.refusedFetches - fetchErrors
		if err != nil {
			return sum, err
		}
		delete(pass.Skipped, c.ID)
		if cc.retention == conversationpolicy.Skip {
			pass.Skipped[c.ID] = true
		} else if cc.membershipReady && state.EnsureConv(c.ID).Done {
			targets[c.ID] = sweepTarget{retention: cc.retention, convID: cc.convID, title: cc.title, toRecipients: cc.toRecipients}
		}
		if state.HistoryPass != nil {
			if cc.refusedRecorded {
				releaseVisitedAfterSkips(state, convs)
			} else {
				// Other failed visits still take their turn. Carry their errors until
				// this pass ends, then retry them in the next pass so one broken
				// channel cannot prevent healthy channels from refreshing.
				state.HistoryPass.Visited[c.ID] = true
			}
		}
		sum.ConversationsProcessed++
		if opts.Progress != nil {
			opts.Progress(fmt.Sprintf("conversation %d/%d (%s): %d messages",
				idx+1, len(convs), conversationTitle(c, imp.res.displayName), sum.MessagesProcessed-before))
		}
		// Flush checkpoint so an interrupted run resumes from this point.
		if err = imp.checkpoint(ctx, syncID, state, sum); err != nil {
			return sum, err
		}
	}

	// Reply sweep: discovers thread replies created since the watermark and
	// archives them canonically. Limited runs participate with a work
	// budget — certification parks safely when it runs out, so standing
	// --limit schedules still converge on reply discovery. --no-threads
	// skips it explicitly.
	if !opts.NoThreads && searchReplies {
		if err = imp.sweepReplies(ctx, syncID, targets, state, sum); err != nil {
			return sum, err
		}
		if err = imp.checkpoint(ctx, syncID, state, sum); err != nil {
			return sum, err
		}
	}

	if err = imp.store.RecomputeConversationStatsContext(ctx, src.ID); err != nil {
		return sum, err
	}
	// A repair session ends only on a clean pass that leaves nothing owed
	// among the conversations this run could actually reach.
	fetchErrors := sum.FetchErrors
	if state.HistoryPass != nil {
		fetchErrors = state.HistoryPass.FetchErrors + sum.refusedFetches
	}
	if state.RepairPending && fetchErrors == 0 {
		eligible := make(map[string]bool, len(convs))
		for _, c := range convs {
			if !pass.Skipped[c.ID] {
				eligible[c.ID] = true
			}
		}
		state.RepairPending = !state.RepairComplete(eligible)
	}
	var fetchErr error
	if fetchErrors > 0 {
		// Retain the failure after clearing traversal state: cancellation of
		// the final checkpoint must not turn this pass into a clean handoff.
		fetchErr = fmt.Errorf("partial Slack sync: %d fetch error(s)", fetchErrors)
		state.HistoryPass = nil
	}
	// Mid-run checkpoints are throttled, so persist the final counters before
	// completing (CompleteSync only writes status and cursor).
	if err = imp.checkpointNow(ctx, syncID, state, sum); err != nil {
		return sum, errors.Join(err, fetchErr)
	}
	if fetchErr != nil {
		// Keep per-channel debt for the next pass while reporting this failure.
		sum.Duration = imp.now().Sub(start)
		return sum, fetchErr
	}
	completedState := *state
	completedState.HistoryPass = nil
	blob, _ := completedState.Marshal()
	if err = imp.store.CompleteSyncContext(ctx, syncID, blob); err != nil {
		return sum, err
	}
	sum.Duration = imp.now().Sub(start)
	return sum, nil
}

// bindSource resolves the run's source and records its owner, the user whose
// messages are "from me". A supplied SourceID keeps the owner from the source
// identifier, so replacing the credential user does not reattribute history.
func (imp *Importer) bindSource(ctx context.Context, opts ImportOptions) (*store.Source, error) {
	if opts.SourceID == 0 {
		src, err := imp.store.GetOrCreateSourceContext(ctx, sourceTypeSlack, opts.TeamID+":"+opts.UserID)
		if err != nil {
			return nil, err
		}
		imp.opts, imp.sourceID, imp.ownerID = opts, src.ID, opts.UserID
		return src, nil
	}
	src, err := imp.store.GetSourceByIDContext(ctx, opts.SourceID)
	if err != nil {
		return nil, err
	}
	owner, ok := strings.CutPrefix(src.Identifier, opts.TeamID+":")
	if src.SourceType != sourceTypeSlack || !ok || owner == "" {
		return nil, errors.New("slack source does not match the credential workspace")
	}
	imp.opts, imp.sourceID, imp.ownerID = opts, src.ID, owner
	return src, nil
}

// includeConversation applies the conversation selection policy. DMs and
// group DMs are selected only by ExcludeDMs/ExcludeGroupDMs (the name
// filters exist to skip noisy channels, not people). Private channels also
// honor ExcludePrivateChannels; all channels honor the name filters.
func includeConversation(c *Conversation, opts *ImportOptions) bool {
	if opts.ChannelIDs != nil && !slices.Contains(opts.ChannelIDs, c.ID) {
		return false
	}
	if c.IsIM {
		return !opts.ExcludeDMs
	}
	if c.IsMpim {
		return !opts.ExcludeGroupDMs
	}
	if c.IsPrivate && opts.ExcludePrivateChannels {
		return false
	}
	if slices.Contains(opts.ExcludeChannels, c.Name) {
		return false
	}
	if len(opts.IncludeChannels) == 0 {
		return true
	}
	return slices.Contains(opts.IncludeChannels, c.Name)
}

// resolveConversationSelection resolves configured channel include/exclude
// names against the workspace's listed channels (matching current names,
// Slack's previous_names, and channel IDs remembered in state) and rejects
// unmatched names before any conversation is archived. With several workspaces
// it only warns, because the name may belong to another one.
func resolveConversationSelection(ctx context.Context, all []Conversation, opts *ImportOptions, state *SyncState, severalWorkspaces bool) ([]Conversation, error) {
	var channels []Conversation
	var channelNames []string
	for _, c := range all {
		if c.IsIM || c.IsMpim {
			continue
		}
		channels = append(channels, c)
		if c.Name != "" {
			channelNames = append(channelNames, c.Name)
		}
	}
	slices.Sort(channelNames)
	channelNames = slices.Compact(channelNames)

	nextExcluded := make(map[string][]string, len(opts.ExcludeChannels))
	excludedIDs := make(map[string]bool)
	var unknownExclude []string
	seenExclude := make(map[string]bool, len(opts.ExcludeChannels))
	for _, name := range opts.ExcludeChannels {
		if seenExclude[name] {
			continue
		}
		seenExclude[name] = true
		remembered := state.ExcludedChannelIDs[name]
		matched := matchSlackChannelName(name, channels, remembered)
		if len(matched) > 0 {
			merged := mergeSortedUnique(remembered, matched)
			nextExcluded[name] = merged
			for _, id := range merged {
				excludedIDs[id] = true
			}
		} else if len(remembered) > 0 {
			// Previously matched channel is no longer listed (e.g. left or
			// deleted); keep remembering its ID in case the user rejoins.
			kept := slices.Clone(remembered)
			nextExcluded[name] = kept
			for _, id := range kept {
				excludedIDs[id] = true
			}
		} else {
			unknownExclude = append(unknownExclude, name)
		}
	}

	nextIncluded := make(map[string][]string, len(opts.IncludeChannels))
	includedIDs := make(map[string]bool)
	var unknownInclude []string
	seenInclude := make(map[string]bool, len(opts.IncludeChannels))
	for _, name := range opts.IncludeChannels {
		if seenInclude[name] {
			continue
		}
		seenInclude[name] = true
		remembered := state.IncludedChannelIDs[name]
		matched := matchSlackChannelName(name, channels, remembered)
		if len(matched) > 0 {
			merged := mergeSortedUnique(remembered, matched)
			nextIncluded[name] = merged
			for _, id := range merged {
				includedIDs[id] = true
			}
		} else {
			unknownInclude = append(unknownInclude, name)
		}
	}

	if len(unknownExclude) > 0 || len(unknownInclude) > 0 {
		unknown := unknownSlackChannelsError(unknownExclude, unknownInclude, channelNames)
		if !severalWorkspaces {
			return nil, unknown
		}
		logging.FromContext(ctx).Warn("Slack channel filter matches nothing in this workspace", "team", opts.TeamID, "error", unknown)
	}

	if len(nextExcluded) == 0 {
		state.ExcludedChannelIDs = nil
	} else {
		state.ExcludedChannelIDs = nextExcluded
	}
	if len(nextIncluded) == 0 {
		state.IncludedChannelIDs = nil
	} else {
		state.IncludedChannelIDs = nextIncluded
	}

	var convs []Conversation
	for _, c := range all {
		if opts.ChannelIDs != nil && !slices.Contains(opts.ChannelIDs, c.ID) {
			continue
		}
		if c.IsIM {
			if !opts.ExcludeDMs {
				convs = append(convs, c)
			}
			continue
		}
		if c.IsMpim {
			if !opts.ExcludeGroupDMs {
				convs = append(convs, c)
			}
			continue
		}
		if c.IsPrivate && opts.ExcludePrivateChannels {
			continue
		}
		if excludedIDs[c.ID] {
			continue
		}
		if len(opts.IncludeChannels) > 0 && !includedIDs[c.ID] {
			continue
		}
		convs = append(convs, c)
	}
	return convs, nil
}

func matchSlackChannelName(name string, channels []Conversation, remembered []string) []string {
	if name == "" {
		return nil
	}
	var ids []string
	for _, c := range channels {
		if c.Name == name || slices.Contains(c.PreviousNames, name) || slices.Contains(remembered, c.ID) {
			ids = append(ids, c.ID)
		}
	}
	return ids
}

func mergeSortedUnique(a, b []string) []string {
	merged := make([]string, 0, len(a)+len(b))
	merged = append(merged, a...)
	merged = append(merged, b...)
	slices.Sort(merged)
	return slices.Compact(merged)
}

func unknownSlackChannelsError(unknownExclude, unknownInclude, available []string) error {
	var parts []string
	if len(unknownExclude) > 0 {
		parts = append(parts, formatUnknownSlackChannels("exclude_channels", unknownExclude, available))
	}
	if len(unknownInclude) > 0 {
		parts = append(parts, formatUnknownSlackChannels("channels", unknownInclude, available))
	}
	return errors.New(strings.Join(parts, "; "))
}

func formatUnknownSlackChannels(setting string, missing, available []string) string {
	entries := make([]string, 0, len(missing))
	for _, name := range missing {
		suggestions := suggestSlackChannelNames(name, available)
		if len(suggestions) > 0 {
			entries = append(entries, fmt.Sprintf("%q (did you mean %s?)", name, strings.Join(suggestions, ", ")))
		} else {
			entries = append(entries, strconv.Quote(name))
		}
	}
	noun := "channel"
	if len(missing) > 1 {
		noun = "channels"
	}
	return fmt.Sprintf("unknown Slack %s in %s: %s", noun, setting, strings.Join(entries, ", "))
}

func suggestSlackChannelNames(want string, available []string) []string {
	norm := strings.ToLower(strings.TrimPrefix(strings.TrimSpace(want), "#"))
	if norm == "" {
		return nil
	}
	allowTypo := utf8.RuneCountInString(norm) > 1
	var suggestions []string
	for _, candidate := range available {
		lc := strings.ToLower(candidate)
		if lc == norm || strings.Contains(lc, norm) || (allowTypo && namematch.AtMostOne(lc, norm)) {
			suggestions = append(suggestions, strconv.Quote(candidate))
		}
	}
	return suggestions
}

// syncConversation ensures the conversation row and membership, then walks
// the conversation's next pinned window (the initial backfill and every
// incremental fetch are the same walk). Thread replies are owed by the
// walks as recorded drain debt (paid before anything else each run) and
// discovered by the reply sweep thereafter.
func (imp *Importer) syncConversation(ctx context.Context, syncID, sourceID int64, c *Conversation, opts ImportOptions, state *SyncState, sum *ImportSummary) (_ *convScope, retErr error) {
	if c.IsIM {
		if err := imp.res.loadMissingUser(ctx, c.User); err != nil {
			return nil, err
		}
	}
	title := conversationTitle(c, imp.res.displayName)
	convID, err := imp.store.EnsureConversationWithTypeContext(ctx, sourceID, c.ID, conversationType(c), title)
	if err != nil {
		return nil, err
	}
	defer func() {
		_, refreshErr := imp.store.RefreshConversationPolicyIfNeeded(ctx, []int64{convID}, imp.now())
		retErr = errors.Join(retErr, refreshErr)
		if refreshErr == nil {
			retErr = errors.Join(retErr, imp.replayRoster(ctx, convID))
		}
	}()
	toRecipients, participantCount, err := imp.ensureMembership(ctx, syncID, convID, c, opts, sum)
	if err != nil {
		return nil, err
	}

	if _, err := imp.store.RefreshConversationPolicyIfNeeded(ctx, []int64{convID}, imp.now()); err != nil {
		return nil, err
	}
	cs := state.EnsureConv(c.ID)
	cc := &convScope{
		channelID: c.ID, title: title,
		convID: convID, sourceID: sourceID, syncID: syncID,
		opts: opts, cs: cs, toRecipients: toRecipients,
		membershipReady: !c.IsMpim || toRecipients != nil,
	}
	cc.opts.MediaConversation = attachmentpolicy.Conversation{
		Type: conversationType(c), ParticipantCount: participantCount,
	}
	cc.retention, err = roomretention.Tier(ctx, imp.store, convID)
	if err != nil || cc.retention == conversationpolicy.Skip {
		return cc, err
	}
	// MPIM membership defines every message's "to" snapshot. A failed
	// members call must hold both history and reply debt so the retry can
	// persist messages only after their recipients are known.
	if !cc.membershipReady {
		return cc, nil
	}

	// DEBT IS SENIOR TO NEW WORK — both debt channels, uniformly. The
	// drain list first (its pages already advanced past these roots), then
	// the catch-up walk (--no-threads backfills, non-channel gap recovery,
	// stamp-less adoption): both are finite, and running them behind the
	// window walk would let a channel whose top-level arrival rate
	// saturates --limit starve the debt forever while the windows keep up.
	if len(cs.PendingThreads) > 0 && !opts.NoThreads {
		if err := imp.drainPendingThreads(ctx, cc, sum); err != nil {
			return nil, err
		}
		if cc.channelUnreadable {
			return cc, nil
		}
	}
	if cs.Done && cs.ThreadsPending && !opts.NoThreads {
		if err := imp.threadCatchUp(ctx, cc, state, sum); err != nil {
			return nil, err
		}
		if cc.channelUnreadable {
			return cc, nil
		}
	}

	// One-page invariant: a walk never fetches a new history page while
	// thread debt is outstanding, which is what keeps the pending list
	// bounded by a single page's roots. --no-threads runs may still page
	// (they record conversation-level debt, never list entries).
	if len(cs.PendingThreads) == 0 || opts.NoThreads {
		if err := imp.walkWindow(ctx, cc, state, sum); err != nil {
			return nil, err
		}
		if cc.channelUnreadable {
			return cc, nil
		}
	}
	// Second chance for catch-up debt: the run that COMPLETES the initial
	// walk pays it immediately (budget permitting) instead of waiting a
	// run — the senior slot above ran while Done was still false. No
	// starvation risk: already-Done conversations get the senior slot.
	if cs.Done && cs.ThreadsPending && !opts.NoThreads {
		if err := imp.threadCatchUp(ctx, cc, state, sum); err != nil {
			return nil, err
		}
	}
	// The maintenance rescan (edits and reaction repair) runs only when
	// explicitly requested: archives ignore post-capture mutations by
	// default. It never charges the fetch budget and is skipped on
	// scoped runs regardless.
	if cs.Done && opts.Maintenance && opts.Limit == 0 {
		if err := imp.rescanHead(ctx, cc, sum); err != nil {
			return nil, err
		}
	}
	return cc, nil
}

// unknownMembershipCount is the participant count an unreadable members
// listing evaluates as. Unknown membership must not pass as a conversation
// under the threshold, so it fails closed while a limit is configured; the
// skips that follow are retryable once the listing can be read again.
func unknownMembershipCount(policy attachmentpolicy.Policy) int {
	if policy.MaxParticipants > 0 {
		return policy.MaxParticipants + 1
	}
	return 0
}

// ensureMembership records the conversation's member list and returns the
// participant count media policy evaluates it against. Channel failures are
// isolated from message archiving, while MPIM callers hold progress because
// membership defines their per-message recipient snapshot. The roster size is
// also archived on the conversation: a media backfill re-reads the archive
// rather than the workspace, so an unreadable listing has to be
// distinguishable there from a conversation with few members.
func (imp *Importer) ensureMembership(ctx context.Context, syncID, convID int64, c *Conversation, opts ImportOptions, sum *ImportSummary) ([]messageRecipient, int, error) {
	var userIDs []string
	add := func(userID string) error {
		if userID != "" {
			userIDs = append(userIDs, userID)
		}
		return nil
	}
	if c.IsIM {
		if err := add(c.User); err != nil {
			return nil, 0, err
		}
		if err := add(opts.UserID); err != nil {
			return nil, 0, err
		}
	} else {
		if err := imp.client.AllMembers(ctx, c.ID, add); err != nil {
			if ctx.Err() != nil {
				return nil, 0, ctx.Err()
			}
			if errors.Is(err, ErrNotFound) {
				imp.recordItem(ctx, syncID, c.ID, "membership", store.SyncRunItemStatusSkipped, "slack_channel_gone", err)
				// Known-gone is distinct from a transient outage. Let the
				// history path confirm/record the gone conversation rather
				// than parking it forever as missing membership; whatever
				// roster earlier runs archived is the last one there was.
				return []messageRecipient{}, 0, nil
			}
			// Isolated (message archiving proceeds) but honest: a members
			// listing outage is a fetch failure and the run must report
			// partial, not success.
			imp.recordItem(ctx, syncID, c.ID, "membership", store.SyncRunItemStatusError, "slack_fetch_error", err)
			sum.FetchErrors++
			sum.Errors++
			// Store failures stay fatal here (see processMessage): the archived
			// roster decides later downloads, so failing to record the outage
			// would silently restore the fail-open behavior.
			if merr := imp.store.MarkConversationMemberCountUnknownContext(ctx, convID); merr != nil {
				return nil, 0, merr
			}
			return nil, unknownMembershipCount(opts.MediaPolicy), nil
		}
	}
	// Complete the provider fetch before entering any rich mutation fence.
	if err := imp.store.SetConversationMemberCountContext(ctx, convID, len(userIDs)); err != nil {
		return nil, 0, err
	}
	if _, err := imp.store.RefreshConversationPolicyIfNeeded(ctx, []int64{convID}, imp.now()); err != nil {
		return nil, 0, err
	}
	full, err := imp.store.ConversationFullEligibleContext(ctx, convID)
	if err != nil {
		return nil, 0, err
	}
	if !full {
		imp.rosters[convID] = userIDs
	}
	var members []store.ConversationParticipantRef
	directRecipients := make([]messageRecipient, 0)
	for _, userID := range userIDs {
		if err := imp.res.loadMissingUser(ctx, userID); err != nil {
			return nil, 0, err
		}
		pid, err := imp.res.resolveID(ctx, userID, convID)
		if err != nil {
			return nil, 0, err
		}
		if pid == 0 {
			continue
		}
		members = append(members, store.ConversationParticipantRef{ParticipantID: pid, Role: "member"})
		if c.IsIM || c.IsMpim {
			directRecipients = append(directRecipients, messageRecipient{id: pid, name: imp.res.displayName(userID), userID: userID})
		}
	}
	// Two Slack users that resolve to one participant are still two members.
	memberCount := len(members)
	members, directRecipients = imp.res.currentMembership(members, directRecipients)
	if err := imp.store.ReplaceConversationParticipantsContext(ctx, convID, members); err != nil {
		return nil, 0, err
	}
	if err := imp.store.SetConversationMemberCountContext(ctx, convID, memberCount); err != nil {
		return nil, 0, err
	}
	return directRecipients, memberCount, nil
}

func (imp *Importer) replayRoster(ctx context.Context, convID int64) error {
	roster, ok := imp.rosters[convID]
	if !ok {
		return nil
	}
	full, err := imp.store.ConversationFullEligibleContext(ctx, convID)
	if err != nil || !full {
		return err
	}
	for _, id := range roster {
		if _, err := imp.res.resolveID(ctx, id, convID); err != nil {
			return err
		}
	}
	delete(imp.rosters, convID)
	return nil
}

// walkWindow walks one pinned window of the conversation's top-level
// history newest→oldest via cursor pages: the initial backfill covers
// ("", pin] and every later (incremental) walk covers (Cursor, pin]. The
// pin is the EXACT instant the walk started, never rounded forward — a
// forward-rounded pin would claim coverage of instants the walk cannot have
// covered and let arrivals inside the rounding shift the pinned pagination
// — and the window is inclusive of the pin, matching Cursor's
// covered-through meaning. Pinning happens BEFORE the first page: page
// cursors index into the bounded window, so introducing the bound mid-walk
// would shift the window under an already-issued cursor and skip messages.
// On completion Cursor advances to the pin (an empty window is one cheap
// page). Fetch errors leave the walk resumable rather than failing the run.
func (imp *Importer) walkWindow(ctx context.Context, cc *convScope, state *SyncState, sum *ImportSummary) error {
	cs := cc.cs
	initial := !cs.Done
	// A resumed walk lacks the IDs returned before its saved cursor.
	if initial && cs.BackfillCursor == "" && !cc.opts.NoThreads {
		cc.present = make(map[string]struct{})
	}
	if cs.BackfillLatest == "" {
		cs.BackfillLatest = tsFormat(imp.now())
	}
	pages := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if cc.limitReached() {
			return nil // resumable: the pin and page cursor persist
		}
		// The window floor overlaps back by the margin (like the sweep's):
		// the pin is OUR clock, message ts is SLACK's — skew between them
		// could otherwise hide a message created just below the pin after
		// the walk read that region. Overlap re-fetches resolve into
		// idempotent upserts.
		oldest := cs.Cursor
		if oldest != "" {
			oldest = overlapFloor(oldest)
		}
		page, err := imp.client.historyPageWithLimit(ctx, HistoryParams{
			ChannelID: cc.channelID,
			Cursor:    cs.BackfillCursor,
			Oldest:    oldest,
			Latest:    cs.BackfillLatest,
			Inclusive: true,
		}, cc.pageBudget())
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, ErrInvalidCursor) && cs.BackfillCursor != "" {
				cs.BackfillCursor = ""
				continue
			}
			if errors.Is(err, ErrNotFound) {
				// Enumerated but unreadable (observed live: a sandbox
				// provisioning-bot DM) or since deleted. There is nothing to
				// fetch — recording it as a hard error would wedge every
				// future run into partial failure. A vacuous stamp keeps
				// the stamp-less adoption from flagging catch-up churn for
				// a channel with nothing to cover.
				imp.recordItem(ctx, cc.syncID, cc.channelID, "fetch", store.SyncRunItemStatusSkipped, "slack_channel_gone", err)
				cs.Done = true
				cs.BackfillCursor, cs.BackfillLatest = "", ""
				cs.LastSkippedAt = tsFormat(imp.now())
				if cs.SweptThrough == "" {
					cs.SweptThrough = tsFormat(imp.now())
				}
				return nil
			}
			imp.recordFetchError(ctx, cc, cc.channelID, "fetch", err, sum)
			return nil
		}
		if page.IsLimited {
			cc.present = nil // Slack hid older history behind the plan limit.
		}
		if err := imp.processPage(ctx, cc, page.Messages, sum); err != nil {
			return err
		}
		cc.budgetUsed += len(page.Messages)
		// Record each discovered root as durable thread-drain debt BEFORE the
		// page's cursor advances: "cursor past page" means "page durable and
		// its thread debt recorded". Recording charges the root's
		// reply_count forecast against the budget (see committed), so a run
		// commits to the reply work even when the drain is deferred.
		if cc.opts.NoThreads {
			// An initial walk consumed threadless flags catch-up debt
			// UNCONDITIONALLY — the flag means "this history was walked
			// without thread coverage", not "threads existed at walk time".
			// A message with no replies today can gain its first reply
			// later, and for a never-swept conversation the sweep-boundary
			// adoption falls back to Cursor, which threadless windows keep
			// advancing — the reply would land below every future floor.
			// The catch-up walk re-reads history at ITS OWN time, when such
			// a message reports reply_count and is recovered. Incremental
			// windows still need no flag: their roots' replies all postdate
			// the (stalled, since sweeps skip --no-threads runs) sweep
			// boundaries, so the next threaded sweep owns them by creation
			// time.
			if initial {
				cs.ThreadsPending = true
			}
		} else {
			for i := range page.Messages {
				m := &page.Messages[i]
				if m.IsThreadRoot() {
					cs.RecordPendingThread(m.TS, m.ReplyCount)
				}
			}
		}
		// Advance page consumption BEFORE draining its threads so cancellation
		// mid-drain persists the next page cursor (or completed window) with
		// the remaining thread debt instead of replaying this page on resume.
		prevDone, prevCursor := cs.Done, cs.Cursor
		prevBackfillLatest := cs.BackfillLatest
		prevSweptThrough := cs.SweptThrough
		prevThreadsPending := cs.ThreadsPending
		if page.NextCursor == "" {
			cs.Done = true
			cs.BackfillCursor = ""
			// Guard against a stale-merge resurrected window whose pin is
			// older than the covered-through bound: Cursor never regresses.
			if tsLess(cs.Cursor, cs.BackfillLatest) {
				cs.Cursor = cs.BackfillLatest
			}
			// A THREADED initial walk certifies its own reply coverage at
			// completion: the inline drains covered every thread through
			// the pin. Stamping here (crash-safe via the conversation-loop
			// checkpoint) means the sweep never has to GUESS this
			// conversation's boundary — Cursor keeps advancing with every
			// later window, so a run that dies before its sweep phase must
			// not leave the stamp to a fallback that reads a moved value.
			if initial && !cc.opts.NoThreads && cs.SweptThrough == "" {
				cs.SweptThrough = cs.BackfillLatest
			}
			if initial && !cc.opts.NoThreads && cs.AuditedThrough == "" {
				cs.AuditedThrough = cs.BackfillLatest
			}
			cs.BackfillLatest = ""
		} else {
			cs.BackfillCursor = page.NextCursor
		}
		if !cc.opts.NoThreads {
			if err := imp.drainPendingThreads(ctx, cc, sum); err != nil {
				return err
			}
			if cc.channelUnreadable {
				// drainPendingThreads dropped PendingThreads and cleared
				// BackfillCursor and AuditedThrough. Restore window state so
				// this walk does not certify coverage for unfetched threads.
				cs.Done, cs.Cursor = prevDone, prevCursor
				cs.BackfillLatest = prevBackfillLatest
				cs.SweptThrough = prevSweptThrough
				cs.ThreadsPending = prevThreadsPending
				return nil // resumable; this page's threads were never fetched
			}
		}
		if page.NextCursor == "" {
			if cc.present != nil && len(cs.PendingThreads) == 0 {
				// Slack's clock can put archived messages beyond our inclusive history pin.
				covered := func(id string) bool {
					ts, ok := strings.CutPrefix(id, cc.channelID+":")
					return ok && !tsLess(prevBackfillLatest, ts)
				}
				_, err := imp.store.ReconcileConversationMessageWindow(ctx, cc.sourceID, cc.convID, cc.present, covered)
				if err != nil {
					// Replay the whole window to rebuild the in-memory set of IDs.
					cs.Done, cs.Cursor = prevDone, prevCursor
					cs.BackfillLatest = prevBackfillLatest
					cs.SweptThrough = prevSweptThrough
					cs.AuditedThrough = ""
					return err
				}
			}
			return nil
		}
		if len(cs.PendingThreads) > 0 {
			// The drain was clipped by the budget or a fetch failure: hold
			// further paging (one-page invariant). The debt and the advanced
			// cursor persist together, so the next run drains first and
			// resumes from the next page — every limited run makes durable
			// progress.
			return nil
		}
		pages++
		if pages%checkpointPageInterval == 0 {
			if err := imp.checkpoint(ctx, cc.syncID, state, sum); err != nil {
				return err
			}
		}
	}
}

// drainPendingThreads pays the conversation's recorded thread debt head-
// first. Each thread resumes from its DrainedTo ts (oldest-exclusive), so
// progress is durable at reply granularity and the root is not refetched on
// resume. Fetched messages charge the budget as actuals while decrementing
// the entry's forecast — converting the charge recorded at discovery time
// rather than paying twice. Fetch failures park the entry at its resume
// point and are isolated like all fetch errors; only store/context failures
// abort the run.
func (imp *Importer) drainPendingThreads(ctx context.Context, cc *convScope, sum *ImportSummary) error {
	cs := cc.cs
	if cc.opts.Progress != nil && len(cs.PendingThreads) > 0 {
		cc.opts.Progress(fmt.Sprintf("%s: draining %d owed thread(s), ~%d replies remaining",
			cc.channelID, len(cs.PendingThreads), cs.PendingForecast()))
	}
	for len(cs.PendingThreads) > 0 {
		if err := ctx.Err(); err != nil {
			return err
		}
		if cc.actualsExhausted() {
			return nil // debt persists; the next run drains first
		}
		pt := &cs.PendingThreads[0]
		oldest := pt.DrainedTo
		if oldest == "" {
			oldest = pt.RootTS // the root itself was archived with its page
		}
		page, err := imp.client.repliesPageWithLimit(ctx, cc.channelID, pt.RootTS, "", oldest, cc.drainPageBudget())
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, ErrChannelNotFound) {
				// The conversation itself is unreadable, so every queued
				// thread would fail the same way. Drop them rather than wedge
				// the conversation behind debt it may never pay. Their walk's
				// page cursor is already past their roots and the audit pin
				// claims they were fetched, so clear both: the walk restarts
				// within its window, and the next audit fetches every thread.
				// If the walk already finished (Done with no open window),
				// flag catch-up debt so dropped threads are recovered once
				// access returns even when search sweeps are enabled.
				imp.recordItem(ctx, cc.syncID, cc.channelID, "fetch", store.SyncRunItemStatusSkipped, "slack_channel_gone", err)
				cs.PendingThreads = nil
				cs.BackfillCursor, cs.CatchUpCursor = "", ""
				cs.AuditedThrough = ""
				if cs.Done && cs.BackfillLatest == "" {
					cs.ThreadsPending = true
				}
				cs.LastSkippedAt = tsFormat(imp.now())
				cc.channelUnreadable = true
				return nil
			}
			if errors.Is(err, ErrNotFound) {
				// Thread gone between discovery and drain: expected churn.
				imp.recordItem(ctx, cc.syncID, sourceMessageID(cc.channelID, pt.RootTS), "thread", store.SyncRunItemStatusSkipped, "slack_thread_gone", err)
				cs.PendingThreads = cs.PendingThreads[1:]
				continue
			}
			imp.recordFetchError(ctx, cc, sourceMessageID(cc.channelID, pt.RootTS), "thread", err, sum)
			return nil // entry parked at DrainedTo; retried next run
		}
		existing, err := imp.preloadPageExisting(ctx, cc, page.Messages)
		if err != nil {
			return err
		}
		progressed := false
		reanchored := false
		preDrained := pt.DrainedTo
		// The response leads with the parent regardless of bounds. Skip it
		// when already archived — no write, no charge: re-persisting would
		// refresh its content and reactions, which is --maintenance work, not
		// the drain's. It is only processed when missing (this fetch is then
		// the first to see the root, and SetReplyTo needs it in place).
		msgs := make([]Message, 0, len(page.Messages))
		for i := range page.Messages {
			if m := &page.Messages[i]; !m.IsThreadReply() {
				archived, err := imp.parentArchived(ctx, cc.sourceID, cc.channelID, m.TS)
				if err != nil {
					return fmt.Errorf("check archived thread parent: %w", err)
				}
				if archived {
					continue
				}
			}
			msgs = append(msgs, page.Messages[i])
		}
		if err := imp.writePageBatches(ctx, cc, msgs, existing, sum, func() func() {
			chunkSaved := *pt
			// Keep the resume point at the last committed batch if this batch
			// rolls back, so an interrupted run retries only uncommitted replies.
			return func() { *pt = chunkSaved }
		}, func(m *Message) {
			if m.IsThreadReply() && m.ThreadTS != pt.RootTS {
				// The entry was anchored at a REPLY (an unparseable-permalink
				// sweep hit): replies(ts=<reply>) serves ONLY that reply
				// (probed live — no bound or limit changes it). The reply's
				// own thread_ts names the true root; adopt it and keep
				// draining so the FULL thread is fetched, the parent guard
				// can fire, and sibling replies are covered.
				pt.RootTS = m.ThreadTS
				reanchored = true
			}
		}, func(m *Message) {
			cc.budgetUsed++
			if m.IsThreadReply() {
				sum.RepliesFetched++
				if pt.DrainedTo == "" || tsLess(pt.DrainedTo, m.TS) {
					pt.DrainedTo = m.TS
					progressed = true
				}
				if pt.Forecast > 0 {
					pt.Forecast--
				}
			}
		}); err != nil {
			return err
		}
		if page.NextCursor == "" {
			if reanchored {
				// Re-fetch from the true root before settling — and roll the
				// resume point back below the solo reply, so the root-
				// anchored pass re-serves it AFTER its parent (SetReplyTo
				// resolves at persist time; a reply persisted before its
				// missing parent would keep a NULL thread link forever).
				pt.DrainedTo = preDrained
				continue
			}
			cs.PendingThreads = cs.PendingThreads[1:]
			continue
		}
		if !progressed {
			// More pages claimed but no reply advanced the resume point
			// (defensive: should be impossible with ascending replies).
			// Park rather than loop forever.
			imp.recordItem(ctx, cc.syncID, sourceMessageID(cc.channelID, pt.RootTS), "thread", store.SyncRunItemStatusError, "slack_drain_stalled",
				fmt.Errorf("thread %s drain made no progress past %s", pt.RootTS, oldest))
			sum.FetchErrors++
			sum.Errors++
			return nil
		}
	}
	return nil
}

// threadCatchUp re-walks a conversation's history fetching ONLY thread
// replies, paying conversation-level thread debt: a --no-threads backfill
// whose pages advanced past roots without fetches, or a non-channel
// conversation recovering a sweep gap. Pure re-read: every persist is an
// upsert. ThreadsPending clears only when the walk finishes with no drain
// debt left, so failures retry.
//
// The walk is shaped like the backfill: each page's roots are recorded as
// drain debt (charging their reply_count forecasts), paging holds while
// debt is outstanding, and the page cursor persists in CatchUpCursor — so
// limited runs make durable progress and a standing --limit schedule
// converges instead of restarting the walk forever.
//
// The upper bound pins at the WALK's start (persisted in CatchUpLatest;
// page cursors are only valid against the bound they were minted with) —
// not the original backfill pin: gap-recovery debt includes replies to
// roots created after the backfill, which a pin-bounded walk would never
// anchor. Roots newer than the walk pin need none of this (their replies
// postdate the sweep watermark by creation time), and the pin keeps the
// newest-first pagination window stable while the walk runs.
func (imp *Importer) threadCatchUp(ctx context.Context, cc *convScope, state *SyncState, sum *ImportSummary) error {
	cs := cc.cs
	if cs.CatchUpLatest == "" {
		cs.CatchUpLatest = tsFormat(imp.now()) // exact instant, never rounded forward
	}
	// A periodic audit is scheduled only when no other thread debt is owed,
	// so the walk that set AuditedThrough fetched every thread whole after
	// its pin: a thread whose newest reply predates that pin has nothing new
	// to fetch. AuditedThrough keeps that pin until this walk completes. The
	// margin absorbs skew between this host's clock, which sets pins, and
	// Slack's, which stamps replies. Other debt takes the full walk: a
	// backfill begun under --no-threads is stamped without having fetched
	// its early threads.
	settledBefore := ""
	if cs.AuditPending && cs.AuditedThrough != "" {
		settledBefore = tsFormat(tsTime(cs.AuditedThrough).Add(-sweepLagMargin))
	}
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if cc.limitReached() {
			return nil // resumes from CatchUpCursor next run
		}
		page, err := imp.client.historyPageWithLimit(ctx, HistoryParams{
			ChannelID: cc.channelID,
			Cursor:    cs.CatchUpCursor,
			Latest:    cs.CatchUpLatest,
			Inclusive: true,
		}, cc.pageBudget())
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, ErrInvalidCursor) && cs.CatchUpCursor != "" {
				cs.CatchUpCursor = ""
				continue
			}
			if errors.Is(err, ErrNotFound) {
				// The conversation is gone: there is nothing left to fetch,
				// ever. Clearing the debt here keeps one deleted channel
				// from wedging every future workspace sync into failure —
				// and a vacuous stamp keeps the stamp-less adoption from
				// re-flagging it (nothing exists to cover; the gap
				// machinery owns any later resurrection). A periodic audit
				// is scheduled only once other debt is paid, so its
				// AuditedThrough is the last walk that fetched every thread:
				// keep it, and the next audit owes every reply since then.
				// Other catch-up debt, such as a backfill begun under
				// --no-threads, was stamped without fetching its threads,
				// so its stamp is cleared and the next audit fetches every
				// thread. LastSkippedAt defers that audit either way.
				imp.recordItem(ctx, cc.syncID, cc.channelID, "fetch", store.SyncRunItemStatusSkipped, "slack_channel_gone", err)
				if !cs.AuditPending {
					cs.AuditedThrough = ""
				}
				cs.ThreadsPending = false
				cs.CatchUpCursor, cs.CatchUpLatest = "", ""
				cs.AuditPending = false
				cs.LastSkippedAt = tsFormat(imp.now())
				if cs.SweptThrough == "" {
					cs.SweptThrough = tsFormat(imp.now())
				}
				return nil
			}
			imp.recordFetchError(ctx, cc, cc.channelID, "fetch", err, sum)
			return nil // cursor stays; retried next run
		}
		// The page itself is only scanned for roots, but it still charges
		// the budget: re-reading history is the walk's dominant work, and
		// an uncharged scan would let a "limited" run page unboundedly.
		cc.budgetUsed += len(page.Messages)
		for i := range page.Messages {
			m := &page.Messages[i]
			if !m.IsThreadRoot() {
				continue
			}
			if settledBefore != "" && m.LatestReply != "" && tsLess(m.LatestReply, settledBefore) {
				continue
			}
			cs.RecordPendingThread(m.TS, m.ReplyCount)
		}
		// Advance page consumption BEFORE draining its threads so cancellation
		// mid-drain persists CatchUpCursor (or walk completion) alongside the
		// remaining thread debt instead of replaying this page on resume.
		prevCatchUpLatest := cs.CatchUpLatest
		prevThreadsPending := cs.ThreadsPending
		prevAuditPending := cs.AuditPending
		if page.NextCursor == "" {
			// The WALK is complete: every root it owed is now recorded as
			// durable PendingThreads debt, which the drain-first step pays
			// unconditionally on every threaded run — so the flag (which
			// only schedules walks) normally clears even when drain debt
			// remains. A truncated search interval can require a later pin:
			// finish this cursor-valid walk, then leave the flag set so the
			// next run starts the queued follow-up instead of restarting the
			// same walk on every overlap.
			auditPin := cs.CatchUpLatest
			cs.CatchUpCursor, cs.CatchUpLatest = "", ""
			cs.ThreadsPending = cs.TruncatedSweepThrough != "" &&
				tsLess(auditPin, cs.TruncatedSweepThrough)
			if auditPin != "" {
				cs.AuditedThrough = auditPin
			}
			cs.AuditPending = false
		} else {
			cs.CatchUpCursor = page.NextCursor
		}
		if err := imp.drainPendingThreads(ctx, cc, sum); err != nil {
			return err
		}
		if cc.channelUnreadable {
			// drainPendingThreads dropped PendingThreads and cleared
			// CatchUpCursor and AuditedThrough. Restore walk state so the
			// catch-up retries once access returns.
			cs.CatchUpLatest = prevCatchUpLatest
			cs.ThreadsPending = prevThreadsPending
			cs.AuditPending = prevAuditPending
			return nil // resumable; this page's threads were never fetched
		}
		if page.NextCursor == "" {
			return nil
		}
		if len(cs.PendingThreads) > 0 {
			return nil // one-page invariant: pay before paging further
		}
		if err := imp.checkpoint(ctx, cc.syncID, state, sum); err != nil {
			return err
		}
	}
}

// parentArchived reports whether a thread parent has a complete archived
// snapshot. A message row without raw JSON may be left by an interrupted
// persistence attempt and must be retried. Store errors are returned so the
// caller holds its thread debt rather than refreshing an archived parent on
// uncertainty.
func (imp *Importer) parentArchived(ctx context.Context, sourceID int64, channelID, ts string) (bool, error) {
	ids, err := imp.store.MessageExistsWithRawBatchContext(ctx, sourceID, []string{sourceMessageID(channelID, ts)})
	if err != nil {
		return false, err
	}
	return len(ids) > 0, nil
}

// rescanHead re-pages the bounded maintenance window, re-upserting messages
// and, unless NoThreads is set, their threads to repair edits and reaction
// changes. Its upper bound is the cursor message INCLUSIVE: with the default
// exclusive bounds, edits to the newest archived message would stay invisible
// until a newer message moved the cursor past it.
func (imp *Importer) rescanHead(ctx context.Context, cc *convScope, sum *ImportSummary) error {
	oldest := fmt.Sprintf("%d.000000", imp.now().Add(-maintenanceRescanWindow).Unix())
	if cc.cs.Cursor != "" && tsLess(cc.cs.Cursor, oldest) {
		// Everything newer than the cursor was just fetched by the
		// incremental pass; nothing older than it has been archived yet.
		return nil
	}
	// Thread selection cannot go through the history window alone: a
	// recent reply can hang under a root older than the window, and the
	// rescan's contract keys on MESSAGE age. The archive is the index
	// Slack does not provide — rescan every thread that holds an archived
	// reply inside the window, regardless of root age, then let the page
	// scan below cover roots the archive has not linked yet (deduped).
	rescanned := map[string]bool{}
	if !cc.opts.NoThreads {
		rootIDs, err := imp.store.ListSlackRecentReplyThreadRootsContext(ctx, cc.sourceID, cc.convID, imp.now().Add(-maintenanceRescanWindow))
		if err != nil {
			return fmt.Errorf("list recent-reply thread roots: %w", err)
		}
		for _, id := range rootIDs {
			_, rootTS, ok := strings.Cut(id, ":")
			if !ok {
				continue
			}
			rescanned[rootTS] = true
			if err := imp.rescanThread(ctx, cc, rootTS, sum); err != nil {
				return err
			}
		}
	}

	pageCursor := ""
	for range maxRescanPages {
		if err := ctx.Err(); err != nil {
			return err
		}
		// Full pages, no budget interplay: the rescan only runs on unlimited
		// syncs (see syncConversation) and never charges the fetch budget.
		page, err := imp.client.historyPageWithLimit(ctx, HistoryParams{
			ChannelID: cc.channelID,
			Cursor:    pageCursor,
			Oldest:    oldest,
			Latest:    cc.cs.Cursor,
			Inclusive: true,
		}, historyPageLimit)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, ErrNotFound) {
				imp.recordItem(ctx, cc.syncID, cc.channelID, "fetch", store.SyncRunItemStatusSkipped, "slack_channel_gone", err)
				return nil
			}
			imp.recordFetchError(ctx, cc, cc.channelID, "fetch", err, sum)
			return nil
		}
		if err := imp.processPage(ctx, cc, page.Messages, sum); err != nil {
			return err
		}
		// Repair thread REPLIES too: history structurally excludes them,
		// and the rescan's contract is edits/reactions on recent messages
		// — replies included unless --no-threads explicitly suppresses
		// every reply-fetching path for this run.
		if !cc.opts.NoThreads {
			for i := range page.Messages {
				m := &page.Messages[i]
				if !m.IsThreadRoot() || rescanned[m.TS] {
					continue
				}
				rescanned[m.TS] = true
				if err := imp.rescanThread(ctx, cc, m.TS, sum); err != nil {
					return err
				}
			}
		}
		if page.NextCursor == "" {
			return nil
		}
		pageCursor = page.NextCursor
	}
	return nil
}

// rescanThread re-fetches a thread's replies during the maintenance rescan,
// re-processing every message INCLUDING the archived parent — the one
// deliberate exception to the archived-parent skip: repairing post-capture
// mutations to source truth is exactly what the explicit repair pass is
// for. Unlimited-only (like the rescan itself), full pages, idempotent.
func (imp *Importer) rescanThread(ctx context.Context, cc *convScope, rootTS string, sum *ImportSummary) error {
	pageCursor := ""
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := imp.client.repliesPageWithLimit(ctx, cc.channelID, rootTS, pageCursor, "", historyPageLimit)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, ErrNotFound) {
				imp.recordItem(ctx, cc.syncID, sourceMessageID(cc.channelID, rootTS), "maintenance", store.SyncRunItemStatusSkipped, "slack_thread_gone", err)
				return nil
			}
			imp.recordFetchError(ctx, cc, sourceMessageID(cc.channelID, rootTS), "maintenance", err, sum)
			return nil
		}
		if err := imp.processPage(ctx, cc, page.Messages, sum); err != nil {
			return err
		}
		if page.NextCursor == "" {
			return nil
		}
		pageCursor = page.NextCursor
	}
}

// processMessage persists one message and its auxiliary rows. Store-level
// failures are fatal (they indicate DB problems); per-item auxiliary
// failures are fatal too — a failed write means the local database is sick,
// and the held cursor makes the abort resumable — with ONE documented
// exemption: FTS, which is derived data with a repo-wide self-healing path
// (FTSNeedsBackfill + rebuild-fts exist precisely because importers
// warn-and-continue on it).
func (imp *Importer) preloadPageExisting(ctx context.Context, cc *convScope, messages []Message) (map[string]int64, error) {
	ids := make([]string, 0, len(messages))
	for i := range messages {
		m := &messages[i]
		if m.Type == "message" && m.TS != "" {
			id := sourceMessageID(cc.channelID, m.TS)
			ids = append(ids, id)
			if cc.present != nil {
				cc.present[id] = struct{}{}
			}
		}
	}
	existing, err := imp.store.MessageExistsBatchContext(ctx, cc.sourceID, ids)
	if err != nil {
		return nil, fmt.Errorf("check existing Slack messages: %w", err)
	}
	return existing, nil
}

func (imp *Importer) processMessage(ctx context.Context, cc *convScope, m *Message, sum *ImportSummary) error {
	return imp.processMessageWithExisting(ctx, cc, m, nil, sum)
}

func (imp *Importer) processMessageWithExisting(ctx context.Context, cc *convScope, m *Message, existing map[string]int64, sum *ImportSummary) error {
	if m.Type != "message" || m.TS == "" {
		return nil
	}
	if cc.retention == conversationpolicy.Stub {
		if cc.owners == nil {
			owners, err := roomretention.OwnerIDs(ctx, imp.store, cc.sourceID, participantIdentifierType)
			if err != nil {
				return err
			}
			cc.owners = owners
		}
		mine := func(id string) bool {
			return id != "" && (id == imp.ownerID || cc.owners[id] || cc.owners[imp.res.identifierValue(id)])
		}
		id := sourceMessageID(cc.channelID, m.TS)
		parent := m.ParentUserID
		if m.Subtype == "thread_broadcast" && m.Root != nil && m.Root.User != "" {
			parent = m.Root.User
		}
		if existing[id] == 0 && !mine(m.User) && !mine(parent) && !slices.ContainsFunc(m.MentionedUserIDs(), mine) {
			return nil
		}
	}
	if m.Subtype == "tombstone" {
		// A deleted thread root persists in history and replies as a
		// tombstone row (USLACKBOT, reply_count kept — probed live). The
		// archive keeps deleted content, so a tombstone never overwrites an
		// archived original — not on window overlap, catch-up/gap re-reads,
		// --full, or --maintenance (the empty tombstone would also wipe
		// archived reactions via ReplaceReactions). It IS persisted when the
		// message was never archived: the placeholder gives orphaned replies
		// a row for SetReplyTo to resolve against. Raw JSON is written only
		// after every fatal auxiliary snapshot, so row+raw is the durable
		// completeness marker; a row alone may be a partial placeholder from
		// an interrupted attempt and must be retried. The probe cannot swallow
		// its error toward "missing" — that direction overwrites — so store
		// failure aborts like every other store op.
		ids, err := imp.store.MessageExistsWithRawBatchContext(ctx, cc.sourceID, []string{sourceMessageID(cc.channelID, m.TS)})
		if err != nil {
			return fmt.Errorf("tombstone existence check: %w", err)
		}
		if len(ids) > 0 {
			if err := imp.store.MarkMessageDeletedContext(ctx, cc.sourceID, sourceMessageID(cc.channelID, m.TS)); err != nil {
				return fmt.Errorf("mark Slack message deleted: %w", err)
			}
			return nil
		}
	}

	p, err := imp.prepareSlackMessage(ctx, cc, m, existing, sum)
	if err != nil {
		return err
	}
	messageID, err := imp.store.PersistMessageContext(ctx, p.data)
	if err != nil {
		return err
	}
	if existing != nil {
		existing[p.data.Message.SourceMessageID] = messageID
	}

	if !cc.filesHandledExternally && (len(m.Files) > 0 || p.wasExisting) {
		if err := imp.stageOrPersistMessageFiles(ctx, cc, messageID, m, sum); err != nil {
			return err
		}
	}

	// Thread replies link to their root by source-message-ID lookup when the
	// root was not already resolved in existing (or on an update, because
	// ON CONFLICT DO UPDATE preserves reply_to_message_id).
	if m.IsThreadReply() && !p.replyLinked {
		if err := imp.store.SetReplyToContext(ctx, cc.sourceID, sourceMessageID(cc.channelID, m.TS), sourceMessageID(cc.channelID, m.ThreadTS)); err != nil {
			return fmt.Errorf("link thread reply: %w", err)
		}
	}

	// Keep the shared source-deletion lifecycle in sync without sacrificing
	// archived Slack content. Tombstones preserve the prior snapshot above,
	// but still mark it inactive; a live message reappearing later clears a
	// stale marker. An offline Slackdump export cannot establish that a
	// deleted message is live again.
	if m.Subtype == "tombstone" {
		if err := imp.store.MarkMessageDeletedContext(ctx, cc.sourceID, p.data.Message.SourceMessageID); err != nil {
			return fmt.Errorf("mark Slack message deleted: %w", err)
		}
	} else if p.wasExisting && !cc.filesHandledExternally {
		if err := imp.store.ClearMessageDeletedFromSourceContext(ctx, cc.sourceID, p.data.Message.SourceMessageID); err != nil {
			return fmt.Errorf("clear Slack message tombstone: %w", err)
		}
	}

	imp.recordProcessedMessage(cc, p.data.Message.SourceMessageID, p.wasExisting, sum)
	return nil
}

type preparedSlackMessage struct {
	data        *store.MessagePersistData
	wasExisting bool
	replyLinked bool
}

func (imp *Importer) prepareSlackMessage(
	ctx context.Context,
	cc *convScope,
	m *Message,
	existing map[string]int64,
	sum *ImportSummary,
) (preparedSlackMessage, error) {
	msg, text := mapMessage(m, cc.channelID, cc.convID, cc.sourceID, m.User == imp.ownerID, imp.mentionName)
	if existing == nil {
		var err error
		existing, err = imp.store.MessageExistsBatchContext(ctx, cc.sourceID, []string{msg.SourceMessageID})
		if err != nil {
			return preparedSlackMessage{}, fmt.Errorf("check existing Slack message: %w", err)
		}
	}
	_, wasExisting := existing[msg.SourceMessageID]
	// Raw JSON is mandatory and doubles as the final completeness marker.
	// Validate it before starting any persistence writes.
	raw := []byte(m.Raw)
	if len(raw) == 0 {
		return preparedSlackMessage{}, fmt.Errorf("slack message %s has no raw JSON archive", msg.SourceMessageID)
	}
	var senderPID int64
	var err error
	if m.User != "" {
		senderPID, err = imp.res.resolveID(ctx, m.User, cc.convID)
	} else if m.BotID != "" {
		senderPID, err = imp.res.resolveBot(ctx, m.BotID, m.Username, cc.convID)
	}
	if err != nil {
		return preparedSlackMessage{}, err
	}
	if senderPID != 0 {
		msg.SenderID = sql.NullInt64{Int64: senderPID, Valid: true}
	}
	recipients, err := imp.buildMessageRecipients(ctx, cc.convID, m, senderPID, cc.toRecipients, wasExisting)
	if err != nil {
		return preparedSlackMessage{}, err
	}
	reactions, err := imp.buildMessageReactions(ctx, cc.convID, m)
	if err != nil {
		return preparedSlackMessage{}, err
	}
	replyLinked := false
	if m.IsThreadReply() && !wasExisting {
		if rootID := existing[sourceMessageID(cc.channelID, m.ThreadTS)]; rootID != 0 {
			msg.ReplyToMessageID = sql.NullInt64{Int64: rootID, Valid: true}
			replyLinked = true
		}
	}
	var fts *store.FTSDoc
	if !cc.indexStoredRows {
		from, to, err := imp.searchAddresses(ctx, m, senderPID, recipients)
		if err != nil {
			return preparedSlackMessage{}, err
		}
		fts = &store.FTSDoc{Body: text, FromAddr: from, ToAddrs: to}
	}
	return preparedSlackMessage{
		data: &store.MessagePersistData{
			Message:        &msg,
			BodyText:       sql.NullString{String: text, Valid: text != ""},
			RawMIME:        raw,
			RawFormat:      "slack_json",
			Recipients:     recipients,
			Reactions:      reactions,
			Edited:         m.Edited != nil,
			PreserveLabels: true,
			FTS:            fts,
			IndexStoredFTS: cc.indexStoredRows,
			OnFTSError: func(ftsErr error) error {
				if errors.Is(ftsErr, context.Canceled) || errors.Is(ftsErr, context.DeadlineExceeded) {
					return ftsErr
				}
				sum.Errors++
				return nil
			},
		},
		wasExisting: wasExisting,
		replyLinked: replyLinked,
	}, nil
}

func (imp *Importer) stageOrPersistMessageFiles(ctx context.Context, cc *convScope, messageID int64, m *Message, sum *ImportSummary) error {
	opts, mediaSum := cc.opts, sum
	if cc.mediaQueue != nil && !opts.NoMedia && opts.AttachmentsDir != "" {
		opts.NoMedia = true
		mediaSum = &ImportSummary{}
		if len(m.Files) > 0 {
			*cc.mediaQueue = append(*cc.mediaQueue, pageMedia{messageID: messageID, message: m})
		}
	}
	return imp.persistFiles(ctx, cc.syncID, messageID, m, opts, mediaSum)
}

func (imp *Importer) recordProcessedMessage(cc *convScope, smid string, wasExisting bool, sum *ImportSummary) {
	if sum.processedMessageIDs == nil {
		sum.processedMessageIDs = make(map[string]struct{})
	}
	if _, counted := sum.processedMessageIDs[smid]; !counted {
		sum.processedMessageIDs[smid] = struct{}{}
		if cc.batchProcessed != nil {
			*cc.batchProcessed = append(*cc.batchProcessed, smid)
		}
		sum.MessagesProcessed++
		if wasExisting {
			sum.MessagesUpdated++
		} else {
			sum.MessagesAdded++
		}
	}
}

// searchAddresses returns the sender and direct-recipient text that a search
// index rebuild derives from the stored rows. Addresses come from the resolved
// participants: the directory also lists ones that a cold room or an identity
// conflict kept out of the archive.
func (imp *Importer) searchAddresses(ctx context.Context, m *Message, senderPID int64, recipients []store.RecipientSet) (from, to string, err error) {
	var toIDs []int64
	for _, set := range recipients {
		if set.Type == "to" {
			toIDs = set.ParticipantIDs
		}
	}
	fields, err := imp.res.searchFields(ctx, append([]int64{senderPID}, toIDs...))
	if err != nil {
		return "", "", err
	}
	if senderPID != 0 {
		name := imp.senderName(m)
		if name == "" {
			name = fields[senderPID].DisplayName
		}
		from = strings.TrimSpace(name + " " + fields[senderPID].SenderAddress)
	}
	addresses := make([]string, 0, len(toIDs))
	for _, id := range toIDs {
		if address := fields[id].RecipientAddress; address != "" {
			addresses = append(addresses, address)
		}
	}
	return from, strings.Join(addresses, " "), nil
}

// senderName returns the directory name, or the name a bot posted under.
func (imp *Importer) senderName(m *Message) string {
	if name := imp.res.displayName(m.User); name != "" {
		return name
	}
	return m.Username
}

// buildMessageRecipients constructs the sender, direct-chat, and mention
// recipient sets for PersistMessageContext. Newly inserted messages omit empty
// sets because they have no prior rows to clear.
func (imp *Importer) buildMessageRecipients(ctx context.Context, room int64, m *Message, senderPID int64, toRecipients []messageRecipient, wasExisting bool) ([]store.RecipientSet, error) {
	var sets []store.RecipientSet
	if senderPID != 0 {
		sets = append(sets, store.RecipientSet{
			Type:           "from",
			ParticipantIDs: []int64{senderPID},
			DisplayNames:   []string{imp.senderName(m)},
		})
	} else if wasExisting {
		sets = append(sets, store.RecipientSet{Type: "from"})
	}
	// Direct-chat membership has a concrete addressee meaning. A nil slice
	// means membership lookup failed, so preserve any prior snapshot; a
	// successful empty snapshot (including a channel) clears prior rows on
	// existing messages.
	if toRecipients != nil {
		var toIDs []int64
		var toNames []string
		for _, recipient := range toRecipients {
			id := imp.res.currentID(recipient.id)
			if id == 0 || id == senderPID || slices.Contains(toIDs, id) {
				continue
			}
			toIDs = append(toIDs, id)
			toNames = append(toNames, recipient.name)
		}
		if len(toIDs) > 0 || wasExisting {
			sets = append(sets, store.RecipientSet{
				Type:           "to",
				ParticipantIDs: toIDs,
				DisplayNames:   toNames,
			})
		}
	}

	var ids []int64
	var names []string
	for _, uid := range m.MentionedUserIDs() {
		pid, err := imp.res.resolveID(ctx, uid, room)
		if err != nil {
			return nil, err
		}
		if pid == 0 {
			continue
		}
		ids = append(ids, pid)
		names = append(names, imp.res.displayName(uid))
	}
	if len(ids) > 0 || wasExisting {
		sets = append(sets, store.RecipientSet{
			Type:           "mention",
			ParticipantIDs: ids,
			DisplayNames:   names,
		})
	}
	return sets, nil
}

// buildMessageReactions constructs the reaction replacement snapshot for
// PersistMessageContext.
func (imp *Importer) buildMessageReactions(ctx context.Context, room int64, m *Message) (*[]store.ReactionRef, error) {
	var reactions []store.ReactionRef
	for _, rc := range m.Reactions {
		for _, uid := range rc.Users {
			pid, err := imp.res.resolveID(ctx, uid, room)
			if err != nil {
				return nil, err
			}
			if pid == 0 {
				continue
			}
			reactions = append(reactions, store.ReactionRef{
				ParticipantID: pid,
				Type:          "emoji",
				Value:         rc.Name,
				CreatedAt:     tsTime(m.TS),
			})
		}
	}
	return &reactions, nil
}

// checkpoint persists the sync state mid-run so an interrupted run resumes.
// Flushes are throttled (see checkpointMinInterval).
func (imp *Importer) checkpoint(ctx context.Context, syncID int64, state *SyncState, sum *ImportSummary) error {
	if time.Since(imp.lastCheckpoint) < imp.checkpointMinInterval {
		return nil
	}
	return imp.checkpointNow(ctx, syncID, state, sum)
}

// checkpointNow persists the sync state unconditionally: for the initial
// resume-state write and the final counters, which must never be skipped.
// Failures are FATAL like every store write (failure taxonomy): the initial
// checkpoint is load-bearing — newest-wins resume and the --full reset both
// exist only in it until the run completes — and a silently lost checkpoint
// would let an interrupted repair evaporate with no error ever surfaced.
func (imp *Importer) checkpointNow(ctx context.Context, syncID int64, state *SyncState, sum *ImportSummary) error {
	blob, err := state.Marshal()
	if err != nil {
		return fmt.Errorf("marshal sync state: %w", err)
	}
	if err := imp.store.UpdateSyncCheckpointContext(ctx, syncID, &store.Checkpoint{
		PageToken:         blob,
		MessagesProcessed: int64(sum.MessagesProcessed),
		MessagesAdded:     int64(sum.MessagesAdded),
		MessagesUpdated:   int64(sum.MessagesUpdated),
		ErrorsCount:       int64(sum.Errors),
	}); err != nil {
		return fmt.Errorf("write sync checkpoint: %w", err)
	}
	imp.lastCheckpoint = time.Now()
	return nil
}

// releaseVisitedAfterSkips lets completed channels refresh when repeated
// interruptions keep a pass open on channels that cannot be read.
func releaseVisitedAfterSkips(state *SyncState, convs []Conversation) {
	for _, c := range convs {
		cs := state.EnsureConv(c.ID)
		if !state.HistoryPass.Visited[c.ID] && !tsLess(cs.Cursor, cs.LastSkippedAt) {
			return
		}
	}
	clear(state.HistoryPass.Visited)
}

// failCheckpoint builds the checkpoint persisted alongside a run failure,
// so resume granularity is the failure instant, not the last throttled
// flush. Nil when the state cannot marshal (FailSync alone then).
func (imp *Importer) failCheckpoint(state *SyncState, sum *ImportSummary) *store.Checkpoint {
	blob, err := state.Marshal()
	if err != nil {
		return nil
	}
	return &store.Checkpoint{
		PageToken:         blob,
		MessagesProcessed: int64(sum.MessagesProcessed),
		MessagesAdded:     int64(sum.MessagesAdded),
		MessagesUpdated:   int64(sum.MessagesUpdated),
		ErrorsCount:       int64(sum.Errors),
	}
}

func (imp *Importer) recordFetchError(ctx context.Context, cc *convScope, itemID, phase string, err error, sum *ImportSummary) {
	if errors.Is(err, ErrNotInChannel) {
		cc.cs.LastSkippedAt = tsFormat(imp.now())
		sum.refusedFetches++
		cc.refusedRecorded = true
		if !sum.refusedRecorded[cc.channelID] {
			if sum.refusedRecorded == nil {
				sum.refusedRecorded = make(map[string]bool)
			}
			message := textutil.SanitizeTerminal(cc.title) + ": Slack refused access because the connected account isn't in this channel; add it to the channel and sync again."
			sum.RefusedChannels = append(sum.RefusedChannels, message)
			imp.recordItem(ctx, cc.syncID, cc.channelID, "fetch", store.SyncRunItemStatusError, "slack_fetch_error", errors.New(message))
			sum.refusedRecorded[cc.channelID] = true
		}
	} else {
		imp.recordItem(ctx, cc.syncID, itemID, phase, store.SyncRunItemStatusError, "slack_fetch_error", err)
	}
	sum.FetchErrors++
	sum.Errors++
}

// recordItem records a per-item outcome on the sync run.
func (imp *Importer) recordItem(ctx context.Context, syncID int64, sourceMessageID, phase, status, kind string, err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	_ = imp.store.RecordSyncRunItemContext(ctx, store.SyncRunItem{
		SyncRunID:       syncID,
		SourceMessageID: sourceMessageID,
		Phase:           phase,
		Status:          status,
		ErrorKind:       kind,
		ErrorMessage:    msg,
	})
}

// BackfillMedia retries eligible Slack file downloads for one workspace:
// messages with unfinished work, plus exclusions now allowed by current
// policy, are re-read from archived JSON and re-persisted. Idempotent
// (content-addressed storage, replace-by-prefix rows).
func (imp *Importer) BackfillMedia(ctx context.Context, opts ImportOptions) (_ *ImportSummary, retErr error) {
	// An explicit media backfill IS the download request. NoMedia means
	// "defer downloads, leave pending markers for backfill-slack-media" —
	// honoring it here would make the payer re-record the markers and
	// report success while downloading nothing, a no-op for exactly the
	// configuration ([slack].media = false) whose documented workflow
	// depends on this command.
	opts.NoMedia = false
	// [slack].media = false defers downloads the same way --no-media does; an
	// explicit backfill is the download request for both. Account-level
	// opt-outs (SkipAccountPolicy) and scope/participant/size rules still
	// apply.
	if opts.MediaPolicy.DisabledReason == attachmentpolicy.SkipPolicyScope {
		opts.MediaPolicy.DisabledReason = ""
	}
	start := imp.now()
	if opts.AttachmentsDir == "" {
		return nil, errors.New("attachments dir required")
	}
	src, err := imp.bindSource(ctx, opts)
	if err != nil {
		return nil, err
	}
	sum := &ImportSummary{SourceID: src.ID}
	// Own the source before reading the state this run carries forward, so
	// a concurrent purge cannot be undone by the copied checkpoint.
	execution, err := imp.store.AcquireSyncExecutionContext(ctx, src.ID)
	if err != nil {
		return nil, fmt.Errorf("acquire Slack media sync execution: %w", err)
	}
	defer func() { retErr = errors.Join(retErr, execution.Release()) }()
	// This run's sync_runs row becomes the source's newest completed run and
	// Import loads its cursor_after as the resume baseline — carry the
	// existing sync state forward verbatim or the next sync would restart.
	state, err := imp.loadResumeState(ctx, src.ID)
	if err != nil {
		return nil, fmt.Errorf("load Slack resume state: %w", err)
	}
	stateBlob, err := state.Marshal()
	if err != nil {
		return nil, err
	}
	syncID, err := execution.StartSyncContext(ctx, "slack_media", "")
	if err != nil {
		return nil, err
	}
	imp = imp.scopedToSync(src.ID, syncID)
	defer func() {
		if retErr != nil {
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
			defer cancel()
			retErr = errors.Join(retErr, imp.store.FailSyncWithCheckpointContext(cleanupCtx, syncID, retErr.Error(), imp.failCheckpoint(state, sum)))
		}
	}()
	if err = imp.checkpointNow(ctx, syncID, state, sum); err != nil {
		return sum, err
	}

	policy := opts.MediaPolicy
	if policy.MaxBytes <= 0 {
		policy.MaxBytes = opts.MaxMediaBytes
	}
	if policy.MaxBytes <= 0 {
		policy.MaxBytes = defaultMaxMediaBytes
	}
	pending, err := imp.store.ListSlackRetryableAttachmentMessagesContext(ctx, src.ID, policy)
	if err != nil {
		return sum, err
	}
	invalidRaw := 0
	for _, item := range pending {
		if err = ctx.Err(); err != nil {
			return sum, err
		}
		raw, rerr := imp.store.GetMessageRawContext(ctx, item.MessageID)
		if rerr != nil && !errors.Is(rerr, sql.ErrNoRows) {
			// Store-read failure: the local database is sick — fatal, like
			// every store failure (see processMessage).
			err = fmt.Errorf("read archived raw for %s: %w", item.SourceMessageID, rerr)
			return sum, err
		}
		var m Message
		if errors.Is(rerr, sql.ErrNoRows) || len(raw) == 0 || m.UnmarshalJSON(raw) != nil {
			// The archived raw is missing or malformed: this pass cannot
			// repair it (--full re-fetches the message and rewrites the
			// raw). Record it actionably, keep the pending count honest —
			// the markers stay in place and discoverable — and fail the run
			// as partial below instead of reporting a clean sweep.
			imp.recordItem(ctx, syncID, item.SourceMessageID, "attachment", store.SyncRunItemStatusError, "slack_raw_invalid",
				fmt.Errorf("archived raw JSON for %s is missing or malformed; run sync-slack --full to re-fetch it", item.SourceMessageID))
			sum.Errors++
			invalidRaw++
			sum.AttachmentsPending += imp.pendingMarkerCount(ctx, item.MessageID)
			continue
		}
		itemOpts := opts
		itemOpts.MediaConversation = attachmentpolicy.Conversation{
			Type: item.ConversationType, ParticipantCount: item.ParticipantCount,
		}
		if err = imp.persistFiles(ctx, syncID, item.MessageID, &m, itemOpts, sum); err != nil {
			return sum, err
		}
		sum.MessagesProcessed++
	}
	if err = imp.checkpointNow(ctx, syncID, state, sum); err != nil {
		return sum, err
	}
	if invalidRaw > 0 {
		sum.Duration = imp.now().Sub(start)
		err = fmt.Errorf("partial Slack media backfill: %d message(s) with invalid archived raw JSON (run sync-slack --full to repair)", invalidRaw)
		return sum, err
	}
	if err = imp.store.CompleteSyncContext(ctx, syncID, stateBlob); err != nil {
		return sum, err
	}
	sum.Duration = imp.now().Sub(start)
	return sum, nil
}

// pendingMarkerCount counts a message's pending attachment markers (rows
// with no content hash that are not metadata-only links), so a skipped
// message still reports its undone work honestly. Best-effort: on a read
// error it returns 1 — the message is in the pending list, so at least one
// marker exists.
func (imp *Importer) pendingMarkerCount(ctx context.Context, messageID int64) int {
	refs, err := imp.store.MessageSlackAttachmentsContext(ctx, messageID)
	if err != nil {
		return 1
	}
	n := 0
	for _, ref := range refs {
		if ref.ContentHash == "" && ref.MediaType != "link" {
			n++
		}
	}
	if n == 0 {
		return 1
	}
	return n
}
