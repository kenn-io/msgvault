package api

import (
	"context"
	"errors"
	"net/http"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/verification"
)

type CalendarEventStore interface {
	ListCalendarOccurrencesContext(ctx context.Context, from, to time.Time) (store.CalendarOccurrencePage, error)
}

func (s *Server) registerCalendarEventsRoute(api huma.API) {
	op := rawAPIV1Operation("listCalendarEvents", http.MethodGet, "/calendar/events", "List archived calendar occurrences")
	op.Tags = []string{"Calendar"}
	op.Parameters = []*huma.Param{
		{Name: "from", In: queryParamLocation, Required: true, Schema: &huma.Schema{Type: huma.TypeString, Format: "date-time"}},
		{Name: "to", In: queryParamLocation, Required: true, Schema: &huma.Schema{Type: huma.TypeString, Format: "date-time"}},
		{Name: "account", In: queryParamLocation, Description: "Narrow delegated reads to a granted account; ignored for owner reads", Schema: &huma.Schema{Type: huma.TypeString}},
		{Name: "collection", In: queryParamLocation, Description: "Narrow delegated reads to granted sources in a collection; ignored for owner reads", Schema: &huma.Schema{Type: huma.TypeString}},
		{Name: sourceIDQueryParam, In: queryParamLocation, Description: "Narrow delegated reads to a granted source; ignored for owner reads", Schema: &huma.Schema{Type: huma.TypeInteger, Format: formatInt64}},
		{Name: "source_ids", In: queryParamLocation, Description: "Comma-separated granted source IDs for delegated reads; overrides source_id; ignored for owner reads", Schema: &huma.Schema{Type: huma.TypeString}},
	}
	op.Responses = jsonResponsesFor[store.CalendarOccurrencePage](api)
	op.Errors = []int{400, 401, 403, 500, 503}
	addErrorResponses(api, op.Responses, op.Errors...)
	registerRawHumaRoute(api, op, s.handleCalendarEvents)
}
func (s *Server) handleCalendarEvents(w http.ResponseWriter, r *http.Request) {
	from, err := time.Parse(time.RFC3339, r.URL.Query().Get("from"))
	if err != nil {
		writeError(w, 400, "invalid_argument", "from must be RFC3339")
		return
	}
	to, err := time.Parse(time.RFC3339, r.URL.Query().Get("to"))
	if err != nil || to.Before(from) || to.Equal(from) && to.Format(time.DateOnly) <= from.Format(time.DateOnly) {
		writeError(w, 400, "invalid_argument", "to must be RFC3339 and after from")
		return
	}
	backend, ok := s.store.(CalendarEventStore)
	if !ok {
		writeError(w, 503, "calendar_unavailable", "Archived calendar events are unavailable")
		return
	}
	ctx := r.Context()
	if s.requestAuthentication(r).Grant != nil {
		ctx = sourcescope.WithSourceIDs(ctx, agentReadSourceIDs(r))
	}
	page, err := backend.ListCalendarOccurrencesContext(ctx, from, to)
	if err != nil {
		if errors.Is(err, store.ErrQueryTooBroad) {
			writeError(w, 400, "query_too_broad", err.Error())
			return
		}
		if s.writeIfContextError(w, err) {
			return
		}
		writeError(w, 500, "calendar_failed", err.Error())
		return
	}
	if s.withholdsVerification(r) {
		for i := range page.Occurrences {
			row := &page.Occurrences[i]
			if verification.Is(verification.Content{Subject: row.Subject}) {
				row.Subject = verification.Masked
			}
			for j := range row.Attendees {
				attendee := &row.Attendees[j]
				for _, field := range []*string{&attendee.Email, &attendee.DisplayName} {
					if verification.Is(verification.Content{Text: *field}) {
						*field = verification.Masked
					}
				}
			}
		}
	}
	writeJSON(w, 200, page)
}
