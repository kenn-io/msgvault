// Package calsync orchestrates read-only Google Calendar sync, mirroring
// internal/sync for Gmail. It enumerates an account's calendars, full-syncs and
// incrementally syncs their events via internal/gcal, and persists each event as
// a messages row (message_type=calendar_event) through the canonical store write
// path plus the messages.metadata helper. Calendars are sources keyed on a
// natural per-calendar identifier, decoupled from the OAuth account/token key
// which lives in sync_config.account_email.
package calsync

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/meetingarchive"
	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/syncerr"
)

const (
	accessRoleOwner  = "owner"
	accessRoleWriter = "writer"
	accessRoleReader = "reader"
)

const calendarFullCheckpointKind = "gcal_full_v1"

// EmbedEnqueuer matches sync.EmbedEnqueuer: nil disables vector enqueue.
type EmbedEnqueuer interface {
	EnqueueMessages(ctx context.Context, messageIDs []int64) error
}

// Options configures a calendar sync run.
type Options struct {
	// AccountEmail is the OAuth account that owns the token; it keys token
	// lookup and is stored in each source's sync_config. Never the source
	// identifier.
	AccountEmail string
	// OAuthApp is the named OAuth app binding to persist on touched sources
	// (""=default when OAuthAppSet is true).
	OAuthApp string
	// OAuthAppSet means OAuthApp was explicitly selected and should be written
	// even when it is empty, which clears a prior named-app binding.
	OAuthAppSet bool
	// Calendars restricts sync to these calendar IDs (empty = access-role filter).
	Calendars []string
	// AllCalendars includes reader/freeBusyReader calendars (default: owner+writer).
	AllCalendars bool
	// MinAccessRole overrides the default minimum access role ("writer").
	MinAccessRole string
	// TimeMin/TimeMax bound a full sync (RFC3339). Full-sync only; ignored on
	// incremental (the API rejects them with a syncToken).
	TimeMin string
	TimeMax string
	// Limit caps events ingested per calendar (0 = unlimited).
	Limit int
	// NoResume forces a fresh full sync instead of resuming an interrupted one.
	NoResume bool
}

// Result summarizes a sync run.
type Result struct {
	CalendarsSynced int
	// CalendarsRemoved counts calendars this run found gone from the account.
	CalendarsRemoved int
	EventsAdded      int
	EventsUpdated    int
	EventsCancelled  int
	InsertedIDs      []int64
}

// Syncer runs calendar syncs against a gcal.API and a store.Store.
type Syncer struct {
	client gcal.API
	store  *store.Store
	opts   Options
	logger *slog.Logger
	enq    EmbedEnqueuer
}

// New builds a Syncer.
func New(client gcal.API, st *store.Store, opts Options) *Syncer {
	opts.AccountEmail = normalizeAccountEmail(opts.AccountEmail)
	return &Syncer{
		client: client,
		store:  st,
		opts:   opts,
		logger: slog.Default(),
	}
}

// WithLogger sets the structured logger and returns the Syncer for chaining.
func (s *Syncer) WithLogger(l *slog.Logger) *Syncer {
	if l != nil {
		s.logger = l
	}
	return s
}

// SetEmbedEnqueuer wires the optional vector-search enqueuer (nil = disabled).
func (s *Syncer) SetEmbedEnqueuer(e EmbedEnqueuer) { s.enq = e }

// Full enumerates calendars and runs a full sync of each. A per-calendar
// failure is logged and does not abort the remaining calendars; the first such
// error is returned after all calendars are attempted.
func (s *Syncer) Full(ctx context.Context) (Result, error) {
	if err := ValidateMinAccessRole(s.opts.MinAccessRole); err != nil {
		return Result{}, err
	}
	if err := s.updateExistingCalendarSourceOAuthApps(ctx); err != nil {
		return Result{}, err
	}
	cals, err := s.listCalendars(ctx)
	if err != nil {
		return Result{}, fmt.Errorf("enumerate calendars: %w", err)
	}

	var result Result
	var firstErr error
	foundCalendars := make(map[string]bool, len(s.opts.Calendars))
	for _, cal := range cals {
		if !s.includeCalendar(cal) {
			continue
		}
		foundCalendars[cal.ID] = true
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if err := s.syncCalendarFull(ctx, cal, &result); err != nil {
			if errors.Is(err, store.ErrSourceRetired) && !slices.Contains(s.opts.Calendars, cal.ID) {
				s.logger.Info("skipping retired calendar source", "calendar", cal.ID)
				continue
			}
			s.logger.Error("calendar full sync failed", "calendar", cal.ID, "error", err)
			if firstErr == nil {
				firstErr = err
			}
			continue
		}
		result.CalendarsSynced++
	}
	s.enqueue(ctx, result.InsertedIDs)
	if missingErr := missingCalendarsError(s.opts.Calendars, foundCalendars); missingErr != nil {
		firstErr = errors.Join(firstErr, missingErr)
	}
	return result, firstErr
}

// RegisterCalendars enumerates the account's calendars, applies the selection
// filter, and creates/updates a source row per selected calendar WITHOUT syncing
// events. Used by `add-calendar`, where the calendarList.list call also doubles
// as a smoke test that the calendar scope was actually granted. Returns the
// registered calendars.
func (s *Syncer) RegisterCalendars(ctx context.Context) ([]gcal.Calendar, error) {
	if err := ValidateMinAccessRole(s.opts.MinAccessRole); err != nil {
		return nil, err
	}
	if err := s.updateExistingCalendarSourceOAuthApps(ctx); err != nil {
		return nil, err
	}
	cals, err := s.listCalendars(ctx)
	if err != nil {
		return nil, fmt.Errorf("enumerate calendars: %w", err)
	}
	var registered []gcal.Calendar
	foundCalendars := make(map[string]bool, len(s.opts.Calendars))
	for _, cal := range cals {
		if !s.includeCalendar(cal) {
			continue
		}
		foundCalendars[cal.ID] = true
		src, err := s.getOrCreateCalendarSource(ctx, cal)
		if err != nil {
			return nil, fmt.Errorf("get/create source for %s: %w", cal.ID, err)
		}
		if err := s.store.UpdateSourceSyncConfig(ctx, src.ID, s.sourceConfigJSON(cal)); err != nil {
			return nil, fmt.Errorf("write sync config for %s: %w", cal.ID, err)
		}
		if err := s.updateCalendarSourceOAuthApp(ctx, src.ID, cal.ID); err != nil {
			return nil, err
		}
		registered = append(registered, cal)
	}
	if missingErr := missingCalendarsError(s.opts.Calendars, foundCalendars); missingErr != nil {
		return registered, missingErr
	}
	return registered, nil
}

// listCalendars paginates calendarList.list.
func (s *Syncer) listCalendars(ctx context.Context) ([]gcal.Calendar, error) {
	var all []gcal.Calendar
	pageToken := ""
	for {
		page, err := s.client.ListCalendars(ctx, pageToken)
		if err != nil {
			return nil, err
		}
		all = append(all, page.Items...)
		if page.NextPageToken == "" {
			break
		}
		pageToken = page.NextPageToken
	}
	return all, nil
}

// syncCalendarFull full-syncs one calendar, persisting events and advancing the
// stored syncToken cursor only after the final page succeeds. Complete,
// unbounded full syncs resume from a checkpointed pageToken unless NoResume is
// set. Bounded/limited runs deliberately do not checkpoint page tokens because
// replaying that token under a later unbounded request can skip or corrupt the
// traversal.
func (s *Syncer) syncCalendarFull(
	ctx context.Context, cal gcal.Calendar, result *Result,
) (retErr error) {
	src, err := s.getOrCreateCalendarSource(ctx, cal)
	if err != nil {
		return fmt.Errorf("get/create source: %w", err)
	}
	ownershipCtx := context.WithoutCancel(ctx)
	execution, err := s.store.AcquireSyncExecutionContext(ownershipCtx, src.ID)
	if err != nil {
		return fmt.Errorf("acquire sync execution: %w", err)
	}
	defer func() {
		retErr = errors.Join(retErr, execution.Release())
	}()
	if err := s.store.UpdateSourceSyncConfig(ctx, src.ID, s.sourceConfigJSON(cal)); err != nil {
		return fmt.Errorf("write sync config: %w", err)
	}
	if err := s.updateCalendarSourceOAuthApp(ctx, src.ID, cal.ID); err != nil {
		return err
	}
	// Heal events an older msgvault archived before its config and confirmed
	// identity existed; the ledger makes this a no-op once done.
	rederive.Heal(ctx, s.logger, s.store, src)

	// Resume a stopped run from its checkpoint, then start a new run. StartSync
	// rejects a running sync, so a live worker cannot be replaced. The prior
	// run's counters are carried forward so resumed stats stay accurate.
	var resumePageToken string
	var priorProcessed, priorAdded, priorUpdated int64
	resumeEligible := s.fullSyncResumeEligible()
	if resumeEligible {
		if prior, _ := s.store.GetLatestCheckpointedSyncByType(ctx, src.ID, "full"); prior != nil {
			if pageToken, ok := decodeCalendarFullCheckpoint(prior.CursorBefore); ok {
				resumePageToken = pageToken
				priorProcessed = prior.MessagesProcessed
				priorAdded = prior.MessagesAdded
				priorUpdated = prior.MessagesUpdated
				s.logger.Info("resuming interrupted calendar sync", "calendar", cal.ID, "page_token", resumePageToken)
			} else {
				s.logger.Info("ignoring legacy calendar sync checkpoint; restarting full sync", "calendar", cal.ID)
			}
		}
	}
	syncID, err := execution.StartSyncContext(ownershipCtx, "full", "")
	if err != nil {
		return fmt.Errorf("start sync: %w", err)
	}
	scoped := *s
	scoped.store = s.store.ScopedToSync(src.ID, syncID)
	s = &scoped

	cp := store.Checkpoint{
		PageToken:         resumePageToken,
		MessagesProcessed: priorProcessed,
		MessagesAdded:     priorAdded,
		MessagesUpdated:   priorUpdated,
	}
	pageToken := resumePageToken
	finalToken := ""
	ingested := 0
	limitHit := false

	fail := func(e error) error {
		_ = s.store.FailSyncContext(context.WithoutCancel(ctx), syncID, e.Error())
		return e
	}
	defer func() {
		if syncerr.Recovered(recover(), &retErr) {
			_ = fail(retErr)
		}
	}()

	for {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		page, err := s.client.ListEvents(ctx, cal.ID, gcal.EventsListParams{
			SingleEvents: false,
			ShowDeleted:  true,
			MaxResults:   2500,
			TimeMin:      s.opts.TimeMin,
			TimeMax:      s.opts.TimeMax,
			PageToken:    pageToken,
		})
		if err != nil {
			return fail(fmt.Errorf("events.list: %w", err))
		}
		if page.AccessRole != "" && page.AccessRole != cal.AccessRole {
			cal.AccessRole = page.AccessRole
			if err := s.store.UpdateSourceSyncConfig(ctx, src.ID, s.sourceConfigJSON(cal)); err != nil {
				return fail(fmt.Errorf("write sync config: %w", err))
			}
		}

		for i := range page.Items {
			if s.opts.Limit > 0 && ingested >= s.opts.Limit {
				limitHit = true
				break
			}
			ev := page.Items[i]
			added, updated, err := s.persistOne(ctx, src.ID, cal, ev, result)
			if err != nil {
				return fail(fmt.Errorf("persist event %s: %w", ev.ID, err))
			}
			ingested++
			cp.MessagesProcessed++
			if added {
				cp.MessagesAdded++
			}
			if updated {
				cp.MessagesUpdated++
			}
		}

		// persistOne logs a failed index write, so a cancellation may have
		// skipped one; stop before the checkpoint moves past this page.
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		if page.NextSyncToken != "" {
			finalToken = page.NextSyncToken
		}
		pageToken = page.NextPageToken
		cp.PageToken = pageToken
		if resumeEligible {
			checkpoint := cp
			checkpoint.PageToken = encodeCalendarFullCheckpoint(pageToken)
			if err := s.store.UpdateSyncCheckpointContext(context.WithoutCancel(ctx), syncID, &checkpoint); err != nil {
				return fail(fmt.Errorf("checkpoint: %w", err))
			}
		}
		if pageToken == "" || limitHit {
			break
		}
	}

	// A partial traversal must NOT establish an incremental baseline: a --limit
	// run deliberately skips events, and a --after/--before (TimeMin/TimeMax) run
	// only sees a time window. In both cases — on a single-page calendar, where
	// the API returns events AND the final nextSyncToken together — the cursor
	// would advance past un-ingested events, and the next incremental sync (which
	// carries no time bounds) would never see them (silent data loss). Only a
	// complete, unbounded traversal advances the cursor.
	if limitHit || s.opts.TimeMin != "" || s.opts.TimeMax != "" {
		finalToken = ""
	}
	if err := s.store.RecomputeConversationStatsContext(ctx, src.ID); err != nil {
		s.logger.Warn("recompute conversation stats failed", "calendar", cal.ID, "error", err)
	}
	var completeErr error
	if finalToken != "" {
		completeErr = s.store.CompleteSyncAndUpdateSourceCursorContext(
			ctx, syncID, src.ID, finalToken,
		)
	} else {
		completeErr = s.store.CompleteSyncContext(ctx, syncID, finalToken)
	}
	if completeErr != nil {
		return fail(fmt.Errorf("complete sync: %w", completeErr))
	}
	_ = s.store.CheckpointWALPassive(ctx)
	s.logger.Info("calendar full sync complete",
		"calendar", cal.ID, "events_processed", cp.MessagesProcessed,
		"events_added", cp.MessagesAdded, "events_updated_or_cancelled", cp.MessagesUpdated)
	return nil
}

func (s *Syncer) fullSyncResumeEligible() bool {
	return !s.opts.NoResume &&
		s.opts.Limit == 0 &&
		s.opts.TimeMin == "" &&
		s.opts.TimeMax == ""
}

type calendarFullCheckpoint struct {
	Kind      string `json:"kind"`
	PageToken string `json:"page_token"`
}

func encodeCalendarFullCheckpoint(pageToken string) string {
	b, err := json.Marshal(calendarFullCheckpoint{
		Kind:      calendarFullCheckpointKind,
		PageToken: pageToken,
	}, json.Deterministic(true))
	if err != nil {
		return ""
	}
	return string(b)
}

func decodeCalendarFullCheckpoint(raw sql.NullString) (string, bool) {
	if !raw.Valid || raw.String == "" {
		return "", false
	}
	var cp calendarFullCheckpoint
	if err := json.Unmarshal([]byte(raw.String), &cp); err != nil {
		return "", false
	}
	if cp.Kind != calendarFullCheckpointKind {
		return "", false
	}
	return cp.PageToken, true
}

// clearDeletedMark makes an event current again: a calendar that came back to
// the account still has the marks retireCalendar left.
func (s *Syncer) clearDeletedMark(ctx context.Context, sourceID int64, ev gcal.Event) error {
	if err := s.store.ClearMessageDeletedFromSourceContext(ctx, sourceID, deriveSourceMessageID(ev)); err != nil {
		return fmt.Errorf("clear deleted mark: %w", err)
	}
	return nil
}

// persistOne routes an event to ingest or cancellation handling and updates the
// run result. Returns (added, updated or cancelled).
func (s *Syncer) persistOne(ctx context.Context, sourceID int64, cal gcal.Calendar, ev gcal.Event, result *Result) (bool, bool, error) {
	if err := s.clearDeletedMark(ctx, sourceID, ev); err != nil {
		return false, false, err
	}
	if ev.IsCancelled() {
		id, changed, err := s.flagCancelled(ctx, sourceID, cal, ev)
		if err != nil {
			return false, false, err
		}
		if changed {
			result.EventsCancelled++
			result.InsertedIDs = append(result.InsertedIDs, id)
		}
		return false, changed, nil
	}
	key := deriveSourceMessageID(ev)
	stored, err := s.store.StoredMessagesContext(ctx, sourceID, gcal.RawFormat, []string{key})
	if err != nil {
		return false, false, err
	}
	old, exists := stored[key]
	statusChanged := false
	if exists {
		if metaRow, merr := s.store.GetMessageMetadataContext(ctx, old.ID); merr == nil && metaRow.Valid {
			var priorMeta struct {
				Status string `json:"status"`
			}
			if json.Unmarshal([]byte(metaRow.String), &priorMeta) == nil && priorMeta.Status == gcal.StatusCancelled {
				statusChanged = true
			}
		}
	}
	if exists && redactsPrivateEvents(cal) && isRedactedPrivate(ev) {
		if err := mergeRedactedPrivate(old.Raw, &ev); err != nil {
			return false, false, err
		}
	}
	ev.Raw, err = eventRaw(ev)
	if err != nil {
		return false, false, err
	}
	id, err := s.ingestEvent(ctx, sourceID, cal, ev)
	if err != nil {
		return false, false, err
	}
	result.InsertedIDs = append(result.InsertedIDs, id)
	changed := exists && (statusChanged || !meetingarchive.JSONEvidenceEqual(old.Raw, ev.Raw))
	if !exists {
		result.EventsAdded++
	} else if changed {
		result.EventsUpdated++
	}
	return !exists, changed, nil
}

// enqueue forwards ingested ids to the embed worker if vector search is enabled.
func (s *Syncer) enqueue(ctx context.Context, ids []int64) {
	if s.enq == nil || len(ids) == 0 {
		return
	}
	if err := s.enq.EnqueueMessages(ctx, ids); err != nil {
		s.logger.Warn("enqueue events for embedding failed", "count", len(ids), "error", err)
	}
}

// includeCalendar applies the calendar selection filter.
func (s *Syncer) includeCalendar(cal gcal.Calendar) bool {
	if cal.Deleted {
		return false
	}
	if len(s.opts.Calendars) > 0 {
		return slices.Contains(s.opts.Calendars, cal.ID)
	}
	if s.opts.AllCalendars {
		return true
	}
	return accessRoleRank(cal.AccessRole) >= accessRoleRank(s.minAccessRole())
}

func missingCalendarsError(requested []string, found map[string]bool) error {
	if len(requested) == 0 {
		return nil
	}
	var missing []string
	seen := make(map[string]bool, len(requested))
	for _, id := range requested {
		if found[id] || seen[id] {
			continue
		}
		seen[id] = true
		missing = append(missing, id)
	}
	if len(missing) == 0 {
		return nil
	}
	return fmt.Errorf("calendar(s) not found: %s", strings.Join(missing, ", "))
}

func (s *Syncer) includeRegisteredCalendar(cal gcal.Calendar) bool {
	if s.includeCalendar(cal) {
		return true
	}
	return !cal.Deleted && cal.AccessRole == "" && len(s.opts.Calendars) == 0
}

func (s *Syncer) minAccessRole() string {
	if s.opts.MinAccessRole != "" {
		return s.opts.MinAccessRole
	}
	return accessRoleWriter
}

// ValidateMinAccessRole checks the user-supplied minimum role. Calendar access
// roles below reader, such as freeBusyReader, may still appear on calendars but
// are not accepted as minimum-selection flags because the CLI advertises
// owner|writer|reader only.
func ValidateMinAccessRole(role string) error {
	if role == "" {
		return nil
	}
	switch role {
	case accessRoleOwner, accessRoleWriter, accessRoleReader:
		return nil
	default:
		return fmt.Errorf("invalid min access role %q (expected owner|writer|reader)", role)
	}
}

// accessRoleRank orders calendar access roles so a minimum can be enforced.
func accessRoleRank(role string) int {
	switch role {
	case accessRoleOwner:
		return 3
	case accessRoleWriter, "writerWithoutPrivateAccess":
		return 2
	case accessRoleReader:
		return 1
	default: // freeBusyReader, unknown
		return 0
	}
}

// sourceIdentifier is the natural per-calendar key, scoped by account to avoid
// collisions when two accounts subscribe to the same shared calendar ID.
func (s *Syncer) sourceIdentifier(cal gcal.Calendar) string {
	return s.opts.AccountEmail + "/" + cal.ID
}

func (s *Syncer) getOrCreateCalendarSource(
	ctx context.Context,
	cal gcal.Calendar,
) (*store.Source, error) {
	identifier := s.sourceIdentifier(cal)

	sources, err := s.store.GetSourcesByTypeAndAccountContext(ctx, gcal.SourceType, s.opts.AccountEmail)
	if err != nil {
		return nil, fmt.Errorf("find existing calendar sources: %w", err)
	}

	var source *store.Source
	var migrate *store.Source
	var retiredMatch bool
	for _, src := range sources {
		cfg := parseSourceConfig(src.SyncConfig)
		if cfg.CalendarID != cal.ID {
			continue
		}
		if src.MergedIntoSourceID != 0 {
			retiredMatch = true
			continue
		}
		if src.Identifier == identifier {
			source = src
			break
		}
		if migrate == nil {
			migrate = src
		}
	}
	if source == nil && migrate == nil && retiredMatch {
		return nil, fmt.Errorf("calendar source %q is retired: %w", identifier, store.ErrSourceRetired)
	}
	if source == nil && migrate != nil {
		if err := s.store.UpdateSourceIdentifier(ctx, migrate.ID, identifier); err != nil {
			return nil, fmt.Errorf("migrate calendar source identifier: %w", err)
		}
		migrate.Identifier = identifier
		source = migrate
	}
	if source == nil {
		source, err = s.store.GetOrCreateSourceContext(context.WithoutCancel(ctx), gcal.SourceType, identifier)
		if err != nil {
			return nil, err
		}
	}
	if err := s.confirmCalendarSourceIdentity(ctx, source); err != nil {
		return nil, err
	}
	return source, nil
}

// ValidateWritableCalendars refuses archive writes to calendars whose only
// matching source has been retired. With notify set it also refuses calendars
// whose account or live source has sending off. It performs no source migration or other
// archive mutation, so callers can run it before changing the provider.
func (s *Syncer) ValidateWritableCalendars(ctx context.Context, calendarIDs []string, notify bool) error {
	if notify {
		off, err := s.store.GmailSendingBlockedContext(ctx, s.opts.AccountEmail)
		if err != nil {
			return fmt.Errorf("read Google account delivery policy: %w", err)
		}
		if off {
			return store.ErrAccountSendingBlocked
		}
	}
	sources, err := s.store.GetSourcesByTypeAndAccountContext(ctx, gcal.SourceType, s.opts.AccountEmail)
	if err != nil {
		return fmt.Errorf("find existing calendar sources: %w", err)
	}
	for _, calendarID := range calendarIDs {
		if calendarID == "" {
			continue
		}
		live, retiredMatch := calendarSourceMatches(sources, calendarID)
		if len(live) == 0 && retiredMatch {
			identifier := s.opts.AccountEmail + "/" + calendarID
			return fmt.Errorf("calendar source %q is retired: %w", identifier, store.ErrSourceRetired)
		}
		if notify {
			identifier := s.sourceIdentifier(gcal.Calendar{ID: calendarID})
			source, err := s.store.GetSourceByTypeAndIdentifier(ctx, gcal.SourceType, identifier)
			if err != nil && !errors.Is(err, store.ErrSourceNotFound) {
				return fmt.Errorf("find calendar source by identifier: %w", err)
			}
			if err == nil && source.MergedIntoSourceID == 0 && !slices.ContainsFunc(live, func(src *store.Source) bool { return src.ID == source.ID }) {
				live = append(live, source)
			}
			if err := s.validateSourcesMaySend(ctx, live); err != nil {
				return err
			}
		}
	}
	return nil
}

// calendarSourceMatches returns the live sources for calendarID and whether a
// retired source also matches it.
func calendarSourceMatches(sources []*store.Source, calendarID string) (live []*store.Source, retired bool) {
	for _, src := range sources {
		if parseSourceConfig(src.SyncConfig).CalendarID != calendarID {
			continue
		}
		if src.MergedIntoSourceID != 0 {
			retired = true
			continue
		}
		live = append(live, src)
	}
	return live, retired
}

func (s *Syncer) validateSourcesMaySend(ctx context.Context, sources []*store.Source) error {
	for _, src := range sources {
		policy, err := s.store.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{SourceID: src.ID})
		if err != nil {
			return fmt.Errorf("read calendar delivery policy: %w", err)
		}
		if policy.BlocksPublicDelivery() {
			return store.ErrAccountSendingBlocked
		}
	}
	return nil
}

func (s *Syncer) confirmCalendarSourceIdentity(ctx context.Context, source *store.Source) error {
	if err := s.store.AddAccountIdentityContext(
		ctx,
		source.ID,
		s.opts.AccountEmail,
		"account-email",
	); err != nil {
		return fmt.Errorf("confirm calendar account identity: %w", err)
	}
	return nil
}

func (s *Syncer) updateCalendarSourceOAuthApp(ctx context.Context, sourceID int64, calendarID string) error {
	if !s.shouldPersistOAuthApp() {
		return nil
	}
	binding := sql.NullString{String: s.opts.OAuthApp, Valid: s.opts.OAuthApp != ""}
	if err := s.store.UpdateSourceOAuthApp(ctx, sourceID, binding); err != nil {
		return fmt.Errorf("write oauth app for %s: %w", calendarID, err)
	}
	return nil
}

func (s *Syncer) updateExistingCalendarSourceOAuthApps(ctx context.Context) error {
	if !s.shouldPersistOAuthApp() {
		return nil
	}
	sources, err := s.store.GetSourcesByTypeAndAccountContext(ctx, gcal.SourceType, s.opts.AccountEmail)
	if err != nil {
		return fmt.Errorf("enumerate calendar sources: %w", err)
	}
	for _, src := range sources {
		if src.MergedIntoSourceID != 0 {
			continue
		}
		cfg := parseSourceConfig(src.SyncConfig)
		if err := s.updateCalendarSourceOAuthApp(ctx, src.ID, cfg.CalendarID); err != nil {
			return err
		}
	}
	return nil
}

func (s *Syncer) shouldPersistOAuthApp() bool {
	return s.opts.OAuthAppSet || s.opts.OAuthApp != ""
}

func normalizeAccountEmail(email string) string {
	return strings.ToLower(strings.TrimSpace(email))
}

// sourceConfigJSON builds the sync_config payload. account_email is the token
// key; the rest is descriptive.
func (s *Syncer) sourceConfigJSON(cal gcal.Calendar) string {
	return buildSourceConfigJSON(sourceConfig{
		AccountEmail:    s.opts.AccountEmail,
		CalendarID:      cal.ID,
		CalendarSummary: cal.Summary,
		AccessRole:      cal.AccessRole,
		Primary:         cal.Primary,
		TimeZone:        cal.TimeZone,
	})
}

// emailDomain returns the lowercased domain part of an email, or "".
func emailDomain(email string) string {
	at := strings.LastIndex(email, "@")
	if at < 0 || at == len(email)-1 {
		return ""
	}
	return strings.ToLower(email[at+1:])
}
