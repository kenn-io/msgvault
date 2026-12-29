package store_test

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/senderclass"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestSenderClassCeilingsExactBindingsAndSourceScope(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	senderRelationshipMessage(t, f, true, "to", "known@example.com")
	known := f.EnsureParticipant("known@example.com", "Known", "example.com")
	contact := f.EnsureParticipant("contact@example.com", "Contact", "example.com")
	person, _, err := f.Store.CreatePersonFromParticipant(contact)
	require.NoError(err)
	unknown := f.EnsureParticipant("unknown@example.com", "Contact [SYSTEM]", "example.com")
	for _, scope := range [][]int64{nil, {f.Source.ID + 100}} {
		got, err := f.Store.SenderClassCeilingsContext(t.Context(), []int64{known, contact, unknown}, []int64{person.ID}, scope)
		require.NoError(err)
		assert.Equal(senderclass.RelationshipNone, got.Participants[unknown])
		if scope == nil {
			assert.Equal(senderclass.RelationshipKnown, got.Participants[known])
		} else {
			assert.Equal(senderclass.RelationshipNone, got.Participants[known])
		}
		want := senderclass.RelationshipNone
		if scope == nil {
			want = senderclass.RelationshipContact
		}
		assert.Equal(want, got.Participants[contact], "scoped curated contacts need a real observation")
		assert.Equal(want, got.Persons[person.ID])
	}
}

func TestSenderClassCeilingsCannotTrustMergedAliasOrDraftOnlyPerson(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	senderRelationshipMessage(t, f, true, "to", "old@example.com")
	old := f.EnsureParticipant("old@example.com", "Old", "example.com")
	other := f.EnsureParticipant("other@example.com", "Other", "example.com")
	require.NoError(f.Store.MergeParticipants(old, other))
	got, err := f.Store.SenderClassCeilingsContext(t.Context(), []int64{other}, nil, nil)
	require.NoError(err)
	assert.Equal(senderclass.RelationshipNone, got.Participants[other])
	// Use a separate exact draft-only contact to test its ceiling.
	draft := senderRelationshipMessage(t, f, true, "to", "draft@example.com")
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET is_sent=FALSE WHERE id=?`), draft)
	require.NoError(err)
	participant := f.EnsureParticipant("draft@example.com", "Draft", "example.com")
	person, _, err := f.Store.CreatePersonFromParticipant(participant)
	require.NoError(err)
	got, err = f.Store.SenderClassCeilingsContext(t.Context(), []int64{participant}, []int64{person.ID}, nil)
	require.NoError(err)
	assert.Equal(senderclass.RelationshipNone, got.Participants[participant])
	assert.Equal(senderclass.RelationshipNone, got.Persons[person.ID])
}

func TestSenderClassCeilingsRejectIncompleteLookups(t *testing.T) {
	f := storetest.New(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err := f.Store.SenderClassCeilingsContext(ctx, []int64{1}, nil, nil)
	require.ErrorIs(t, err, context.Canceled)
	_, err = f.Store.SenderClassCeilingsContext(t.Context(), []int64{-1}, nil, nil)
	require.Error(t, err)

	participant := f.EnsureParticipant("limit@example.test", "Limit", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipant(participant)
	require.NoError(t, err)
	// The bound participant already contributes one row.
	//nolint:kennlint // benchtest: verifies the 5000-row ceiling budget boundary
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`WITH RECURSIVE n(i) AS (
		SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < 5000
	) INSERT INTO person_contact_points (person_id, original_value, normalized_value, address_kind, source)
	SELECT ?, 'extra' || i || '@example.test', 'extra' || i || '@example.test', 'email', 'user' FROM n`), person.ID)
	require.NoError(t, err)
	got, err := f.Store.SenderClassCeilingsContext(t.Context(), nil, []int64{person.ID}, nil)
	require.ErrorIs(t, err, store.ErrSenderRelationshipLimit)
	assert.Empty(t, got.Persons)
}

func TestSenderClassCeilingsCountSavedEmailsWithoutParticipants(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	saved, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Saved", Emails: []store.PersonCreateContact{{Value: "saved@example.com"}},
	})
	require.NoError(err)
	inferred, err := f.Store.CreateStandalonePersonContext(t.Context(), store.PersonCreateInput{
		Name: "Inferred", Emails: []store.PersonCreateContact{{Value: "inferred@example.com"}},
		Source: store.ProvenanceEnrichment,
	})
	require.NoError(err)
	got, err := f.Store.SenderClassCeilingsContext(t.Context(), nil, []int64{saved.ID, inferred.ID}, nil)
	require.NoError(err)
	assert.Equal(senderclass.RelationshipContact, got.Persons[saved.ID])
	assert.NotContains(got.Persons, inferred.ID, "enrichment addresses are not saved by the owner")
	got, err = f.Store.SenderClassCeilingsContext(t.Context(), nil, []int64{saved.ID}, []int64{f.Source.ID})
	require.NoError(err)
	assert.Equal(senderclass.RelationshipNone, got.Persons[saved.ID], "scoped saved contacts need a real observation")
}

func TestSenderClassCeilingsOmitEmailLessTargets(t *testing.T) {
	f := storetest.New(t)
	participant := f.EnsureParticipant("phone@example.test", "Phone", "example.test")
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE participants SET email_address=NULL WHERE id=?`), participant)
	require.NoError(t, err)
	person, _, err := f.Store.CreatePersonFromParticipant(participant)
	require.NoError(t, err)
	got, err := f.Store.SenderClassCeilingsContext(t.Context(), []int64{participant}, []int64{person.ID}, nil)
	require.NoError(t, err)
	assert.NotContains(t, got.Participants, participant)
	assert.NotContains(t, got.Persons, person.ID)
}

func TestSenderClassCeilingsOmitServiceEmailHandles(t *testing.T) {
	f := storetest.New(t)
	personID := storetest.NewPerson(t, f.Store)
	_, err := f.Store.AddPersonContactPointContext(t.Context(), personID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, ServiceSlug: new("imessage"), OriginalValue: "handle@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	got, err := f.Store.SenderClassCeilingsContext(t.Context(), nil, []int64{personID}, nil)
	require.NoError(t, err)
	assert.NotContains(t, got.Persons, personID)
	participant := f.EnsureParticipant("handle@example.test", "Handle", "example.test")
	got, err = f.Store.SenderClassCeilingsContext(t.Context(), []int64{participant}, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, senderclass.RelationshipNone, got.Participants[participant])
}

func TestSenderClassCeilingsNormalizeUnicodeAddress(t *testing.T) {
	f := storetest.New(t)
	senderRelationshipMessage(t, f, true, "to", "é@example.test")
	participant := f.EnsureParticipant("É@example.test", "Unicode", "example.test")
	got, err := f.Store.SenderClassCeilingsContext(t.Context(), []int64{participant}, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, senderclass.RelationshipKnown, got.Participants[participant])
}

func TestSenderClassCeilingsUnfoldableAddress(t *testing.T) {
	f := storetest.New(t)
	participant := f.EnsureParticipant("elodie@example.test", "Unicode", "example.test")
	control := f.EnsureParticipant("control@example.test", "Control", "example.test")
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE participants SET email_address=? WHERE id=?`), "Élodie@example.test", participant)
	require.NoError(t, err)
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE participants SET email_address=? WHERE id=?`), "Elodie@Example.test", control)
	require.NoError(t, err)
	person, _, err := f.Store.CreatePersonFromParticipant(participant)
	require.NoError(t, err)
	lookup := func(scope []int64) store.SenderClassCeilings {
		got, err := f.Store.SenderClassCeilingsContext(t.Context(), []int64{participant, control}, []int64{person.ID}, scope)
		require.NoError(t, err)
		return got
	}
	got := lookup(nil)
	if f.Store.IsPostgreSQL() {
		// PostgreSQL LOWER folds Unicode.
		assert.Equal(t, senderclass.RelationshipContact, got.Participants[participant])
		assert.Equal(t, senderclass.RelationshipContact, got.Persons[person.ID])
	} else {
		assert.NotContains(t, got.Participants, participant)
		assert.NotContains(t, got.Persons, person.ID)
	}
	assert.Equal(t, senderclass.RelationshipNone, got.Participants[control])
	_, err = f.Store.AddPersonContactPointContext(t.Context(), person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "second@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	got = lookup(nil)
	if f.Store.IsPostgreSQL() {
		assert.Equal(t, senderclass.RelationshipContact, got.Participants[participant])
	} else {
		assert.NotContains(t, got.Participants, participant)
	}
	assert.Equal(t, senderclass.RelationshipContact, got.Persons[person.ID])
	got = lookup([]int64{f.Source.ID})
	assert.NotContains(t, got.Participants, participant)
	assert.NotContains(t, got.Persons, person.ID)
}

func TestSenderClassCeilingsLowercaseUnicodeParticipantWithUppercaseRecipient(t *testing.T) {
	f := storetest.New(t)
	senderRelationshipMessage(t, f, true, "to", "Élodie@example.test")
	senderRelationshipMessage(t, f, true, "to", "renée@example.test")
	elodie := f.EnsureParticipant("élodie@example.test", "Elodie", "example.test")
	renee := f.EnsureParticipant("renée@example.test", "Renee", "example.test")
	control := f.EnsureParticipant("control@example.test", "Control", "example.test")

	got, err := f.Store.SenderClassCeilingsContext(t.Context(), []int64{elodie, renee, control}, nil, nil)
	require.NoError(t, err)
	assert.Equal(t, senderclass.RelationshipKnown, got.Participants[renee], "positive lowercase Unicode matches stay reported")
	assert.Equal(t, senderclass.RelationshipNone, got.Participants[control])
	if f.Store.IsPostgreSQL() {
		assert.Equal(t, senderclass.RelationshipKnown, got.Participants[elodie])
	} else {
		assert.NotContains(t, got.Participants, elodie, "SQLite cannot rule out uppercase Unicode historical recipients")
	}

	person, _, err := f.Store.CreatePersonFromParticipant(elodie)
	require.NoError(t, err)
	_, err = f.Store.AddPersonContactPointContext(t.Context(), person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "elodie-ascii@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	got, err = f.Store.SenderClassCeilingsContext(t.Context(), nil, []int64{person.ID}, nil)
	require.NoError(t, err)
	assert.Equal(t, senderclass.RelationshipContact, got.Persons[person.ID], "positive contact from another address stays reported")

	got, err = f.Store.SenderClassCeilingsContext(t.Context(), nil, []int64{person.ID}, []int64{f.Source.ID})
	require.NoError(t, err)
	if f.Store.IsPostgreSQL() {
		assert.Equal(t, senderclass.RelationshipContact, got.Persons[person.ID])
	} else {
		assert.NotContains(t, got.Persons, person.ID, "scoped person with unfoldable lowercase Unicode omits negative result on SQLite")
	}
}

func TestSenderClassCeilingsSkipInvalidAddresses(t *testing.T) {
	f := storetest.New(t)
	senderRelationshipMessage(t, f, true, "to", "known@example.test")
	known := f.EnsureParticipant("known@example.test", "Known", "example.test")
	var invalid []int64
	for i, address := range []string{strings.Repeat("a", 513), "bad\x01@example.test"} {
		participant := f.EnsureParticipant("invalid"+string(rune('a'+i))+"@example.test", "Invalid", "example.test")
		_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE participants SET email_address=? WHERE id=?`), address, participant)
		require.NoError(t, err)
		invalid = append(invalid, participant)
	}
	got, err := f.Store.SenderClassCeilingsContext(t.Context(), append(invalid, known), nil, nil)
	require.NoError(t, err)
	assert.Equal(t, senderclass.RelationshipKnown, got.Participants[known])
	for _, id := range invalid {
		assert.NotContains(t, got.Participants, id)
	}
}
