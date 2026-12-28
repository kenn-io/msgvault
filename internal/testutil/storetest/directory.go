package storetest

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

func CreateDirectoryPerson(
	t *testing.T,
	st *store.Store,
	displayName, email, category, contactState, organizationName string,
) *store.Person {
	t.Helper()
	ctx := t.Context()
	participantID, err := st.EnsureParticipantByIdentifier("email", email, displayName)
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipantContext(ctx, participantID)
	require.NoError(t, err)
	person, err = st.UpdatePersonDisplayNameContext(ctx, person.ID, person.Revision, &displayName)
	require.NoError(t, err)
	_, err = st.AddPersonNameContext(ctx, person.ID, store.PersonNameInput{
		NameKind: store.PersonNameFormatted, Formatted: &displayName, OriginalValue: displayName,
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: email,
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	_, err = st.AddPersonCategoryContext(ctx, person.ID, store.PersonCategoryInput{
		OriginalValue: category, Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	organization, err := st.CreateOrganizationContext(ctx, store.OrganizationInput{
		Name: organizationName, Kind: store.OrganizationKindCompany,
	})
	require.NoError(t, err)
	_, err = st.AddEmploymentContext(ctx, store.EmploymentInput{
		PersonID: person.ID, OrganizationID: organization.ID, Source: store.ProvenanceUser,
	})
	require.NoError(t, err)
	if contactState == "active" {
		_, err = st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO person_contact_state (
			person_id, last_contact_at, interaction_count
		) VALUES (?, CURRENT_TIMESTAMP, 1)`), person.ID)
		require.NoError(t, err)
	}
	return person
}

func CreateEnvelopePerson(
	t *testing.T, st *store.Store, email string,
) *store.Person {
	t.Helper()
	participantID, err := st.EnsureParticipant(email, "Test User", "example.com")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipant(participantID)
	require.NoError(t, err)
	return person
}

func DirectoryPersonIDs(people []store.DirectoryPersonSummary) []int64 {
	ids := make([]int64, 0, len(people))
	for _, person := range people {
		ids = append(ids, person.ID)
	}
	return ids
}

// MatrixCuratedContact preserves the case of the supplied Matrix identifier.
func MatrixCuratedContact(f *Fixture, kind store.ContactAddressKind, value string) int64 {
	existing, err := f.Store.CreateStandalonePersonContext(f.T.Context(),
		store.PersonCreateInput{Name: "Existing Example"})
	require.NoError(f.T, err)
	_, err = f.Store.AddPersonContactPointContext(f.T.Context(), existing.ID, store.PersonContactPointInput{
		AddressKind: kind, ServiceSlug: new("matrix"), ScopeKind: new("server"),
		ScopeValue: new("matrix.example.com"), OriginalValue: value,
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(f.T, err)
	return existing.ID
}

func MatrixObservedContact(f *Fixture, kind store.ContactAddressKind, value string) int64 {
	participantID := f.EnsureParticipant("primary@example.org", "Existing Example", "example.org")
	_, err := f.Store.RecordContactObservationContext(f.T.Context(), participantID,
		store.ParticipantContactObservationInput{
			AddressKind: kind, ServiceSlug: new("matrix"), ScopeKind: new("server"),
			ScopeValue: new("matrix.example.com"), OriginalValue: value,
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
		})
	require.NoError(f.T, err)
	return 0
}

func MustOrganization(t *testing.T, st *store.Store, name string) *store.Organization {
	t.Helper()
	organization, err := st.CreateOrganizationContext(t.Context(), store.OrganizationInput{Name: name, Kind: store.OrganizationKindCompany})
	require.NoError(t, err)
	return organization
}

func MustNamedPersonID(t *testing.T, f *Fixture, email, username string) int64 {
	t.Helper()
	participant := f.EnsureParticipant(email, username, "example.com")
	person, _, err := f.Store.CreatePersonFromParticipant(participant)
	require.NoError(t, err)
	_, err = f.Store.UpdatePersonDisplayNameContext(t.Context(), person.ID, person.Revision, &username)
	require.NoError(t, err)
	return person.ID
}

func MustPromotedPerson(ctx context.Context, t *testing.T, st *store.Store, email, name string) *store.Person {
	t.Helper()
	participant, err := st.EnsureParticipantContext(ctx, email, name, "example.com")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipantContext(ctx, participant)
	require.NoError(t, err)
	return person
}

// MustTwoPersonIDs promotes two synthetic participants to durable persons and
// returns their person IDs in creation order.
func MustTwoPersonIDs(t *testing.T, f *Fixture) (int64, int64) {
	t.Helper()
	aliceParticipant := f.EnsureParticipant("alice@example.com", "alice", "example.com")
	bobParticipant := f.EnsureParticipant("bob@example.com", "bob", "example.com")
	alice, _, err := f.Store.CreatePersonFromParticipant(aliceParticipant)
	require.NoError(t, err)
	bob, _, err := f.Store.CreatePersonFromParticipant(bobParticipant)
	require.NoError(t, err)
	return alice.ID, bob.ID
}

func NewPerson(t *testing.T, st *store.Store) int64 {
	t.Helper()
	require := require.New(t)
	participantID, err := st.EnsureParticipantByIdentifier("email", "alice@example.com", "Alice Example")
	require.NoError(err)
	person, _, err := st.CreatePersonFromParticipantContext(t.Context(), participantID)
	require.NoError(err)
	return person.ID
}

func OrganizationTextDefinition(slug string) store.AttributeDefinitionInput {
	input := PersonTextDefinition(slug)
	input.UniversalID = "test-org-" + slug
	input.ObjectType = store.AttributeObjectOrganization
	return input
}

func PartialDate(year, month, day int) store.PartialDate {
	date := store.PartialDate{}
	if year != 0 {
		date.Year = new(year)
	}
	if month != 0 {
		date.Month = new(month)
	}
	if day != 0 {
		date.Day = new(day)
	}
	return date
}

func PersonTextDefinition(slug string) store.AttributeDefinitionInput {
	return store.AttributeDefinitionInput{
		UniversalID: "test-" + slug,
		ObjectType:  store.AttributeObjectPerson,
		Slug:        slug,
		Label:       "Test " + slug,
		ValueType:   store.AttributeValueText,
		FieldType:   store.AttributeFieldText,
		Cardinality: store.AttributeCardinalitySingle,
		Ownership:   store.AttributeOwnershipUser,
		UICreatable: true,
		UIEditable:  true,
		APIMutable:  true,
		IsAudited:   true,
		IsDeletable: true,
	}
}

func TableRowCount(t *testing.T, st *store.Store, table string) int {
	t.Helper()
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(),
		"SELECT COUNT(*) FROM "+table,
	).Scan(&count))
	return count
}

func SetDeliveryRule(t *testing.T, st *store.Store, q store.DeliveryPolicyQuery, policy store.DeliveryPolicy) *store.DeliveryPolicyReceipt {
	t.Helper()
	state, err := st.GetDeliveryPolicyContext(t.Context(), q)
	require.NoError(t, err)
	w := store.DeliveryPolicyWrite{SourceID: q.SourceID, Domain: q.Domain, PersonUID: q.PersonUID, Endpoint: q.Endpoint, ExpectedRevision: state.Revision, Policy: policy, Actor: "owner", Reason: "fixture"}
	if q.PersonUID != "" && q.Endpoint == "" && policy == store.DeliverySendAllowed {
		w.ScopeAcknowledgement = store.DeliveryPersonAllRoutes
	}
	receipt, err := st.SetDeliveryPolicyContext(t.Context(), w)
	require.NoError(t, err)
	return receipt
}
