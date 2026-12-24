package store_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestWithdrawnMatchReleasesOnlyMembersThatItAdded(t *testing.T) {
	type fixture struct {
		st                *store.Store
		saved, other      int64
		source, candidate int64
		person            *store.Person
	}
	accept := func(t *testing.T, f *fixture, by string) {
		t.Helper()
		_, _, err := f.st.AcceptIdentityMatchCandidateContext(t.Context(), f.candidate, by, nil)
		require.NoError(t, err)
	}
	removeSource := func(t *testing.T, f *fixture) {
		t.Helper()
		require.NoError(t, f.st.RemoveSource(f.source))
	}
	for _, tc := range []struct {
		name           string
		change         func(*testing.T, *fixture)
		linked, member bool
	}{
		{"source removed", removeSource, false, false},
		{"source removed by the daemon", func(t *testing.T, f *fixture) {
			t.Helper()
			_, _, err := f.st.RemoveSourceSerialized(t.Context(), f.source)
			require.NoError(t, err)
		}, false, false},
		{"match rejected", func(t *testing.T, f *fixture) {
			t.Helper()
			_, err := f.st.DecideIdentityMatchCandidateContext(t.Context(), f.candidate, store.IdentityMatchStateRejected, "user", nil)
			require.NoError(t, err)
		}, false, false},
		{"confirmed by the user", func(t *testing.T, f *fixture) {
			t.Helper()
			accept(t, f, "user")
			removeSource(t, f)
		}, true, true},
		{"also linked by the user", func(t *testing.T, f *fixture) {
			t.Helper()
			_, err := f.st.LinkParticipants(f.saved, f.other)
			require.NoError(t, err)
			removeSource(t, f)
		}, true, true},
		{"saved again with both contacts", func(t *testing.T, f *fixture) {
			t.Helper()
			_, _, err := f.st.CreatePersonFromParticipant(f.saved)
			require.NoError(t, err)
			removeSource(t, f)
		}, false, true},
		{"unlinked by the user", func(t *testing.T, f *fixture) {
			t.Helper()
			_, err := f.st.UnlinkParticipants(f.saved, f.other)
			require.NoError(t, err)
			removeSource(t, f)
		}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fixture{st: storetest.New(t).Store}
			source, err := f.st.GetOrCreateSource("gmail", "me@example.com")
			require.NoError(t, err)
			f.source = source.ID
			f.saved, err = f.st.EnsureParticipantByIdentifier("beeper", "@one:beeper.local", "Alice")
			require.NoError(t, err)
			f.other, err = f.st.EnsureParticipantByIdentifier("beeper", "@two:beeper.local", "Alice")
			require.NoError(t, err)
			f.person, _, err = f.st.CreatePersonFromParticipant(f.saved)
			require.NoError(t, err)
			candidate, _, err := f.st.UpsertIdentityMatchCandidateContext(t.Context(), store.IdentityMatchCandidateInput{
				LeftKind: store.IdentityMatchParticipant, LeftID: f.saved, RightKind: store.IdentityMatchParticipant, RightID: f.other,
				Basis: store.IdentityMatchStableProviderID, NormalizedValue: new("beeper:@alice"), SourceID: &f.source,
				State: store.IdentityMatchStateCandidate, Source: store.ProvenanceArchiveObservation,
			})
			require.NoError(t, err)
			f.candidate = candidate.ID
			accept(t, f, "system")
			person, err := f.st.GetPerson(f.person.ID)
			require.NoError(t, err)
			require.Equal(t, []int64{f.saved, f.other}, person.ParticipantIDs)
			before := person.Revision

			tc.change(t, f)
			assert.Equal(t, tc.linked, linkedPair(t, f.st, f.saved, f.other))
			person, err = f.st.GetPerson(f.person.ID)
			require.NoError(t, err)
			if tc.member {
				assert.Equal(t, []int64{f.saved, f.other}, person.ParticipantIDs)
				return
			}
			assert.Equal(t, []int64{f.saved}, person.ParticipantIDs)
			assert.Greater(t, person.Revision, before, "readers of the person notice the change")
		})
	}
}
