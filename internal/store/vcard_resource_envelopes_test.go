package store_test

import (
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vcard"
)

func TestVCardResourceEnvelopeRoundTripsExactBodyAndMetadata(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	person := createEnvelopePerson(t, st, "alice@example.com")
	raw := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Alice\r\n" +
		"item1.EMAIL;TYPE=home;X-KEEP=one:alice@example.com\r\n" +
		"item1.X-ABLABEL:Home\r\nEND:VCARD\r\n")
	envelope := parseStoreEnvelope(t, raw, "book", "source-1")
	envelope.CanonicalPersonUID = person.VCardUID

	created, err := st.PutVCardResourceEnvelopeContext(
		t.Context(), store.VCardResourceEnvelopeInput{
			PersonID: person.ID, Envelope: envelope,
		},
	)
	require.NoError(err)
	assert.Equal(int64(1), created.Revision)
	assert.Equal(raw, created.OriginalRawBytes)
	assert.Equal(raw, created.StoredBody)
	assert.Equal(vcard.ContentHash(raw), created.ContentHash)
	assert.Equal(vcard.ETagForBody(raw), created.ETag)
	assert.Equal(envelope.PropertyTree, created.PropertyTree)

	loaded, err := st.GetVCardResourceEnvelopeContext(
		t.Context(), "book", "source-1",
	)
	require.NoError(err)
	assert.Equal(created.ID, loaded.ID)
	assert.Equal(created.PropertyTree, loaded.PropertyTree)
	assert.Equal(created.Residue, loaded.Residue)

	v3, err := st.RenderVCardResourceViewContext(
		t.Context(), "book", "source-1", vcard.Version30,
	)
	require.NoError(err)
	assert.Contains(string(v3), "VERSION:3.0")
	unchanged, err := st.GetVCardResourceEnvelopeContext(
		t.Context(), "book", "source-1",
	)
	require.NoError(err)
	assert.Equal(int64(1), unchanged.Revision)
	assert.Equal(raw, unchanged.StoredBody)
}

func TestVCardResourceUpdatePersistsBodyTreeMappingsAndResidue(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	person := createEnvelopePerson(t, st, "alice@example.com")
	raw := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Alice\r\n" +
		"EMAIL;X-KEEP=opaque:old@example.com\r\n" +
		"X-VENDOR;X-FUTURE=yes:keep\r\nEND:VCARD\r\n")
	envelope := parseStoreEnvelope(t, raw, "book", "mapped")
	email := findStoreProperty(t, envelope.PropertyTree, "EMAIL")
	envelope.NativeMappings = []vcard.NativeMapping{{
		Identity: email.Identity, SourceRef: "book",
		Table: "person_contact_points", RowID: 10, Field: "original_value",
		Kind: vcard.HandlingNative,
	}}
	envelope.Residue = vcard.ResidueWithMappings(
		envelope.PropertyTree, envelope.NativeMappings,
	)
	created, err := st.PutVCardResourceEnvelopeContext(
		t.Context(), store.VCardResourceEnvelopeInput{
			PersonID: person.ID, Envelope: envelope,
		},
	)
	require.NoError(err)

	replacement, err := vcard.NewProperty("", "EMAIL", "new@example.com")
	require.NoError(err)
	merged, err := created.MergeProperties(
		[]vcard.PropertyEdit{{Identity: email.Identity, Property: replacement}},
	)
	require.NoError(err)
	prepared, err := merged.PrepareCanonicalRender()
	require.NoError(err)
	committed, err := st.PutVCardResourceEnvelopeContext(
		t.Context(), store.VCardResourceEnvelopeInput{
			PersonID: person.ID, ExpectedRevision: &created.Revision,
			ProjectionFingerprint: "rendered", Envelope: prepared,
		},
	)
	require.NoError(err)

	assert.Equal(int64(2), committed.Revision)
	assert.Equal("rendered", committed.ProjectionFingerprint)
	assert.Contains(string(committed.StoredBody), "EMAIL;X-KEEP=opaque:new@example.com")
	assert.Contains(string(committed.StoredBody), "X-VENDOR;X-FUTURE=yes:keep")
	assert.Equal(vcard.ContentHash(committed.StoredBody), committed.ContentHash)
	assert.Equal(vcard.ETagForBody(committed.StoredBody), committed.ETag)
	require.Len(committed.NativeMappings, 1)
	assert.Equal(email.Identity, committed.NativeMappings[0].Identity)
	require.Len(committed.Residue, 2)
	assert.Equal("FN", committed.Residue[0].Property.Name)
	assert.Equal("X-VENDOR", committed.Residue[1].Property.Name)

	reloaded, err := st.GetVCardResourceEnvelopeContext(
		t.Context(), "book", "mapped",
	)
	require.NoError(err)
	assert.Equal(committed.StoredBody, reloaded.StoredBody)
	assert.Equal(committed.PropertyTree, reloaded.PropertyTree)
	assert.Equal(committed.NativeMappings, reloaded.NativeMappings)
	assert.Equal(committed.Residue, reloaded.Residue)
}

func TestVCardResourceNoOpDoesNotAdvanceRevision(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	person := createEnvelopePerson(t, st, "alice@example.com")
	envelope := parseStoreEnvelope(t,
		[]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Alice\r\nEND:VCARD\r\n"),
		"book", "noop",
	)
	created, err := st.PutVCardResourceEnvelopeContext(
		t.Context(), store.VCardResourceEnvelopeInput{
			PersonID: person.ID, ProjectionFingerprint: "same",
			Envelope: envelope,
		},
	)
	require.NoError(err)

	expectedRevision := created.Revision
	noOp, err := st.PutVCardResourceEnvelopeContext(
		t.Context(), store.VCardResourceEnvelopeInput{
			PersonID: person.ID, ExpectedRevision: &expectedRevision,
			ProjectionFingerprint: "same", Envelope: created.ResourceEnvelope,
		},
	)
	require.NoError(err)
	assert.Equal(created.Revision, noOp.Revision)
	assert.Equal(created.UpdatedAt, noOp.UpdatedAt)

	advanced, err := st.PutVCardResourceEnvelopeContext(
		t.Context(), store.VCardResourceEnvelopeInput{
			PersonID: person.ID, ExpectedRevision: &expectedRevision,
			ProjectionFingerprint: "newer", Envelope: created.ResourceEnvelope,
		},
	)
	require.NoError(err)
	assert.Equal(created.Revision+1, advanced.Revision)
	staleRevision := created.Revision
	_, err = st.PutVCardResourceEnvelopeContext(
		t.Context(), store.VCardResourceEnvelopeInput{
			PersonID: person.ID, ExpectedRevision: &staleRevision,
			ProjectionFingerprint: "newer", Envelope: advanced.ResourceEnvelope,
		},
	)
	require.ErrorIs(err, store.ErrVCardResourceWriteConflict)
}

func TestVCardResourceUpdateRejectsPersonReassignment(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	originalOwner := createEnvelopePerson(t, st, "original-owner@example.com")
	otherPerson := createEnvelopePerson(t, st, "other-person@example.com")
	created, err := st.PutVCardResourceEnvelopeContext(
		t.Context(), store.VCardResourceEnvelopeInput{
			PersonID: originalOwner.ID,
			Envelope: parseStoreEnvelope(t,
				[]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Owner\r\nEND:VCARD\r\n"),
				"book", "owned-resource",
			),
		},
	)
	require.NoError(err)

	replacement := created.ResourceEnvelope
	// Reproduce the bypass: an omitted canonical UID is normally filled from
	// PersonID, but must not make an existing resource transferable.
	replacement.CanonicalPersonUID = ""
	_, err = st.PutVCardResourceEnvelopeContext(
		t.Context(), store.VCardResourceEnvelopeInput{
			PersonID: otherPerson.ID, ExpectedRevision: &created.Revision,
			Envelope: replacement,
		},
	)
	require.ErrorIs(err, store.ErrVCardResourceInvalid)

	unchanged, err := st.GetVCardResourceEnvelopeContext(
		t.Context(), "book", "owned-resource",
	)
	require.NoError(err)
	assert.Equal(originalOwner.ID, unchanged.PersonID)
	assert.Equal(originalOwner.VCardUID, unchanged.CanonicalPersonUID)
	assert.Equal(created.Revision, unchanged.Revision)
}

func TestVCardResourceIdentityAndHrefAreScopedBySource(t *testing.T) {
	st := testutil.NewTestStore(t)
	person := createEnvelopePerson(t, st, "alice@example.com")
	raw := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Alice\r\nEND:VCARD\r\n")
	first := parseStoreEnvelope(t, raw, "book-a", "shared-uid")
	first.Href = "/people/alice.vcf"
	_, err := st.PutVCardResourceEnvelopeContext(
		t.Context(), store.VCardResourceEnvelopeInput{
			PersonID: person.ID, Envelope: first,
		},
	)
	require.NoError(t, err)

	secondSource := parseStoreEnvelope(t, raw, "book-b", "shared-uid")
	secondSource.Href = first.Href
	_, err = st.PutVCardResourceEnvelopeContext(
		t.Context(), store.VCardResourceEnvelopeInput{
			PersonID: person.ID, Envelope: secondSource,
		},
	)
	require.NoError(t, err)

	duplicateHref := parseStoreEnvelope(t, raw, "book-a", "different-uid")
	duplicateHref.Href = first.Href
	_, err = st.PutVCardResourceEnvelopeContext(
		t.Context(), store.VCardResourceEnvelopeInput{
			PersonID: person.ID, Envelope: duplicateHref,
		},
	)
	require.ErrorIs(t, err, store.ErrVCardResourceIdentityExists)
}

func TestVCardResourceRejectsStaleWriterAcrossHandles(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	dbPath := filepath.Join(t.TempDir(), "vcard-cas.db")
	first, err := store.OpenForTest(t.Context(), dbPath)
	require.NoError(err)
	t.Cleanup(func() { _ = first.Close() })
	require.NoError(first.InitSchema())
	person := createEnvelopePerson(t, first, "alice@example.com")
	second, err := store.OpenForTest(t.Context(), dbPath)
	require.NoError(err)
	t.Cleanup(func() { _ = second.Close() })

	envelope := parseStoreEnvelope(t,
		[]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Initial\r\nEND:VCARD\r\n"),
		"book", "cas",
	)
	created, err := first.PutVCardResourceEnvelopeContext(
		t.Context(), store.VCardResourceEnvelopeInput{
			PersonID: person.ID, Envelope: envelope,
		},
	)
	require.NoError(err)
	firstRead, err := first.GetVCardResourceEnvelopeContext(
		t.Context(), "book", "cas",
	)
	require.NoError(err)
	secondRead, err := second.GetVCardResourceEnvelopeContext(
		t.Context(), "book", "cas",
	)
	require.NoError(err)

	firstPrepared := replaceStoreFormattedName(
		t, firstRead.ResourceEnvelope, "First",
	)
	winner, err := first.PutVCardResourceEnvelopeContext(
		t.Context(), store.VCardResourceEnvelopeInput{
			PersonID: person.ID, ExpectedRevision: &firstRead.Revision,
			Envelope: firstPrepared,
		},
	)
	require.NoError(err)
	secondPrepared := replaceStoreFormattedName(
		t, secondRead.ResourceEnvelope, "Stale",
	)
	_, err = second.PutVCardResourceEnvelopeContext(
		t.Context(), store.VCardResourceEnvelopeInput{
			PersonID: person.ID, ExpectedRevision: &secondRead.Revision,
			Envelope: secondPrepared,
		},
	)
	require.ErrorIs(err, store.ErrVCardResourceWriteConflict)
	var conflict *store.VCardResourceWriteConflictError
	require.ErrorAs(err, &conflict)
	assert.Equal(secondRead.Revision, conflict.ExpectedRevision)

	loaded, err := second.GetVCardResourceEnvelopeContext(
		t.Context(), "book", "cas",
	)
	require.NoError(err)
	assert.Equal(winner.Revision, loaded.Revision)
	assert.Contains(string(loaded.StoredBody), "FN:First")
	assert.NotContains(string(loaded.StoredBody), "FN:Stale")
	assert.Equal(created.OriginalRawBytes, loaded.OriginalRawBytes)
}

func TestVCardResourcePreservesInitialRawBytesOnReplacement(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	person := createEnvelopePerson(t, st, "alice@example.com")
	initialRaw := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Initial\r\nEND:VCARD\r\n")
	initial := parseStoreEnvelope(t, initialRaw, "book", "replace")
	created, err := st.PutVCardResourceEnvelopeContext(
		t.Context(), store.VCardResourceEnvelopeInput{
			PersonID: person.ID, Envelope: initial,
		},
	)
	require.NoError(err)

	replacementRaw := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Replacement\r\nEND:VCARD\r\n")
	replacement := parseStoreEnvelope(t, replacementRaw, "book", "replace")
	updated, err := st.PutVCardResourceEnvelopeContext(
		t.Context(), store.VCardResourceEnvelopeInput{
			PersonID: person.ID, ExpectedRevision: &created.Revision,
			Envelope: replacement,
		},
	)
	require.NoError(err)
	assert.Equal(initialRaw, updated.OriginalRawBytes)
	assert.Equal(replacementRaw, updated.StoredBody)
}

func TestCanonicalAndSourceUIDNamespacesRemainSeparate(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	person := createEnvelopePerson(t, st, "alice@example.com")
	testutil.InsertPersonUIDAlias(t, st, "retired-canonical", &person.ID, "merge")
	_, err := st.ResolvePersonByVCardUIDContext(
		t.Context(), "retired-canonical",
	)
	require.ErrorIs(err, store.ErrPersonNotFound)

	envelope := parseStoreEnvelope(t,
		[]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Alice\r\nEND:VCARD\r\n"),
		"book", "retired-canonical",
	)
	_, err = st.PutVCardResourceEnvelopeContext(
		t.Context(), store.VCardResourceEnvelopeInput{
			PersonID: person.ID, Envelope: envelope,
		},
	)
	require.NoError(err)
	records, err := st.GetVCardResourceEnvelopeByCanonicalUIDContext(
		t.Context(), person.VCardUID,
	)
	require.NoError(err)
	require.Len(records, 1)
	assert.Equal("retired-canonical", records[0].SourceResourceUID)
}

func TestVCardResourceReadRejectsCorruptHash(t *testing.T) {
	st := testutil.NewTestStore(t)
	person := createEnvelopePerson(t, st, "alice@example.com")
	envelope := parseStoreEnvelope(t,
		[]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Alice\r\nEND:VCARD\r\n"),
		"book", "corrupt",
	)
	created, err := st.PutVCardResourceEnvelopeContext(
		t.Context(), store.VCardResourceEnvelopeInput{
			PersonID: person.ID, Envelope: envelope,
		},
	)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(),
		st.Rebind(`UPDATE vcard_resource_envelopes SET content_hash = 'bad' WHERE id = ?`),
		created.ID,
	)
	require.NoError(t, err)

	_, err = st.GetVCardResourceEnvelopeContext(
		t.Context(), "book", "corrupt",
	)
	require.ErrorIs(t, err, store.ErrVCardResourceInvalid)
}

func createEnvelopePerson(
	t *testing.T, st *store.Store, email string,
) *store.Person {
	t.Helper()
	participantID, err := st.EnsureParticipant(email, "Test User", "example.com")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipant(participantID)
	require.NoError(t, err)
	return person
}

func parseStoreEnvelope(
	t *testing.T, raw []byte, sourceRef, sourceUID string,
) vcard.ResourceEnvelope {
	t.Helper()
	envelope, err := vcard.ParseResourceEnvelope(raw)
	require.NoError(t, err)
	envelope.SourceRef = sourceRef
	envelope.SourceResourceUID = sourceUID
	return envelope
}

func findStoreProperty(
	t *testing.T, properties []vcard.PropertyOccurrence, name string,
) vcard.PropertyOccurrence {
	t.Helper()
	for _, property := range properties {
		if property.Property.Name == name {
			return property
		}
	}
	require.FailNow(t, "property not found", name)
	return vcard.PropertyOccurrence{}
}

func replaceStoreFormattedName(
	t *testing.T,
	envelope vcard.ResourceEnvelope,
	value string,
) vcard.ResourceEnvelope {
	t.Helper()
	current := findStoreProperty(t, envelope.PropertyTree, "FN")
	replacement, err := vcard.NewProperty(
		current.Property.Group, current.Property.OriginalName, value,
	)
	require.NoError(t, err)
	merged, err := envelope.MergeProperties([]vcard.PropertyEdit{{
		Identity: current.Identity, Property: replacement,
	}})
	require.NoError(t, err)
	prepared, err := merged.PrepareCanonicalRender()
	require.NoError(t, err)
	return prepared
}

// TestVCardResourceWritesRetrySQLiteSnapshotContention pins the SQLite half of
// the write path's concurrency story. Envelope writes are deferred read-then-
// write transactions: by the time one asks for the WAL writer lock it already
// holds a read snapshot, so an unrelated write that committed in between makes
// SQLite fail it with SQLITE_BUSY at once instead of waiting on the busy
// handler. Without the contended-write retry roughly a tenth of these Puts
// surfaced "database is locked" to the caller under one concurrent writer.
func TestVCardResourceWritesRetrySQLiteSnapshotContention(t *testing.T) {
	require := require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	ctx := t.Context()
	person := createEnvelopePerson(t, st, "alice@example.com")
	created, err := st.PutVCardResourceEnvelopeContext(ctx, store.VCardResourceEnvelopeInput{
		PersonID: person.ID,
		Envelope: parseStoreEnvelope(t,
			[]byte("BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Alice\r\nEND:VCARD\r\n"),
			"book", "contended"),
	})
	require.NoError(err)

	// The writer pauses between transactions: the retry policy is bounded and
	// backs off, so it is built for a busy neighbour, not one that never lets
	// go of the file. Without the retry a single collision fails the Put, and
	// at this duty cycle two hundred Puts collide many times over.
	stop := make(chan struct{})
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		pause := time.NewTicker(2 * time.Millisecond)
		defer pause.Stop()
		for {
			select {
			case <-stop:
				return
			case <-pause.C:
			}
			_, _ = st.AddPersonCategoryContext(t.Context(), person.ID,
				store.PersonCategoryInput{
					OriginalValue: "contention",
					Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceUser},
				})
			pause.Reset(2 * time.Millisecond)
		}
	}()
	t.Cleanup(func() {
		close(stop)
		<-writerDone
	})

	revision := created.Revision
	for i := range 200 {
		body := fmt.Appendf(nil, "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Alice %d\r\nEND:VCARD\r\n", i)
		record, err := st.PutVCardResourceEnvelopeContext(ctx, store.VCardResourceEnvelopeInput{
			PersonID: person.ID, ExpectedRevision: &revision,
			Envelope: parseStoreEnvelope(t, body, "book", "contended"),
		})
		require.NoError(err, "put %d must absorb SQLite snapshot contention", i)
		revision = record.Revision
	}
}
