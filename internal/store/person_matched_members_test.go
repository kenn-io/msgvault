package store_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/carddavfixture"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestWithdrawnMatchReleasesOnlyMembersThatItAdded(t *testing.T) {
	shared := testutil.NewTestStore(t)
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
			// Another match of the account makes the cleanup run.
			first, err := f.st.EnsureParticipantByIdentifier("beeper", "@three:beeper.local", "Bob")
			require.NoError(t, err)
			second, err := f.st.EnsureParticipantByIdentifier("beeper", "@four:beeper.local", "Bob")
			require.NoError(t, err)
			candidate, _, err := f.st.UpsertIdentityMatchCandidateContext(t.Context(), store.IdentityMatchCandidateInput{
				LeftKind: store.IdentityMatchParticipant, LeftID: first, RightKind: store.IdentityMatchParticipant, RightID: second,
				Basis: store.IdentityMatchStableProviderID, NormalizedValue: new("beeper:@bob"), SourceID: &f.source,
				State: store.IdentityMatchStateCandidate, Source: store.ProvenanceArchiveObservation,
			})
			require.NoError(t, err)
			_, _, err = f.st.AcceptIdentityMatchCandidateContext(t.Context(), candidate.ID, "system", nil)
			require.NoError(t, err)
			removeSource(t, f)
			require.False(t, storetest.LinkedPair(t, f.st, first, second), "test setup: the cleanup withdrew a link")
		}, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fixture{st: emptiedFixture(t, shared).Store}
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
			assert.Equal(t, tc.linked, storetest.LinkedPair(t, f.st, f.saved, f.other))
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

func TestMergedContactTakesOverTheMembershipOfTheOther(t *testing.T) {
	shared := testutil.NewTestStore(t)
	for _, tc := range []struct {
		name string
		// absorbed is merged into survivor, before the match is rejected.
		absorbed, survivor func(saved, matched, outside int64) int64
		want               func(saved, matched, outside int64) []int64
	}{
		{"matched contact into an outside one",
			func(_, matched, _ int64) int64 { return matched }, func(_, _, outside int64) int64 { return outside },
			func(saved, _, _ int64) []int64 { return []int64{saved} }},
		{"saved contact into an outside one",
			func(saved, _, _ int64) int64 { return saved }, func(_, _, outside int64) int64 { return outside },
			func(_, _, outside int64) []int64 { return []int64{outside} }},
		{"outside contact and its link into a matched one",
			func(_, _, outside int64) int64 { return outside }, func(_, matched, _ int64) int64 { return matched },
			func(saved, _, _ int64) []int64 { return []int64{saved} }},
		{"outside contact and its link into the saved one",
			func(_, _, outside int64) int64 { return outside }, func(saved, _, _ int64) int64 { return saved },
			func(saved, _, outside int64) []int64 { return []int64{saved, outside + 1} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := emptiedFixture(t, shared).Store
			ids := make([]int64, 3)
			for i, name := range []string{"@saved", "@matched", "@outside"} {
				var err error
				ids[i], err = st.EnsureParticipantByIdentifier("beeper", name, "Alice")
				require.NoError(t, err)
			}
			saved, matched, outside := ids[0], ids[1], ids[2]
			person, _, err := st.CreatePersonFromParticipant(saved)
			require.NoError(t, err)
			candidate := upsertPairCandidate(t, st, saved, matched, store.IdentityMatchStableProviderID)
			_, _, err = st.AcceptIdentityMatchCandidateContext(t.Context(), candidate.ID, "system", nil)
			require.NoError(t, err)

			if tc.absorbed(saved, matched, outside) == outside {
				friend, err := st.EnsureParticipantByIdentifier("beeper", "@linked", "Alice")
				require.NoError(t, err)
				require.Equal(t, outside+1, friend)
				_, err = st.LinkParticipants(outside, friend)
				require.NoError(t, err)
			}
			require.NoError(t, st.MergeParticipants(tc.absorbed(saved, matched, outside), tc.survivor(saved, matched, outside)))
			_, err = st.DecideIdentityMatchCandidateContext(t.Context(), candidate.ID, store.IdentityMatchStateRejected, "user", nil)
			require.NoError(t, err)
			person, err = st.GetPerson(person.ID)
			require.NoError(t, err)
			assert.Equal(t, tc.want(saved, matched, outside), person.ParticipantIDs)
		})
	}
}

func TestWithdrawnMatchKeepsMembersOnTheCard(t *testing.T) {
	const saved, matched = "EMAIL:alex@example.test", "EMAIL:alias@example.test"
	for _, tc := range []struct {
		name string
		// The addresses on the card before and after the match.
		before, after []string
		// The addresses on the server, if they conflict with the card.
		conflict []string
		member   bool
	}{
		{"on the card before the match", []string{saved, matched}, []string{saved, matched}, nil, true},
		{"on the card after the match", []string{saved}, []string{saved, matched}, nil, true},
		{"not on the card", []string{saved}, []string{saved}, nil, false},
		{"the card has an unreadable address", []string{saved}, []string{saved, "EMAIL;CHARSET=NO-SUCH-CHARSET:x"}, nil, false},
		{"on both versions of a card in conflict", []string{saved}, []string{saved, matched}, []string{matched}, true},
		{"on one version of a card in conflict", []string{saved}, []string{saved, matched}, []string{saved}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st, account, book := storetest.NewCardDAVStore(t)
			var ids []int64
			for _, line := range []string{saved, matched} {
				id, err := st.EnsureParticipant(strings.TrimPrefix(line, "EMAIL:"), "Alex Example", "example.test")
				require.NoError(t, err)
				ids = append(ids, id)
			}
			body := func(lines []string) []byte {
				return []byte("BEGIN:VCARD\r\nVERSION:2.1\r\nUID:card-alex\r\nFN:Alex Example\r\n" + strings.Join(lines, "\r\n") + "\r\nEND:VCARD\r\n")
			}
			var card carddavrecord.RemoteResource
			putCard := func(version string, lines []string) {
				t.Helper()
				card = carddavfixture.RemoteResource(book.CanonicalURL+"alex.vcf", "card-alex", "Alex Example", "alex@example.test", version)
				card.RemoteBody, card.RemoteETag, card.SemanticHash = body(lines), version, "semantic-"+version
				carddavfixture.ApplyParticipantBindingCards(t, st, account, book, card)
			}
			members := func() []int64 {
				t.Helper()
				return carddavfixture.BindingCardPerson(t, st, book, card.Href).ParticipantIDs
			}
			putCard("one", tc.before)
			person, _, err := st.CreatePersonFromParticipant(ids[0])
			require.NoError(t, err)
			candidate := upsertPairCandidate(t, st, ids[0], ids[1], store.IdentityMatchStableProviderID)
			_, _, err = st.AcceptIdentityMatchCandidateContext(t.Context(), candidate.ID, "system", nil)
			require.NoError(t, err)
			putCard("two", tc.after)
			require.ElementsMatch(t, ids, members())
			if tc.conflict != nil {
				carddavfixture.RecordBindingConflict(t, st, book.ID, card, person.ID, body(tc.conflict))
			}

			_, err = st.DecideIdentityMatchCandidateContext(t.Context(), candidate.ID, store.IdentityMatchStateRejected, "user", nil)
			require.NoError(t, err)
			if !tc.member {
				assert.Equal(t, ids[:1], members())
				return
			}
			assert.ElementsMatch(t, ids, members())
			if tc.conflict == nil {
				putCard("three", []string{saved})
				assert.Equal(t, ids[:1], members(), "neither the match nor the card has the contact")
			}
		})
	}
}
