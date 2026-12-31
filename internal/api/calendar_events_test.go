package api

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/agentgrant"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/calendarwindow"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

type calendarEventsTestStore struct {
	*mockStore

	err   error
	calls int
}

func (s *calendarEventsTestStore) ListCalendarOccurrencesContext(_ context.Context, from, to time.Time) (calendarwindow.CalendarOccurrencePage, error) {
	s.calls++
	return calendarwindow.CalendarOccurrencePage{Occurrences: []calendarwindow.CalendarOccurrence{{MessageID: 42, Subject: "Planning", Start: from, End: to}}, Unexpandable: []calendarwindow.CalendarUnexpandable{}}, s.err
}
func TestCalendarEventsRoute(t *testing.T) {
	backend := &calendarEventsTestStore{mockStore: &mockStore{stats: &StoreStats{}}}
	srv := NewServer(&config.Config{Server: config.ServerConfig{APIKey: "synthetic-owner-key", AgentAccess: true, RemoteClients: []config.RemoteClientConfig{{ClientID: "synthetic-reader", APIKey: "synthetic-reader-key"}}}}, backend, nil, testLogger())
	srv.agentGrants = agentgrant.NewRegistry()
	_, secret, _, err := srv.agentGrants.Issue("calendar", []agentgrant.Permission{agentgrant.PermissionCalendarWrite}, []agentgrant.SourceRef{{ID: 1, Type: "gcal", Identifier: "calendar@example.com"}}, time.Time{})
	require.NoError(t, err)
	path := "/api/v1/calendar/events?from=2027-03-01T00:00:00Z&to=2027-04-01T00:00:00Z"
	for _, tc := range []struct {
		name, path, token string
		err               error
		status            int
		want              string
	}{
		{"owner", path, "", nil, 200, `"message_id":42`},
		{"delegated without calendar.event.read", path, secret, nil, 403, ""},
		{"remote", path, "synthetic-reader-key", nil, 403, ""},
		{"missing", "/api/v1/calendar/events", "", nil, 400, "invalid_argument"},
		{"reversed", strings.Replace(path, "2027-04-01", "2027-02-01", 1), "", nil, 400, "invalid_argument"},
		{"broad", path, "", calendarwindow.ErrQueryTooBroad, 400, "query_too_broad"},
		{"series cap", path, "", fmt.Errorf("%w: more than 2000 recurring series overlap the window; a narrower window will not reduce open-ended series", calendarwindow.ErrQueryTooBroad), 400, "more than 2000 recurring series overlap the window; a narrower window will not reduce open-ended series"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			backend.err = tc.err
			before := backend.calls
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, tc.path, nil)
			if tc.name == "remote" {
				r.Header.Set("X-Api-Key", tc.token)
			} else if tc.token != "" {
				r.Header.Set(apiprotocol.AgentTokenHeader, tc.token)
			} else {
				r.Header.Set("X-Api-Key", "synthetic-owner-key")
			}
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, r)
			require.Equal(t, tc.status, w.Code, w.Body.String())
			if tc.want != "" {
				assert.Contains(t, w.Body.String(), tc.want)
			}
			if tc.status == 401 || tc.status == 403 {
				assert.Equal(t, before, backend.calls)
			}
		})
	}
}

func TestCalendarEventsAgentSourceScopeRealStore(t *testing.T) {
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	allowed, err := st.GetOrCreateSource("gcal", "allowed@example.test")
	requirements.NoError(err)
	other, err := st.GetOrCreateSource("gcal", "other@example.test")
	requirements.NoError(err)
	for _, src := range []*store.Source{allowed, other} {
		seriesTitle := src.Identifier + " series"
		if src.ID == allowed.ID {
			seriesTitle = "482913"
		}
		for _, event := range []struct{ id, subject, body, raw string }{
			{"series", seriesTitle, seriesTitle + "\nWhen: 2027-03-04 17:00 - 18:00\nYour verification code is 482913", fmt.Sprintf(`{"id":"series","summary":%q,"description":"Your verification code is 482913","start":{"dateTime":"2027-03-04T17:00:00Z"},"end":{"dateTime":"2027-03-04T18:00:00Z"},"recurrence":["RRULE:FREQ=DAILY;COUNT=2"]}`, seriesTitle)},
			{"edited", src.Identifier + " edited", src.Identifier + " edited\nWhen: 2027-03-05 17:00 - 18:00", fmt.Sprintf(`{"id":"edited","summary":%q,"recurringEventId":"series","status":"confirmed","originalStartTime":{"dateTime":"2027-03-05T17:00:00Z"},"start":{"dateTime":"2027-03-05T17:00:00Z"},"end":{"dateTime":"2027-03-05T18:00:00Z"}}`, src.Identifier+" edited")},
		} {
			_, err := st.PersistMessage(&store.MessagePersistData{
				Message:      &store.Message{SourceID: src.ID, SourceMessageID: event.id, MessageType: "calendar_event", Subject: sql.NullString{String: event.subject, Valid: true}},
				Conversation: &store.ConversationPersistData{SourceConversationID: event.id, ConversationType: "calendar", Title: event.subject},
				BodyText:     sql.NullString{String: event.body, Valid: true},
				RawMIME:      []byte(event.raw), RawFormat: "gcal_json", Metadata: &sql.NullString{String: `{"calendar_id":"example.test"}`, Valid: true},
			})
			requirements.NoError(err)
		}
	}
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{HomeDir: t.TempDir(), Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}, Store: st, Logger: testLogger()})
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	_, token, _, err := srv.agentGrants.Issue("calendar", []agentgrant.Permission{agentgrant.PermissionCalendarEventRead}, []agentgrant.SourceRef{{ID: allowed.ID, Type: "gcal", Identifier: allowed.Identifier}}, time.Time{})
	requirements.NoError(err)
	_, bothToken, _, err := srv.agentGrants.Issue("both calendars", []agentgrant.Permission{agentgrant.PermissionCalendarEventRead}, []agentgrant.SourceRef{
		{ID: allowed.ID, Type: "gcal", Identifier: allowed.Identifier},
		{ID: other.ID, Type: "gcal", Identifier: other.Identifier},
	}, time.Time{})
	requirements.NoError(err)
	_, err = st.CreateCollectionContext(t.Context(), "selected-calendar", "", []int64{allowed.ID})
	requirements.NoError(err)
	_, err = st.CreateCollectionContext(t.Context(), "mixed-calendars", "", []int64{allowed.ID, other.ID})
	requirements.NoError(err)
	// Bare verification codes identified only in the description are masked while
	// unrelated and edited titles stay visible.
	selected := map[string]int64{"[verification content masked]": allowed.ID, allowed.Identifier + " edited": allowed.ID}
	all := map[string]int64{"[verification content masked]": allowed.ID, allowed.Identifier + " edited": allowed.ID, other.Identifier + " series": other.ID, other.Identifier + " edited": other.ID}
	for _, tc := range []struct {
		name, header, token, query string
		status                     int
		want                       map[string]int64
	}{
		{"agent", apiprotocol.AgentTokenHeader, token, "", http.StatusOK, selected},
		{"both calendars", apiprotocol.AgentTokenHeader, bothToken, "", http.StatusOK, all},
		{"source", apiprotocol.AgentTokenHeader, bothToken, fmt.Sprintf("&source_id=%d", allowed.ID), http.StatusOK, selected},
		{"sources", apiprotocol.AgentTokenHeader, bothToken, fmt.Sprintf("&source_ids=%d", allowed.ID), http.StatusOK, selected},
		{"repeated sources", apiprotocol.AgentTokenHeader, bothToken, fmt.Sprintf("&source_ids=%d&source_ids=%d", allowed.ID, other.ID), http.StatusOK, all},
		{"plural overrides scalar", apiprotocol.AgentTokenHeader, bothToken, fmt.Sprintf("&source_id=%d&source_ids=%d", other.ID, allowed.ID), http.StatusOK, selected},
		{"account", apiprotocol.AgentTokenHeader, bothToken, "&account=" + allowed.Identifier, http.StatusOK, selected},
		{"collection", apiprotocol.AgentTokenHeader, bothToken, "&collection=selected-calendar", http.StatusOK, selected},
		{"ungranted source", apiprotocol.AgentTokenHeader, token, fmt.Sprintf("&source_id=%d", other.ID), http.StatusForbidden, nil},
		{"ungranted account", apiprotocol.AgentTokenHeader, token, "&account=" + other.Identifier, http.StatusForbidden, nil},
		{"mixed collection denied", apiprotocol.AgentTokenHeader, token, "&collection=mixed-calendars", http.StatusForbidden, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/calendar/events?from=2027-03-04T00:00:00Z&to=2027-03-06T00:00:00Z"+tc.query, nil)
			r.Header.Set(tc.header, tc.token)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, r)
			requirements.Equal(tc.status, w.Code, w.Body.String())
			if tc.status != http.StatusOK {
				return
			}
			var page calendarwindow.CalendarOccurrencePage
			requirements.NoError(json.Unmarshal(w.Body.Bytes(), &page))
			requirements.Len(page.Occurrences, len(tc.want))
			got := make(map[string]int64, len(page.Occurrences))
			for _, occurrence := range page.Occurrences {
				got[occurrence.Subject] = occurrence.SourceID
			}
			assert.Equal(t, tc.want, got)
		})
	}
}

func TestCalendarEventsVerificationMasking(t *testing.T) {
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	cal, err := st.GetOrCreateSource("gcal", "cal@example.test")
	requirements.NoError(err)
	for _, event := range []struct{ id, subject, body, raw string }{
		{
			"code-series", "482913", "482913\n<p>Your verification code is <b>482913</b></p>",
			`{"id":"code-series","summary":"482913","description":"<p>Your verification code is <b>482913</b></p>","start":{"dateTime":"2027-03-04T10:00:00Z"},"end":{"dateTime":"2027-03-04T11:00:00Z"},"recurrence":["RRULE:FREQ=DAILY;COUNT=4"],"attendees":[{"email":"guest@example.test","displayName":"482913"},{"email":"alice@example.test","displayName":"Alice"}]}`,
		},
		{
			"sparse-cancel", "", "",
			`{"id":"sparse-cancel","recurringEventId":"code-series","originalStartTime":{"dateTime":"2027-03-05T10:00:00Z"},"status":"cancelled"}`,
		},
		{
			"retained-code-exception", "482913", "",
			`{"id":"retained-code-exception","summary":"482913","recurringEventId":"code-series","status":"confirmed","originalStartTime":{"dateTime":"2027-03-06T10:00:00Z"},"start":{"dateTime":"2027-03-06T11:00:00Z"},"end":{"dateTime":"2027-03-06T12:00:00Z"}}`,
		},
		{
			"edited-ordinary-exception", "Rescheduled sync", "",
			`{"id":"edited-ordinary-exception","summary":"Rescheduled sync","recurringEventId":"code-series","status":"confirmed","originalStartTime":{"dateTime":"2027-03-07T10:00:00Z"},"start":{"dateTime":"2027-03-07T11:00:00Z"},"end":{"dateTime":"2027-03-07T12:00:00Z"}}`,
		},
		{
			"angle-code", "AB1234", "AB1234\nYour verification code is <AB1234>",
			`{"id":"angle-code","summary":"AB1234","description":"Your verification code is <AB1234>","start":{"dateTime":"2027-03-04T12:00:00Z"},"end":{"dateTime":"2027-03-04T13:00:00Z"}}`,
		},
		{
			"zoom-meeting", "Weekly Engineering Sync", "Weekly Engineering Sync\n<p>Join Zoom Meeting<br>Passcode: <b>987654</b></p>",
			`{"id":"zoom-meeting","summary":"Weekly Engineering Sync","description":"<p>Join Zoom Meeting<br>Passcode: <b>987654</b></p>","start":{"dateTime":"2027-03-04T15:00:00Z"},"end":{"dateTime":"2027-03-04T16:00:00Z"},"attendees":[{"email":"bob@example.test","displayName":"Bob"}]}`,
		},
	} {
		_, err := st.PersistMessage(&store.MessagePersistData{
			Message:      &store.Message{SourceID: cal.ID, SourceMessageID: event.id, MessageType: "calendar_event", Subject: sql.NullString{String: event.subject, Valid: event.subject != ""}},
			Conversation: &store.ConversationPersistData{SourceConversationID: event.id, ConversationType: "calendar", Title: event.subject},
			BodyText:     sql.NullString{String: event.body, Valid: event.body != ""},
			RawMIME:      []byte(event.raw), RawFormat: "gcal_json", Metadata: &sql.NullString{String: `{"calendar_id":"example.test"}`, Valid: true},
		})
		requirements.NoError(err)
	}
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{HomeDir: t.TempDir(), Server: config.ServerConfig{APIKey: "owner", AgentAccess: true}}, Store: st, Logger: testLogger()})
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(t.Context()))) })
	sources := []agentgrant.SourceRef{{ID: cal.ID, Type: "gcal", Identifier: cal.Identifier}}
	for _, tc := range []struct {
		name                 string
		permissions          []agentgrant.Permission
		wantCode, wantAlphan string
	}{
		{"without verification.read", []agentgrant.Permission{agentgrant.PermissionCalendarEventRead}, "[verification content masked]", "[verification content masked]"},
		{"with verification.read", []agentgrant.Permission{agentgrant.PermissionCalendarEventRead, agentgrant.PermissionVerificationRead}, "482913", "AB1234"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			_, token, _, err := srv.agentGrants.Issue(tc.name, tc.permissions, sources, time.Time{})
			requirements.NoError(err)
			r := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/calendar/events?from=2027-03-04T00:00:00Z&to=2027-03-08T00:00:00Z", nil)
			r.Header.Set(apiprotocol.AgentTokenHeader, token)
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, r)
			requirements.Equal(http.StatusOK, w.Code, w.Body.String())
			var page calendarwindow.CalendarOccurrencePage
			requirements.NoError(json.Unmarshal(w.Body.Bytes(), &page))
			requirements.Len(page.Occurrences, 6)
			// Sorted by Start:
			// 0: code-series (Mar 4 10:00), 1: angle-code (Mar 4 12:00), 2: zoom-meeting (Mar 4 15:00),
			// 3: sparse-cancel (Mar 5 10:00), 4: retained-code-exception (Mar 6 11:00), 5: edited-ordinary-exception (Mar 7 11:00)
			assertions.Equal(tc.wantCode, page.Occurrences[0].Subject)
			assertions.Equal(tc.wantAlphan, page.Occurrences[1].Subject)
			assertions.Equal("Weekly Engineering Sync", page.Occurrences[2].Subject)
			assertions.Equal("cancelled", page.Occurrences[3].Status)
			assertions.Equal(tc.wantCode, page.Occurrences[3].Subject)
			assertions.Equal(tc.wantCode, page.Occurrences[4].Subject)
			assertions.Equal("Rescheduled sync", page.Occurrences[5].Subject)
			for _, idx := range []int{0, 3} {
				names := map[string]string{}
				for _, a := range page.Occurrences[idx].Attendees {
					names[a.Email] = a.DisplayName
				}
				assertions.Equal(tc.wantCode, names["guest@example.test"])
				assertions.Equal("Alice", names["alice@example.test"])
			}
			requirements.Len(page.Occurrences[2].Attendees, 1)
			assertions.Equal("Bob", page.Occurrences[2].Attendees[0].DisplayName)
		})
	}
}
