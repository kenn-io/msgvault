// Package caldav archives CalDAV calendars without writing to the server.
// Each calendar is one source. Its events are stored as iCalendar through the
// same path as ICS imports, so readers list and expand them like any other
// calendar event.
package caldav

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/calevent"
	"go.kenn.io/msgvault/internal/carddav"
	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/syncerr"
)

// SourceType is the sources.source_type value for a CalDAV calendar.
const SourceType = "caldav"

// rawFormat is the raw format of archived iCalendar events.
const rawFormat = "ics"

// Account is one configured CalDAV account.
type Account struct {
	// Name is the stable label of the [[caldav]] entry. It prefixes the
	// identifier of every calendar source, so it also names the scheduler job.
	Name     string
	URL      string
	Username string
	// TimeZone reads floating times; empty uses X-WR-TIMEZONE, then UTC.
	TimeZone string
	// Calendars limits the account to these collection URLs.
	Calendars []string
}

// Calendar is one selected calendar and its archive source.
type Calendar struct {
	Name   string
	URL    string
	Source *store.Source
}

// Summary reports what one sync did.
type Summary struct {
	Calendars int
	// Events counts the events the server holds; Changed the ones archived
	// or replaced by this run.
	Events, Changed int
	// Skipped counts resources that could not be read as iCalendar. While
	// any remain, events missing from the server are not marked deleted.
	Skipped  int
	Removed  int64
	Duration time.Duration
	// Failed holds the calendars that failed, by source identifier. The
	// other calendars synced.
	Failed map[string]error
}

// Err joins the calendar failures in identifier order.
func (s *Summary) Err() error {
	if s == nil {
		return nil
	}
	var errs []error
	for _, id := range slices.Sorted(maps.Keys(s.Failed)) {
		errs = append(errs, s.Failed[id])
	}
	return errors.Join(errs...)
}

// Sources returns the archive sources of an account's calendars, leaving out
// those merged into another source.
func Sources(ctx context.Context, st *store.Store, account string) ([]*store.Source, error) {
	known, err := st.ListSourcesContext(ctx, SourceType)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(known, func(src *store.Source) bool {
		return !strings.HasPrefix(src.Identifier, account+"/") || src.MergedIntoSourceID != 0
	}), nil
}

type sourceConfig struct {
	AccountEmail    string `json:"account_email,omitempty"`
	CalendarID      string `json:"calendar_id"`
	CalendarSummary string `json:"calendar_summary,omitempty"`
	TimeZone        string `json:"time_zone,omitempty"`
	// Primary attributes the calendar's events to AccountEmail.
	Primary bool `json:"primary,omitzero"`
}

// A calendar's source identifier is "<account name>/<collection URL>", so the
// account name before the first slash also names its scheduler job.
func sourceIdentifier(account string, collection *url.URL) string {
	return account + "/" + carddav.CollectionURLIdentity(collection)
}

// Register discovers the account's calendars and creates or refreshes one
// source per selected calendar. A calendar whose source was removed from the
// archive stays out.
func Register(ctx context.Context, st *store.Store, client *carddav.Client, account Account) ([]Calendar, error) {
	selected, err := discover(ctx, client, account)
	if err != nil {
		return nil, err
	}
	calendars := make([]Calendar, 0, len(selected))
	for _, cal := range selected {
		src, err := register(ctx, st, account, cal)
		if errors.Is(err, store.ErrSourceRetired) {
			continue
		}
		if err != nil {
			return nil, err
		}
		calendars = append(calendars, Calendar{Name: cal.DisplayName, URL: cal.URL.String(), Source: src})
	}
	return calendars, nil
}

// discover returns the calendars the account selects, in discovery order.
func discover(ctx context.Context, client *carddav.Client, account Account) ([]carddav.DiscoveredBook, error) {
	found, err := carddav.DiscoverCalendars(ctx, client, account.URL)
	if err != nil {
		return nil, fmt.Errorf("discover calendars: %w", err)
	}
	if len(account.Calendars) == 0 {
		return found, nil
	}
	var selected []carddav.DiscoveredBook
	for _, raw := range account.Calendars {
		want, err := url.Parse(raw)
		if err != nil {
			return nil, fmt.Errorf("parse configured calendar URL: %w", err)
		}
		i := slices.IndexFunc(found, func(cal carddav.DiscoveredBook) bool {
			return carddav.SameCollectionURL(want, cal.URL) ||
				cal.DiscoveryAliasURL != nil && carddav.SameCollectionURL(want, cal.DiscoveryAliasURL)
		})
		if i < 0 {
			return nil, fmt.Errorf("configured calendar %s was not discovered", raw)
		}
		selected = append(selected, found[i])
	}
	return selected, nil
}

func register(ctx context.Context, st *store.Store, account Account, cal carddav.DiscoveredBook) (*store.Source, error) {
	src, err := st.GetOrCreateSourceContext(ctx, SourceType, sourceIdentifier(account.Name, cal.URL))
	if err != nil {
		return nil, err
	}
	email := accountEmail(account.Username)
	// Confirm the identity before the config names it, so attribution sees a
	// confirmed address when the config change re-derives the events.
	if email != "" {
		if err := st.AddAccountIdentityContext(ctx, src.ID, email, "account-email"); err != nil {
			return nil, fmt.Errorf("confirm calendar account identity: %w", err)
		}
	}
	// Every calendar the account signs in to belongs to it, as an owned
	// Google or Microsoft calendar does; a user name that is not an email
	// address leaves the events unattributed.
	cfg, err := json.Marshal(sourceConfig{AccountEmail: email, CalendarID: cal.URL.String(), CalendarSummary: cal.DisplayName, TimeZone: account.TimeZone, Primary: email != ""}, json.Deterministic(true))
	if err != nil {
		return nil, err
	}
	if err := st.UpdateSourceSyncConfig(ctx, src.ID, string(cfg)); err != nil {
		return nil, err
	}
	// Name a new source only, so a name set with update-account survives.
	if !src.DisplayName.Valid || src.DisplayName.String == "" {
		if err := st.UpdateSourceDisplayNameContext(ctx, src.ID, account.Name+" / "+cal.DisplayName); err != nil {
			return nil, err
		}
	}
	return src, nil
}

func accountEmail(username string) string {
	email, err := search.ParseAccountAddress(username)
	if err != nil {
		return ""
	}
	return email
}

// Sync archives every selected calendar of the account, registering any that
// discovery finds for the first time. Each run reads every event and stores
// the ones that changed. A calendar that discovery no longer finds was
// deleted; its events stay in the archive, marked deleted.
//
// The error reports a failure of the account as a whole. A calendar that
// fails is reported in Summary.Failed, and the other calendars still sync.
func Sync(ctx context.Context, st *store.Store, client *carddav.Client, account Account, log *slog.Logger) (*Summary, error) {
	start := time.Now()
	selected, err := discover(ctx, client, account)
	if err != nil {
		return nil, err
	}
	sum := &Summary{Failed: map[string]error{}}
	live := map[string]bool{}
	for _, cal := range selected {
		src, err := register(ctx, st, account, cal)
		if errors.Is(err, store.ErrSourceRetired) {
			live[sourceIdentifier(account.Name, cal.URL)] = true
			continue
		}
		if err != nil {
			return sum, err
		}
		live[src.Identifier] = true
		sum.Calendars++
		if err := syncCalendar(ctx, st, client, src, cal, account, log, sum); err != nil {
			sum.Failed[src.Identifier] = fmt.Errorf("calendar %s: %w", cal.DisplayName, err)
			if ctx.Err() != nil {
				return sum, ctx.Err()
			}
		}
	}
	sum.Duration = time.Since(start)
	if len(account.Calendars) == 0 && len(sum.Failed) == 0 {
		return sum, retireMissing(ctx, st, account, live)
	}
	return sum, nil
}

// retireMissing marks the events of calendars the server no longer lists
// deleted. With a configured calendar list, an unlisted calendar was only
// deselected, so it is left alone.
func retireMissing(ctx context.Context, st *store.Store, account Account, live map[string]bool) error {
	known, err := Sources(ctx, st, account.Name)
	if err != nil {
		return err
	}
	for _, src := range known {
		if live[src.Identifier] {
			continue
		}
		if err := retireCalendar(ctx, st, src); err != nil {
			return fmt.Errorf("calendar %s: %w", src.Identifier, err)
		}
	}
	return nil
}

func retireCalendar(ctx context.Context, st *store.Store, src *store.Source) (err error) {
	syncID, err := st.StartSyncContext(ctx, src.ID, "full")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			_ = st.FailSyncContext(context.WithoutCancel(ctx), syncID, err.Error())
		}
	}()
	defer func() { syncerr.Recovered(recover(), &err) }()
	scoped := st.ScopedToSync(src.ID, syncID)
	if _, err := scoped.ReconcileSourceMessageSnapshot(ctx, src.ID, map[string]struct{}{}); err != nil {
		return err
	}
	return scoped.CompleteSyncAndPreserveSourceCursorContext(ctx, syncID, src.ID, "")
}

// resource is the events of one calendar object resource.
type resource struct {
	href   string
	events []store.PreparedICS
}

func syncCalendar(ctx context.Context, st *store.Store, client *carddav.Client, src *store.Source, cal carddav.DiscoveredBook, account Account, log *slog.Logger, sum *Summary) (err error) {
	rederive.Heal(ctx, log, st, src)
	syncID, err := st.StartSyncContext(ctx, src.ID, "full")
	if err != nil {
		return err
	}
	defer func() {
		if err != nil {
			// Record the failure even when the sync was canceled.
			_ = st.FailSyncContext(context.WithoutCancel(ctx), syncID, err.Error())
		}
	}()
	defer func() { syncerr.Recovered(recover(), &err) }()
	scoped := st.ScopedToSync(src.ID, syncID)
	members, err := carddav.ReadCalendar(ctx, client, cal)
	if err != nil {
		return fmt.Errorf("read calendar: %w", err)
	}
	slices.SortFunc(members, func(a, b carddav.Member) int { return strings.Compare(a.Href, b.Href) })
	seen := map[string]struct{}{}
	current := map[string]store.PreparedICS{}
	skipped := 0
	resources := make([]resource, 0, len(members))
	for _, member := range members {
		var prepared []store.PreparedICS
		err := member.Err
		if err == nil {
			prepared, err = store.PrepareCalendarResource(member.Body, account.TimeZone)
		}
		if errors.Is(err, calevent.ErrNoEvent) {
			// Tasks and journal entries are not events.
			continue
		}
		if err != nil {
			skipped++
			log.Warn("skip unreadable calendar resource", "calendar", cal.DisplayName, "href", member.Href, "error", err)
			continue
		}
		r := resource{href: member.Href}
		for _, event := range prepared {
			if _, dup := seen[event.EventID()]; dup {
				// Two resources hold the same event; the first by href wins.
				log.Warn("skip duplicate calendar event", "calendar", cal.DisplayName, "href", member.Href)
				continue
			}
			seen[event.EventID()] = struct{}{}
			current[event.EventID()] = event
			r.events = append(r.events, event)
		}
		resources = append(resources, r)
	}
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	stored, err := scoped.StoredMessagesContext(ctx, src.ID, rawFormat, ids)
	if err != nil {
		return err
	}
	archived, err := scoped.SourceMessageMetadata(ctx, src.ID)
	if err != nil {
		return err
	}
	metadata := func(id string) calevent.ICSMetadata {
		var meta calevent.ICSMetadata
		if record, ok := archived[id]; ok {
			_ = json.Unmarshal([]byte(record.Metadata.String), &meta)
		}
		return meta
	}
	changed, added := 0, 0
	for _, r := range resources {
		// A returning edit that was undone is stored again, even unchanged,
		// so it overrides its occurrence again.
		events := slices.DeleteFunc(slices.Clone(r.events), func(event store.PreparedICS) bool {
			m, ok := stored[event.EventID()]
			meta := metadata(event.EventID())
			return ok && bytes.Equal(m.Raw, event.Raw()) && !meta.Superseded && meta.SeriesID == event.SeriesID()
		})
		if len(events) == 0 {
			continue
		}
		result, err := scoped.PersistICalendarContext(ctx, src.ID, events)
		if err != nil {
			return fmt.Errorf("store %s: %w", r.href, err)
		}
		changed += result.Changed
		for _, event := range events {
			if _, ok := stored[event.EventID()]; !ok {
				added++
			}
		}
	}
	// An event that returns after a deletion is current again.
	for id, m := range stored {
		if m.DeletedFromSourceAt.Valid {
			if err := scoped.ClearMessageDeletedFromSourceContext(ctx, src.ID, id); err != nil {
				return err
			}
		}
	}
	var removed int64
	if skipped == 0 {
		present, err := keepUndoneEdits(ctx, scoped, src.ID, account.TimeZone, archived, seen, current, metadata)
		if err != nil {
			return err
		}
		// The read was complete, so an archived event it did not return was
		// deleted on the server. The archive keeps it, marked deleted.
		if removed, err = scoped.ReconcileSourceMessageSnapshot(ctx, src.ID, present); err != nil {
			return err
		}
	} else {
		log.Warn("calendar has unreadable resources; events missing from the server are not marked deleted", "calendar", cal.DisplayName, "skipped", skipped)
	}
	sum.Events += len(seen)
	sum.Changed += changed
	sum.Skipped += skipped
	sum.Removed += removed
	if err := scoped.UpdateSyncCheckpointContext(ctx, syncID, &store.Checkpoint{MessagesProcessed: int64(len(seen)), MessagesAdded: int64(added), MessagesUpdated: int64(changed - added), ErrorsCount: int64(skipped)}); err != nil {
		return err
	}
	return scoped.CompleteSyncAndPreserveSourceCursorContext(ctx, syncID, src.ID, "")
}

// keepUndoneEdits returns the events a complete read leaves current: those it
// returned, and archived edits of one occurrence whose series it returned and
// still generates that occurrence. Such an edit was undone on the server, not
// deleted, even when an earlier read marked it deleted. It stays archived,
// marked superseded, and overrides nothing. An edit whose occurrence the
// series no longer generates was cancelled, and an edit whose series is gone
// was deleted with it; both are left to be marked deleted.
func keepUndoneEdits(ctx context.Context, st *store.Store, sourceID int64, zone string, archived map[string]store.MessageMetadataRecord, seen map[string]struct{}, current map[string]store.PreparedICS, metadata func(string) calevent.ICSMetadata) (map[string]struct{}, error) {
	present := maps.Clone(seen)
	var missing []string
	for id := range archived {
		if _, ok := seen[id]; !ok {
			missing = append(missing, id)
		}
	}
	stored, err := st.StoredMessagesContext(ctx, sourceID, rawFormat, missing)
	if err != nil {
		return nil, err
	}
	for id, m := range stored {
		if m.Raw == nil {
			continue
		}
		edit, err := store.PrepareCalendarResource(m.Raw, zone)
		if err != nil || len(edit) != 1 {
			continue
		}
		meta := metadata(id)
		seriesID := meta.SeriesID
		if seriesID == "" {
			seriesID = edit[0].EditedSeries()
		}
		series, ok := current[seriesID]
		if !ok || !store.CalendarSeriesGenerates(ctx, series, edit[0]) {
			continue
		}
		if !meta.Superseded {
			if err := st.SupersedeICalendarEditContext(ctx, sourceID, id); err != nil {
				return nil, err
			}
		}
		// An edit deleted with its occurrence, whose occurrence came back
		// without it, was undone too.
		if m.DeletedFromSourceAt.Valid {
			if err := st.ClearMessageDeletedFromSourceContext(ctx, sourceID, id); err != nil {
				return nil, err
			}
		}
		present[id] = struct{}{}
	}
	return present, nil
}
