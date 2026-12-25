// Package subsettest holds subset-copy tests that need only the store's
// exported API.
package subsettest

import (
	"database/sql"
	"path/filepath"
	"testing"

	_ "github.com/mattn/go-sqlite3"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/subsetfixture"
)

func subsetPersonDefinition(slug string) store.AttributeDefinitionInput {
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

type subsetPersonMergeFixture struct {
	mergeID, sourcePersonID int64
	absorbedUID             string
}

func seedSubsetPersonMerge(
	t *testing.T, sourcePath string, missingSplitParticipant bool,
) subsetPersonMergeFixture {
	t.Helper()
	require := require.New(t)
	ctx := t.Context()
	st, err := store.Open(sourcePath)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(st.Close()) })
	participantID := int64(3)
	if missingSplitParticipant {
		created, err := st.EnsureParticipant(
			"subset-merge-hidden@example.com", "Hidden", "example.com")
		require.NoError(err)
		participantID = created
	}
	_, err = st.LinkParticipants(2, participantID)
	require.NoError(err)
	survivor, _, err := st.CreatePersonFromParticipant(1)
	require.NoError(err)
	absorbed, _, err := st.CreatePersonFromParticipant(2)
	require.NoError(err)
	_, err = st.AddPersonNameContext(ctx, absorbed.ID, store.PersonNameInput{
		NameKind: store.PersonNameFormatted, Formatted: new("Subset Absorbed"),
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	for personID, value := range map[int64]string{
		survivor.ID: "email", absorbed.ID: "chat",
	} {
		_, err = st.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
			PersonID: personID, DefinitionSlug: store.AttributeSlugPrimaryChannel,
			Value:  store.AttributeValue{Type: store.AttributeValueText, Text: &value},
			Source: store.ProvenanceUser,
		})
		require.NoError(err)
	}
	survivor, err = st.GetPersonContext(ctx, survivor.ID)
	require.NoError(err)
	absorbed, err = st.GetPersonContext(ctx, absorbed.ID)
	require.NoError(err)
	merged, err := st.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: survivor.Revision,
		ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey:           "subset-person-merge", Actor: "test",
	})
	require.NoError(err)
	split, err := st.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
		SourcePersonID: merged.Person.ID, MergeID: merged.Merge.ID,
		ParticipantIDs:         []int64{participantID},
		ExpectedSourceRevision: merged.Person.Revision,
		IdempotencyKey:         "subset-person-split", Actor: "test",
	})
	require.NoError(err)
	return subsetPersonMergeFixture{
		mergeID: merged.Merge.ID, sourcePersonID: split.SourcePerson.ID,
		absorbedUID: absorbed.VCardUID,
	}
}

func TestSubsetCompletePersonMergePacket(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	sourceDir := t.TempDir()
	destinationDir := filepath.Join(t.TempDir(), "subset")
	sourcePath := createTestSourceDB(t, sourceDir)
	fixture := seedSubsetPersonMerge(t, sourcePath, false)
	source, err := store.Open(sourcePath)
	require.NoError(err)
	sourceIdentityRevision, err := source.IdentityRevision()
	require.NoError(err)
	require.NoError(source.Close())
	_, err = store.CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, 4, store.CopySubsetOptions{
		IncludeIdentity: true, IncludeProfiles: true,
		IncludeAttributes: true, IncludeVCardResources: true,
	})
	require.NoError(err)
	destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(destination.Close()) })
	destinationIdentityRevision, err := destination.IdentityRevision()
	require.NoError(err)
	assert.Positive(sourceIdentityRevision)
	assert.Equal(sourceIdentityRevision, destinationIdentityRevision)
	detail, err := destination.GetPersonMergeContext(ctx, fixture.mergeID)
	require.NoError(err)
	assert.Len(detail.Participants, 3)
	assert.NotEmpty(detail.Rows)
	assert.Len(detail.Splits, 1)
	assert.Len(detail.ReviewCandidates, 1)
	snapshot, err := destination.GetPersonMergeSnapshotContext(
		ctx, fixture.mergeID)
	require.NoError(err)
	assert.NotEmpty(snapshot.JSON)
	alias, err := destination.ResolveRetiredPersonUIDContext(
		t.Context(), fixture.absorbedUID)
	require.NoError(err)
	require.NotNil(alias.SurvivingPersonID)
	assert.Equal(fixture.sourcePersonID, *alias.SurvivingPersonID)
}

func TestSubsetIncludesFullySplitPersonMergePacket(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	sourcePath := createTestSourceDB(t, t.TempDir())
	source, err := store.Open(sourcePath)
	require.NoError(err)
	survivor, _, err := source.CreatePersonFromParticipant(1)
	require.NoError(err)
	absorbed, _, err := source.CreatePersonFromParticipant(2)
	require.NoError(err)
	merged, err := source.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: survivor.Revision,
		ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey:           "subset-closed-merge", Actor: "test",
	})
	require.NoError(err)
	split, err := source.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
		SourcePersonID: merged.Person.ID, MergeID: merged.Merge.ID,
		ParticipantIDs:         absorbed.ParticipantIDs,
		ExpectedSourceRevision: merged.Person.Revision,
		IdempotencyKey:         "subset-close-merge", Actor: "test",
	})
	require.NoError(err)
	require.True(split.ExactReversal)
	require.NoError(source.Close())

	destinationDir := filepath.Join(t.TempDir(), "subset")
	copyResult, err := store.CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, 4, store.CopySubsetOptions{
		IncludeIdentity: true, IncludeProfiles: true,
		IncludeAttributes: true, IncludeVCardResources: true,
	})
	require.NoError(err)
	assert.Equal(int64(1), copyResult.PersonMergePackets)
	assert.Zero(copyResult.OmittedPersonMergePackets)

	destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(destination.Close()) })
	detail, err := destination.GetPersonMergeContext(ctx, merged.Merge.ID)
	require.NoError(err)
	assert.Nil(detail.Merge.CurrentPersonID)
	assert.Len(detail.Splits, 1)
	_, err = destination.GetPersonContext(ctx, split.SourcePerson.ID)
	require.NoError(err)
	_, err = destination.GetPersonContext(ctx, split.NewPerson.ID)
	require.NoError(err)
}

func TestSubsetPersonMergePacketCanSplitAfterNewPersonCreation(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	sourcePath := createTestSourceDB(t, t.TempDir())
	source, err := store.Open(sourcePath)
	require.NoError(err)
	survivor, _, err := source.CreatePersonFromParticipant(1)
	require.NoError(err)
	absorbed, _, err := source.CreatePersonFromParticipant(2)
	require.NoError(err)
	merged, err := source.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: survivor.Revision,
		ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey:           "subset-roundtrip-merge", Actor: "test",
	})
	require.NoError(err)
	historicalAbsorbedID := absorbed.ID
	require.NoError(source.Close())

	destinationDir := filepath.Join(t.TempDir(), "subset")
	copyResult, err := store.CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, 4, store.CopySubsetOptions{
		IncludeIdentity: true, IncludeProfiles: true,
		IncludeAttributes: true, IncludeVCardResources: true,
	})
	require.NoError(err)
	assert.Equal(int64(1), copyResult.PersonMergePackets)
	assert.Zero(copyResult.OmittedPersonMergePackets)
	destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(destination.Close()) })

	unrelatedParticipant, err := destination.EnsureParticipant(
		"subset-roundtrip-unrelated@example.com", "Unrelated", "example.com")
	require.NoError(err)
	unrelated, created, err := destination.CreatePersonFromParticipantContext(
		ctx, unrelatedParticipant)
	require.NoError(err)
	require.True(created)
	assert.Greater(unrelated.ID, historicalAbsorbedID,
		"new profiles must not reuse IDs embedded in imported merge lineage")
	current, err := destination.GetPersonContext(ctx, merged.Person.ID)
	require.NoError(err)
	split, err := destination.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
		SourcePersonID: current.ID, MergeID: merged.Merge.ID,
		ParticipantIDs:         absorbed.ParticipantIDs,
		ExpectedSourceRevision: current.Revision,
		IdempotencyKey:         "subset-roundtrip-split", Actor: "test",
	})
	require.NoError(err)
	assert.True(split.ExactReversal)
	assert.Contains(split.NewPerson.ParticipantIDs, int64(2))
}

func TestSubsetPersonMergePacketReservesRestorableRowIDs(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	sourcePath := createTestSourceDB(t, t.TempDir())
	source, err := store.Open(sourcePath)
	require.NoError(err)
	survivor, _, err := source.CreatePersonFromParticipant(1)
	require.NoError(err)
	absorbed, _, err := source.CreatePersonFromParticipant(2)
	require.NoError(err)
	other, _, err := source.CreatePersonFromParticipant(3)
	require.NoError(err)
	historical, err := source.AddPersonRelationshipContext(ctx, store.PersonRelationshipInput{
		SourcePersonID: survivor.ID, TargetPersonID: absorbed.ID, TypeSlug: "friend",
		Source: store.ProvenanceUser, Actor: "test",
	})
	require.NoError(err)
	survivor, err = source.GetPersonContext(ctx, survivor.ID)
	require.NoError(err)
	absorbed, err = source.GetPersonContext(ctx, absorbed.ID)
	require.NoError(err)
	merged, err := source.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: survivor.Revision,
		ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey:           "subset-row-id-merge", Actor: "test",
	})
	require.NoError(err)
	require.NoError(source.Close())

	destinationDir := filepath.Join(t.TempDir(), "subset")
	copyResult, err := store.CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, 4, store.CopySubsetOptions{
		IncludeIdentity: true, IncludeProfiles: true,
		IncludeAttributes: true, IncludeVCardResources: true,
	})
	require.NoError(err)
	assert.Equal(int64(1), copyResult.PersonMergePackets)
	destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(destination.Close()) })

	current, err := destination.GetPersonContext(ctx, merged.Person.ID)
	require.NoError(err)
	created, err := destination.AddPersonRelationshipContext(ctx, store.PersonRelationshipInput{
		SourcePersonID: current.ID, TargetPersonID: other.ID, TypeSlug: "friend",
		Source: store.ProvenanceUser, Actor: "test",
	})
	require.NoError(err)
	assert.Greater(created.ID, historical.ID,
		"new rows must not reuse IDs embedded in imported merge snapshots")
	current, err = destination.GetPersonContext(ctx, current.ID)
	require.NoError(err)
	split, err := destination.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
		SourcePersonID: current.ID, MergeID: merged.Merge.ID,
		ParticipantIDs:         absorbed.ParticipantIDs,
		ExpectedSourceRevision: current.Revision,
		IdempotencyKey:         "subset-row-id-split", Actor: "test",
	})
	require.NoError(err)
	restored, err := destination.GetPersonRelationshipContext(ctx, historical.ID)
	require.NoError(err)
	assert.ElementsMatch([]int64{split.SourcePerson.ID, split.NewPerson.ID},
		[]int64{restored.SourcePersonID, restored.TargetPersonID})
}

func TestSubsetCorruptPersonMergeSnapshotIsReported(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	sourcePath := createTestSourceDB(t, t.TempDir())
	source, err := store.Open(sourcePath)
	require.NoError(err)
	survivor, _, err := source.CreatePersonFromParticipant(1)
	require.NoError(err)
	absorbed, _, err := source.CreatePersonFromParticipant(2)
	require.NoError(err)
	merged, err := source.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: survivor.Revision,
		ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey:           "subset-corrupt-merge", Actor: "test",
	})
	require.NoError(err)
	_, err = source.DB().ExecContext(ctx, source.Rebind(
		`UPDATE person_merges SET snapshot_blob = ? WHERE id = ?`),
		[]byte("corrupt"), merged.Merge.ID)
	require.NoError(err)
	require.NoError(source.Close())

	_, err = store.CopySubsetWithOptions(t.Context(), sourcePath, filepath.Join(t.TempDir(), "subset"), 4,
		store.CopySubsetOptions{
			IncludeIdentity: true, IncludeProfiles: true,
			IncludeAttributes: true, IncludeVCardResources: true,
		})
	require.ErrorIs(err, store.ErrPersonMergeSnapshotCorrupt)
}

func TestSubsetPersonMergePacketWithAbsorbedTrackingIsComplete(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	sourcePath := createTestSourceDB(t, t.TempDir())
	source, err := store.Open(sourcePath)
	require.NoError(err)
	survivor, _, err := source.CreatePersonFromParticipant(1)
	require.NoError(err)
	absorbed, _, err := source.CreatePersonFromParticipant(2)
	require.NoError(err)
	_, err = source.SetPersonTrackingContext(ctx, absorbed.ID, true)
	require.NoError(err)
	merged, err := source.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: survivor.Revision,
		ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey:           "subset-absorbed-tracking", Actor: "test",
	})
	require.NoError(err)
	require.NoError(source.Close())

	destinationDir := filepath.Join(t.TempDir(), "subset")
	_, err = store.CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, 4, store.CopySubsetOptions{
		IncludeIdentity: true, IncludeProfiles: true,
		IncludeAttributes: true, IncludeVCardResources: true,
	})
	require.NoError(err)
	destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(destination.Close()) })
	_, err = destination.GetPersonMergeContext(ctx, merged.Merge.ID)
	require.NoError(err)
	tracking, err := destination.GetPersonTrackingContext(ctx, merged.Person.ID)
	require.NoError(err)
	require.True(tracking.Tracked)
}

func TestSubsetPersonMergePacketWithAbsorbedSplitResultIsOmitted(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	sourcePath := createTestSourceDB(t, t.TempDir())
	first := seedSubsetPersonMerge(t, sourcePath, false)
	source, err := store.Open(sourcePath)
	require.NoError(err)
	detail, err := source.GetPersonMergeContext(ctx, first.mergeID)
	require.NoError(err)
	require.Len(detail.Splits, 1)
	survivor, err := source.GetPersonContext(ctx, first.sourcePersonID)
	require.NoError(err)
	absorbed, err := source.GetPersonContext(ctx, detail.Splits[0].NewPersonID)
	require.NoError(err)
	_, err = source.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: survivor.Revision,
		ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey:           "subset-absorbed-split-result", Actor: "test",
	})
	require.NoError(err)
	require.NoError(source.Close())

	destinationDir := filepath.Join(t.TempDir(), "subset")
	_, err = store.CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, 4, store.CopySubsetOptions{
		IncludeIdentity: true, IncludeProfiles: true,
		IncludeAttributes: true, IncludeVCardResources: true,
	})
	require.NoError(err)
	destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(destination.Close()) })
	_, err = destination.GetPersonMergeContext(ctx, first.mergeID)
	require.ErrorIs(err, store.ErrPersonMergeNotFound)
	var danglingSplits int
	require.NoError(destination.DB().QueryRowContext(ctx, `SELECT COUNT(*)
		FROM person_splits split_record
		LEFT JOIN persons source_person ON source_person.id = split_record.source_person_id
		LEFT JOIN persons new_person ON new_person.id = split_record.new_person_id
		WHERE source_person.id IS NULL OR new_person.id IS NULL`).Scan(&danglingSplits))
	assert.Zero(danglingSplits)
}

func TestSubsetPersonMergePacketWithRemappedDefinitionIsOmitted(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	ctx := t.Context()
	sourcePath := createTestSourceDB(t, t.TempDir())
	source, err := store.Open(sourcePath)
	require.NoError(err)
	survivor, _, err := source.CreatePersonFromParticipant(1)
	require.NoError(err)
	absorbed, _, err := source.CreatePersonFromParticipant(2)
	require.NoError(err)
	definitionInput := subsetPersonDefinition("merge_remapped_definition")
	definition, err := source.CreateAttributeDefinitionContext(ctx, definitionInput)
	require.NoError(err)
	_, err = source.DB().ExecContext(ctx,
		`UPDATE attribute_definitions SET id = 4242 WHERE id = ?`, definition.ID)
	require.NoError(err)
	for personID, value := range map[int64]string{
		survivor.ID: "survivor", absorbed.ID: "absorbed",
	} {
		_, err = source.SetPersonAttributeValueContext(ctx, store.PersonAttributeValueInput{
			PersonID: personID, DefinitionSlug: definitionInput.Slug,
			Value:  store.AttributeValue{Type: store.AttributeValueText, Text: &value},
			Source: store.ProvenanceUser,
		})
		require.NoError(err)
	}
	survivor, err = source.GetPersonContext(ctx, survivor.ID)
	require.NoError(err)
	absorbed, err = source.GetPersonContext(ctx, absorbed.ID)
	require.NoError(err)
	merged, err := source.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: survivor.Revision,
		ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey:           "subset-remapped-definition", Actor: "test",
	})
	require.NoError(err)
	require.Len(merged.ReviewCandidates, 1)
	require.NoError(source.Close())

	destinationDir := filepath.Join(t.TempDir(), "subset")
	_, err = store.CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, 4, store.CopySubsetOptions{
		IncludeIdentity: true, IncludeProfiles: true,
		IncludeAttributes: true, IncludeVCardResources: true,
	})
	require.NoError(err)
	destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(destination.Close()) })
	var mergeCount, candidateCount int
	require.NoError(destination.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM person_merges`).Scan(&mergeCount))
	require.NoError(destination.DB().QueryRowContext(ctx,
		`SELECT COUNT(*) FROM person_merge_review_candidates`).Scan(&candidateCount))
	assert.Zero(mergeCount)
	assert.Zero(candidateCount)
	copiedDefinition, err := destination.GetAttributeDefinitionBySlugContext(
		ctx, store.AttributeObjectPerson, definitionInput.Slug)
	require.NoError(err)
	assert.NotEqual(int64(4242), copiedDefinition.ID)
}

func TestSubsetPersonMergePacketWithRemappedRelationshipTypeIsOmitted(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	sourcePath := createTestSourceDB(t, t.TempDir())
	source, err := store.Open(sourcePath)
	require.NoError(err)
	survivor, _, err := source.CreatePersonFromParticipant(1)
	require.NoError(err)
	absorbed, _, err := source.CreatePersonFromParticipant(2)
	require.NoError(err)
	other, _, err := source.CreatePersonFromParticipant(3)
	require.NoError(err)
	relationshipType, err := source.CreateRelationshipTypeContext(ctx,
		store.RelationshipTypeInput{
			Slug: "subset-remapped-relationship", ForwardLabel: "knows",
			ReverseLabel: "known by",
		})
	require.NoError(err)
	_, err = source.DB().ExecContext(ctx,
		`UPDATE relationship_types SET id = 4242 WHERE id = ?`, relationshipType.ID)
	require.NoError(err)
	_, err = source.AddPersonRelationshipContext(ctx, store.PersonRelationshipInput{
		SourcePersonID: absorbed.ID, TargetPersonID: other.ID,
		TypeSlug: relationshipType.Slug, Source: store.ProvenanceUser, Actor: "test",
	})
	require.NoError(err)
	survivor, err = source.GetPersonContext(ctx, survivor.ID)
	require.NoError(err)
	absorbed, err = source.GetPersonContext(ctx, absorbed.ID)
	require.NoError(err)
	merged, err := source.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: survivor.Revision,
		ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey:           "subset-remapped-relationship", Actor: "test",
	})
	require.NoError(err)
	require.NoError(source.Close())

	destinationDir := filepath.Join(t.TempDir(), "subset")
	_, err = store.CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, 4, store.CopySubsetOptions{
		IncludeIdentity: true, IncludeProfiles: true,
		IncludeAttributes: true, IncludeVCardResources: true,
	})
	require.NoError(err)
	destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(destination.Close()) })
	copiedType, err := destination.GetRelationshipTypeBySlugContext(ctx, relationshipType.Slug)
	require.NoError(err)
	require.NotEqual(int64(4242), copiedType.ID)
	_, err = destination.GetPersonMergeContext(ctx, merged.Merge.ID)
	require.ErrorIs(err, store.ErrPersonMergeNotFound)
}

func TestSubsetPersonMergePacketWithRemappedOrganizationDefinitionIsOmitted(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	sourcePath := createTestSourceDB(t, t.TempDir())
	source, err := store.Open(sourcePath)
	require.NoError(err)
	survivor, _, err := source.CreatePersonFromParticipant(1)
	require.NoError(err)
	absorbed, _, err := source.CreatePersonFromParticipant(2)
	require.NoError(err)
	organization, err := source.CreateOrganizationContext(ctx, store.OrganizationInput{
		Name: "Remapped Definition Org", Kind: store.OrganizationKindCompany,
	})
	require.NoError(err)
	definitionInput := subsetPersonDefinition("merge_remapped_org_definition")
	definitionInput.ObjectType = store.AttributeObjectOrganization
	definitionInput.ValueType = store.AttributeValueRecordReference
	definitionInput.FieldType = store.AttributeFieldPerson
	definitionInput.RecordTarget = new("person")
	definition, err := source.CreateAttributeDefinitionContext(ctx, definitionInput)
	require.NoError(err)
	_, err = source.DB().ExecContext(ctx,
		`UPDATE attribute_definitions SET id = 4242 WHERE id = ?`, definition.ID)
	require.NoError(err)
	_, err = source.SetOrganizationAttributeValueContext(ctx, store.OrganizationAttributeValueInput{
		OrganizationID: organization.ID, DefinitionSlug: definitionInput.Slug,
		Value: store.AttributeValue{
			Type: store.AttributeValueRecordReference, RecordType: new("person"),
			RecordID: &absorbed.ID,
		},
		Source: store.ProvenanceUser,
	})
	require.NoError(err)
	_, err = source.AddEmploymentContext(ctx, store.EmploymentInput{
		PersonID: survivor.ID, OrganizationID: organization.ID,
		Title: new("Engineer"), Source: store.ProvenanceUser,
	})
	require.NoError(err)
	survivor, err = source.GetPersonContext(ctx, survivor.ID)
	require.NoError(err)
	absorbed, err = source.GetPersonContext(ctx, absorbed.ID)
	require.NoError(err)
	merged, err := source.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: survivor.Revision,
		ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey:           "subset-remapped-org-definition", Actor: "test",
	})
	require.NoError(err)
	require.NoError(source.Close())

	destinationDir := filepath.Join(t.TempDir(), "subset")
	_, err = store.CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, 4, store.CopySubsetOptions{
		IncludeIdentity: true, IncludeProfiles: true,
		IncludeAttributes: true, IncludeVCardResources: true,
	})
	require.NoError(err)
	destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(destination.Close()) })
	copiedDefinition, err := destination.GetAttributeDefinitionBySlugContext(
		ctx, store.AttributeObjectOrganization, definitionInput.Slug)
	require.NoError(err)
	require.NotEqual(int64(4242), copiedDefinition.ID)
	_, err = destination.GetPersonMergeContext(ctx, merged.Merge.ID)
	require.ErrorIs(err, store.ErrPersonMergeNotFound)
}

func TestSubsetPersonMergePacketWithRemappedServiceIsOmitted(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	sourcePath := createTestSourceDB(t, t.TempDir())
	source, err := store.Open(sourcePath)
	require.NoError(err)
	var sourceServiceID int64
	require.NoError(source.DB().QueryRowContext(ctx,
		`SELECT id FROM communication_services WHERE slug = 'whatsapp'`).Scan(&sourceServiceID))
	_, err = source.DB().ExecContext(ctx, `UPDATE communication_services
		SET slug = 'subset-merge-custom-chat', display_label = 'Subset Merge Custom Chat',
		    normalization = 'lower', is_system = FALSE
		WHERE id = ?`, sourceServiceID)
	require.NoError(err)
	survivor, _, err := source.CreatePersonFromParticipant(1)
	require.NoError(err)
	absorbed, _, err := source.CreatePersonFromParticipant(2)
	require.NoError(err)
	serviceSlug := "subset-merge-custom-chat"
	_, err = source.AddPersonContactPointContext(ctx, absorbed.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressUsername, ServiceSlug: &serviceSlug,
		OriginalValue: "absorbed-user",
		Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	survivor, err = source.GetPersonContext(ctx, survivor.ID)
	require.NoError(err)
	absorbed, err = source.GetPersonContext(ctx, absorbed.ID)
	require.NoError(err)
	merged, err := source.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: survivor.Revision,
		ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey:           "subset-remapped-service", Actor: "test",
	})
	require.NoError(err)
	require.NoError(source.Close())

	destinationDir := filepath.Join(t.TempDir(), "subset")
	_, err = store.CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, 4, store.CopySubsetOptions{
		IncludeIdentity: true, IncludeProfiles: true,
		IncludeAttributes: true, IncludeVCardResources: true,
	})
	require.NoError(err)
	destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(destination.Close()) })
	copiedService, err := destination.ResolveCommunicationServiceContext(ctx, serviceSlug)
	require.NoError(err)
	require.NotEqual(sourceServiceID, copiedService.ID)
	_, err = destination.GetPersonMergeContext(ctx, merged.Merge.ID)
	require.ErrorIs(err, store.ErrPersonMergeNotFound)
}

func TestSubsetIncompletePersonMergePacketIsOmitted(t *testing.T) {
	require := require.New(t)
	sourceDir := t.TempDir()
	destinationDir := filepath.Join(t.TempDir(), "subset")
	sourcePath := createTestSourceDB(t, sourceDir)
	fixture := seedSubsetPersonMerge(t, sourcePath, true)
	_, err := store.CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, 4, store.CopySubsetOptions{
		IncludeIdentity: true, IncludeProfiles: true,
		IncludeAttributes: true, IncludeVCardResources: true,
	})
	require.NoError(err)
	destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(destination.Close()) })
	_, err = destination.GetPersonContext(t.Context(), fixture.sourcePersonID)
	require.NoError(err)
	for _, table := range []string{
		"person_merges", "person_merge_participants", "person_merge_rows",
		"person_merge_review_candidates", "person_splits",
	} {
		var count int
		require.NoError(destination.DB().QueryRowContext(
			t.Context(),
			`SELECT COUNT(*) FROM `+table).Scan(&count))
		assert.Zero(t, count, table)
	}
	_, err = destination.ResolveRetiredPersonUIDContext(
		t.Context(), fixture.absorbedUID)
	assert.ErrorIs(t, err, store.ErrPersonUIDAliasNotFound)
}

func TestSubsetMergeAliasIsOmittedWithoutAttributes(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	sourcePath := createTestSourceDB(t, t.TempDir())
	fixture := seedSubsetPersonMerge(t, sourcePath, false)
	destinationDir := filepath.Join(t.TempDir(), "subset")
	result, err := store.CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, 4, store.CopySubsetOptions{
		IncludeIdentity: true, IncludeProfiles: true, IncludeVCardResources: true,
	})
	require.NoError(err)
	assert.Zero(t, result.PersonMergePackets)
	assert.Equal(t, int64(1), result.OmittedPersonMergePackets)
	destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(destination.Close()) })

	_, err = destination.GetPersonMergeContext(ctx, fixture.mergeID)
	require.ErrorIs(err, store.ErrPersonMergeNotFound)
	_, err = destination.ResolveRetiredPersonUIDContext(ctx, fixture.absorbedUID)
	require.ErrorIs(err, store.ErrPersonUIDAliasNotFound,
		"a merge-created alias must not outlive its omitted lineage packet")
}

func TestSubsetPersonMergePacketWithMissingRelationshipDependencyIsOmitted(t *testing.T) {
	require := require.New(t)
	sourceDir := t.TempDir()
	destinationDir := filepath.Join(t.TempDir(), "subset")
	sourcePath := createTestSourceDB(t, sourceDir)
	ctx := t.Context()
	st, err := store.Open(sourcePath)
	require.NoError(err)
	hiddenParticipant, err := st.EnsureParticipant(
		"subset-merge-outside@example.com", "Outside", "example.com")
	require.NoError(err)
	hidden, _, err := st.CreatePersonFromParticipant(hiddenParticipant)
	require.NoError(err)
	absorbed, _, err := st.CreatePersonFromParticipant(2)
	require.NoError(err)
	_, err = st.AddPersonRelationshipContext(ctx, store.PersonRelationshipInput{
		SourcePersonID: absorbed.ID, TargetPersonID: hidden.ID, TypeSlug: "friend",
		Source: store.ProvenanceUser, Actor: "test",
	})
	require.NoError(err)
	survivor, _, err := st.CreatePersonFromParticipant(1)
	require.NoError(err)
	survivor, err = st.GetPersonContext(ctx, survivor.ID)
	require.NoError(err)
	absorbed, err = st.GetPersonContext(ctx, absorbed.ID)
	require.NoError(err)
	merged, err := st.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: survivor.Revision,
		ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey:           "subset-missing-relationship", Actor: "test",
	})
	require.NoError(err)
	absorbedUID := absorbed.VCardUID
	require.NoError(st.Close())

	_, err = store.CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, 4, store.CopySubsetOptions{
		IncludeIdentity: true, IncludeProfiles: true,
		IncludeAttributes: true, IncludeVCardResources: true,
	})
	require.NoError(err)
	destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(destination.Close()) })
	_, err = destination.GetPersonMergeContext(ctx, merged.Merge.ID)
	require.ErrorIs(err, store.ErrPersonMergeNotFound)
	_, err = destination.ResolveRetiredPersonUIDContext(ctx, absorbedUID)
	require.ErrorIs(err, store.ErrPersonUIDAliasNotFound)
}

func TestSubsetPersonMergePacketWithUnchangedHiddenRelationshipIsOmitted(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	sourcePath := createTestSourceDB(t, t.TempDir())
	source, err := store.Open(sourcePath)
	require.NoError(err)
	hiddenParticipant, err := source.EnsureParticipant(
		"subset-unchanged-hidden@example.com", "Hidden", "example.com")
	require.NoError(err)
	hidden, _, err := source.CreatePersonFromParticipant(hiddenParticipant)
	require.NoError(err)
	survivor, _, err := source.CreatePersonFromParticipant(1)
	require.NoError(err)
	absorbed, _, err := source.CreatePersonFromParticipant(2)
	require.NoError(err)
	_, err = source.AddPersonRelationshipContext(ctx, store.PersonRelationshipInput{
		SourcePersonID: survivor.ID, TargetPersonID: hidden.ID, TypeSlug: "acquaintance",
		Source: store.ProvenanceUser, Actor: "test",
	})
	require.NoError(err)
	survivor, err = source.GetPersonContext(ctx, survivor.ID)
	require.NoError(err)
	absorbed, err = source.GetPersonContext(ctx, absorbed.ID)
	require.NoError(err)
	merged, err := source.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: survivor.Revision,
		ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey:           "subset-unchanged-hidden-relationship", Actor: "test",
	})
	require.NoError(err)
	require.NoError(source.Close())

	destinationDir := filepath.Join(t.TempDir(), "subset")
	_, err = store.CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, 4, store.CopySubsetOptions{
		IncludeIdentity: true, IncludeProfiles: true,
		IncludeAttributes: true, IncludeVCardResources: true,
	})
	require.NoError(err)
	destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(destination.Close()) })
	_, err = destination.GetPersonMergeContext(ctx, merged.Merge.ID)
	require.ErrorIs(err, store.ErrPersonMergeNotFound)
}

func TestSubsetPersonMergePacketWithMissingRelationshipReviewDependencyIsOmitted(t *testing.T) {
	for _, dependency := range []string{"matched_person", "accepted_relationship"} {
		t.Run(dependency, func(t *testing.T) {
			require := require.New(t)
			ctx := t.Context()
			sourcePath := createTestSourceDB(t, t.TempDir())
			source, err := store.Open(sourcePath)
			require.NoError(err)
			hiddenParticipantA, err := source.EnsureParticipant(
				"subset-review-hidden-a@example.com", "Hidden A", "example.com")
			require.NoError(err)
			hiddenParticipantB, err := source.EnsureParticipant(
				"subset-review-hidden-b@example.com", "Hidden B", "example.com")
			require.NoError(err)
			hiddenA, _, err := source.CreatePersonFromParticipant(hiddenParticipantA)
			require.NoError(err)
			hiddenB, _, err := source.CreatePersonFromParticipant(hiddenParticipantB)
			require.NoError(err)
			survivor, _, err := source.CreatePersonFromParticipant(1)
			require.NoError(err)
			absorbed, _, err := source.CreatePersonFromParticipant(2)
			require.NoError(err)

			var matchedPersonID, acceptedRelationshipID sql.NullInt64
			switch dependency {
			case "matched_person":
				matchedPersonID = sql.NullInt64{Int64: hiddenA.ID, Valid: true}
			case "accepted_relationship":
				edge, err := source.AddPersonRelationshipContext(ctx, store.PersonRelationshipInput{
					SourcePersonID: hiddenA.ID, TargetPersonID: hiddenB.ID,
					TypeSlug: "friend", Source: store.ProvenanceUser, Actor: "test",
				})
				require.NoError(err)
				acceptedRelationshipID = sql.NullInt64{Int64: edge.ID, Valid: true}
			}
			_, err = source.DB().ExecContext(ctx, `INSERT INTO person_relationship_reviews (
				person_id, raw_related_value, raw_related_type, value_kind,
				matched_person_id, accepted_relationship_id, source
			) VALUES (?, ?, 'friend', 'text', ?, ?, 'system')`,
				absorbed.ID, dependency, matchedPersonID, acceptedRelationshipID)
			require.NoError(err)
			survivor, err = source.GetPersonContext(ctx, survivor.ID)
			require.NoError(err)
			absorbed, err = source.GetPersonContext(ctx, absorbed.ID)
			require.NoError(err)
			merged, err := source.MergePersonsContext(ctx, store.PersonMergeRequest{
				SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
				ExpectedSurvivorRevision: survivor.Revision,
				ExpectedAbsorbedRevision: absorbed.Revision,
				IdempotencyKey:           "subset-review-" + dependency, Actor: "test",
			})
			require.NoError(err)
			require.NoError(source.Close())

			destinationDir := filepath.Join(t.TempDir(), "subset")
			_, err = store.CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, 4, store.CopySubsetOptions{
				IncludeIdentity: true, IncludeProfiles: true,
				IncludeAttributes: true, IncludeVCardResources: true,
			})
			require.NoError(err)
			destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
			require.NoError(err)
			t.Cleanup(func() { require.NoError(destination.Close()) })
			_, err = destination.GetPersonMergeContext(ctx, merged.Merge.ID)
			require.ErrorIs(err, store.ErrPersonMergeNotFound)
		})
	}
}

func TestSubsetPersonMergePacketWithOmittedPriorMergeIsOmitted(t *testing.T) {
	require := require.New(t)
	sourceDir := t.TempDir()
	destinationDir := filepath.Join(t.TempDir(), "subset")
	sourcePath := createTestSourceDB(t, sourceDir)
	first := seedSubsetPersonMerge(t, sourcePath, true)
	ctx := t.Context()
	st, err := store.Open(sourcePath)
	require.NoError(err)
	current, err := st.GetPersonContext(ctx, first.sourcePersonID)
	require.NoError(err)
	third, _, err := st.CreatePersonFromParticipant(3)
	require.NoError(err)
	current, err = st.GetPersonContext(ctx, current.ID)
	require.NoError(err)
	third, err = st.GetPersonContext(ctx, third.ID)
	require.NoError(err)
	second, err := st.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: third.ID, AbsorbedID: current.ID,
		ExpectedSurvivorRevision: third.Revision,
		ExpectedAbsorbedRevision: current.Revision,
		IdempotencyKey:           "subset-dependent-merge", Actor: "test",
	})
	require.NoError(err)
	_, err = st.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
		SourcePersonID: second.Person.ID, MergeID: second.Merge.ID,
		ParticipantIDs:         current.ParticipantIDs,
		ExpectedSourceRevision: second.Person.Revision,
		IdempotencyKey:         "subset-dependent-split", Actor: "test",
	})
	require.NoError(err)
	require.NoError(st.Close())

	_, err = store.CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, 4, store.CopySubsetOptions{
		IncludeIdentity: true, IncludeProfiles: true,
		IncludeAttributes: true, IncludeVCardResources: true,
	})
	require.NoError(err)
	destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(destination.Close()) })
	for _, mergeID := range []int64{first.mergeID, second.Merge.ID} {
		_, err = destination.GetPersonMergeContext(ctx, mergeID)
		assert.ErrorIs(t, err, store.ErrPersonMergeNotFound)
	}
}

func TestSubsetPersonMergePacketWithOmittedSplitOwnerIsOmitted(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	sourcePath := createTestSourceDB(t, t.TempDir())
	source, err := store.Open(sourcePath)
	require.NoError(err)
	extraAbsorbedParticipant, err := source.EnsureParticipant(
		"subset-split-extra@example.com", "Extra", "example.com")
	require.NoError(err)
	_, err = source.DB().ExecContext(ctx, `INSERT INTO message_recipients
		(message_id, participant_id, recipient_type) VALUES (1, ?, 'cc')`,
		extraAbsorbedParticipant)
	require.NoError(err)
	_, err = source.LinkParticipants(3, extraAbsorbedParticipant)
	require.NoError(err)
	hiddenParticipant, err := source.EnsureParticipant(
		"subset-split-hidden@example.com", "Hidden", "example.com")
	require.NoError(err)
	hidden, _, err := source.CreatePersonFromParticipant(hiddenParticipant)
	require.NoError(err)
	outerSurvivor, _, err := source.CreatePersonFromParticipant(1)
	require.NoError(err)
	innerSurvivor, _, err := source.CreatePersonFromParticipant(2)
	require.NoError(err)
	innerAbsorbed, _, err := source.CreatePersonFromParticipant(3)
	require.NoError(err)
	_, err = source.AddPersonRelationshipContext(ctx, store.PersonRelationshipInput{
		SourcePersonID: outerSurvivor.ID, TargetPersonID: hidden.ID,
		TypeSlug: "friend", Source: store.ProvenanceUser, Actor: "test",
	})
	require.NoError(err)
	outerSurvivor, err = source.GetPersonContext(ctx, outerSurvivor.ID)
	require.NoError(err)
	innerMerge, err := source.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: innerSurvivor.ID, AbsorbedID: innerAbsorbed.ID,
		ExpectedSurvivorRevision: innerSurvivor.Revision,
		ExpectedAbsorbedRevision: innerAbsorbed.Revision,
		IdempotencyKey:           "subset-split-inner-merge", Actor: "test",
	})
	require.NoError(err)
	outerMerge, err := source.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: outerSurvivor.ID, AbsorbedID: innerMerge.Person.ID,
		ExpectedSurvivorRevision: outerSurvivor.Revision,
		ExpectedAbsorbedRevision: innerMerge.Person.Revision,
		IdempotencyKey:           "subset-split-outer-merge", Actor: "test",
	})
	require.NoError(err)
	_, err = source.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
		SourcePersonID: outerMerge.Person.ID, MergeID: outerMerge.Merge.ID,
		ParticipantIDs:         innerAbsorbed.ParticipantIDs,
		ExpectedSourceRevision: outerMerge.Person.Revision,
		IdempotencyKey:         "subset-split-outer-partial", Actor: "test",
	})
	require.NoError(err)
	require.NoError(source.Close())

	destinationDir := filepath.Join(t.TempDir(), "subset")
	result, err := store.CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, 4, store.CopySubsetOptions{
		IncludeIdentity: true, IncludeProfiles: true,
		IncludeAttributes: true, IncludeVCardResources: true,
	})
	require.NoError(err)
	assert.Equal(t, int64(2), result.OmittedPersonMergePackets)
	destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(destination.Close()) })
	for _, mergeID := range []int64{innerMerge.Merge.ID, outerMerge.Merge.ID} {
		_, err = destination.GetPersonMergeContext(ctx, mergeID)
		require.ErrorIs(err, store.ErrPersonMergeNotFound)
	}
}

func TestSubsetPersonMergePacketsPruneAliasDependenciesToFixedPoint(t *testing.T) {
	require := require.New(t)
	ctx := t.Context()
	sourcePath := createTestSourceDB(t, t.TempDir())
	first := seedSubsetPersonMerge(t, sourcePath, true)
	source, err := store.Open(sourcePath)
	require.NoError(err)
	survivor, err := source.GetPersonContext(ctx, first.sourcePersonID)
	require.NoError(err)
	absorbed, _, err := source.CreatePersonFromParticipant(3)
	require.NoError(err)
	absorbedUID := absorbed.VCardUID
	second, err := source.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: survivor.Revision,
		ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey:           "subset-alias-dependent-merge", Actor: "test",
	})
	require.NoError(err)
	require.NoError(source.Close())

	destinationDir := filepath.Join(t.TempDir(), "subset")
	_, err = store.CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, 4, store.CopySubsetOptions{
		IncludeIdentity: true, IncludeProfiles: true,
		IncludeAttributes: true, IncludeVCardResources: true,
	})
	require.NoError(err)
	destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(destination.Close()) })
	for _, mergeID := range []int64{first.mergeID, second.Merge.ID} {
		_, err = destination.GetPersonMergeContext(ctx, mergeID)
		require.ErrorIs(err, store.ErrPersonMergeNotFound)
	}
	for _, retiredUID := range []string{first.absorbedUID, absorbedUID} {
		_, err = destination.ResolveRetiredPersonUIDContext(ctx, retiredUID)
		require.ErrorIs(err, store.ErrPersonUIDAliasNotFound)
	}
}

func createTestSourceDB(t *testing.T, dir string) string {
	t.Helper()
	dbPath := filepath.Join(dir, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	_ = st.Close()
	subsetfixture.Seed(t, dbPath, 4)
	return dbPath
}
