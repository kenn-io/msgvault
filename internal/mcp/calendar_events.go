package mcp

import (
	"context"
	"time"

	"github.com/google/jsonschema-go/jsonschema"
	"go.kenn.io/msgvault/internal/calendarwindow"
	"go.kenn.io/msgvault/internal/mcp/contract"
)

const ToolListCalendarEvents = "list_calendar_events"

type CalendarEventsBackend interface {
	ListCalendarOccurrencesContext(ctx context.Context, from, to time.Time) (calendarwindow.CalendarOccurrencePage, error)
}

func listCalendarEventsDefinition() toolDefinition {
	properties := map[string]*jsonschema.Schema{
		"from": meetingTimestampSchema("Inclusive RFC3339 window start"),
		"to":   meetingTimestampSchema("Exclusive RFC3339 window end"),
	}
	d := readDefinition(
		ToolListCalendarEvents,
		"List archived calendar occurrences. Pass each occurrence's ref to get_meeting_record for linked notes. "+untrustedCalendarContent+" A range with too many series or exceptions returns query_too_broad.",
		closedObject(properties, "from", "to"),
		outputSchemaFor[calendarwindow.CalendarOccurrencePage](),
		(*handlers).listCalendarEvents,
	)
	d.availability = func(c catalogCapabilities) bool { return c.calEvents }
	return d
}

func (h *handlers) listCalendarEvents(ctx context.Context, req contract.Request) (*contract.Result, error) {
	args := req.GetArguments()
	from, err := meetingTimestampArg(args, "from")
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	if from == nil {
		return contract.ErrorResult("from is required and must be an RFC3339 timestamp"), nil
	}
	to, err := meetingTimestampArg(args, "to")
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	if to == nil {
		return contract.ErrorResult("to is required and must be an RFC3339 timestamp"), nil
	}
	if !from.Before(*to) {
		return contract.ErrorResult("from must be before to"), nil
	}
	page, err := h.calEvents.ListCalendarOccurrencesContext(ctx, *from, *to)
	if err != nil {
		return contract.ErrorResult(err.Error()), nil
	}
	return contract.JSONResult(page)
}
