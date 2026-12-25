// Package relationship manages the contact activity calendar in the People view.
package relationship

import (
	"errors"
	"strconv"
	"time"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/tui/render"
)

var ErrChanged = errors.New("relationship activity changed; retry to reload")

type cacheKey struct {
	canonicalID      int64
	year             int
	timezone         string
	cacheRevision    string
	identityRevision int64
}

type Model struct {
	Calendar         *query.RelationshipCalendarResponse
	calendars        map[cacheKey]*query.RelationshipCalendarResponse
	Year             int
	FirstYear        int
	Generation       uint64
	Loading          bool
	Err              error
	Restarted        bool
	cacheRevision    string
	identityRevision int64
}

func (m *Model) Reset() {
	m.Abandon()
	m.Calendar = nil
	m.Year = 0
	m.FirstYear = 0
	m.Err = nil
	m.Restarted = false
	m.cacheRevision = ""
	m.identityRevision = 0
	if m.calendars == nil {
		m.calendars = make(map[cacheKey]*query.RelationshipCalendarResponse)
	}
}

func (m *Model) Abandon() {
	m.Generation++
	m.Loading = false
}

// Zone returns the daemon timezone and the location used for year bounds.
// Opaque local labels cannot identify a zone in the daemon's analytics engine.
// An omitted timezone uses the daemon's UTC default, including year bounds.
func Zone(location *time.Location, localTimezone string) (string, *time.Location) {
	if location == nil {
		location = time.Local
	}
	name := location.String()
	if name == "Local" {
		name = localTimezone
	}
	if name != "" && name != "Local" {
		if loaded, err := time.LoadLocation(name); err == nil {
			return name, loaded
		}
	}
	return "", time.UTC
}

func (m *Model) InitializeYears(contact *query.PersonSummary, now time.Time, location *time.Location) {
	currentYear := now.In(location).Year()
	firstYear := currentYear
	if contact != nil && !contact.FirstAt.IsZero() {
		firstYear = contact.FirstAt.In(location).Year()
	}
	firstYear = max(1970, min(firstYear, currentYear))
	m.FirstYear = firstYear
	if m.Year < firstYear || m.Year > currentYear {
		m.Year = currentYear
	}
}

func (m *Model) cached(contact *query.PersonSummary, timezone string) *query.RelationshipCalendarResponse {
	if contact == nil || m.cacheRevision == "" {
		return nil
	}
	key := cacheKey{
		canonicalID:      contact.ID,
		year:             m.Year,
		timezone:         timezone,
		cacheRevision:    m.cacheRevision,
		identityRevision: m.identityRevision,
	}
	return m.calendars[key]
}

// Begin reports whether the selected year needs a request to the daemon.
func (m *Model) Begin(contact *query.PersonSummary, now time.Time, timezone string, location *time.Location) bool {
	m.Generation++
	if contact.ActivityCount == 0 {
		m.Calendar = nil
		m.Loading = false
		m.Err = nil
		return false
	}
	m.InitializeYears(contact, now, location)
	if cached := m.cached(contact, timezone); cached != nil {
		m.Calendar = cached
		m.Loading = false
		m.Err = nil
		return false
	}
	m.Calendar = nil
	m.Loading = true
	m.Err = nil
	return true
}

// Apply reports whether the shell should reload the contact after a revision change.
func (m *Model) Apply(contact *query.PersonSummary, result *query.RelationshipCalendarResponse, timezone string) bool {
	revisionChanged := (contact.CacheRevision != "" && result.CacheRevision != contact.CacheRevision) ||
		(m.cacheRevision != "" &&
			(result.CacheRevision != m.cacheRevision ||
				result.IdentityRevision != m.identityRevision))
	if revisionChanged {
		m.Calendar = nil
		clear(m.calendars)
		m.cacheRevision = ""
		m.identityRevision = 0
		if !m.Restarted {
			m.Restarted = true
			return true
		}
		m.Err = ErrChanged
		return false
	}

	response := *result
	response.Days = append([]query.RelationshipCalendarDay(nil), result.Days...)
	m.cacheRevision = response.CacheRevision
	m.identityRevision = response.IdentityRevision
	key := cacheKey{
		canonicalID:      response.CanonicalID,
		year:             response.Year,
		timezone:         timezone,
		cacheRevision:    response.CacheRevision,
		identityRevision: response.IdentityRevision,
	}
	if m.calendars == nil {
		m.calendars = make(map[cacheKey]*query.RelationshipCalendarResponse)
	}
	m.calendars[key] = &response
	m.Calendar = &response
	m.Err = nil
	m.Restarted = false
	return false
}

func (m *Model) Step(delta int, contact *query.PersonSummary, now time.Time, location *time.Location) bool {
	m.InitializeYears(contact, now, location)
	currentYear := now.In(location).Year()
	nextYear := m.Year + delta
	if nextYear < m.FirstYear || nextYear > currentYear {
		return false
	}
	m.Year = nextYear
	m.Loading = false
	m.Err = nil
	m.Restarted = false
	return true
}

func (m *Model) Lines(
	contact *query.PersonSummary, width int, styles render.Styles, spinner string, reloadHint func(string) string,
) []string {
	heading := alignedLine("● Relationship", strconv.Itoa(m.Year), max(width, 1))
	switch {
	case contact != nil && contact.ActivityCount == 0:
		return []string{"", "No sent or received messages with this contact yet."}
	case m.Loading && m.Calendar == nil:
		return []string{"", heading, spinner + " Loading relationship activity..."}
	case m.Err != nil:
		return []string{"", heading, m.Err.Error() + reloadHint(" [r retry]")}
	case m.Calendar == nil:
		return []string{"", heading, "Relationship activity has not loaded." + reloadHint(" Press r to retry.")}
	default:
		return append([]string{""}, heatmapLines(
			m.Calendar,
			max(width, 1),
			styles,
			render.NoColorRequested(),
		)...)
	}
}
