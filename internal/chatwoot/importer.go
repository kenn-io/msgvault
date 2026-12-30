package chatwoot

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"strconv"
	"time"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/callsync"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sqltrace"
	"go.kenn.io/msgvault/internal/syncerr"
)

type ImportOptions struct {
	InboxID           int64
	SelfAgentIDs      []int64
	IncludePrivate    bool
	Limit             int
	Full              bool
	ReconcileInterval time.Duration
	Policy            attachmentpolicy.Policy
	NoMedia           bool
	AttachmentsDir    string
	RecordingMaxBytes int64
}

type ImportSummary struct {
	SourceID          int64
	Sources           int
	MessagesAdded     int
	MessagesProcessed int
	Meetings          int
	MediaFailures     int
	Partial           bool
}

type Importer struct {
	store          *store.Store
	client         *Client
	agents         map[int64]Actor
	resolvedActors map[string]int64
	failedMedia    map[string]int64
	requestBudget  int
	boundsProbed   bool
}

// now is replaceable so tests can hold fixtures inside the refresh window.
var now = time.Now

// DefaultRecordingMaxBytes permits long call audio without buffering the file.
const DefaultRecordingMaxBytes int64 = 4 << 30

const (
	maxSyncRequests = 10000
	// activityOverlap rereads conversations near the watermark, because
	// Chatwoot orders equal activity times arbitrarily between pages.
	activityOverlap = 10 * time.Minute
	// Chatwoot message IDs are 32-bit (MessageFinder::MESSAGE_ID_MAX), so this
	// exclusive endpoint lies above every ID.
	openBound = math.MaxInt32 + 1
	// artifactWindow bounds how long a recording, transcript or failed
	// download is rechecked. Chatwoot updates them without new activity.
	artifactWindow = callsync.LateArtifactWindow
	// walkQueueLimit is how many conversations a listing queues before they are
	// processed, which keeps the checkpoint small.
	walkQueueLimit = 100
)

func NewImporter(s *store.Store, c *Client) *Importer { return &Importer{store: s, client: c} }

// Register adds the given visible inboxes. Sync never silently registers a
// newly created inbox; the daemon operator chooses its archive boundary here.
func (imp *Importer) Register(ctx context.Context, inboxes []Inbox) ([]*store.Source, error) {
	if imp == nil || imp.store == nil || imp.client == nil {
		return nil, errors.New("chatwoot importer unavailable")
	}
	var sources []*store.Source
	for _, inbox := range inboxes {
		if inbox.ID <= 0 {
			return sources, errors.New("chatwoot returned invalid inbox ID")
		}
		if err := ctx.Err(); err != nil {
			return sources, err
		}
		source, err := imp.store.GetOrCreateSourceContext(context.WithoutCancel(ctx), SourceType, SourceIdentifier(imp.client.baseURL, imp.client.accountID, inbox.ID))
		if err != nil {
			return sources, err
		}
		if err = imp.store.UpdateSourceDisplayNameContext(ctx, source.ID, inbox.Name); err != nil {
			if !errors.Is(err, store.ErrSourceSettingsInvalid) {
				return sources, err
			}
		} else {
			source.DisplayName.String = inbox.Name
			source.DisplayName.Valid = inbox.Name != ""
		}
		sources = append(sources, source)
	}
	if len(sources) == 0 {
		return nil, errors.New("no selected Chatwoot inboxes are visible")
	}
	return sources, nil
}

func (imp *Importer) resumeState(ctx context.Context, sourceID int64) (*syncState, error) {
	state := newSyncState()
	prior, err := imp.store.GetLastSuccessfulSyncByType(ctx, sourceID, SourceType)
	if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
		return nil, err
	}
	if prior != nil && prior.CursorAfter.Valid {
		state, err = parseSyncState(prior.CursorAfter.String)
		if err != nil {
			return nil, err
		}
	}
	checkpoint, err := imp.store.GetLatestCheckpointedSyncByType(ctx, sourceID, SourceType)
	if err != nil && !errors.Is(err, store.ErrSyncRunNotFound) {
		return nil, err
	}
	// Each checkpoint is a complete snapshot, including all older saved gaps.
	if checkpoint != nil && checkpoint.CursorBefore.Valid && (prior == nil || checkpoint.ID > prior.ID) {
		state, err = parseSyncState(checkpoint.CursorBefore.String)
		if err != nil {
			return nil, err
		}
	}
	return state, nil
}

type fatalImportError struct{ error }

func (e *fatalImportError) Unwrap() error { return e.error }

func (imp *Importer) checkpoint(ctx context.Context, syncID int64, state *syncState, sum *ImportSummary) (resultErr error) {
	defer func() {
		if resultErr != nil {
			resultErr = &fatalImportError{resultErr}
		}
	}()
	blob, err := state.marshal()
	if err != nil {
		return err
	}
	return imp.store.UpdateSyncCheckpointContext(ctx, syncID, &store.Checkpoint{PageToken: blob, MessagesAdded: int64(sum.MessagesAdded), MessagesProcessed: int64(sum.MessagesProcessed), ErrorsCount: int64(sum.MediaFailures)})
}

func (imp *Importer) Import(ctx context.Context, opts ImportOptions) (sum *ImportSummary, resultErr error) {
	if imp == nil || imp.store == nil || imp.client == nil {
		return nil, errors.New("chatwoot importer unavailable")
	}
	if opts.InboxID <= 0 || opts.Limit < 0 || opts.Policy.Validate() != nil || opts.RecordingMaxBytes < 0 || opts.RecordingMaxBytes == math.MaxInt64 {
		return nil, errors.New("invalid Chatwoot import options")
	}
	for _, id := range opts.SelfAgentIDs {
		if id <= 0 {
			return nil, errors.New("chatwoot self agent IDs must be positive")
		}
	}
	scope := SourceIdentifier(imp.client.baseURL, imp.client.accountID, opts.InboxID)
	source, err := imp.store.GetSourceByTypeAndIdentifier(ctx, SourceType, scope)
	if err != nil {
		return nil, err
	}
	if !opts.IncludePrivate {
		hasPrivate, err := imp.store.ChatwootHasPrivateNotes(ctx, source.ID)
		if err != nil {
			return nil, err
		}
		if hasPrivate {
			return nil, errors.New("chatwoot include_private cannot be turned off after private notes are archived; set include_private = true")
		}
	}
	state, err := imp.resumeState(ctx, source.ID)
	if err != nil {
		return nil, err
	}
	interval := opts.ReconcileInterval
	if interval <= 0 {
		interval = 24 * time.Hour
	}
	switch {
	case opts.Full && state.Walk != walkFull:
		state.Walk, state.NextPage, state.WalkStartedAt = walkFull, 1, now().UTC()
	case state.Walk == "" && now().Sub(state.ReconciledAt) >= interval:
		state.Walk, state.NextPage, state.WalkStartedAt = walkReconcile, 1, now().UTC()
	}
	syncID, err := imp.store.StartSyncContext(ctx, source.ID, SourceType)
	if err != nil {
		return nil, err
	}
	scoped := *imp
	scoped.store = imp.store.ScopedToSync(source.ID, syncID)
	scoped.agents = map[int64]Actor{}
	scoped.resolvedActors = map[string]int64{}
	scoped.failedMedia = map[string]int64{}
	scoped.boundsProbed = false
	imp = &scoped
	sum = &ImportSummary{SourceID: source.ID, Sources: 1}
	failures := map[string]error{}
	defer func() {
		errorCount := int64(sum.MediaFailures) + int64(len(failures))
		if resultErr != nil {
			errorCount++
		}
		for _, key := range slices.Sorted(maps.Keys(failures)) {
			resultErr = errors.Join(resultErr, failures[key])
		}
		if resultErr != nil {
			sum.Partial = true
			blob, marshalErr := state.marshal()
			resultErr = errors.Join(resultErr, marshalErr)
			if marshalErr == nil {
				resultErr = errors.Join(resultErr, imp.store.FailSyncWithCheckpointContext(context.WithoutCancel(ctx), syncID, "Chatwoot sync did not complete", &store.Checkpoint{PageToken: blob, MessagesAdded: int64(sum.MessagesAdded), MessagesProcessed: int64(sum.MessagesProcessed), ErrorsCount: errorCount}))
			}
		}
	}()
	defer func() { syncerr.Recovered(recover(), &resultErr) }()
	// Preserve resumed progress before any network request can fail.
	if err = imp.checkpoint(ctx, syncID, state, sum); err != nil {
		return sum, err
	}
	agents, agentErr := imp.client.ListAgents(ctx)
	if ctx.Err() != nil {
		return sum, ctx.Err()
	}
	if agentErr == nil {
		for _, a := range agents {
			imp.agents[a.ID] = a
		}
	} else {
		sqltrace.FromContext(ctx).Logger.Warn("Chatwoot agent lookup failed; continuing with message sender evidence", "error", agentErr)
	}
	if err = imp.syncSelfAgents(ctx, source.ID, opts.SelfAgentIDs); err != nil {
		return sum, err
	}
	budget := imp.requestBudget
	if budget <= 0 {
		budget = maxSyncRequests
	}
	requests := 0
	listed := map[int64]Conversation{}
	reached, err := imp.scanActivity(ctx, source.ID, opts.InboxID, state, listed, &requests, budget/2)
	if err != nil {
		return sum, err
	}
	// A listing queues a bounded batch, which is processed before the next
	// batch is listed, so one run backfills as far as its budget allows.
	visited := map[string]bool{}
	for {
		before := requests
		if err = imp.listNextPages(ctx, source.ID, opts.InboxID, state, listed, failures, &requests, budget); err != nil {
			return sum, err
		}
		if err = imp.checkpoint(ctx, syncID, state, sum); err != nil {
			return sum, err
		}
		if err = imp.processSavedWork(ctx, source.ID, syncID, state, listed, visited, failures, opts, sum, &requests, budget); err != nil {
			return sum, err
		}
		if state.Walk == "" || state.NextPage == 0 || requests >= budget || requests == before {
			break
		}
	}
	if state.Walk != "" && state.NextPage > 0 {
		sum.Partial = true
	}
	healthyPending := false
	for key, cs := range state.Conversations {
		if len(cs.Pending) > 0 {
			sum.Partial = true
			healthyPending = healthyPending || failures[key] == nil
		}
	}
	if state.Walk != "" && state.NextPage == 0 && !healthyPending {
		// The next reconcile rereads what was written since this one started.
		state.Walk, state.ReconciledAt = "", state.WalkStartedAt
	}
	// A scan that ran out of budget leaves changed conversations for the next
	// sync, but the listing's own completion doesn't depend on it.
	sum.Partial = sum.Partial || !reached
	if len(failures) > 0 {
		return sum, nil
	}
	blob, err := state.marshal()
	if err != nil {
		return sum, err
	}
	if err = imp.store.CompleteSyncAndUpdateSourceCursorContext(ctx, syncID, source.ID, blob); err != nil {
		return sum, err
	}
	return sum, nil
}

// syncSelfAgents applies configured owner changes without reversing manual removals.
func (imp *Importer) syncSelfAgents(ctx context.Context, sourceID int64, selfAgentIDs []int64) error {
	var wanted []string
	for _, id := range selfAgentIDs {
		a := Actor{ID: id, Type: actorUser}
		if enriched, ok := imp.agents[id]; ok {
			a = enriched
		}
		if _, err := imp.resolveActor(ctx, sourceID, a, ""); err != nil {
			return err
		}
		address := imp.actorIdentifier(a)
		wanted = append(wanted, address)
	}
	return imp.store.SyncChatwootSelfAgents(ctx, sourceID, wanted)
}

func (imp *Importer) listConversations(ctx context.Context, page int, inboxID int64, sortBy string) ([]Conversation, error) {
	if page == math.MaxInt {
		return nil, errors.New("chatwoot conversation page overflow")
	}
	batch, err := imp.client.ListConversations(ctx, page, inboxID, sortBy)
	if err != nil {
		return nil, err
	}
	for index, c := range batch {
		if c.ID <= 0 || c.InboxID <= 0 || (c.AccountID != 0 && c.AccountID != imp.client.accountID) || c.LastActivityAt <= 0 {
			return nil, errors.New("chatwoot returned invalid conversation scope")
		}
		if sortBy == sortByActivity && index > 0 && c.LastActivityAt > batch[index-1].LastActivityAt {
			return nil, errors.New("chatwoot did not honor conversation activity order")
		}
	}
	return batch, nil
}

// scanActivity queues conversations whose activity is newer than the archive.
// It runs every sync, stops at the saved watermark, and reports whether it
// reached it within budget.
func (imp *Importer) scanActivity(ctx context.Context, sourceID, inboxID int64, state *syncState, listed map[int64]Conversation, requests *int, budget int) (bool, error) {
	scanNow := now().UTC()
	if state.ActivityWatermark > scanNow.Unix() {
		state.ActivityWatermark = 0
		state.ActivitySettled = 0
		state.ActivitySeenAt = time.Time{}
		state.ActivityNextPage, state.ActivityOffset, state.ActivityNewest = 0, 0, 0
	}
	if state.ActivityNextPage == 0 {
		state.ActivityNextPage = 1
		state.ActivityStartedAt = scanNow
		state.ActivityNewest = state.ActivityWatermark
	}
	cutoff := state.ActivityWatermark - int64(activityOverlap/time.Second)
	if state.ActivityWatermark > 0 && state.ActivitySettled == state.ActivityWatermark {
		cutoff = state.ActivityWatermark + 1
	}
	initial := state.ActivityWatermark == 0 && state.ReconciledAt.IsZero()
	queued := 0
	for done := false; !done; state.ActivityNextPage++ {
		if *requests >= budget {
			return false, nil
		}
		*requests++
		batch, err := imp.listConversations(ctx, state.ActivityNextPage, inboxID, sortByActivity)
		if err != nil {
			return false, err
		}
		// The first sync only records the watermark; its listing covers the rest.
		done = len(batch) == 0 || initial
		for index := state.ActivityOffset; index < len(batch); index++ {
			if queued >= walkQueueLimit {
				state.ActivityOffset = index
				return false, nil
			}
			c := batch[index]
			if c.LastActivityAt <= state.ActivityStartedAt.Unix() {
				state.ActivityNewest = max(state.ActivityNewest, c.LastActivityAt)
			}
			if c.LastActivityAt < cutoff {
				done = true
			} else if !initial && c.InboxID == inboxID {
				if err = imp.enqueue(ctx, sourceID, state, c, "", listed); err != nil {
					return false, err
				}
				if cs := state.Conversations[strconv.FormatInt(c.ID, 10)]; cs != nil && len(cs.Pending) > 0 {
					queued++
				}
			}
		}
		state.ActivityOffset = 0
	}
	newest := state.ActivityNewest
	if newest != state.ActivityWatermark || state.ActivitySeenAt.IsZero() {
		state.ActivitySeenAt = scanNow
	} else if scanNow.Sub(state.ActivitySeenAt) >= activityOverlap {
		state.ActivitySettled = newest
	}
	state.ActivityWatermark = newest
	state.ActivityNextPage, state.ActivityOffset, state.ActivityNewest = 0, 0, 0
	state.ActivityStartedAt = time.Time{}
	return true, nil
}

// listNextPages continues the listing of every conversation, which runs only
// for --full and the periodic reconcile, until a batch is queued.
func (imp *Importer) listNextPages(ctx context.Context, sourceID, inboxID int64, state *syncState, listed map[int64]Conversation, failures map[string]error, requests *int, budget int) error {
	for state.Walk != "" && state.NextPage > 0 {
		queued := 0
		for key, cs := range state.Conversations {
			if len(cs.Pending) > 0 && failures[key] == nil {
				queued++
			}
		}
		if *requests >= budget || queued >= walkQueueLimit {
			return nil
		}
		*requests++
		batch, err := imp.listConversations(ctx, state.NextPage, inboxID, sortByCreated)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			// The walk ends when the queued conversations finish, so a bounded
			// --full run resumes its saved ranges instead of restarting.
			state.NextPage = 0
			break
		}
		for _, c := range batch {
			if c.InboxID == inboxID {
				if err = imp.enqueue(ctx, sourceID, state, c, state.Walk, listed); err != nil {
					return err
				}
			}
		}
		state.NextPage++
	}
	return nil
}

// enqueue saves history work for one listed conversation. A full walk rereads
// all of it. Otherwise only messages above the archived ones are read, and
// nothing when the archive already holds the conversation's newest message.
func (imp *Importer) enqueue(ctx context.Context, sourceID int64, state *syncState, c Conversation, walk string, listed map[int64]Conversation) error {
	key := strconv.FormatInt(c.ID, 10)
	listed[c.ID] = c
	cs := state.Conversations[key]
	if cs == nil {
		cs = &conversationState{}
	}
	// Messages written concurrently can commit out of ID order, so a read can
	// miss one on either side of the archived head. Reconcile rereads the whole
	// history of each conversation updated since the last one.
	switch {
	case walk == walkFull || (walk == walkReconcile && (c.UpdatedAt <= 0 || c.UpdatedAt >= float64(state.ReconciledAt.Add(-activityOverlap).Unix()))):
		cs.Pending = []idRange{{1, openBound}}
	case len(cs.Pending) > 0:
	default:
		head, err := imp.store.ChatwootConversationHead(ctx, sourceID, key)
		if err != nil {
			return err
		}
		// Daily updated_at reconciliation recovers lower IDs missed by the created_at seed.
		if c.LastMessageID <= head {
			return nil
		}
		cs.Pending = []idRange{{head + 1, openBound}}
	}
	state.Conversations[key] = cs
	return nil
}

// processSavedWork rotates through conversations with pending history or live
// artifacts, so a bounded run cannot starve any of them.
func (imp *Importer) processSavedWork(ctx context.Context, sourceID, syncID int64, state *syncState, listed map[int64]Conversation, visited map[string]bool, failures map[string]error, opts ImportOptions, sum *ImportSummary, requests *int, budget int) error {
	keys := make([]string, 0, len(state.Conversations))
	for key, cs := range state.Conversations {
		if cs.idle() {
			delete(state.Conversations, key)
			continue
		}
		// Each conversation gets one turn per run, so --limit stays per run.
		if !visited[key] {
			keys = append(keys, key)
		}
	}
	slices.Sort(keys)
	for index, key := range keys {
		if key > state.LastSavedConversation {
			keys = append(slices.Clone(keys[index:]), keys[:index]...)
			break
		}
	}
	for _, key := range keys {
		if err := ctx.Err(); err != nil {
			return err
		}
		if *requests >= budget {
			sum.Partial = true
			break
		}
		id, err := strconv.ParseInt(key, 10, 64)
		if err != nil || id <= 0 {
			return errors.New("invalid Chatwoot saved conversation")
		}
		cs := state.Conversations[key]
		c, ok := listed[id]
		if !ok {
			*requests++
			c, err = imp.client.GetConversation(ctx, id)
			switch {
			case errors.Is(err, ErrNotFound):
				// Deleted or no longer visible conversations cannot supply new history.
				// Keep their archived records, and retire the unavailable work item.
				cs = &conversationState{}
				err = nil
			case err == nil && (c.InboxID <= 0 || (c.AccountID != 0 && c.AccountID != imp.client.accountID)):
				err = errors.New("chatwoot saved conversation scope mismatch")
			case err == nil && c.InboxID != opts.InboxID:
				// A moved conversation is discoverable under its new inbox. Retire
				// this source's saved work while keeping its archived records.
				cs = &conversationState{}
			}
		}
		if err == nil && !cs.idle() {
			err = imp.processConversation(ctx, sourceID, syncID, c, cs, state, opts, sum, requests, budget)
		}
		if err != nil {
			var fatal *fatalImportError
			if ctx.Err() != nil || errors.As(err, &fatal) {
				return err
			}
			failures[key] = fmt.Errorf("chatwoot conversation %d: %w", id, err)
			sum.Partial = true
		} else if cs.idle() {
			delete(state.Conversations, key)
		}
		state.LastSavedConversation = key
		visited[key] = true
		if err = imp.checkpoint(ctx, syncID, state, sum); err != nil {
			return err
		}
	}
	return nil
}

func (imp *Importer) processConversation(ctx context.Context, sourceID, syncID int64, c Conversation, cs *conversationState, state *syncState, opts ImportOptions, sum *ImportSummary, requests *int, budget int) error {
	if cs.Artifacts == nil {
		cs.Artifacts = map[string]int64{}
	}
	artifactIDs := make([]int64, 0, len(cs.Artifacts))
	for idText := range cs.Artifacts {
		id, err := strconv.ParseInt(idText, 10, 64)
		if err != nil || id <= 0 || id >= openBound {
			return errors.New("invalid Chatwoot artifact checkpoint")
		}
		artifactIDs = append(artifactIDs, id)
	}
	slices.Sort(artifactIDs)
	handled := map[int64]bool{}
	if err := imp.walkConversation(ctx, sourceID, syncID, c, cs, state, opts, sum, requests, budget, handled); err != nil {
		return err
	}
	artifactIDs = slices.DeleteFunc(artifactIDs, func(id int64) bool { return handled[id] })
	if len(cs.Pending) > 0 {
		sum.Partial = true
	}
	split, _ := slices.BinarySearch(artifactIDs, cs.LastArtifact+1)
	for _, segment := range [][]int64{artifactIDs[split:], artifactIDs[:split]} {
		artifactIDs = segment
		// Recordings and transcripts change without conversation activity. One range
		// read covers a conversation's artifacts. A capped read resumes past its last
		// ID; one it skipped below that is read on its own, since creation order can
		// put it past the cap on every read.
		for len(artifactIDs) > 0 {
			if *requests >= budget {
				sum.Partial = true
				return nil
			}
			r := idRange{artifactIDs[0], artifactIDs[len(artifactIDs)-1] + 1}
			single := len(artifactIDs) == 1
			*requests++
			messages, err := imp.client.ListMessages(ctx, c.ID, r.After, r.Before)
			if errors.Is(err, ErrNotFound) {
				clear(cs.Artifacts)
				return nil
			}
			oversized := errors.Is(err, ErrResponseTooLarge) && !single
			if err != nil && !oversized {
				return err
			}
			if _, err = subtractHandled(r, messageIDs(messages)); err != nil {
				return err
			}
			returned := make(map[int64]Message, len(messages))
			var last int64
			for _, m := range messages {
				returned[m.ID] = m
				last = max(last, m.ID)
			}
			capped := len(messages) >= imp.client.messageRangeCap && !single
			var above []int64
			for _, id := range artifactIDs {
				idText := strconv.FormatInt(id, 10)
				m, ok := returned[id]
				switch {
				case !oversized && !ok && capped && id > last:
					above = append(above, id)
					continue
				case oversized || (!ok && capped):
					if *requests >= budget {
						sum.Partial = true
						return nil
					}
					if err = imp.refreshArtifact(ctx, sourceID, c, cs, id, opts, sum, requests); err != nil {
						return err
					}
				case !ok:
					delete(cs.Artifacts, idText)
				case m.Private && !opts.IncludePrivate:
					delete(cs.Artifacts, idText)
				default:
					if err = imp.validateMessage(c, m, opts); err != nil {
						return err
					}
					refreshFrom, persistErr := imp.persistMessage(ctx, sourceID, c, m, opts, sum)
					if persistErr != nil {
						return persistErr
					}
					cs.trackArtifact(idText, refreshFrom)
					sum.MessagesProcessed++
				}
				cs.LastArtifact = id
			}
			artifactIDs = above
		}
	}
	return nil
}

// refreshArtifact rereads one pending artifact by its exact ID.
func (imp *Importer) refreshArtifact(ctx context.Context, sourceID int64, c Conversation, cs *conversationState, id int64, opts ImportOptions, sum *ImportSummary, requests *int) error {
	idText := strconv.FormatInt(id, 10)
	*requests++
	messages, err := imp.client.ListMessages(ctx, c.ID, id, id+1)
	if errors.Is(err, ErrNotFound) {
		delete(cs.Artifacts, idText)
		return nil
	}
	if err != nil {
		return err
	}
	if _, err = subtractHandled(idRange{id, id + 1}, messageIDs(messages)); err != nil {
		return err
	}
	if len(messages) == 0 || (messages[0].Private && !opts.IncludePrivate) {
		delete(cs.Artifacts, idText)
		return nil
	}
	if err = imp.validateMessage(c, messages[0], opts); err != nil {
		return err
	}
	refreshFrom, err := imp.persistMessage(ctx, sourceID, c, messages[0], opts, sum)
	if err != nil {
		return err
	}
	cs.trackArtifact(idText, refreshFrom)
	sum.MessagesProcessed++
	return nil
}

func messageIDs(messages []Message) []int64 {
	ids := make([]int64, 0, len(messages))
	for _, m := range messages {
		ids = append(ids, m.ID)
	}
	return ids
}

func (imp *Importer) validateMessage(c Conversation, m Message, opts ImportOptions) error {
	if (m.ConversationID != 0 && m.ConversationID != c.ID) || (m.InboxID != 0 && m.InboxID != opts.InboxID) || (m.AccountID != 0 && m.AccountID != imp.client.accountID) {
		return errors.New("chatwoot message scope does not match the selected inbox conversation")
	}
	for _, a := range m.Attachments {
		if a.ID < 0 || (a.MessageID != 0 && a.MessageID != m.ID) {
			return errors.New("chatwoot attachment scope mismatch")
		}
	}
	return nil
}

func (imp *Importer) walkConversation(ctx context.Context, sourceID, syncID int64, c Conversation, cs *conversationState, state *syncState, opts ImportOptions, sum *ImportSummary, requests *int, budget int, historyHandled map[int64]bool) error {
	used := 0
	for len(cs.Pending) > 0 && *requests < budget && (opts.Limit == 0 || used < opts.Limit) {
		if !imp.boundsProbed && *requests+3 > budget {
			return nil
		}
		r := cs.Pending[0]
		*requests++
		messages, err := imp.client.ListMessages(ctx, c.ID, r.After, r.Before)
		if errors.Is(err, ErrResponseTooLarge) && r.Before-r.After > 1 {
			middle := r.After + (r.Before-r.After)/2
			if c.LastMessageID >= r.After && c.LastMessageID < r.Before-1 {
				middle = c.LastMessageID + 1
			}
			cs.Pending = append([]idRange{{r.After, middle}, {middle, r.Before}}, cs.Pending[1:]...)
			if err = imp.checkpoint(ctx, syncID, state, sum); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if _, err = subtractHandled(r, messageIDs(messages)); err != nil {
			return err
		}
		if len(messages) == 0 {
			cs.Pending = cs.Pending[1:]
			if err = imp.checkpoint(ctx, syncID, state, sum); err != nil {
				return err
			}
			continue
		}
		if !imp.boundsProbed {
			id := messages[0].ID
			exact, probeErr := imp.client.ListMessages(ctx, c.ID, id, id+1)
			*requests++
			if probeErr != nil {
				return probeErr
			}
			if len(exact) != 1 || exact[0].ID != id {
				return &fatalImportError{errors.New("chatwoot API does not support exact combined message bounds")}
			}
			empty, probeErr := imp.client.ListMessages(ctx, c.ID, id, id)
			*requests++
			if probeErr != nil {
				return probeErr
			}
			if len(empty) != 0 {
				return &fatalImportError{errors.New("chatwoot API does not support empty combined message bounds")}
			}
			imp.boundsProbed = true
		}
		slices.SortFunc(messages, func(a, b Message) int {
			if a.ID < b.ID {
				return -1
			}
			if a.ID > b.ID {
				return 1
			}
			return 0
		})
		var handled []int64
		cut := false
		for index, m := range messages {
			if index > 0 && messages[index-1].ID == m.ID {
				continue
			}
			if opts.Limit > 0 && used >= opts.Limit {
				cut = true
				break
			}
			if err = imp.validateMessage(c, m, opts); err != nil {
				return err
			}
			if !m.Private || opts.IncludePrivate {
				refreshFrom, persistErr := imp.persistMessage(ctx, sourceID, c, m, opts, sum)
				if persistErr != nil {
					return persistErr
				}
				cs.trackArtifact(strconv.FormatInt(m.ID, 10), refreshFrom)
				used++
				sum.MessagesProcessed++
				historyHandled[m.ID] = true
			}
			handled = append(handled, m.ID)
		}
		gaps, err := subtractHandled(r, handled)
		if err != nil {
			return err
		}
		// Chatwoot caps a bounded range response, so a shorter one holds the
		// whole range once every message in it is handled.
		switch {
		case cut && len(handled) > 0 && len(messages) < imp.client.messageRangeCap:
			// The whole range came back, so only the unhandled tail is unproven.
			gaps = []idRange{{handled[len(handled)-1] + 1, r.Before}}
		case cut:
		case len(messages) < imp.client.messageRangeCap:
			gaps = nil
		case len(handled) >= 2:
			// A capped response proves nothing about its holes, since a later-created
			// message can have a lower ID. Splitting at the middle ID rereads each
			// half, so cost grows with pages, not holes.
			middle := handled[len(handled)/2]
			gaps = []idRange{{r.After, middle}, {middle, r.Before}}
		}
		cs.Pending = append(gaps, cs.Pending[1:]...)
		if err = imp.checkpoint(ctx, syncID, state, sum); err != nil {
			return err
		}
	}
	return nil
}
