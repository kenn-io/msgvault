package store_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestSavedContactPhone(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	const phone = "+12025550143"
	person, err := f.Store.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Dana Kim", Phones: []store.PersonCreateContact{{Value: phone}}})
	require.NoError(t, err)
	id, err := f.Store.EnsureParticipantByPhone(ctx, phone, "Dana", "imessage")
	require.NoError(t, err)
	require.NoError(t, f.Store.CompleteSync(f.StartSync(), ""))
	assertSavedOwner(t, f.Store, id, person.ID)
	profile, err := f.Store.GetPersonProfileContext(ctx, person.ID)
	require.NoError(t, err)
	require.Len(t, profile.ContactPoints, 1)
	require.NoError(t, f.Store.SupersedePersonContactPointContext(ctx, person.ID, profile.ContactPoints[0].Envelope.ID, nil))
	owner, err := f.Store.PersonForParticipantsContext(ctx, []int64{id})
	require.NoError(t, err)
	assert.Nil(t, owner)
}

func assertSavedOwner(t *testing.T, st *store.Store, id, owner int64) {
	t.Helper()
	p, err := st.PersonForParticipantsContext(t.Context(), []int64{id})
	require.NoError(t, err)
	require.NotNil(t, p)
	assert.Equal(t, owner, p.ID)
}

func TestSavedContactUnmatched(t *testing.T) {
	for _, scenario := range []string{"shared", "formatted", "referenced", "removed", "short"} {
		t.Run(scenario, func(t *testing.T) {
			f := storetest.New(t)
			ctx := t.Context()
			phone := "+12025550143"
			p, err := f.Store.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Dana Kim"})
			require.NoError(t, err)
			envelope := store.ValueEnvelopeInput{Source: store.ProvenanceUser}
			if scenario == "referenced" {
				ref := "example-import"
				envelope = store.ValueEnvelopeInput{Source: store.ProvenanceEnrichment, SourceRef: &ref}
			}
			point, err := f.Store.AddPersonContactPointContext(ctx, p.ID, store.PersonContactPointInput{AddressKind: store.ContactAddressPhone, OriginalValue: phone, Envelope: envelope})
			require.NoError(t, err)
			switch scenario {
			case "shared":
				curatedContact(f, store.ContactAddressPhone, phone)
			case "formatted":
				telegramCuratedPhone(f, store.ContactAddressPhone, "+1 202 555 0143")
			case "removed":
				require.NoError(t, f.Store.SupersedePersonContactPointContext(ctx, p.ID, point.Envelope.ID, nil))
			case "short":
				phone = "+123"
			}
			id, err := f.Store.EnsurePhoneParticipantContext(ctx, phone, "Dana")
			require.NoError(t, err)
			require.NoError(t, f.Store.CompleteSync(f.StartSync(), ""))
			owner, err := f.Store.PersonForParticipantsContext(ctx, []int64{id})
			require.NoError(t, err)
			assert.Nil(t, owner)
			if scenario == "formatted" {
				_, created, err := f.Store.CreatePersonFromParticipantWithDisplayNameContext(ctx, id, nil)
				require.NoError(t, err)
				assert.True(t, created)
			}
		})
	}
}

func TestSavedContactPromote(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	const email = "dana@example.com"
	id, err := f.Store.EnsureParticipantContext(ctx, email, "Dana", "example.com")
	require.NoError(t, err)
	owner := curatedContact(f, store.ContactAddressEmail, email)
	name := "New Name"
	p, created, err := f.Store.CreatePersonFromParticipantWithDisplayNameContext(ctx, id, &name)
	require.NoError(t, err)
	assert.False(t, created)
	assert.Equal(t, owner, p.ID)
	require.NotNil(t, p.DisplayName)
	assert.Equal(t, "Existing Example", *p.DisplayName)
	assertSavedOwner(t, f.Store, id, owner)
}

func TestSavedContactEmail(t *testing.T) {
	f := storetest.New(t)
	st := f.Store
	ctx := t.Context()
	p, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Dana Kim"})
	require.NoError(t, err)
	const email = "DANA@example.com"
	point, err := st.AddPersonContactPointContext(ctx, p.ID, store.PersonContactPointInput{AddressKind: store.ContactAddressEmail, OriginalValue: strings.ToLower(email), Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceEnrichment}})
	require.NoError(t, err)
	batch, err := st.EnsureParticipantsBatch(ctx, []mime.Address{{Email: email, Domain: "example.com"}})
	require.NoError(t, err)
	require.NoError(t, st.CompleteSyncAndUpdateSourceCursorContext(ctx, f.StartSync(), f.Source.ID, "cursor"))
	assertSavedOwner(t, st, batch[email], p.ID)
	person, err := st.GetPersonContext(ctx, p.ID)
	require.NoError(t, err)
	_, err = st.ApplyPersonProfilePatchContext(ctx, p.ID, person.Revision, store.PersonProfilePatch{
		ContactPoints: &store.PersonContactPointPatch{Supersede: []int64{point.Envelope.ID}, Add: []store.PersonContactPointInput{{
			AddressKind: store.ContactAddressEmail, OriginalValue: "corrected@example.com", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		}}},
	})
	require.NoError(t, err)
	owner, err := st.PersonForParticipantsContext(ctx, []int64{batch[email]})
	require.NoError(t, err)
	assert.Nil(t, owner)
}

func TestSavedContactRetryAndUnrelatedUnlink(t *testing.T) {
	f := storetest.New(t)
	st, ctx := f.Store, t.Context()
	id := f.EnsureParticipant("first@example.com", "Dana", "example.com")
	person, _, err := st.CreatePersonFromParticipantWithDisplayNameContext(ctx, id, nil)
	require.NoError(t, err)
	_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{AddressKind: store.ContactAddressEmail, OriginalValue: "second@example.com", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser}})
	require.NoError(t, err)
	second := f.EnsureParticipant("second@example.com", "Dana", "example.com")
	// Force the first attach to fail after sync has committed.
	_, err = st.DB().ExecContext(ctx, "ALTER TABLE person_participants RENAME COLUMN match_owned TO unavailable")
	require.NoError(t, err)
	require.NoError(t, st.CompleteSync(f.StartSync(), ""))
	owner, err := st.PersonForParticipantsContext(ctx, []int64{second})
	require.NoError(t, err)
	assert.Nil(t, owner)
	_, err = st.DB().ExecContext(ctx, "ALTER TABLE person_participants RENAME COLUMN unavailable TO match_owned")
	require.NoError(t, err)
	require.NoError(t, st.CompleteSync(f.StartSync(), ""))
	assertSavedOwner(t, st, second, person.ID)
	left := f.EnsureParticipant("left@example.com", "Left", "example.com")
	right := f.EnsureParticipant("right@example.com", "Right", "example.com")
	candidate := upsertPairCandidate(t, st, left, right, store.IdentityMatchStableProviderID)
	_, _, err = st.AcceptIdentityMatchCandidateContext(ctx, candidate.ID, "system", new("stable provider ID"))
	require.NoError(t, err)
	_, err = st.DecideIdentityMatchCandidateContext(ctx, candidate.ID, store.IdentityMatchStateRejected, "user", new("different people"))
	require.NoError(t, err)
	assertSavedOwner(t, st, second, person.ID)
}

func TestSavedContactOwnershipChanges(t *testing.T) {
	for _, change := range []string{"shared", "reject", "remove", "linked before sync"} {
		t.Run(change, func(t *testing.T) {
			f := storetest.New(t)
			st, ctx := f.Store, t.Context()
			const phone = "+12025550143"
			p, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Dana", Phones: []store.PersonCreateContact{{Value: phone}}})
			require.NoError(t, err)
			id, err := st.EnsureParticipantByPhone(ctx, phone, "Dana", "imessage")
			require.NoError(t, err)
			email := f.EnsureParticipant("dana@example.com", "Dana", "example.com")
			if change != "linked before sync" {
				require.NoError(t, st.CompleteSync(f.StartSync(), ""))
				assertSavedOwner(t, st, id, p.ID)
			}
			unbound := func(id int64) {
				t.Helper()
				owner, err := st.PersonForParticipantsContext(ctx, []int64{id})
				require.NoError(t, err)
				assert.Nil(t, owner)
			}
			if change == "shared" {
				curatedContact(f, store.ContactAddressPhone, phone)
				unbound(id)
				return
			}
			candidate := upsertPairCandidate(t, st, id, email, store.IdentityMatchStableProviderID)
			_, _, err = st.AcceptIdentityMatchCandidateContext(ctx, candidate.ID, "system", new("stable provider ID"))
			require.NoError(t, err)
			if change == "linked before sync" {
				require.NoError(t, st.CompleteSync(f.StartSync(), ""))
			}
			assertSavedOwner(t, st, id, p.ID)
			assertSavedOwner(t, st, email, p.ID)
			switch change {
			case "reject":
				_, err = st.DecideIdentityMatchCandidateContext(ctx, candidate.ID, store.IdentityMatchStateRejected, "user", new("different people"))
				require.NoError(t, err)
				assertSavedOwner(t, st, id, p.ID)
				unbound(email)
			case "remove":
				profile, err := st.GetPersonProfileContext(ctx, p.ID)
				require.NoError(t, err)
				require.NoError(t, st.SupersedePersonContactPointContext(ctx, p.ID, profile.ContactPoints[0].Envelope.ID, nil))
				unbound(id)
				unbound(email)
			}
		})
	}
}
