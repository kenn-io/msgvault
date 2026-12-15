package daemonclient

import (
	"context"
	"errors"
	"strings"

	"go.kenn.io/msgvault/internal/contactcadence"
	"go.kenn.io/msgvault/internal/peoplebrowser"
	"go.kenn.io/msgvault/internal/store"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
)

var _ peoplebrowser.DirectoryLister = (*PeopleBrowser)(nil)

// ListDirectoryPeople forwards the Store Directory query to the daemon.
// The daemon owns filtering, ordering, limits, and cursor validation.
func (b *PeopleBrowser) ListDirectoryPeople(
	ctx context.Context,
	query store.DirectoryPeopleQuery,
) (*store.DirectoryPeoplePage, error) {
	q := generated.ListDirectoryPeopleQuery{
		Q:                 optionalString(query.Query),
		Address:           optionalString(strings.TrimSpace(query.Address)),
		Cadence:           optionalString(query.Cadence),
		Cursor:            optionalString(query.Cursor),
		Limit:             int64FromInt(query.Limit),
		ContactState:      optionalString(query.ContactState),
		Category:          optionalString(query.Category),
		Organization:      optionalString(query.Organization),
		PrimaryChannel:    optionalString(query.PrimaryChannel),
		LastContactAfter:  query.LastContactAfter,
		LastContactBefore: query.LastContactBefore,
	}
	if query.DueWithinDays != nil {
		days := int64(*query.DueWithinDays)
		q.DueWithinDays = &days
	}
	if query.OrganizationID > 0 {
		q.OrganizationID = &query.OrganizationID
	}
	if query.Sort != "" {
		sort := generated.ListDirectoryPeopleQuerySort(query.Sort)
		q.Sort = &sort
	}

	resp, err := b.engine.store.DirectoryPeople(ctx, q, query.Location)
	if err != nil {
		return nil, err
	}
	page := &store.DirectoryPeoplePage{
		People:     make([]store.DirectoryPersonSummary, len(resp.People)),
		NextCursor: stringValue(resp.NextCursor),
	}
	if f := resp.Location; f != nil {
		page.Location = &store.DirectoryLocationFilter{Locality: stringValue(f.Locality), Region: stringValue(f.Region), Country: stringValue(f.Country),
			NearLatitude: f.NearLatitude, NearLongitude: f.NearLongitude, RadiusKM: f.RadiusKm, PresentFrom: f.PresentFrom, PresentUntil: f.PresentUntil}
	}
	if c := resp.LocationCoverage; c != nil {
		page.LocationCoverage = &store.DirectoryLocationCoverage{
			Total: int(c.Total), Matched: int(c.Matched), NoAddress: int(c.NoAddress),
			NoLocality: int(c.NoLocality), NoCoordinates: int(c.NoCoordinates), PastOnly: int(c.PastOnly),
		}
	}
	for _, preset := range resp.CadencePresets {
		page.CadencePresets = append(page.CadencePresets, contactcadence.Preset{List: preset.List, Days: preset.Days})
	}
	if coverage := resp.CadenceCoverage; coverage != nil {
		page.CadenceCoverage = &store.DirectoryCadenceCoverage{Total: int(coverage.Total), NoList: int(coverage.NoList), Unknown: int(coverage.Unknown), Scheduled: int(coverage.Scheduled)}
	}
	for i, person := range resp.People {
		page.People[i] = store.DirectoryPersonSummary{
			ID:                 person.ID,
			VCardUID:           person.VcardUID,
			CardDAVBindings:    cardDAVBindingsFromGenerated(person.CarddavBindings),
			DisplayName:        person.DisplayName,
			Revision:           person.Revision,
			PrimaryChannel:     stringValue(person.PrimaryChannel),
			ContactState:       person.ContactState,
			LastContactAt:      copyTime(person.LastContactAt),
			LastContactChannel: stringValue(person.LastContactChannel),
			Categories:         append([]string{}, person.Categories...),
			Organizations:      append([]string{}, person.Organizations...),
		}
		for _, m := range person.LocationMatches {
			page.People[i].LocationMatches = append(page.People[i].LocationMatches, store.DirectoryLocationMatch{
				AddressID: m.AddressID, Locality: stringValue(m.Locality), Region: stringValue(m.Region), CountryCode: stringValue(m.CountryCode), CountryName: stringValue(m.CountryName),
				Kind: m.Kind, Presence: m.Presence, Reason: m.Reason, DistanceKM: m.DistanceKm, UncertaintyM: m.UncertaintyM, Source: store.Provenance(m.Source),
				RecordedAt: m.RecordedAt, ActiveFrom: m.ActiveFrom, ActiveUntil: m.ActiveUntil, Conflicting: m.Conflicting != nil && *m.Conflicting,
			})
		}
		if c := person.Cadence; c != nil {
			page.People[i].Cadence = store.DirectoryCadence{FrequencyDays: c.FrequencyDays, List: stringValue(c.List), DueAt: copyTime(c.DueAt), Status: c.Status, Stale: c.Stale, DaysOverdue: directoryInt(c.DaysOverdue)}
		}
		if c := person.ReachOutContext; c != nil {
			page.People[i].ReachOutContext = &store.DirectoryReachOutContext{AwaitingReplyCount: directoryInt(c.AwaitingReplyCount), NeedsReplyCount: directoryInt(c.NeedsReplyCount), OpenLoopsStale: c.OpenLoopsStale, SuggestedList: stringValue(c.SuggestedList), SignalsStale: c.SignalsStale}
		}
	}
	return page, nil
}

func directoryInt(value *int64) *int {
	if value == nil {
		return nil
	}
	n := int(*value)
	return &n
}

const directoryLocationVersion = "5.123.0"

// ErrDirectoryLocationUnsupported prevents a location filter from silently disappearing.
var ErrDirectoryLocationUnsupported = errors.New("location filters require daemon API " + directoryLocationVersion + " or newer")

// DirectoryPeople sends CLI and browser queries through the same version gate.
// Older servers ignore unrecognized parameters, which would disclose unrelated people.
func (c *Client) DirectoryPeople(ctx context.Context, q generated.ListDirectoryPeopleQuery, f *store.DirectoryLocationFilter) (*generated.DirectoryPeopleResponse, error) {
	if f != nil {
		if err := f.Validate(); err != nil {
			return nil, err
		}
		health, err := c.Health(ctx)
		if err != nil {
			return nil, err
		}
		if health == nil || health.APISchemaVersion == nil || !APISchemaVersionAtLeast(*health.APISchemaVersion, directoryLocationVersion) {
			return nil, ErrDirectoryLocationUnsupported
		}
		q.Locality, q.Region, q.Country = optionalString(f.Locality), optionalString(f.Region), optionalString(f.Country)
		q.NearLatitude, q.NearLongitude, q.RadiusKm = f.NearLatitude, f.NearLongitude, f.RadiusKM
		q.PresentFrom, q.PresentUntil = optionalTimeRFC3339(f.PresentFrom), optionalTimeRFC3339(f.PresentUntil)
	}
	resp, err := APIResponse(c, func(client *apiclient.Client) (*generated.ListDirectoryPeopleResp, error) {
		return client.ListDirectoryPeopleWithResponse(ctx, &generated.ListDirectoryPeopleRequestOptions{Query: &q})
	})
	if err != nil {
		return nil, err
	}
	if resp.JSON200 == nil {
		return nil, errors.New("empty directory people response")
	}
	if f != nil && (resp.JSON200.Location == nil || resp.JSON200.LocationCoverage == nil) {
		return nil, ErrDirectoryLocationUnsupported
	}
	return resp.JSON200, nil
}
