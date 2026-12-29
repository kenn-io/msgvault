package daemonclient

import (
	"context"
	"errors"
	"time"

	"go.kenn.io/msgvault/internal/calendarwindow"
	"go.kenn.io/msgvault/internal/calevent"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func (c *Client) ListCalendarOccurrencesContext(ctx context.Context, from, to time.Time) (calendarwindow.CalendarOccurrencePage, error) {
	response, err := APIResponse(c, func(client *apiclient.Client) (*generated.ListCalendarEventsResp, error) {
		return client.ListCalendarEventsWithResponse(ctx, &generated.ListCalendarEventsRequestOptions{Query: &generated.ListCalendarEventsQuery{From: from, To: to}})
	})
	if err != nil {
		return calendarwindow.CalendarOccurrencePage{}, err
	}
	if response.JSON200 == nil {
		return calendarwindow.CalendarOccurrencePage{}, errors.New("calendar events: empty response")
	}
	decoded := response.JSON200
	page := calendarwindow.CalendarOccurrencePage{Occurrences: make([]calendarwindow.CalendarOccurrence, 0, len(decoded.Occurrences)), Unexpandable: make([]calendarwindow.CalendarUnexpandable, 0, len(decoded.Unexpandable))}
	for _, o := range decoded.Occurrences {
		attendees := make([]calevent.Attendee, 0, len(o.Attendees))
		for _, a := range o.Attendees {
			attendees = append(attendees, calevent.Attendee{Email: a.Email, DisplayName: a.DisplayName, Role: a.Role, RSVP: a.Rsvp, IsCopySelf: a.IsSelf})
		}
		page.Occurrences = append(page.Occurrences, calendarwindow.CalendarOccurrence{Ref: stringValue(o.Ref), MessageID: o.MessageID, SeriesMessageID: o.SeriesMessageID, SourceID: o.SourceID, Subject: o.Subject, Start: o.Start, End: o.End, AllDay: o.AllDay, StartDate: o.StartDate, EndDate: o.EndDate, Status: o.Status, EventType: stringValue(o.EventType), DeletedFromSource: o.DeletedFromSource, Attendees: attendees})
	}
	for _, u := range decoded.Unexpandable {
		page.Unexpandable = append(page.Unexpandable, calendarwindow.CalendarUnexpandable(u))
	}
	return page, nil
}
