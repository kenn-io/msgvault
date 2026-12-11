package carddav

import (
	"context"
	"errors"
)

// DiscoverCalendars follows RFC 6764/4791 discovery from the entered URL
// through the principal and calendar home set, and lists the calendars there
// that can hold events. It reads only.
func DiscoverCalendars(ctx context.Context, client *Client, enteredURL string) ([]DiscoveredBook, error) {
	if client == nil {
		return nil, errors.New("CalDAV discovery requires a client")
	}
	operationCtx, cancel := context.WithTimeout(ctx, client.operationTimeout)
	defer cancel()
	discovery, err := discoverWithBudget(operationCtx, client, calendarKind, enteredURL, &Budget{remaining: client.operationBytes})
	return discovery.Books, err
}

// ReadCalendar returns every calendar object resource of a discovered
// calendar: a PROPFIND listing, then calendar-multiget where the calendar
// advertises it and GET otherwise. A resource deleted between the listing and
// its fetch is left out. It reads only.
func ReadCalendar(ctx context.Context, client *Client, calendar DiscoveredBook) ([]Member, error) {
	if client == nil || calendar.URL == nil {
		return nil, errors.New("CalDAV read requires a client and a calendar")
	}
	operationCtx, cancel := context.WithTimeout(ctx, client.operationTimeout)
	defer cancel()
	remote := &davRemote{client: client, calendar: true}
	budget := &Budget{remaining: client.operationBytes}
	hrefs, collection, err := remote.fetchMemberListing(operationCtx, calendar.URL, budget)
	if err != nil {
		return nil, err
	}
	members, _, err := remote.fetchMembers(operationCtx,
		davCollection{URL: collection.String(), SupportsMultiget: calendar.SupportsMultiget}, collection, hrefs, budget)
	return members, err
}
