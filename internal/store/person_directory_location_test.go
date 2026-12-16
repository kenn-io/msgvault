package store_test

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestDirectoryLocation(t *testing.T) {
	st := storetest.New(t).Store
	ctx := t.Context()
	march := time.Date(2020, 3, 14, 18, 0, 0, 0, time.UTC)
	home := store.ValueEnvelopeInput{Source: store.ProvenanceUser, TypeTokens: []string{"HOME"}}
	add := func(name, city, geo string, env store.ValueEnvelopeInput) *store.PersonAddress {
		t.Helper()
		p := createDirectoryPerson(t, st, name, name+"@example.test", "friend", "inactive", "Example Co")
		in := store.PersonAddressInput{AddressKind: store.PersonAddressPostal, Locality: &city, Region: new("Ontario"), CountryCode: new("CA"), CountryName: new("Canada"), Envelope: env}
		if geo != "" {
			in.GeoURI = &geo
		}
		if name == "Ohio" {
			in.Region, in.CountryCode, in.CountryName = new("Ohio"), new("US"), new("United States")
		}
		a, err := st.AddPersonAddressContext(ctx, p.ID, in)
		require.NoError(t, err)
		return a
	}
	toronto := add("Alex", "Toronto", "geo:43.6532,-79.3832;foo=bar", home)
	king := add("Blair", "King City", "geo:43.93,-79.53,15;u=20", home)
	add("Casey", "Ottawa", "geo:45.42,-75.69", home)
	old := add("Dev", "Toronto", "geo:43.65,-79.38", home)
	require.NoError(t, st.SupersedePersonAddressContext(ctx, old.PersonID, old.Envelope.ID, nil))
	visitor := add("Eli", "Toronto", "geo:43.65,-79.38", store.ValueEnvelopeInput{
		Source: store.ProvenanceUser, TypeLabel: new("Temporary"), ActiveFrom: &march, ActiveUntil: new(march.Add(24 * time.Hour)),
	})
	ohio := add("Ohio", "Toronto", "geo:40.46,-80.6", home)
	missing := add("Fin", "Toronto", "", home)
	add("Grace", "Toronto", "geo:43.65,-79.38", store.ValueEnvelopeInput{Source: store.ProvenanceUser, TypeTokens: []string{"home", "Work"}})
	undated := add("Hana", "Toronto", "geo:0,0", store.ValueEnvelopeInput{Source: store.ProvenanceUser})
	add("Ian", "", "geo:45,45", home)
	createDirectoryPerson(t, st, "Jo", "jo@example.test", "friend", "inactive", "Example Co")
	page := func(q store.DirectoryPeopleQuery) *store.DirectoryPeoplePage {
		t.Helper()
		result, err := st.DirectoryPeoplePageContext(ctx, q)
		require.NoError(t, err)
		return result
	}
	city := &store.DirectoryLocationFilter{Locality: "  ToRonTo "}
	q := store.DirectoryPeopleQuery{Location: city}
	for _, order := range []string{store.DirectoryPeopleSortName, store.DirectoryPeopleSortLastContactAsc, store.DirectoryPeopleSortLastContactDesc} {
		for _, limit := range []int{1, 2, 100} {
			result, err := st.DirectoryPeoplePageContext(ctx, store.DirectoryPeopleQuery{Location: city, Limit: limit, Sort: order})
			assert.Nil(t, result)
			require.ErrorIs(t, err, store.ErrAmbiguousDirectoryLocality)
			require.ErrorIs(t, err, store.ErrInvalidDirectoryQuery)
		}
	}
	city.Locality = "King City"
	assert.Equal(t, []int64{king.PersonID}, directoryPersonIDs(page(q).People))
	city.Locality = "Toronto"
	assert.Equal(t, []int64{toronto.PersonID}, directoryPersonIDs(page(store.DirectoryPeopleQuery{Location: city, Query: "Alex"}).People))
	city.Country = "US"
	assert.Equal(t, []int64{ohio.PersonID}, directoryPersonIDs(page(q).People))
	city.Country = "Canada"
	all := page(q)
	assert.Equal(t, []int64{toronto.PersonID, missing.PersonID, undated.PersonID}, directoryPersonIDs(all.People))
	assert.Equal(t, &store.DirectoryLocationCoverage{Total: 11, Matched: 3, PastOnly: 2, NoAddress: 2, NoLocality: 1}, all.LocationCoverage)
	assert.Nil(t, all.CadenceCoverage)
	require.NotEmpty(t, all.People)
	require.Len(t, all.People[0].LocationMatches, 1)
	m := all.People[0].LocationMatches[0]
	assert.Equal(t, toronto.Envelope.ID, m.AddressID)
	assert.Equal(t, "home", m.Kind)
	assert.Equal(t, "open", m.Presence)
	assert.Equal(t, "locality", m.Reason)
	assert.Equal(t, store.ProvenanceUser, m.Source)
	assert.False(t, m.RecordedAt.IsZero())
	assert.Equal(t, "CA", m.CountryCode)
	assert.Equal(t, "Canada", m.CountryName)
	city.Region = "Ontario"
	for _, country := range []string{"", "ca", "Canada"} {
		city.Country = country
		assert.Equal(t, []int64{toronto.PersonID, missing.PersonID, undated.PersonID}, directoryPersonIDs(page(q).People))
	}
	city.Region = "ON"
	assert.Empty(t, page(q).People)
	city.Region = "Ontario"
	city.PresentFrom, city.PresentUntil = new(march.Add(-time.Hour)), &march
	trip := page(q)
	require.Len(t, trip.People, 4)
	assert.Equal(t, visitor.PersonID, trip.People[1].ID)
	assert.Equal(t, "dated", trip.People[1].LocationMatches[0].Presence)
	assert.Equal(t, "temporary", trip.People[1].LocationMatches[0].Kind)
	assert.Equal(t, "other", trip.People[3].LocationMatches[0].Kind)
	assert.Equal(t, 1, trip.LocationCoverage.PastOnly)

	// A person with a known distant point and a second, unlocated
	// address has been evaluated and is outside the circle.
	_, err := st.AddPersonAddressContext(ctx, ohio.PersonID, store.PersonAddressInput{
		AddressKind: store.PersonAddressPostal, Locality: new("Columbus"), Envelope: home,
	})
	require.NoError(t, err)
	// Neither a missing URI nor a malformed one can place this person.
	_, err = st.AddPersonAddressContext(ctx, missing.PersonID, store.PersonAddressInput{
		AddressKind: store.PersonAddressPostal, Locality: new("King City"), GeoURI: new("geo:043.65,-079.38"), Envelope: home,
	})
	require.NoError(t, err)
	near := &store.DirectoryLocationFilter{NearLatitude: new(43.6532), NearLongitude: new(-79.3832), RadiusKM: new(40.0)}
	q = store.DirectoryPeopleQuery{Location: near, Limit: 1}
	first := page(q)
	require.Len(t, first.People, 1)
	require.NotEmpty(t, first.NextCursor)
	assert.Equal(t, toronto.PersonID, first.People[0].ID)
	assert.Equal(t, new(0.0), first.People[0].LocationMatches[0].DistanceKM)
	require.NotNil(t, first.LocationCoverage)
	assert.Equal(t, 1, first.LocationCoverage.NoCoordinates)
	assert.Equal(t, 2, first.LocationCoverage.Matched)
	q.Cursor = first.NextCursor
	second := page(q)
	assert.Equal(t, first.LocationCoverage, second.LocationCoverage)
	assert.Empty(t, second.NextCursor)
	require.Len(t, second.People, 1)
	assert.Equal(t, king.PersonID, second.People[0].ID)
	match := second.People[0].LocationMatches[0]
	assert.Equal(t, "King City", match.Locality)
	assert.Equal(t, new(20.0), match.UncertaintyM)
	assert.Equal(t, "radius", match.Reason)
	require.NotNil(t, match.DistanceKM)
	assert.InDelta(t, 33, *match.DistanceKM, 1)
	near.RadiusKM = match.DistanceKM
	_, err = st.DirectoryPeoplePageContext(ctx, q)
	require.ErrorIs(t, err, store.ErrInvalidDirectoryCursor)
	q.Cursor = ""
	assert.Equal(t, 2, page(q).LocationCoverage.Matched)
	near.RadiusKM = new(math.Nextafter(*match.DistanceKM, 0))
	assert.Equal(t, 1, page(q).LocationCoverage.Matched)
	near.NearLatitude, near.NearLongitude = new(0.0), new(0.0)
	assert.Equal(t, []int64{undated.PersonID}, directoryPersonIDs(page(q).People))

	org := mustOrganization(t, st, "Scoped Company")
	_, err = st.AddEmploymentContext(ctx, store.EmploymentInput{PersonID: undated.PersonID, OrganizationID: org.ID, Source: store.ProvenanceUser})
	require.NoError(t, err)
	q.OrganizationID, q.Cadence = org.ID, "no_list"
	combined := page(q)
	require.Len(t, combined.People, 1)
	assert.Equal(t, &store.DirectoryCadenceCoverage{Total: 1, NoList: 1}, combined.CadenceCoverage)
	assert.Equal(t, 1, combined.LocationCoverage.Total)

	// The other Toronto no longer contributes a distinct region or country.
	require.NoError(t, st.SupersedePersonAddressContext(ctx, ohio.PersonID, ohio.Envelope.ID, nil))
	current := page(store.DirectoryPeopleQuery{Location: &store.DirectoryLocationFilter{Locality: "Toronto"}})
	assert.Equal(t, []int64{toronto.PersonID, missing.PersonID, undated.PersonID}, directoryPersonIDs(current.People))
}

func TestDirectoryLocationIncompletePlaces(t *testing.T) {
	st := storetest.New(t).Store
	ctx := t.Context()
	add := func(person, locality string, region, code, country *string) int64 {
		t.Helper()
		p := createDirectoryPerson(t, st, person, person+"@example.test", "friend", "inactive", "Example Co")
		_, err := st.AddPersonAddressContext(ctx, p.ID, store.PersonAddressInput{
			AddressKind: store.PersonAddressPostal, Locality: &locality, Region: region, CountryCode: code, CountryName: country,
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(t, err)
		return p.ID
	}
	canada := add("Alex", "Toronto", nil, new("CA"), nil)
	usa := add("Blair", "Toronto", nil, nil, new("United States"))
	add("Casey", "Springfield", nil, nil, nil)
	ohio := add("Dev", "Springfield", new("Ohio"), nil, nil)
	add("Eli", "Ottawa", nil, new("CA"), nil)
	add("Fin", "Ottawa", nil, nil, new("Canada"))
	for _, city := range []string{"Toronto", "Springfield", "Ottawa"} {
		for _, limit := range []int{1, 100} {
			page, err := st.DirectoryPeoplePageContext(ctx, store.DirectoryPeopleQuery{
				Location: &store.DirectoryLocationFilter{Locality: city}, Limit: limit,
			})
			assert.Nil(t, page)
			require.ErrorIs(t, err, store.ErrAmbiguousDirectoryLocality, city)
		}
	}
	for _, tc := range []struct {
		filter store.DirectoryLocationFilter
		want   int64
	}{
		{store.DirectoryLocationFilter{Locality: "Toronto", Country: "CA"}, canada},
		{store.DirectoryLocationFilter{Locality: "Toronto", Country: "United States"}, usa},
		{store.DirectoryLocationFilter{Locality: "Springfield", Region: "Ohio"}, ohio},
	} {
		page, err := st.DirectoryPeoplePageContext(ctx, store.DirectoryPeopleQuery{Location: &tc.filter})
		require.NoError(t, err)
		assert.Equal(t, []int64{tc.want}, directoryPersonIDs(page.People))
	}

	// A matching code and name on a later address links the two forms.
	add("Grace", "Ottawa", nil, new("CA"), new("Canada"))
	page, err := st.DirectoryPeoplePageContext(ctx, store.DirectoryPeopleQuery{
		Location: &store.DirectoryLocationFilter{Locality: "Ottawa"}, Limit: 1,
	})
	require.NoError(t, err)
	assert.Equal(t, 3, page.LocationCoverage.Matched)
}

func TestDirectoryLocationActiveAndConflictingHomes(t *testing.T) {
	st := storetest.New(t).Store
	p := createDirectoryPerson(t, st, "Kai", "kai@example.test", "friend", "inactive", "Example Co")
	for i, city := range []string{"Toronto", "Ottawa", "Toronto"} {
		env := store.ValueEnvelopeInput{Source: store.ProvenanceUser, TypeLabel: new("Home")}
		switch i {
		case 0:
			env.ActiveUntil = new(time.Now().UTC().AddDate(1, 0, 0))
		case 2:
			env.ActiveFrom = new(time.Now().UTC().AddDate(2, 0, 0))
		}
		_, err := st.AddPersonAddressContext(t.Context(), p.ID, store.PersonAddressInput{AddressKind: store.PersonAddressPostal, Locality: &city, Envelope: env})
		require.NoError(t, err)
	}
	page, err := st.DirectoryPeoplePageContext(t.Context(), store.DirectoryPeopleQuery{Location: &store.DirectoryLocationFilter{Locality: "Toronto"}})
	require.NoError(t, err)
	require.Len(t, page.People, 1)
	require.Len(t, page.People[0].LocationMatches, 1)
	m := page.People[0].LocationMatches[0]
	assert.True(t, m.Conflicting)
	assert.Equal(t, "dated", m.Presence)
}
