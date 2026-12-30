package synccmd

import (
	"context"
	"encoding/json/v2"

	"go.kenn.io/msgvault/internal/calsync"
	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/store"
)

// GoogleCalendars syncs the calendars of one Google account.
type GoogleCalendars struct {
	// Registered holds the account's active calendar sources.
	Registered []*store.Source
	Options    calsync.Options
	Full       bool
	// Open resolves the OAuth app into the options and signs in.
	Open func(context.Context, *calsync.Options) (gcal.API, error)
}

// GoogleCalendars runs an incremental sync when every selected calendar is
// registered and no option needs the whole calendar, and a full sync otherwise.
func (e SourceEnv) GoogleCalendars(ctx context.Context, run GoogleCalendars) (calsync.Result, error) {
	account := run.Options.AccountEmail
	client, err := run.Open(ctx, &run.Options)
	if err != nil {
		return calsync.Result{}, e.record(ctx, gcal.SourceType, account, err)
	}
	defer func() { _ = client.Close() }()
	syncer := calsync.New(client, e.Store, run.Options).WithLogger(e.Logger)
	var result calsync.Result
	if run.needsFull() {
		result, err = syncer.Full(ctx)
	} else {
		result, err = syncer.Incremental(ctx)
	}
	return result, e.record(ctx, gcal.SourceType, account, err)
}

// needsFull reports whether the run must list the account's calendars.
func (run GoogleCalendars) needsFull() bool {
	opts := run.Options
	if run.Full || opts.TimeMin != "" || opts.TimeMax != "" || opts.Limit > 0 ||
		opts.AllCalendars || opts.MinAccessRole != "" {
		return true
	}
	registered := RegisteredCalendarIDs(run.Registered)
	if len(registered) == 0 {
		return true
	}
	for _, id := range opts.Calendars {
		if _, ok := registered[id]; !ok {
			return true
		}
	}
	return false
}

// RegisteredCalendarIDs returns the provider calendar IDs of sources.
func RegisteredCalendarIDs(sources []*store.Source) map[string]struct{} {
	ids := make(map[string]struct{}, len(sources))
	for _, src := range sources {
		if src == nil || !src.SyncConfig.Valid || src.SyncConfig.String == "" {
			continue
		}
		var cfg struct {
			CalendarID string `json:"calendar_id"`
		}
		if err := json.Unmarshal([]byte(src.SyncConfig.String), &cfg); err != nil {
			continue
		}
		if cfg.CalendarID != "" {
			ids[cfg.CalendarID] = struct{}{}
		}
	}
	return ids
}
