package calsync

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"sync"

	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/syncerr"
)

// Incremental syncs each of the account's existing calendar sources from its
// stored syncToken. A calendar with no token yet is full-synced. A 410 (expired
// token) self-heals: the cursor is cleared and the calendar is full-resynced.
// Per-calendar failures are logged and do not abort the others. A calendar that
// is gone from the account is retired instead of failing on every run.
func (s *Syncer) Incremental(ctx context.Context) (Result, error) {
	if err := ValidateMinAccessRole(s.opts.MinAccessRole); err != nil {
		return Result{}, err
	}
	sources, err := s.store.GetSourcesByTypeAndAccountContext(ctx, gcal.SourceType, s.opts.AccountEmail)
	if err != nil {
		return Result{}, fmt.Errorf("enumerate calendar sources: %w", err)
	}

	var result Result
	var firstErr error
	recordErr := func(err error) {
		s.logger.Error("calendar incremental sync failed", "error", err)
		if firstErr == nil {
			firstErr = err
		}
	}
	listed := sync.OnceValues(func() ([]gcal.Calendar, error) { return s.listCalendars(ctx) })
	recordSyncErr := func(src *store.Source, cal gcal.Calendar, err error) {
		if _, notFound := errors.AsType[*gcal.NotFoundError](err); !notFound {
			recordErr(err)
			return
		}
		// A 404 alone is not proof: retire only when a complete calendar list
		// also lacks the calendar.
		cals, listErr := listed()
		if listErr != nil {
			recordErr(errors.Join(err, fmt.Errorf("check for removed calendar: %w", listErr)))
			return
		}
		if slices.ContainsFunc(cals, func(c gcal.Calendar) bool { return c.ID == cal.ID && !c.Deleted }) {
			recordErr(err)
			return
		}
		if err := s.retireCalendar(ctx, src, cal); err != nil {
			recordErr(fmt.Errorf("retire removed calendar %q: %w", cal.ID, err))
			return
		}
		result.CalendarsRemoved++
	}
	selectedCalendars := make(map[string]struct{}, len(s.opts.Calendars))
	for _, calendarID := range s.opts.Calendars {
		selectedCalendars[calendarID] = struct{}{}
	}
	foundCalendars := make(map[string]bool, len(s.opts.Calendars))
	activeSources := make([]*store.Source, 0, len(sources))
	for _, src := range sources {
		if src.MergedIntoSourceID != 0 {
			cfg := parseSourceConfig(src.SyncConfig)
			if _, selected := selectedCalendars[cfg.CalendarID]; selected {
				foundCalendars[cfg.CalendarID] = true
				recordErr(fmt.Errorf("calendar %q source is retired: %w", cfg.CalendarID, store.ErrSourceRetired))
			}
			continue
		}
		activeSources = append(activeSources, src)
	}
	sources = activeSources

	if s.shouldPersistOAuthApp() {
		for _, src := range sources {
			cfg := parseSourceConfig(src.SyncConfig)
			if err := s.updateCalendarSourceOAuthApp(ctx, src.ID, cfg.CalendarID); err != nil {
				recordErr(err)
			}
		}
	}

	for _, src := range sources {
		if err := ctx.Err(); err != nil {
			return result, err
		}
		if err := s.confirmCalendarSourceIdentity(ctx, src); err != nil {
			recordErr(fmt.Errorf("confirm account identity for source %d: %w", src.ID, err))
			continue
		}
		cfg := parseSourceConfig(src.SyncConfig)
		if cfg.CalendarID == "" || cfg.Removed {
			continue
		}
		cal := gcal.Calendar{
			ID:         cfg.CalendarID,
			Summary:    cfg.CalendarSummary,
			AccessRole: cfg.AccessRole,
			Primary:    cfg.Primary,
			TimeZone:   cfg.TimeZone,
		}
		if !s.includeRegisteredCalendar(cal) {
			continue
		}
		foundCalendars[cal.ID] = true

		// No token yet → full sync.
		if !src.SyncCursor.Valid || src.SyncCursor.String == "" {
			if err := s.syncCalendarFull(ctx, cal, &result); err != nil {
				recordSyncErr(src, cal, err)
				continue
			}
			result.CalendarsSynced++
			continue
		}

		err := s.incrementalCalendar(ctx, src, cal, &result)
		if errors.Is(err, ErrSyncTokenExpired) {
			s.logger.Warn("calendar sync token expired; running full resync", "calendar", cal.ID)
			if ferr := s.syncCalendarFull(ctx, cal, &result); ferr != nil {
				recordSyncErr(src, cal, ferr)
				continue
			}
			result.CalendarsSynced++
			continue
		}
		if err != nil {
			recordSyncErr(src, cal, err)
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

// retireCalendar keeps a removed calendar's events in the archive, marks them
// deleted at the source, and excludes the calendar from later incremental runs.
// The cursor is cleared so a calendar that comes back gets a full sync.
func (s *Syncer) retireCalendar(ctx context.Context, src *store.Source, cal gcal.Calendar) error {
	syncID, err := s.store.StartSync(src.ID, "full")
	if err != nil {
		return fmt.Errorf("start sync: %w", err)
	}
	fail := func(e error) error {
		_ = s.store.FailSync(syncID, e.Error())
		return e
	}
	marked, err := s.store.ScopedToSync(src.ID, syncID).ReconcileSourceMessageSnapshot(ctx, src.ID, map[string]struct{}{})
	if err != nil {
		return fail(fmt.Errorf("mark events deleted: %w", err))
	}
	if err := s.store.CompleteSyncAndUpdateSourceCursorContext(ctx, syncID, src.ID, ""); err != nil {
		return fail(fmt.Errorf("complete sync: %w", err))
	}
	// Written last: a failure here leaves no cursor, so the next run retires the
	// calendar again.
	cfg := parseSourceConfig(src.SyncConfig)
	cfg.Removed = true
	if err := s.store.UpdateSourceSyncConfig(ctx, src.ID, buildSourceConfigJSON(cfg)); err != nil {
		return fmt.Errorf("write sync config: %w", err)
	}
	s.logger.Warn("calendar is no longer on the account; its events are kept and marked deleted; "+
		"incremental runs skip it until a full sync finds it again",
		"calendar", cal.ID, "events_marked_deleted", marked)
	return nil
}

// incrementalCalendar runs a single calendar's incremental sync. It advances the
// stored cursor only when every event on the page persisted; if any event failed
// (recorded to sync_run_items), it fails the run and leaves the cursor untouched
// so the next sync re-delivers and retries the failed events rather than losing
// them. A 410 surfaces as ErrSyncTokenExpired for the caller to self-heal.
func (s *Syncer) incrementalCalendar(ctx context.Context, src *store.Source, cal gcal.Calendar, result *Result) (retErr error) {
	rederive.Heal(ctx, s.logger, s.store, src)
	syncID, err := s.store.StartSyncContext(context.WithoutCancel(ctx), src.ID, "incremental")
	if err != nil {
		return fmt.Errorf("start sync: %w", err)
	}
	scoped := *s
	scoped.store = s.store.ScopedToSync(src.ID, syncID)
	s = &scoped
	fail := func(e error) error {
		_ = s.store.FailSyncContext(context.WithoutCancel(ctx), syncID, e.Error())
		return e
	}
	defer func() {
		if syncerr.Recovered(recover(), &retErr) {
			_ = fail(retErr)
		}
	}()

	token := src.SyncCursor.String
	pageToken := ""
	finalToken := ""
	cp := store.Checkpoint{}

	for {
		if err := ctx.Err(); err != nil {
			return fail(err)
		}
		page, err := s.client.ListEvents(ctx, cal.ID, gcal.EventsListParams{
			SyncToken:    token,
			SingleEvents: false,
			ShowDeleted:  true,
			MaxResults:   2500,
			PageToken:    pageToken,
		})
		if err != nil {
			if _, ok := errors.AsType[*gcal.GoneError](err); ok {
				if failErr := s.store.FailSyncAndClearSourceCursorContext(
					ctx, syncID, src.ID, ErrSyncTokenExpired.Error(),
				); failErr != nil {
					return fmt.Errorf("expire calendar sync token: %w", failErr)
				}
				return ErrSyncTokenExpired
			}
			return fail(fmt.Errorf("events.list: %w", err))
		}
		if page.AccessRole != "" && page.AccessRole != cal.AccessRole {
			cal.AccessRole = page.AccessRole
			if err := s.store.UpdateSourceSyncConfig(ctx, src.ID, s.sourceConfigJSON(cal)); err != nil {
				return fail(fmt.Errorf("write sync config: %w", err))
			}
		}

		for i := range page.Items {
			ev := page.Items[i]
			added, updated, perr := s.persistOne(ctx, src.ID, cal, ev, result)
			if perr != nil {
				cp.ErrorsCount++
				s.recordItemError(ctx, syncID, ev.ID, perr)
				continue
			}
			cp.MessagesProcessed++
			if added {
				cp.MessagesAdded++
			}
			if updated {
				cp.MessagesUpdated++
			}
		}

		if page.NextSyncToken != "" {
			finalToken = page.NextSyncToken
		}
		pageToken = page.NextPageToken
		cp.PageToken = pageToken
		if err := s.store.UpdateSyncCheckpointContext(context.WithoutCancel(ctx), syncID, &cp); err != nil {
			return fail(fmt.Errorf("checkpoint: %w", err))
		}
		if pageToken == "" {
			break
		}
	}

	// If any event failed to persist, do NOT advance the cursor. The Calendar
	// syncToken only re-delivers CHANGED events, so silently swallowing a failure
	// would drop that event from the archive forever. Leaving the cursor
	// unadvanced (and failing the run) means the next incremental sync re-delivers
	// the same delta and retries the failed events, while the events that did
	// persist re-upsert idempotently — mirroring the full-sync path's
	// fail-and-resume rather than skip. A genuinely poison event then surfaces as
	// a repeated, visible per-item error instead of silent data loss.
	if cp.ErrorsCount > 0 {
		return fail(fmt.Errorf("%d calendar event(s) failed to persist; sync token not advanced so they retry on the next sync", cp.ErrorsCount))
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
	s.logger.Info("calendar incremental sync complete",
		"calendar", cal.ID, "events_processed", cp.MessagesProcessed,
		"events_added", cp.MessagesAdded, "events_updated_or_cancelled", cp.MessagesUpdated,
		"errors", cp.ErrorsCount)
	return nil
}

func (s *Syncer) recordItemError(ctx context.Context, syncID int64, eventID string, err error) {
	_ = s.store.RecordSyncRunItemContext(context.WithoutCancel(ctx), store.SyncRunItem{
		SyncRunID:       syncID,
		SourceMessageID: eventID,
		Phase:           "ingest",
		Status:          store.SyncRunItemStatusError,
		ErrorKind:       "calendar_ingest_error",
		ErrorMessage:    err.Error(),
	})
}

// parseSourceConfig decodes a source's sync_config JSON into sourceConfig.
func parseSourceConfig(cfg sql.NullString) sourceConfig {
	var c sourceConfig
	if cfg.Valid && cfg.String != "" {
		_ = json.Unmarshal([]byte(cfg.String), &c)
	}
	return c
}
