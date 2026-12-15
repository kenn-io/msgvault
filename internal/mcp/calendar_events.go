package mcp

import (
	"context"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"go.kenn.io/msgvault/internal/store"
)

const ToolListCalendarEvents = "list_calendar_events"

type CalendarEventsBackend interface {
	ListCalendarOccurrencesContext(ctx context.Context, from, to time.Time) (store.CalendarOccurrencePage, error)
}

func listCalendarEventsDefinition() toolDefinition {
	properties := map[string]*jsonschema.Schema{
		"from": meetingTimestampSchema("Inclusive RFC3339 window start"),
		"to":   meetingTimestampSchema("Exclusive RFC3339 window end"),
	}
	d := readDefinition(
		ToolListCalendarEvents,
		"List archived calendar occurrences. "+untrustedCalendarContent+" Pass each occurrence's ref to get_meeting_record for linked notes; windows exceeding series or exception limits return query_too_broad.",
		closedObject(properties, "from", "to"),
		outputSchemaFor[store.CalendarOccurrencePage](),
		(*handlers).listCalendarEvents,
	)
	d.availability = func(c catalogCapabilities) bool { return c.calEvents }
	return d
}

func (h *handlers) listCalendarEvents(ctx context.Context, req toolRequest) (*toolResult, error) {
	args := req.GetArguments()
	from, err := meetingTimestampArg(args, "from")
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}
	if from == nil {
		return toolErrorResult("from is required and must be an RFC3339 timestamp"), nil
	}
	to, err := meetingTimestampArg(args, "to")
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}
	if to == nil {
		return toolErrorResult("to is required and must be an RFC3339 timestamp"), nil
	}
	if !from.Before(*to) {
		return toolErrorResult("from must be before to"), nil
	}
	page, err := h.calEvents.ListCalendarOccurrencesContext(ctx, *from, *to)
	if err != nil {
		return toolErrorResult(err.Error()), nil
	}
	return jsonResult(page)
}
