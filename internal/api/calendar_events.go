package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/calendarwindow"
	"go.kenn.io/msgvault/internal/sourcescope"
)

type CalendarEventStore interface {
	ListCalendarOccurrencesContext(ctx context.Context, from, to time.Time) (calendarwindow.CalendarOccurrencePage, error)
}

func registerCalendarEventsRoute(api huma.API) {
	op := rawAPIV1Operation("listCalendarEvents", http.MethodGet, "/calendar/events", "List archived calendar occurrences")
	op.Tags = []string{"Calendar"}
	op.Parameters = []*huma.Param{
		{Name: "from", In: "query", Required: true, Schema: &huma.Schema{Type: "string", Format: "date-time"}},
		{Name: "to", In: "query", Required: true, Schema: &huma.Schema{Type: "string", Format: "date-time"}},
	}
	op.Responses = apiwire.JSONResponsesFor[calendarwindow.CalendarOccurrencePage](api)
	op.Errors = []int{400, 401, 403, 500, 503}
	apiwire.AddErrorResponses(api, op.Responses, op.Errors...)
	apiwire.RegisterRawRoute(api, op, withServer((*Server).handleCalendarEvents))
}
func (s *Server) handleCalendarEvents(w http.ResponseWriter, r *http.Request) {
	from, err := time.Parse(time.RFC3339, r.URL.Query().Get("from"))
	if err != nil {
		apiwire.WriteError(w, 400, "invalid_argument", "from must be RFC3339")
		return
	}
	to, err := time.Parse(time.RFC3339, r.URL.Query().Get("to"))
	if err != nil || to.Before(from) || to.Equal(from) && to.Format(time.DateOnly) <= from.Format(time.DateOnly) {
		apiwire.WriteError(w, 400, "invalid_argument", "to must be RFC3339 and after from")
		return
	}
	backend, ok := s.store.(CalendarEventStore)
	if !ok {
		apiwire.WriteError(w, 503, "calendar_unavailable", "Archived calendar events are unavailable")
		return
	}
	ctx := r.Context()
	if s.requestAuthentication(r).Grant != nil {
		ctx = sourcescope.WithSourceIDs(ctx, agentReadSourceIDs(r))
	}
	page, err := backend.ListCalendarOccurrencesContext(ctx, from, to)
	if err != nil {
		if errors.Is(err, calendarwindow.ErrQueryTooBroad) {
			apiwire.WriteError(w, 400, "query_too_broad", err.Error())
			return
		}
		if apiwire.WriteIfContextError(w, err) {
			return
		}
		apiwire.WriteError(w, 500, "calendar_failed", err.Error())
		return
	}
	if !s.maskCalendarOccurrences(w, r, page.Occurrences) {
		return
	}
	apiwire.WriteJSON(w, 200, page)
}
