package identitytest

import (
	"database/sql"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestAssociateParticipantIdentifierConcurrentFallback(t *testing.T) {
	st := storetest.New(t).Store
	ctx := t.Context()
	pid, err := st.EnsureParticipantContext(ctx, "new@example.com", "New", "example.com")
	require.NoError(t, err)
	for i := range 20 {
		value := fmt.Sprintf("object-%d", i)
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, err := st.EnsureParticipantByIdentifierContext(ctx, "teams", value, "Fallback")
			assert.NoError(t, err)
		}()
		go func() {
			defer wg.Done()
			_, err := st.AssociateParticipantIdentifierContext(ctx, "teams", value, pid)
			assert.NoError(t, err)
		}()
		wg.Wait()
		owner, _, err := st.ParticipantByIdentifierContext(ctx, "teams", value)
		require.NoError(t, err)
		assert.Equal(t, pid, owner)
	}
	var participants int
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM participants`).Scan(&participants))
	assert.Equal(t, 1, participants)
}

func readRevisions(t *testing.T, f *storetest.Fixture) (identity, account, identifier int64) {
	t.Helper()
	identity, err := f.Store.IdentityRevision()
	require.NoError(t, err, "IdentityRevision")
	account, err = f.Store.AccountIdentityRevision()
	require.NoError(t, err, "AccountIdentityRevision")
	identifier, err = f.Store.ParticipantIdentifierRevision()
	require.NoError(t, err, "ParticipantIdentifierRevision")
	return identity, account, identifier
}

// TestSetParticipantIdentifierOwnerEvidenceBumpsRevisions pins the cache
// staleness contract: pointing an identifier that matches a confirmed
// account-identity address at a participant changes owner_participants and
// the export-derived is_from_me/is_owner bakes, so the mutation must bump
// both revisions (the account-identity bump forces the full rebuild that
// re-derives committed shards). Idempotent re-runs must bump nothing, or
// every importer re-run would force a rebuild.
func TestSetParticipantIdentifierOwnerEvidenceBumpsRevisions(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store

	require.NoError(st.AddAccountIdentity(f.Source.ID, "Me@Example.com", "manual"), "AddAccountIdentity")
	alias := f.EnsureParticipant("alias@example.com", "Alias", "example.com")

	identityBefore, accountBefore, identifierBefore := readRevisions(t, f)
	require.NoError(st.SetParticipantIdentifier(alias, "email", "me@example.com"),
		"set owner-evidence identifier")
	identityAfter, accountAfter, identifierAfter := readRevisions(t, f)
	assert.Greater(identityAfter, identityBefore, "identity revision after owner-evidence change")
	assert.Greater(accountAfter, accountBefore, "account identity revision after owner-evidence change")
	assert.Greater(identifierAfter, identifierBefore, "participant identifier revision after change")

	require.NoError(st.SetParticipantIdentifier(alias, "email", "me@example.com"),
		"idempotent re-set")
	identityNoop, accountNoop, identifierNoop := readRevisions(t, f)
	assert.Equal(identityAfter, identityNoop, "identity revision after no-op re-set")
	assert.Equal(accountAfter, accountNoop, "account identity revision after no-op re-set")
	assert.Equal(identifierAfter, identifierNoop, "participant identifier revision after no-op re-set")
}

// TestSetParticipantIdentifierRepointOwnerEvidenceBumpsRevisions covers the
// repoint direction: moving owner evidence from one participant to another
// changes which participant resolves as the owner, so it must bump both
// revisions even though no new row is created.
func TestSetParticipantIdentifierRepointOwnerEvidenceBumpsRevisions(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store

	require.NoError(st.AddAccountIdentity(f.Source.ID, "+15550100", "manual"), "AddAccountIdentity")
	first := f.EnsureParticipant("first@example.com", "First", "example.com")
	second := f.EnsureParticipant("second@example.com", "Second", "example.com")
	require.NoError(st.SetParticipantIdentifier(first, "phone", "+15550100"), "seed owner evidence")

	identityBefore, accountBefore, identifierBefore := readRevisions(t, f)
	require.NoError(st.SetParticipantIdentifier(second, "phone", "+15550100"), "repoint owner evidence")
	identityAfter, accountAfter, identifierAfter := readRevisions(t, f)
	assert.Greater(identityAfter, identityBefore, "identity revision after owner-evidence repoint")
	assert.Greater(accountAfter, accountBefore, "account identity revision after owner-evidence repoint")
	assert.Greater(identifierAfter, identifierBefore, "participant identifier revision after repoint")

	id, _, err := st.ParticipantByIdentifier("phone", "+15550100")
	require.NoError(err, "ParticipantByIdentifier")
	assert.Equal(second, id, "identifier must point at the new participant")
}

func TestSetParticipantIdentifierRepointRefreshesSenderAttribution(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store

	require.NoError(st.AddAccountIdentity(f.Source.ID, "+15550100", "manual"), "confirm owner identity")
	first := f.EnsureParticipant("first@example.com", "First", "example.com")
	second := f.EnsureParticipant("second@example.com", "Second", "example.com")
	require.NoError(st.SetParticipantIdentifier(first, "phone", "+15550100"), "seed owner evidence")

	persistMessage := func(sourceMessageID string, senderID int64) int64 {
		message := f.NewMessage().WithSourceMessageID(sourceMessageID).Build()
		message.SenderID = sql.NullInt64{Int64: senderID, Valid: true}
		messageID, err := st.UpsertMessage(message)
		require.NoError(err, "persist %s", sourceMessageID)
		return messageID
	}
	firstMessageID := persistMessage("identifier-first", first)
	secondMessageID := persistMessage("identifier-second", second)

	require.NoError(st.SetParticipantIdentifier(second, "phone", "+15550100"), "repoint owner evidence")

	firstIsFromMe, err := st.GetMessageIsFromMe(t.Context(), firstMessageID)
	require.NoError(err, "read former owner attribution")
	assert.False(firstIsFromMe, "reassignment must clear attribution from the former identifier owner")
	secondIsFromMe, err := st.GetMessageIsFromMe(t.Context(), secondMessageID)
	require.NoError(err, "read new owner attribution")
	assert.True(secondIsFromMe, "reassignment must attribute messages from the new identifier owner")

	var firstIdentityDerived, secondIdentityDerived bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT identity_is_from_me
		FROM messages
		WHERE id = ?
	`), firstMessageID).Scan(&firstIdentityDerived))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT identity_is_from_me
		FROM messages
		WHERE id = ?
	`), secondMessageID).Scan(&secondIdentityDerived))
	assert.False(firstIdentityDerived, "former identifier owner provenance")
	assert.True(secondIdentityDerived, "new identifier owner provenance")
}

// TestSetParticipantIdentifierNonOwnerEvidenceBumpsOnlyIdentifierRevision
// verifies plain alternate identifiers (the common importer case) advance
// only the participant-identifier revision — the identity directory bakes
// identifier values, so the derived refresh must fire, but neither the
// identity nor account-identity revision moves (no full rebuild, and no
// escalation when new messages coincide).
func TestSetParticipantIdentifierNonOwnerEvidenceBumpsOnlyIdentifierRevision(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store

	require.NoError(st.AddAccountIdentity(f.Source.ID, "me@example.com", "manual"), "AddAccountIdentity")
	alias := f.EnsureParticipant("alias@example.com", "Alias", "example.com")

	identityBefore, accountBefore, identifierBefore := readRevisions(t, f)
	require.NoError(st.SetParticipantIdentifier(alias, "email", "other@example.com"),
		"set non-owner identifier")
	identityAfter, accountAfter, identifierAfter := readRevisions(t, f)
	assert.Equal(identityBefore, identityAfter, "identity revision after non-owner identifier")
	assert.Equal(accountBefore, accountAfter, "account identity revision after non-owner identifier")
	assert.Greater(identifierAfter, identifierBefore, "participant identifier revision after non-owner identifier")

	id, _, err := st.ParticipantByIdentifier("email", "other@example.com")
	require.NoError(err, "ParticipantByIdentifier")
	assert.Equal(alias, id, "identifier mapping must still be written")
}

func TestEnsureParticipantByIdentifierBumpsRevisionOnlyWhenCreatingIdentifier(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store

	_, _, before := readRevisions(t, f)
	participantID, err := st.EnsureParticipantByIdentifier(
		"example", "revision-user", "Revision User",
	)
	require.NoError(err)
	_, _, afterCreate := readRevisions(t, f)
	assert.Equal(before+1, afterCreate, "new identifier must invalidate derived identity data")

	againID, err := st.EnsureParticipantByIdentifier(
		"example", "revision-user", "Revision User",
	)
	require.NoError(err)
	assert.Equal(participantID, againID)
	_, _, afterRetry := readRevisions(t, f)
	assert.Equal(afterCreate, afterRetry, "idempotent ensure must not advance the revision")
}

func TestEnsureParticipantByPhoneBumpsRevisionOnlyForIdentifierChanges(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store
	const phone = "+1555010199"

	_, _, before := readRevisions(t, f)
	participantID, err := st.EnsureParticipantByPhone(t.Context(), phone, "Revision User", "whatsapp")
	require.NoError(err)
	_, _, afterCreate := readRevisions(t, f)
	assert.Equal(before+1, afterCreate, "new phone identifier must invalidate derived identity data")

	againID, err := st.EnsureParticipantByPhone(t.Context(), phone, "Revision User", "whatsapp")
	require.NoError(err)
	assert.Equal(participantID, againID)
	_, _, afterRetry := readRevisions(t, f)
	assert.Equal(afterCreate, afterRetry, "idempotent ensure must not advance the revision")

	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE participant_identifiers
		SET service_id = NULL, scope_kind = NULL, scope_value = NULL
		WHERE identifier_type = ? AND identifier_value = ?`), "whatsapp", phone)
	require.NoError(err)
	_, _, beforeRepair := readRevisions(t, f)
	_, err = st.EnsureParticipantByPhone(t.Context(), phone, "Revision User", "whatsapp")
	require.NoError(err)
	_, _, afterRepair := readRevisions(t, f)
	assert.Equal(beforeRepair+1, afterRepair,
		"service metadata repair must invalidate derived identity data")

	_, err = st.EnsureParticipantByPhone(t.Context(), phone, "Revision User", "whatsapp")
	require.NoError(err)
	_, _, afterRepairRetry := readRevisions(t, f)
	assert.Equal(afterRepair, afterRepairRetry,
		"idempotent metadata ensure must not advance the revision")

	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE participant_identifiers
		SET scope_kind = '', scope_value = ''
		WHERE identifier_type = ? AND identifier_value = ?`), "whatsapp", phone)
	require.NoError(err)
	_, _, beforeNullRepair := readRevisions(t, f)
	_, err = st.EnsureParticipantByPhone(t.Context(), phone, "Revision User", "whatsapp")
	require.NoError(err)
	_, _, afterNullRepair := readRevisions(t, f)
	assert.Equal(beforeNullRepair+1, afterNullRepair,
		"empty scope normalization must invalidate derived identity data")

	var nullScopes int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*)
		FROM participant_identifiers
		WHERE identifier_type = ? AND identifier_value = ?
		  AND scope_kind IS NULL AND scope_value IS NULL`),
		"whatsapp", phone,
	).Scan(&nullScopes))
	assert.Equal(1, nullScopes)
}
