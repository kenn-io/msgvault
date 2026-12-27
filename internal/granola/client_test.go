package granola

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestListNotes_ParamsAndPagination(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	var calls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("Bearer grn_testkey", r.Header.Get("Authorization"))
		assert.Equal("/v1/notes", r.URL.Path)
		calls = append(calls, r.URL.RawQuery)
		w.Header().Set("Content-Type", "application/json")
		if r.URL.Query().Get("cursor") == "" {
			_, _ = fmt.Fprint(w, `{"notes":[{"id":"not_Ab12Cd34Ef56Gh","object":"note","title":"First","owner":{"name":"Alice Smith","email":"alice@example.com"},"created_at":"2026-06-01T15:02:11Z","updated_at":"2026-06-01T16:45:00Z"}],"hasMore":true,"cursor":"c2"}`)
			return
		}
		_, _ = fmt.Fprint(w, `{"notes":[{"id":"not_Zz98Yy87Xx76Wv","object":"note","title":null,"owner":{"name":null,"email":"alice@example.com"},"created_at":"2026-06-02T09:15:00Z","updated_at":"2026-06-02T09:50:00Z"}],"hasMore":false,"cursor":null}`)
	}))
	defer srv.Close()

	c := NewClient(srv.URL, "grn_testkey")
	updatedAfter := time.Date(2026, 5, 1, 0, 0, 0, 123456789, time.UTC)

	page1, err := c.ListNotes(t.Context(), ListNotesParams{UpdatedAfter: updatedAfter, PageSize: 30})
	require.NoError(err)
	require.Len(page1.Notes, 1)
	assert.Equal("not_Ab12Cd34Ef56Gh", page1.Notes[0].ID)
	assert.Equal("Alice Smith", page1.Notes[0].Owner.Name)
	assert.True(page1.HasMore)
	require.Equal("c2", page1.Cursor)

	page2, err := c.ListNotes(t.Context(), ListNotesParams{UpdatedAfter: updatedAfter, PageSize: 30, Cursor: page1.Cursor})
	require.NoError(err)
	require.Len(page2.Notes, 1)
	assert.Empty(page2.Notes[0].Title, "null title decodes to empty string")
	assert.False(page2.HasMore)
	assert.Empty(page2.Cursor, "null cursor decodes to empty string")

	require.Len(calls, 2)
	assert.Equal("page_size=30&updated_after=2026-05-01T00%3A00%3A00.123456789Z", calls[0])
	assert.Equal("cursor=c2&page_size=30&updated_after=2026-05-01T00%3A00%3A00.123456789Z", calls[1])
}

func TestListNotes_AcceptsDateOnlyTimestamps(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = fmt.Fprint(w, `{"notes":[{"id":"note-date-only","title":"Date only","owner":{"email":"user@example.com"},"created_at":"2026-05-19","updated_at":"2026-05-20"}],"hasMore":false,"cursor":null}`)
	}))
	defer srv.Close()

	out, err := NewClient(srv.URL, "grn_testkey").ListNotes(t.Context(), ListNotesParams{})
	require.NoError(err)
	require.Len(out.Notes, 1)
	assert.Equal(time.Date(2026, 5, 19, 0, 0, 0, 0, bareDate), out.Notes[0].CreatedAt)
	assert.Equal(time.Date(2026, 5, 20, 0, 0, 0, 0, bareDate), out.Notes[0].UpdatedAt)
}

func TestGetNote_DecodesAndKeepsRaw(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	fixture, err := os.ReadFile("testdata/note_full.json")
	require.NoError(err)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("/v1/notes/not_Ab12Cd34Ef56Gh", r.URL.Path)
		assert.Equal("transcript", r.URL.Query().Get("include"))
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(fixture)
	}))
	defer srv.Close()

	n, err := NewClient(srv.URL, "grn_testkey").GetNote(t.Context(), "not_Ab12Cd34Ef56Gh")
	require.NoError(err)

	assert.Equal("Quarterly Planning Review", n.Title)
	assert.Equal("alice@example.com", n.Owner.Email)
	require.NotNil(n.CalendarEvent)
	assert.Equal("bob@example.com", n.CalendarEvent.Organiser)
	assert.Equal(time.Date(2026, 6, 1, 15, 0, 0, 0, time.UTC), n.CalendarEvent.ScheduledStartTime)
	assert.Equal("When: 2026-06-01 15:00 UTC - 16:00 UTC", whenLine(n))
	require.Len(n.Attendees, 3)
	assert.Empty(n.Attendees[2].Name, "null attendee name decodes to empty string")
	require.Len(n.Transcript, 3)
	assert.Equal("Alice Smith", n.Transcript[0].Speaker.Name)
	assert.Equal("Speaker C", n.Transcript[2].Speaker.DiarizationLabel)
	assert.JSONEq(string(fixture), string(n.Raw), "raw preserves the verbatim response")
}

func TestGetNote_AcceptsDateOnlyTimestamps(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	payload := []byte(`{
		"id":"note-date-only","title":"Date only","owner":{"email":"user@example.com"},
		"created_at":"2026-05-19","updated_at":"2026-05-20",
		"calendar_event":{"scheduled_start_time":"2026-05-21","scheduled_end_time":"2026-05-22"},
		"transcript":[{"text":"Hello","start_time":"2026-05-23","end_time":"2026-05-24"}]
	}`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer srv.Close()

	note, err := NewClient(srv.URL, "grn_testkey").GetNote(t.Context(), "note-date-only")
	require.NoError(err)
	assert.Equal(time.Date(2026, 5, 19, 0, 0, 0, 0, bareDate), note.CreatedAt)
	assert.Equal(time.Date(2026, 5, 20, 0, 0, 0, 0, bareDate), note.UpdatedAt)
	require.NotNil(note.CalendarEvent)
	assert.Equal("When: 2026-05-21 - 2026-05-22", whenLine(note))
	assert.Equal(time.Date(2026, 5, 21, 0, 0, 0, 0, bareDate), note.CalendarEvent.ScheduledStartTime)
	assert.Equal(time.Date(2026, 5, 22, 0, 0, 0, 0, bareDate), note.CalendarEvent.ScheduledEndTime)
	require.Len(note.Transcript, 1)
	assert.Equal(time.Date(2026, 5, 23, 0, 0, 0, 0, bareDate), note.Transcript[0].StartTime)
	assert.Equal(time.Date(2026, 5, 24, 0, 0, 0, 0, bareDate), note.Transcript[0].EndTime)
	assert.JSONEq(string(payload), string(note.Raw))
}

func TestGetNote_NullCalendarEvent(t *testing.T) {
	require := require.New(t)

	fixture, err := os.ReadFile("testdata/note_no_calendar.json")
	require.NoError(err)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write(fixture)
	}))
	defer srv.Close()

	n, err := NewClient(srv.URL, "grn_testkey").GetNote(t.Context(), "not_Zz98Yy87Xx76Wv")
	require.NoError(err)
	require.Nil(n.CalendarEvent)
	require.Empty(n.Title)
	require.Empty(n.SummaryMarkdown, "null summary_markdown decodes to empty string")
	require.Len(n.Transcript, 2)
}

func TestClient_RetriesOn429(t *testing.T) {
	require := require.New(t)

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"notes":[],"hasMore":false,"cursor":null}`)
	}))
	defer srv.Close()

	out, err := NewClient(srv.URL, "grn_testkey").ListNotes(t.Context(), ListNotesParams{})
	require.NoError(err)
	require.Empty(out.Notes)
	require.Equal(int32(2), hits.Load(), "expected one retry after the 429")
}

func TestClient_UnauthorizedIsActionable(t *testing.T) {
	require := require.New(t)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer srv.Close()

	_, err := NewClient(srv.URL, "grn_bad").ListNotes(t.Context(), ListNotesParams{})
	require.Error(err)
	require.Contains(err.Error(), "api_key")
}

func TestListNotesOutput_FixtureRoundTrip(t *testing.T) {
	// Guards the struct tags against drift from the OpenAPI field names.
	require := require.New(t)
	fixture, err := os.ReadFile("testdata/note_full.json")
	require.NoError(err)
	var n Note
	require.NoError(json.Unmarshal(fixture, &n))
	require.Equal("not_Ab12Cd34Ef56Gh", n.ID)
	require.Equal("## Quarterly Planning Review\n\n- Agreed on **three priorities**\n- Budget approved", n.SummaryMarkdown)
	require.Len(n.FolderMembership, 1)
	require.Equal("Planning", n.FolderMembership[0].Name)
	require.Nil(n.FolderMembership[0].ParentFolderID)
}

func TestNoteTitleDatesTheLocalDay(t *testing.T) {
	note := &Note{CreatedAt: time.Date(2026, 12, 22, 23, 0, 0, 0, time.UTC)}
	assert.Equal(t, "Meeting on 2026-12-23", noteTitle(note, time.FixedZone("JST", 9*3600)))
}

func TestNoteTitleKeepsADateWithNoTime(t *testing.T) {
	var note Note
	require.NoError(t, json.Unmarshal([]byte(`{"calendar_event":{"scheduled_start_time":"2026-12-23"}}`), &note))
	assert.Equal(t, "Meeting on 2026-12-23", noteTitle(&note, time.FixedZone("EST", -5*3600)))
}
