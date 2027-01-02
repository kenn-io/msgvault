package calsync

import (
	"encoding/json/v2"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/gcal"
	"go.kenn.io/msgvault/internal/store"
)

// removedCalendarFixture syncs two calendars, then makes "team" answer 404. The
// calendar list still has it, so each test decides whether it is really gone.
func removedCalendarFixture(t *testing.T) (*gcal.MockAPI, *Syncer, *store.Store, *store.Source) {
	t.Helper()
	m := gcal.NewMockAPI()
	m.Calendars = []gcal.Calendar{{ID: "team", AccessRole: "owner"}, {ID: "primary", AccessRole: "owner"}}
	m.FullEvents["team"] = [][]gcal.Event{{timedEvent("t1", "Planning")}}
	m.FullSyncToken["team"] = "TEAM1"
	m.FullEvents["primary"] = [][]gcal.Event{{timedEvent("e1", "Lunch")}}
	m.FullSyncToken["primary"] = "P1"
	m.IncNextToken["P1"] = "P2"
	m.IncNextToken["P2"] = "P3"

	s, st := newSyncer(t, m, Options{})
	_, err := s.Full(t.Context())
	require.NoError(t, err)
	src, err := st.GetSourceByIdentifier(t.Context(), testAccount+"/team")
	require.NoError(t, err)
	m.MissingCalendars["team"] = true
	return m, s, st, src
}

func TestIncremental_RemovedCalendarIsRetiredOnce(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*testing.T, *gcal.MockAPI, *store.Store, *store.Source)
	}{
		{"stored token", func(*testing.T, *gcal.MockAPI, *store.Store, *store.Source) {}},
		{"expired token", func(_ *testing.T, m *gcal.MockAPI, _ *store.Store, _ *store.Source) {
			m.GoneTokens["TEAM1"] = true
		}},
		{"no token", func(t *testing.T, _ *gcal.MockAPI, st *store.Store, src *store.Source) {
			t.Helper()
			require.NoError(t, st.UpdateSourceSyncCursor(src.ID, ""))
		}},
		{"listed as deleted", func(_ *testing.T, m *gcal.MockAPI, _ *store.Store, _ *store.Source) {
			m.Calendars = append(m.Calendars, gcal.Calendar{ID: "team", AccessRole: "owner", Deleted: true})
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			m, s, st, src := removedCalendarFixture(t)
			m.Calendars = m.Calendars[1:]
			tc.setup(t, m, st, src)

			res, err := s.Incremental(t.Context())
			require.NoError(err)
			assert.Equal(1, res.CalendarsSynced)
			assert.Equal(1, res.CalendarsRemoved)

			gone, ok := getMsg(t, st, src.ID, "t1")
			require.True(ok, "the event stays in the archive")
			assert.True(gone.deletedFromSource.Valid, "the event is marked deleted")
			primary := primarySource(t, st)
			assert.Equal("P2", primary.SyncCursor.String, "the other calendar still syncs")
			kept, ok := getMsg(t, st, primary.ID, "e1")
			require.True(ok)
			assert.False(kept.deletedFromSource.Valid)

			events, lists := m.ListEventsCalls(), m.ListCalendarsCalls()
			res, err = s.Incremental(t.Context())
			require.NoError(err)
			assert.Zero(res.CalendarsRemoved)
			assert.Equal(events+1, m.ListEventsCalls(), "only the primary calendar is read")
			assert.Equal(lists, m.ListCalendarsCalls())
		})
	}
}

func TestIncremental_NotFoundWithoutProofOfRemovalStaysAnError(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(*gcal.MockAPI)
	}{
		{"calendar still listed", func(*gcal.MockAPI) {}},
		{"calendar list fails", func(m *gcal.MockAPI) {
			m.Calendars = m.Calendars[1:]
			m.ListCalendarsErr = errors.New("backend error")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			m, s, st, src := removedCalendarFixture(t)
			tc.setup(m)

			res, err := s.Incremental(t.Context())
			var notFound *gcal.NotFoundError
			require.ErrorAs(err, &notFound)
			assert.Zero(res.CalendarsRemoved)
			assert.Equal(1, res.CalendarsSynced)

			row, ok := getMsg(t, st, src.ID, "t1")
			require.True(ok)
			assert.False(row.deletedFromSource.Valid)
			after, err := st.GetSourceByIdentifier(t.Context(), testAccount+"/team")
			require.NoError(err)
			assert.Equal("TEAM1", after.SyncCursor.String)
		})
	}
}

func TestRemovedCalendarThatComesBackSyncsAgain(t *testing.T) {
	for _, tc := range []struct {
		name   string
		resume func(*testing.T, *Syncer) error
	}{
		{"full sync", func(t *testing.T, s *Syncer) error {
			t.Helper()
			_, err := s.Full(t.Context())
			return err
		}},
		{"registered again", func(t *testing.T, s *Syncer) error {
			t.Helper()
			if _, err := s.RegisterCalendars(t.Context()); err != nil {
				return err
			}
			_, err := s.Incremental(t.Context())
			return err
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			m, s, st, src := removedCalendarFixture(t)
			listed := m.Calendars
			m.Calendars = listed[1:]
			_, err := s.Incremental(t.Context())
			require.NoError(err)

			m.Calendars = listed
			delete(m.MissingCalendars, "team")
			m.FullSyncToken["team"] = "TEAM2"
			require.NoError(tc.resume(t, s))

			row, ok := getMsg(t, st, src.ID, "t1")
			require.True(ok)
			assert.False(row.deletedFromSource.Valid, "a returned event is current again")
			after, err := st.GetSourceByIdentifier(t.Context(), testAccount+"/team")
			require.NoError(err)
			assert.Equal("TEAM2", after.SyncCursor.String)
			assert.False(parseSourceConfig(after.SyncConfig).Removed)
		})
	}
}

func TestPersistEvent_RestoresEventOfReturnedCalendar(t *testing.T) {
	for _, tc := range []struct{ name, status string }{
		{"updated", gcal.StatusConfirmed},
		{"cancelled", gcal.StatusCancelled},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			m, s, st, src := removedCalendarFixture(t)
			team := m.Calendars[0]
			m.Calendars = m.Calendars[1:]
			_, err := s.Incremental(t.Context())
			require.NoError(err)

			ev := timedEvent("t1", "Planning")
			ev.Status = tc.status
			_, err = s.PersistEvent(t.Context(), team, ev)
			require.NoError(err)

			row, ok := getMsg(t, st, src.ID, "t1")
			require.True(ok)
			assert.False(row.deletedFromSource.Valid, "a live write makes the event current")
			var meta eventMetadata
			require.NoError(json.Unmarshal([]byte(row.metadata.String), &meta))
			assert.Equal(tc.status, meta.Status)
			after, err := st.GetSourceByIdentifier(t.Context(), testAccount+"/team")
			require.NoError(err)
			assert.Empty(after.SyncCursor.String, "the next run still does a full sync")
		})
	}
}
