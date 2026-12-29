package store_test

import (
	"testing"

	"go.kenn.io/msgvault/internal/testutil/storetest"

	Assert "github.com/stretchr/testify/assert"   //nolint:importas // Keep constructors available in nested assertion scopes.
	Require "github.com/stretchr/testify/require" //nolint:importas // Keep constructors available in nested assertion scopes.
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/carddavfixture"
)

func TestCardDAVParticipantBindingCandidateOwnership(t *testing.T) {
	t.Run("automatic membership", func(t *testing.T) {
		for _, mode := range []string{"system", "user", "stale-system"} {
			t.Run(mode, func(t *testing.T) {
				assert := Assert.New(t)
				require := Require.New(t)
				st, account, book := storetest.NewCardDAVStore(t)
				a, err := st.EnsureParticipant("alex@example.test", "Alex Example", "example.test")
				require.NoError(err)
				b, err := st.EnsureParticipant("other@example.test", "Other Example", "example.test")
				require.NoError(err)
				card := carddavfixture.RemoteResource(book.CanonicalURL+"candidate.vcf", "candidate-card", "Alex Example", "alex@example.test", "one")
				carddavfixture.ApplyParticipantBindingCards(t, st, account, book, card)
				candidate, _, err := st.UpsertIdentityMatchCandidateContext(t.Context(), store.IdentityMatchCandidateInput{LeftKind: store.IdentityMatchParticipant, LeftID: a, RightKind: store.IdentityMatchParticipant, RightID: b, Basis: store.IdentityMatchStableProviderID, NormalizedValue: new("synthetic-provider-id"), State: store.IdentityMatchStateCandidate, Source: store.ProvenanceUser})
				require.NoError(err)
				switch mode {
				case "system", "user":
					_, _, err = st.AcceptIdentityMatchCandidateContext(t.Context(), candidate.ID, mode, nil)
					require.NoError(err)
				case "stale-system":
					stale, err := st.DecideIdentityMatchCandidateContext(t.Context(), candidate.ID, store.IdentityMatchStateAccepted, "system", nil)
					require.NoError(err)
					_, err = st.DecideIdentityMatchCandidateContext(t.Context(), candidate.ID, store.IdentityMatchStateAccepted, "user", nil)
					require.NoError(err)
					require.NoError(st.ApplyAcceptedIdentityMatchSnapshotForTest(t.Context(), stale, "system"))
				}
				automatic := mode == "system"
				assert.Equal(automatic, carddavfixture.BindingOwned(t, st, a))
				assert.Equal(automatic, carddavfixture.BindingOwned(t, st, b))
			})
		}
	})
	t.Run("mixed membership", func(t *testing.T) {
		for _, actor := range []string{"system", "user"} {
			t.Run(actor, func(t *testing.T) {
				assert := Assert.New(t)
				require := Require.New(t)
				st, account, book := storetest.NewCardDAVStore(t)
				a, err := st.EnsureParticipant("alex@example.test", "Alex Example", "example.test")
				require.NoError(err)
				other, err := st.EnsureParticipant("work@example.test", "Alex Example", "example.test")
				require.NoError(err)
				_, err = st.LinkParticipants(a, other)
				require.NoError(err)
				person, _, err := st.CreatePersonFromParticipant(a)
				require.NoError(err)
				_, err = st.UnlinkParticipants(a, other)
				require.NoError(err)
				b, err := st.EnsureParticipant("alias@example.test", "Alex Example", "example.test")
				require.NoError(err)
				card := carddavfixture.RemoteResource(book.CanonicalURL+"mixed-ownership.vcf", person.VCardUID, "Alex Example", "alex@example.test", "one")
				card.RemoteBody = []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:" + person.VCardUID + "\r\nFN:Alex Example\r\nEMAIL:alex@example.test\r\nEMAIL:alias@example.test\r\nEND:VCARD\r\n")
				card.Emails = []string{"alex@example.test", "alias@example.test"}
				carddavfixture.ApplyParticipantBindingCards(t, st, account, book, card)
				assert.Equal(person.ID, carddavfixture.BindingCardPerson(t, st, book, card.Href).ID)
				assert.False(carddavfixture.BindingOwned(t, st, a))
				require.True(carddavfixture.BindingOwned(t, st, b))

				candidate, _, err := st.UpsertIdentityMatchCandidateContext(t.Context(), store.IdentityMatchCandidateInput{
					LeftKind: store.IdentityMatchParticipant, LeftID: a,
					RightKind: store.IdentityMatchParticipant, RightID: b,
					Basis: store.IdentityMatchStableProviderID, NormalizedValue: new("synthetic-provider-id"),
					State: store.IdentityMatchStateCandidate, Source: store.ProvenanceArchiveObservation,
				})
				require.NoError(err)
				_, _, err = st.AcceptIdentityMatchCandidateContext(t.Context(), candidate.ID, actor, nil)
				require.NoError(err)
				assert.False(carddavfixture.BindingOwned(t, st, a))
				assert.Equal(actor == "system", carddavfixture.BindingOwned(t, st, b))

				result, err := st.ReconcileCardDAVParticipantBindingsContext(t.Context(), store.CardDAVParticipantBindingOptions{Undo: true})
				require.NoError(err)
				if actor == "system" {
					assert.Equal(1, result.ParticipantsUnbound)
					assert.True(storetest.LinkedPair(t, st, a, b))
					assert.ElementsMatch([]int64{a, other}, carddavfixture.BindingCardPerson(t, st, book, card.Href).ParticipantIDs)
				} else {
					assert.Zero(result.ParticipantsUnbound)
					assert.ElementsMatch([]int64{a, b, other}, carddavfixture.BindingCardPerson(t, st, book, card.Href).ParticipantIDs)
				}
				shared, err := st.ProfilePeersContext(t.Context(), []int64{b})
				require.NoError(err)
				assert.Equal([]int64{other}, shared[b], "the linked alias represents a profile shared with the work address")
			})
		}
	})
}
