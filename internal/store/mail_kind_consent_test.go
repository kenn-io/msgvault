package store_test

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mailkind"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func mailKindDisclosure(t *testing.T) mailkind.Disclosure {
	t.Helper()
	cfg := mailkind.Config{Enabled: true, RetentionDeclaration: "synthetic retention policy"}
	cfg.ApplyDefaults()
	disclosure, err := cfg.Disclosure()
	require.NoError(t, err)
	return disclosure
}

func TestMailKindConsentPurposeAndPolicy(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	disclosure := mailKindDisclosure(t)
	fingerprint, err := disclosure.Fingerprint()
	require.NoError(t, err)
	active, err := st.HasMailKindConsentContext(ctx, fingerprint)
	require.NoError(t, err)
	assert.False(t, active)
	_, changed, err := st.GrantMailKindConsentContext(ctx, disclosure, "fixture", nil)
	require.NoError(t, err)
	assert.True(t, changed)
	var purpose string
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT purpose FROM provider_consents WHERE fingerprint = ?`), fingerprint).Scan(&purpose))
	assert.Equal(t, "mail_kind_decision", purpose, "the classifier registers its own consent purpose")
	active, err = st.HasMailKindConsentContext(ctx, fingerprint)
	require.NoError(t, err)
	assert.True(t, active)
	changedDisclosure := disclosure
	changedDisclosure.RetentionDeclaration += " changed"
	changedFingerprint, err := changedDisclosure.Fingerprint()
	require.NoError(t, err)
	active, err = st.HasMailKindConsentContext(ctx, changedFingerprint)
	require.NoError(t, err)
	assert.False(t, active)
	changed, err = st.RevokeMailKindConsentContext(ctx, fingerprint, "fixture", nil)
	require.NoError(t, err)
	assert.True(t, changed)
	called := false
	allowed, err := st.MailKindConsentEgressContext(ctx, fingerprint, func() error { called = true; return nil })
	require.NoError(t, err)
	assert.False(t, allowed)
	assert.False(t, called)
	_, _, err = st.GrantMailKindConsentContext(ctx, disclosure, "fixture", nil)
	require.NoError(t, err)
	// Deliberate archive corruption must fail closed: the stored profile is an
	// immutable consent snapshot, and egress verifies it rather than trusting it.
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE mail_kind_profiles SET endpoint = 'https://changed.example' WHERE fingerprint = ?`), fingerprint)
	require.NoError(t, err)
	allowed, err = st.MailKindConsentEgressContext(ctx, fingerprint, func() error { called = true; return nil })
	require.Error(t, err)
	assert.False(t, allowed)
	assert.False(t, called)
	// Archive mutation admission is checked before recording a grant.
	_, _, err = st.GrantMailKindConsentContext(ctx, disclosure, "fixture", func(context.Context) (func(), error) {
		return nil, errors.New("fixture operation gate busy")
	})
	require.ErrorContains(t, err, "gate busy")
}

func TestMailKindRevokeWaitsForDispatch(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	disclosure := mailKindDisclosure(t)
	fingerprint, err := disclosure.Fingerprint()
	require.NoError(t, err)
	_, _, err = st.GrantMailKindConsentContext(ctx, disclosure, "fixture", nil)
	require.NoError(t, err)
	entered, release := make(chan struct{}), make(chan struct{})
	dispatchDone := make(chan error, 1)
	go func() {
		_, dispatchErr := st.MailKindConsentEgressContext(ctx, fingerprint, func() error {
			close(entered)
			<-release
			return nil
		})
		dispatchDone <- dispatchErr
	}()
	<-entered
	revoking, revoked := make(chan struct{}), make(chan error, 1)
	admitted := make(chan struct{})
	go func() {
		close(revoking)
		_, revokeErr := st.RevokeMailKindConsentContext(ctx, fingerprint, "fixture", func(context.Context) (func(), error) {
			close(admitted)
			return func() {}, nil
		})
		revoked <- revokeErr
	}()
	<-revoking
	// As in the existing person-match owner test, unrelated archive work can
	// finish during dispatch; the revoke admission callback verifies ordering.
	_, err = st.DB().ExecContext(ctx, `INSERT INTO participants (display_name) VALUES ('Unrelated Example')`)
	require.NoError(t, err)
	select {
	case <-admitted:
		assert.Fail(t, "revocation acquired archive admission during dispatch")
	case <-revoked:
		assert.Fail(t, "revocation returned during dispatch")
	default:
	}
	close(release)
	require.NoError(t, <-dispatchDone)
	require.NoError(t, <-revoked)
	called := false
	allowed, err := st.MailKindConsentEgressContext(ctx, fingerprint, func() error { called = true; return nil })
	require.NoError(t, err)
	assert.False(t, allowed)
	assert.False(t, called)
}

func TestMailKindAutomaticCandidateScanUsesAuthorizedSourceScope(t *testing.T) {
	st := testutil.NewTestStore(t)
	disclosure := mailKindDisclosure(t)
	fingerprint, err := disclosure.Fingerprint()
	require.NoError(t, err)

	ctx := t.Context()
	sourceB, messageB1, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "scope-b@example.test", "b-1", "Older B", "Body")
	require.NoError(t, err)
	sourceA, messageA1, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "scope-a@example.test", "a-1", "Older A", "Body")
	require.NoError(t, err)
	_, messageA2, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "scope-a@example.test", "a-2", "Newer A", "Body")
	require.NoError(t, err)
	_, messageB2, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "scope-b@example.test", "b-2", "Newer B", "Body")
	require.NoError(t, err)

	sourceACTX := sourcescope.WithSourceIDs(ctx, []int64{sourceA.ID})
	ids, err := st.NextMailKindCandidatesContext(sourceACTX, fingerprint, 1)
	require.NoError(t, err)
	assert.Equal(t, []int64{messageA1}, ids)

	sourceBCTX := sourcescope.WithSourceIDs(ctx, []int64{sourceB.ID})
	ids, err = st.NextMailKindCandidatesContext(sourceBCTX, fingerprint, 1)
	require.NoError(t, err)
	assert.Equal(t, []int64{messageB1}, ids)

	// Finishing A's newer message must leave B's older unfinished message next.
	_, tokenA1, err := st.MailKindInputContext(sourceACTX, messageA1)
	require.NoError(t, err)
	require.NoError(t, st.CompleteMailKindCandidateContext(sourceACTX, fingerprint, messageA1, tokenA1, nil))
	ids, err = st.NextMailKindCandidatesContext(sourceBCTX, fingerprint, 1)
	require.NoError(t, err)
	assert.Equal(t, []int64{messageB1}, ids)
	_, tokenB1, err := st.MailKindInputContext(sourceBCTX, messageB1)
	require.NoError(t, err)
	require.NoError(t, st.CompleteMailKindCandidateContext(sourceBCTX, fingerprint, messageB1, tokenB1, nil))
	// Explicit IDs ignore automatic progress.
	ids, err = st.ListMailKindCandidatesContext(sourceBCTX, 1, []int64{messageB1})
	require.NoError(t, err)
	assert.Equal(t, []int64{messageB1}, ids)
	ids, err = st.NextMailKindCandidatesContext(sourceBCTX, fingerprint, 1)
	require.NoError(t, err)
	assert.Equal(t, []int64{messageB2}, ids)
	ids, err = st.NextMailKindCandidatesContext(sourceACTX, fingerprint, 1)
	require.NoError(t, err)
	assert.Equal(t, []int64{messageA2}, ids)

	otherDisclosure := disclosure
	otherDisclosure.RetentionDeclaration += " separate fingerprint"
	otherFingerprint, err := otherDisclosure.Fingerprint()
	require.NoError(t, err)
	ids, err = st.NextMailKindCandidatesContext(sourceACTX, otherFingerprint, 1)
	require.NoError(t, err)
	assert.Equal(t, []int64{messageA1}, ids)
}

func TestMailKindActiveHistoricalGrantsRemainRevocable(t *testing.T) {
	st := testutil.NewTestStore(t)
	first := mailKindDisclosure(t)
	second := first
	second.RetentionDeclaration += " updated"
	fingerprints := []string{}
	for _, d := range []mailkind.Disclosure{first, second} {
		fp, err := d.Fingerprint()
		require.NoError(t, err)
		fingerprints = append(fingerprints, fp)
		_, _, err = st.GrantMailKindConsentContext(t.Context(), d, "fixture", nil)
		require.NoError(t, err)
	}
	active, err := st.ListActiveMailKindConsentsContext(t.Context())
	require.NoError(t, err)
	assert.ElementsMatch(t, fingerprints, active)
	for _, fp := range active {
		changed, err := st.RevokeMailKindConsentContext(t.Context(), fp, "fixture", nil)
		require.NoError(t, err)
		assert.True(t, changed)
		changed, err = st.RevokeMailKindConsentContext(t.Context(), fp, "fixture", nil)
		require.NoError(t, err)
		assert.False(t, changed)
	}
	active, err = st.ListActiveMailKindConsentsContext(t.Context())
	require.NoError(t, err)
	assert.Empty(t, active)
}

func TestMailKindBatchAdmissionSharedByScopedHandles(t *testing.T) {
	st := testutil.NewTestStore(t)
	release, err := st.BeginMailKindBatchContext(t.Context())
	require.NoError(t, err)
	scoped := st.ScopedToSync(1, 1)
	_, err = scoped.BeginMailKindBatchContext(t.Context())
	require.ErrorContains(t, err, "already running")
	release()
	done, err := scoped.BeginMailKindBatchContext(t.Context())
	require.NoError(t, err)
	_, err = st.BeginMailKindBatchContext(t.Context())
	require.ErrorContains(t, err, "already running")
	done()
}

func TestMailKindScanOffersMailThatReusesARemovedID(t *testing.T) {
	st := testutil.NewTestStore(t)
	d := mailKindDisclosure(t)
	fp, err := d.Fingerprint()
	require.NoError(t, err)
	_, kept, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "kept@example.test", "kept", "Notice", "Body")
	require.NoError(t, err)
	removedSource, removed, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "removed@example.test", "removed", "Notice", "Body")
	require.NoError(t, err)
	for _, id := range []int64{kept, removed} {
		_, token, err := st.MailKindInputContext(t.Context(), id)
		require.NoError(t, err)
		require.NoError(t, st.CompleteMailKindCandidateContext(t.Context(), fp, id, token, nil))
	}
	ids, err := st.NextMailKindCandidatesContext(t.Context(), fp, 1)
	require.NoError(t, err)
	require.Empty(t, ids)

	// Removing an account deletes the highest message, and SQLite gives that
	// ID to the next message it stores.
	require.NoError(t, st.RemoveSource(removedSource.ID))
	_, arrived, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "kept@example.test", "arrived", "Notice", "Body")
	require.NoError(t, err)
	if !store.IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")) {
		require.Equal(t, removed, arrived)
	}
	ids, err = st.NextMailKindCandidatesContext(t.Context(), fp, 1)
	require.NoError(t, err)
	assert.Equal(t, []int64{arrived}, ids)
}

func TestMailKindInputUsesRelayedFromAddress(t *testing.T) {
	st := testutil.NewTestStore(t)
	_, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.test", "relayed", "Build failed", "Body")
	require.NoError(t, err)
	author, err := st.EnsureParticipant("alice@example.test", "Alice", "example.test")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET sender_id = ? WHERE id = ?`), author, id)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO message_recipients (message_id, participant_id, recipient_type, display_name, email_address, is_relayed)
		VALUES (?, ?, 'from', 'Alice', 'notifications@relay.example', TRUE)`), id, author)
	require.NoError(t, err)

	in, token, err := st.MailKindInputContext(t.Context(), id)
	require.NoError(t, err)
	assert.Equal(t, "notifications@relay.example", in.SenderEmail)

	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE message_recipients SET email_address = 'alerts@relay.example' WHERE message_id = ?`), id)
	require.NoError(t, err)
	_, changed, err := st.MailKindInputContext(t.Context(), id)
	require.NoError(t, err)
	assert.NotEqual(t, token, changed, "a changed relay address must invalidate the evidence token")
}

func TestMailKindSkipsUntypedChatMessages(t *testing.T) {
	st := testutil.NewTestStore(t)
	d := mailKindDisclosure(t)
	fp, err := d.Fingerprint()
	require.NoError(t, err)
	_, mail, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "mail@example.test", "mail", "Receipt", "Paid 12 EUR.")
	require.NoError(t, err)
	_, chat, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "chat@example.test", "chat", "Receipt", "Paid 12 EUR.")
	require.NoError(t, err)
	for _, id := range []int64{mail, chat} {
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET message_type = '' WHERE id = ?`), id)
		require.NoError(t, err)
	}
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversations SET conversation_type = 'direct_chat'
		WHERE id = (SELECT conversation_id FROM messages WHERE id = ?)`), chat)
	require.NoError(t, err)

	ids, err := st.NextMailKindCandidatesContext(t.Context(), fp, 10)
	require.NoError(t, err)
	assert.Equal(t, []int64{mail}, ids)
	ids, err = st.ListMailKindCandidatesContext(t.Context(), 10, []int64{mail, chat})
	require.NoError(t, err)
	assert.Equal(t, []int64{mail}, ids)
	in, _, err := st.MailKindInputContext(t.Context(), chat)
	require.ErrorIs(t, err, store.ErrMailKindIneligible)
	assert.Equal(t, "direct_chat", in.ConversationType)
}

func TestMailKindInputReadsOneSnapshot(t *testing.T) {
	st := testutil.NewTestStore(t)
	_, id, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "reader@example.test", "snapshot", "Notice", "Body")
	require.NoError(t, err)
	// The evidence read must not truncate later recipients after repeated rows.
	st.SetMailKindListRowsForTest(2)
	for _, key := range []string{"first", "second", "third", "last"} {
		name := "Person"
		if key == "last" {
			name = "Keep your backup codes safe"
		}
		participant, err := st.EnsureParticipantByIdentifier("synthetic", key, name)
		require.NoError(t, err)
		_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO message_recipients (message_id, participant_id, recipient_type, display_name) VALUES (?, ?, 'to', ?)`), id, participant, name)
		require.NoError(t, err)
	}
	_, _, err = st.MailKindInputContext(t.Context(), id)
	require.ErrorIs(t, err, store.ErrMailKindIneligible)
	st.SetMailKindListRowsForTest(1000)
	// An import that replaces the message between evidence reads must not
	// pair the earlier subject with the replacement body, so every read
	// shares the caller's snapshot.
	ctx, release, err := st.BeginReadSnapshotContext(t.Context())
	require.NoError(t, err)
	defer release()
	before, _, err := st.MailKindInputContext(ctx, id)
	require.NoError(t, err)
	require.NoError(t, st.UpsertMessageBody(id, sql.NullString{String: "Your password is hunter2", Valid: true}, sql.NullString{}))
	after, _, err := st.MailKindInputContext(ctx, id)
	require.NoError(t, err)
	assert.Equal(t, before.BodyText, after.BodyText)
}
