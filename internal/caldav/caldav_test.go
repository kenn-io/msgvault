package caldav

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/carddav"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

const (
	review = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\nBEGIN:VEVENT\r\nUID:review@example.org\r\n" +
		"DTSTAMP:20261201T000000Z\r\nDTSTART:20270106T150000Z\r\nDTEND:20270106T160000Z\r\nSUMMARY:%s\r\n" +
		"ORGANIZER;CN=Me:mailto:me@example.com\r\nATTENDEE;CN=Pat;PARTSTAT=ACCEPTED:mailto:pat@example.com\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"
	// A weekly series with one moved occurrence, in one resource as CalDAV
	// stores them.
	standup = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\n" +
		"BEGIN:VEVENT\r\nUID:standup@example.org\r\nDTSTAMP:20261201T000000Z\r\nDTSTART;TZID=America/New_York:20270105T090000\r\n" +
		"DTEND;TZID=America/New_York:20270105T093000\r\nRRULE:FREQ=WEEKLY;COUNT=4\r\nSUMMARY:Standup\r\nEND:VEVENT\r\n" +
		"BEGIN:VEVENT\r\nUID:standup@example.org\r\nDTSTAMP:20261201T000000Z\r\nRECURRENCE-ID;TZID=America/New_York:20270119T090000\r\n" +
		"DTSTART;TZID=America/New_York:20270119T110000\r\nDTEND;TZID=America/New_York:20270119T113000\r\nSUMMARY:Standup (moved)\r\nEND:VEVENT\r\n" +
		"END:VCALENDAR\r\n"
	task = "BEGIN:VCALENDAR\r\nVERSION:2.0\r\nPRODID:-//Example//EN\r\nBEGIN:VTODO\r\nUID:task@example.org\r\n" +
		"DTSTAMP:20261201T000000Z\r\nSUMMARY:Buy milk\r\nEND:VTODO\r\nEND:VCALENDAR\r\n"
)

// server is a CalDAV server with one calendar, /home/cal/, whose resources
// the test edits between syncs. It records every method it receives.
type server struct {
	mu        sync.Mutex
	resources map[string]string
	methods   map[string]bool
	// gone hides the calendar from discovery, as after its deletion.
	gone bool
	// listing, when set, replaces the calendar's discovery response.
	listing string
	// failRead fails every read of the calendar's events.
	failRead bool
}

func newServer(t *testing.T) (*server, *carddav.Client) {
	t.Helper()
	s := &server{
		resources: map[string]string{"review.ics": fmt.Sprintf(review, "Review"), "standup.ics": standup, "task.ics": task},
		methods:   map[string]bool{},
	}
	httpServer := httptest.NewServer(http.HandlerFunc(s.serve))
	t.Cleanup(httpServer.Close)
	local, err := url.Parse(httpServer.URL)
	require.NoError(t, err)
	// The client dials a documentation address so the SSRF guard sees a
	// public destination; only dialing is redirected to the local server.
	origin, err := url.Parse("http://203.0.113.1/dav")
	require.NoError(t, err)
	client, err := carddav.NewClient(carddav.ClientOptions{
		CredentialOrigin: origin, Username: "me@example.com", Password: "secret", AllowInsecureCredentials: true,
		DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, local.Host)
		},
	})
	require.NoError(t, err)
	return s, client
}

func (s *server) set(name, body string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if body == "" {
		delete(s.resources, name)
		return
	}
	s.resources[name] = body
}

func (s *server) serve(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.methods[r.Method] = true
	body, _ := io.ReadAll(r.Body)
	write := func(responses string) {
		w.WriteHeader(http.StatusMultiStatus)
		_, _ = io.WriteString(w, testutil.DAVMultiStatus(responses, "urn:ietf:params:xml:ns:caldav"))
	}
	switch {
	case r.Method == "PROPFIND" && r.URL.Path == "/dav":
		write(testutil.DAVPropResponse("/dav", `<D:current-user-principal><D:href>/principal/</D:href></D:current-user-principal>`))
	case r.Method == "PROPFIND" && r.URL.Path == "/principal/":
		write(testutil.DAVPropResponse("/principal/", `<C:calendar-home-set><D:href>/home/</D:href></C:calendar-home-set>`))
	case r.Method == "PROPFIND" && r.URL.Path == "/home/":
		calendar := testutil.DAVPropResponse("/home/cal/", `<D:displayname>Work</D:displayname><D:resourcetype><D:collection/><C:calendar/></D:resourcetype>`+
			`<C:supported-calendar-component-set><C:comp name="VEVENT"/><C:comp name="VTODO"/></C:supported-calendar-component-set>`+
			`<D:supported-report-set><D:supported-report><D:report><C:calendar-multiget/></D:report></D:supported-report></D:supported-report-set>`)
		if s.gone {
			calendar = ""
		}
		if s.listing != "" {
			calendar = s.listing
		}
		write(testutil.DAVPropResponse("/home/", `<D:resourcetype><D:collection/></D:resourcetype>`) + calendar +
			testutil.DAVPropResponse("/home/tasks/", `<D:displayname>Tasks</D:displayname><D:resourcetype><D:collection/><C:calendar/></D:resourcetype>`+
				`<C:supported-calendar-component-set><C:comp name="VTODO"/></C:supported-calendar-component-set>`))
	case r.Method == "PROPFIND" && r.URL.Path == "/home/cal/":
		var responses strings.Builder
		responses.WriteString(testutil.DAVPropResponse("/home/cal/", `<D:resourcetype><D:collection/><C:calendar/></D:resourcetype>`))
		for _, name := range slices.Sorted(maps.Keys(s.resources)) {
			responses.WriteString(testutil.DAVPropResponse("/home/cal/"+name, `<D:getetag>"`+etag(s.resources[name])+`"</D:getetag><D:resourcetype/>`))
		}
		write(responses.String())
	case s.failRead && r.Method == "REPORT":
		w.WriteHeader(http.StatusInternalServerError)
	case r.Method == "REPORT" && r.URL.Path == "/home/cal/" && strings.Contains(string(body), "calendar-multiget"):
		var responses strings.Builder
		for name, raw := range s.resources {
			if strings.Contains(string(body), "/home/cal/"+name) {
				responses.WriteString(testutil.DAVPropResponse("/home/cal/"+name, `<D:getetag>"`+etag(raw)+`"</D:getetag><C:calendar-data><![CDATA[`+raw+`]]></C:calendar-data>`))
			}
		}
		write(responses.String())
	default:
		w.WriteHeader(http.StatusMethodNotAllowed)
	}
}

func etag(raw string) string {
	return fmt.Sprintf("%x-%d", len(raw), strings.Count(raw, "\n"))
}

type fixture struct {
	t       *testing.T
	st      *store.Store
	server  *server
	client  *carddav.Client
	account Account
}

func newFixture(t *testing.T) *fixture {
	t.Helper()
	srv, client := newServer(t)
	return &fixture{t: t, st: testutil.NewTestStore(t), server: srv, client: client,
		account: Account{Name: "work", URL: "http://203.0.113.1/dav", Username: "me@example.com"}}
}

func (f *fixture) sync() *Summary {
	f.t.Helper()
	sum, err := Sync(f.t.Context(), f.st, f.client, f.account, slog.New(slog.DiscardHandler))
	require.NoError(f.t, err)
	require.NoError(f.t, sum.Err())
	return sum
}

// occurrences lists January 2027 occurrences as the calendar reader returns them.
func (f *fixture) occurrences() []string {
	f.t.Helper()
	page, err := f.st.ListCalendarOccurrencesContext(f.t.Context(),
		time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2027, 2, 1, 0, 0, 0, 0, time.UTC))
	require.NoError(f.t, err)
	require.Empty(f.t, page.Unexpandable)
	var out []string
	for _, o := range page.Occurrences {
		line := o.Start.UTC().Format("01-02 15:04") + " " + o.Subject
		if o.DeletedFromSource {
			line += " (deleted)"
		}
		out = append(out, line)
	}
	return out
}

func TestSyncArchivesEventsReadOnly(t *testing.T) {
	assertions, requirements := assert.New(t), require.New(t)
	f := newFixture(t)

	sum := f.sync()
	assertions.Equal(1, sum.Calendars, "a calendar without events is not selected")
	assertions.Equal(3, sum.Events)
	assertions.Equal(3, sum.Changed)
	assertions.Equal(0, sum.Skipped, "a task is not an event and not an error")
	assertions.Equal([]string{
		"01-05 14:00 Standup",
		"01-06 15:00 Review",
		"01-12 14:00 Standup",
		"01-19 16:00 Standup (moved)",
		"01-26 14:00 Standup",
	}, f.occurrences())

	sources, err := f.st.ListSourcesContext(t.Context(), SourceType)
	requirements.NoError(err)
	requirements.Len(sources, 1)
	assertions.Equal("work/http://203.0.113.1:80/home/cal/", sources[0].Identifier)
	assertions.Equal("work / Work", sources[0].DisplayName.String)
	native, err := f.st.CountNativeMessagesForSource(sources[0].ID)
	requirements.NoError(err)
	assertions.Equal(int64(3), native, "CalDAV events are the calendar's own records, not email invites")
	run, err := f.st.GetLastSuccessfulSync(sources[0].ID)
	requirements.NoError(err)
	requirements.NotNil(run)
	assertions.Equal(int64(3), run.MessagesAdded)

	again := f.sync()
	assertions.Equal(0, again.Changed, "an unchanged calendar stores nothing")
	assertions.Equal([]string{"PROPFIND", "REPORT"}, slices.Sorted(maps.Keys(f.server.methods)), "sync never writes to the server")
}

func TestSyncAppliesServerEditsWithoutANewRevision(t *testing.T) {
	assertions := assert.New(t)
	f := newFixture(t)
	f.sync()

	// The edit keeps SEQUENCE and DTSTAMP, as some clients do; the server's
	// copy is still the current one.
	f.server.set("review.ics", fmt.Sprintf(review, "Design review"))
	sum := f.sync()
	assertions.Equal(1, sum.Changed)
	assertions.Contains(f.occurrences(), "01-06 15:00 Design review")
}

func TestSyncMarksDeletedEventsAndRestoresReturnedOnes(t *testing.T) {
	assertions := assert.New(t)
	f := newFixture(t)
	f.sync()

	f.server.set("review.ics", "")
	sum := f.sync()
	assertions.Equal(int64(1), sum.Removed)
	assertions.Contains(f.occurrences(), "01-06 15:00 Review (deleted)")

	f.server.set("review.ics", fmt.Sprintf(review, "Review"))
	f.sync()
	assertions.Contains(f.occurrences(), "01-06 15:00 Review")
}

func TestSyncKeepsEventsWhileAResourceIsUnreadable(t *testing.T) {
	assertions := assert.New(t)
	f := newFixture(t)
	f.sync()

	f.server.set("review.ics", "")
	f.server.set("broken.ics", "BEGIN:VCALENDAR\r\nBEGIN:VEVENT\r\nDTSTART:20270107T100000Z\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n")
	sum := f.sync()
	assertions.Equal(1, sum.Skipped)
	assertions.Equal(int64(0), sum.Removed, "an unreadable resource may hold a missing event")
	assertions.Contains(f.occurrences(), "01-06 15:00 Review")
}

func TestSyncMarksEventsOfADeletedCalendar(t *testing.T) {
	f := newFixture(t)
	f.sync()

	f.server.mu.Lock()
	f.server.gone = true
	f.server.mu.Unlock()
	f.sync()
	assert.Contains(t, f.occurrences(), "01-06 15:00 Review (deleted)")
}

func TestSyncRejectsAConfiguredCalendarThatIsNotDiscovered(t *testing.T) {
	assertions := assert.New(t)
	f := newFixture(t)
	f.sync()

	f.account.Calendars = []string{"http://203.0.113.1/home/other/"}
	_, err := Sync(t.Context(), f.st, f.client, f.account, slog.New(slog.DiscardHandler))
	require.ErrorContains(t, err, "was not discovered")
	assertions.Contains(f.occurrences(), "01-06 15:00 Review", "a failed selection deletes nothing")
}

func TestRegisterListsSelectedCalendarsWithoutReadingEvents(t *testing.T) {
	assertions, requirements := assert.New(t), require.New(t)
	f := newFixture(t)
	f.account.Calendars = []string{"http://203.0.113.1/home/cal"}

	calendars, err := Register(t.Context(), f.st, f.client, f.account)
	requirements.NoError(err)
	requirements.Len(calendars, 1)
	assertions.Equal("Work", calendars[0].Name)
	assertions.Empty(f.occurrences())
	assertions.False(f.server.methods["REPORT"], "registration reads no events")
}

func (f *fixture) edit(change func(*server)) {
	f.server.mu.Lock()
	defer f.server.mu.Unlock()
	change(f.server)
}

// movedEditDeleted reports whether the archived move of the standup is marked
// deleted.
func (f *fixture) movedEditDeleted() bool {
	f.t.Helper()
	var deleted bool
	require.NoError(f.t, f.st.DB().QueryRowContext(f.t.Context(), f.st.Rebind(`SELECT deleted_from_source_at IS NOT NULL FROM messages WHERE subject = ?`), "Standup (moved)").Scan(&deleted))
	return deleted
}

// standupMaster is the standup series without its moved occurrence.
func standupMaster(extra string) string {
	master, _, _ := strings.Cut(standup, "END:VEVENT\r\n")
	return master + extra + "END:VEVENT\r\nEND:VCALENDAR\r\n"
}

func TestSyncRetiresTruncatedSeriesAndHidesOldEditAfterUpgrade(t *testing.T) {
	f := newFixture(t)
	f.server.set("standup.ics", strings.ReplaceAll(standup, "standup@example.org", "standup@example.org,1"))
	f.sync()

	// Older versions kept the full raw events but keyed both by the UID before the comma.
	old, err := store.PrepareCalendarResource([]byte(standup), f.account.TimeZone)
	require.NoError(t, err)
	require.Len(t, old, 2)
	for _, event := range old {
		subject := "Standup"
		if event.EditedSeries() != "" {
			subject = "Standup (moved)"
		}
		_, err := f.st.DB().ExecContext(t.Context(), f.st.Rebind(`UPDATE messages SET source_message_id = ? WHERE subject = ?`), event.EventID(), subject)
		require.NoError(t, err)
	}

	assert.Equal(t, int64(1), f.sync().Removed)
	assert.Contains(t, f.occurrences(), "01-19 16:00 Standup (moved)")
}

func TestSyncUndoesFloatingMoveAfterTimeZoneChange(t *testing.T) {
	f := newFixture(t)
	f.account.TimeZone = "America/New_York"
	f.server.set("standup.ics", strings.ReplaceAll(standup, ";TZID=America/New_York", ""))
	f.sync()

	f.account.TimeZone = "America/Chicago"
	f.server.set("standup.ics", strings.ReplaceAll(standupMaster(""), ";TZID=America/New_York", ""))
	assert.Zero(t, f.sync().Removed)
	assert.False(t, f.movedEditDeleted())
}

func TestSyncRestoresAnOccurrenceWhoseMoveWasUndone(t *testing.T) {
	assertions := assert.New(t)
	f := newFixture(t)
	f.sync()

	f.server.set("standup.ics", standupMaster(""))
	for range 2 {
		f.sync()
		assertions.Contains(f.occurrences(), "01-19 14:00 Standup")
		assertions.NotContains(f.occurrences(), "01-19 16:00 Standup (moved)")
		assertions.NotContains(f.occurrences(), "01-19 16:00 Standup (moved) (deleted)")
	}
	assertions.False(f.movedEditDeleted(), "an undone edit stays archived, not deleted")

	// Moving the occurrence again brings back the same edit unchanged.
	f.server.set("standup.ics", standup)
	f.sync()
	assertions.Contains(f.occurrences(), "01-19 16:00 Standup (moved)")
	assertions.NotContains(f.occurrences(), "01-19 14:00 Standup")
}

func TestSyncMarksTheEditOfACancelledOccurrenceDeleted(t *testing.T) {
	assertions := assert.New(t)
	f := newFixture(t)
	f.sync()

	f.server.set("standup.ics", standupMaster("EXDATE;TZID=America/New_York:20270119T090000\r\n"))
	f.sync()
	assertions.True(f.movedEditDeleted(), "a cancelled occurrence's edit is deleted, not undone")
	assertions.NotContains(f.occurrences(), "01-19 14:00 Standup")
}

func TestSyncMarksTheEditsOfADeletedSeriesDeleted(t *testing.T) {
	assertions := assert.New(t)
	f := newFixture(t)
	f.sync()

	f.server.set("standup.ics", "")
	f.sync()
	assertions.True(f.movedEditDeleted())
	assertions.NotContains(f.occurrences(), "01-26 14:00 Standup", "a deleted series generates nothing")
}

func TestSyncKeepsEventsWhenDiscoveryCannotReadACalendar(t *testing.T) {
	for name, listing := range map[string]string{
		"failed response": `<D:response><D:href>/home/cal/</D:href><D:status>HTTP/1.1 500 Internal Server Error</D:status></D:response>`,
		"failed property": `<D:response><D:href>/home/cal/</D:href><D:propstat><D:prop><D:displayname>Work</D:displayname></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat>` +
			`<D:propstat><D:prop><D:resourcetype/></D:prop><D:status>HTTP/1.1 503 Service Unavailable</D:status></D:propstat></D:response>`,
		"missing type": testutil.DAVPropResponse("/home/cal/", `<D:displayname>Work</D:displayname>`),
	} {
		t.Run(name, func(t *testing.T) {
			f := newFixture(t)
			f.sync()

			f.edit(func(s *server) { s.listing = listing })
			_, err := Sync(t.Context(), f.st, f.client, f.account, slog.New(slog.DiscardHandler))
			require.Error(t, err)
			assert.Contains(t, f.occurrences(), "01-06 15:00 Review", "an incomplete discovery deletes nothing")
		})
	}
}

func TestSyncAttributesEventsToAnEmailUsername(t *testing.T) {
	for username, want := range map[string]string{"me@example.com": "me@example.com", "me": ""} {
		t.Run(username, func(t *testing.T) {
			f := newFixture(t)
			f.account.Username = username
			f.sync()
			var address string
			require.NoError(t, f.st.DB().QueryRowContext(t.Context(), f.st.Rebind(`SELECT COALESCE(account_address, '') FROM messages WHERE subject = ?`), "Review").Scan(&address))
			assert.Equal(t, want, address)
		})
	}
}

func TestSyncRestoresAnOccurrenceWhoseCancellationWasUndone(t *testing.T) {
	assertions := assert.New(t)
	f := newFixture(t)
	f.sync()

	f.server.set("standup.ics", standupMaster("EXDATE;TZID=America/New_York:20270119T090000\r\n"))
	f.sync()
	assertions.True(f.movedEditDeleted())

	// The occurrence comes back at its usual time, without the earlier move.
	f.server.set("standup.ics", standupMaster(""))
	f.sync()
	assertions.Contains(f.occurrences(), "01-19 14:00 Standup")
	assertions.NotContains(f.occurrences(), "01-19 16:00 Standup (moved) (deleted)")
	assertions.False(f.movedEditDeleted(), "the edit is undone, not deleted")
}

func TestSyncReportsAFailedCalendarSeparately(t *testing.T) {
	assertions := assert.New(t)
	f := newFixture(t)
	f.sync()

	f.edit(func(s *server) { s.failRead = true })
	sum, err := Sync(t.Context(), f.st, f.client, f.account, slog.New(slog.DiscardHandler))
	require.NoError(t, err, "the account itself synced")
	assertions.Equal([]string{"work/http://203.0.113.1:80/home/cal/"}, slices.Collect(maps.Keys(sum.Failed)))
	require.ErrorContains(t, sum.Err(), "read calendar")
	assertions.Contains(f.occurrences(), "01-06 15:00 Review", "a failed read deletes nothing")
}
