package store_test

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func addDeliveryTestPerson(t *testing.T, st *store.Store, name, email string) (*store.Person, int64) {
	t.Helper()
	ctx := t.Context()
	p, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: name})
	require.NoError(t, err)
	if email == "" {
		return p, 0
	}
	cp, err := st.AddPersonContactPointContext(ctx, p.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: email,
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	p, err = st.GetPersonContext(ctx, p.ID)
	require.NoError(t, err)
	return p, cp.Envelope.ID
}

func TestDeliveryPolicyDefaultsApprovalAndOptimisticLock(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	p, cpID := addDeliveryTestPerson(t, st, "Alice", "alice@example.test")

	state, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: p.VCardUID, Endpoint: "Alice@Example.Test"})
	require.NoError(err)
	assert.Equal("alice@example.test", state.Endpoint)
	assert.Nil(state.StoredPolicy)
	assert.Equal(store.DeliveryDraftOnly, state.EffectivePolicy)
	assert.Equal("system_default", state.InheritanceSource)

	receipt, err := st.SetDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{
		PersonUID: p.VCardUID, Endpoint: "alice@example.test", ExpectedRevision: state.Revision,
		Policy: store.DeliverySendAllowed, Actor: "owner", Reason: "approved",
	})
	require.NoError(err)
	assert.Equal(store.DeliverySendAllowed, receipt.After.EffectivePolicy)
	assert.Equal("explicit_approval", receipt.After.Reason)
	assert.Equal(state.Revision+1, receipt.After.Revision)
	require.NotNil(receipt.Audit)
	require.NotNil(receipt.Audit.ContactPointID)
	assert.Equal(cpID, *receipt.Audit.ContactPointID)

	// Policy writes leave persons.revision untouched.
	reloaded, err := st.GetPersonContext(ctx, p.ID)
	require.NoError(err)
	assert.Equal(p.Revision, reloaded.Revision)

	// Stale revision fails with conflict.
	_, err = st.SetDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{
		PersonUID: p.VCardUID, Endpoint: "alice@example.test", ExpectedRevision: state.Revision,
		Policy: store.DeliveryDraftOnly, Actor: "owner", Reason: "stale",
	})
	require.ErrorIs(err, store.ErrDeliveryPolicyRevisionConflict)
	assert.Equal("revision_conflict", store.DeliveryErrorCode(err))

	// Unchanged write is a no-op with nil Audit and no revision bump.
	noop, err := st.SetDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{
		PersonUID: p.VCardUID, Endpoint: "alice@example.test", ExpectedRevision: receipt.After.Revision,
		Policy: store.DeliverySendAllowed, Actor: "owner", Reason: "repeat",
	})
	require.NoError(err)
	assert.Nil(noop.Audit)
	assert.Equal(receipt.After.Revision, noop.After.Revision)
}

func TestDeliveryPolicyPersonDefaultInheritanceAndNewAddresses(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	p, _ := addDeliveryTestPerson(t, st, "Bob", "bob1@example.test")

	state, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: p.VCardUID})
	require.NoError(err)

	_, err = st.SetDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{
		PersonUID: p.VCardUID, ExpectedRevision: state.Revision,
		Policy: store.DeliverySendAllowed, Actor: "owner", Reason: "missing ack",
	})
	require.ErrorIs(err, store.ErrDeliveryPolicyInvalid)
	assert.Equal("scope_acknowledgement_missing", store.DeliveryErrorCode(err))

	rec, err := st.SetDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{
		PersonUID: p.VCardUID, ExpectedRevision: state.Revision,
		Policy: store.DeliverySendAllowed, ScopeAcknowledgement: store.DeliveryPersonAllRoutes,
		Actor: "owner", Reason: "allow saved routes",
	})
	require.NoError(err)
	assert.Equal(store.DeliverySendAllowed, rec.After.EffectivePolicy)

	s1, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: p.VCardUID, Endpoint: "bob1@example.test"})
	require.NoError(err)
	assert.Equal(store.DeliverySendAllowed, s1.EffectivePolicy)
	assert.Equal("person_default", s1.InheritanceSource)

	_, err = st.AddPersonContactPointContext(ctx, p.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "bob2@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	source, err := st.GetOrCreateSourceContext(ctx, "imap", "sender@example.test")
	require.NoError(err)
	setDeliveryRule(t, st, store.DeliveryPolicyQuery{SourceID: source.ID}, store.DeliverySendAllowed)
	setDeliveryRule(t, st, store.DeliveryPolicyQuery{Domain: "example.test"}, store.DeliverySendAllowed)
	s2, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: p.VCardUID, Endpoint: "bob2@example.test"})
	require.NoError(err)
	assert.Equal(store.DeliveryDraftOnly, s2.EffectivePolicy)
	assert.Equal("approval_predates_address", s2.Reason)
	states, err := st.WithDeliveryAdmissionContext(ctx, source.ID, []store.DeliveryPolicyQuery{{PersonUID: s2.PersonUID, Endpoint: "bob2@example.test"}}, func(context.Context) error { assert.Fail("send attempted"); return nil })
	require.Error(err)
	require.Len(states, 1)
	assert.Equal("approval_predates_address", states[0].Reason)

	restricted, err := st.SetDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{
		PersonUID: p.VCardUID, Endpoint: "bob1@example.test", ExpectedRevision: s2.Revision,
		Policy: store.DeliveryDraftOnly, Actor: "owner", Reason: "pause route",
	})
	require.NoError(err)
	assert.Equal(store.DeliveryDraftOnly, restricted.After.EffectivePolicy)

	cleared, err := st.ClearDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{
		PersonUID: p.VCardUID, Endpoint: "bob1@example.test", ExpectedRevision: restricted.After.Revision,
		Actor: "owner", Reason: "restore default",
	})
	require.NoError(err)
	assert.Nil(cleared.After.StoredPolicy)
	assert.Equal(store.DeliverySendAllowed, cleared.After.EffectivePolicy)
}

func TestDeliveryPolicyBindingLapseAndAmbiguity(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	alice, cpID := addDeliveryTestPerson(t, st, "Alice", "shared@example.test")

	state, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: alice.VCardUID, Endpoint: "shared@example.test"})
	require.NoError(err)
	rec, err := st.SetDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{
		PersonUID: alice.VCardUID, Endpoint: "shared@example.test", ExpectedRevision: state.Revision,
		Policy: store.DeliverySendAllowed, Actor: "owner", Reason: "approve",
	})
	require.NoError(err)
	assert.Equal(store.DeliverySendAllowed, rec.After.EffectivePolicy)

	// Another person holding an alias spelling makes the address ambiguous.
	_, bobCP := addDeliveryTestPerson(t, st, "Bob", "Bob <shared@example.test>")
	ambig, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: alice.VCardUID, Endpoint: "shared@example.test"})
	require.NoError(err)
	assert.Equal(store.DeliveryDraftOnly, ambig.EffectivePolicy)
	assert.Equal("ambiguous_endpoint", ambig.Reason)

	// Retiring Bob's alias restores Alice's approval.
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE person_contact_points SET active_until = CURRENT_TIMESTAMP WHERE id = ?`), bobCP)
	require.NoError(err)
	restored, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: alice.VCardUID, Endpoint: "shared@example.test"})
	require.NoError(err)
	assert.Equal(store.DeliverySendAllowed, restored.EffectivePolicy)

	// Retiring and re-adding Alice's address lapses the binding until re-approved.
	_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE person_contact_points SET active_until = CURRENT_TIMESTAMP WHERE id = ?`), cpID)
	require.NoError(err)
	detached, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: alice.VCardUID, Endpoint: "shared@example.test"})
	require.NoError(err)
	assert.Equal(store.DeliveryDraftOnly, detached.EffectivePolicy)
	assert.Equal("detached_endpoint", detached.Reason)

	_, err = st.AddPersonContactPointContext(ctx, alice.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "shared@example.test",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	source, err := st.GetOrCreateSourceContext(ctx, "imap", "sender@example.test")
	require.NoError(err)
	setDeliveryRule(t, st, store.DeliveryPolicyQuery{SourceID: source.ID}, store.DeliverySendAllowed)
	setDeliveryRule(t, st, store.DeliveryPolicyQuery{Domain: "example.test"}, store.DeliverySendAllowed)
	lapsed, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: alice.VCardUID, Endpoint: "shared@example.test"})
	require.NoError(err)
	assert.Equal(store.DeliveryDraftOnly, lapsed.EffectivePolicy)
	assert.Equal("binding_changed", lapsed.Reason)
	states, err := st.WithDeliveryAdmissionContext(ctx, source.ID, []store.DeliveryPolicyQuery{{PersonUID: lapsed.PersonUID, Endpoint: "shared@example.test"}}, func(context.Context) error { assert.Fail("send attempted"); return nil })
	require.Error(err)
	require.Len(states, 1)
	assert.Equal("binding_changed", states[0].Reason)

	rebound, err := st.SetDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{
		PersonUID: alice.VCardUID, Endpoint: "shared@example.test", ExpectedRevision: lapsed.Revision,
		Policy: store.DeliverySendAllowed, Actor: "owner", Reason: "reapprove",
	})
	require.NoError(err)
	assert.Equal(store.DeliverySendAllowed, rebound.After.EffectivePolicy)
	assert.NotNil(rebound.Audit)
}

func TestDeliveryPolicyValidationAndRestrictionGuards(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	p, _ := addDeliveryTestPerson(t, st, "Cara", "cara@example.test")

	_, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: "missing-uid"})
	require.ErrorIs(err, store.ErrDeliveryPersonUnknown)
	assert.Equal("unknown_person", store.DeliveryErrorCode(err))

	_, err = st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: p.VCardUID, Endpoint: "not-an-email"})
	require.ErrorIs(err, store.ErrDeliveryPolicyInvalid)

	state, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: p.VCardUID})
	require.NoError(err)
	_, err = st.SetDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{
		PersonUID: p.VCardUID, Endpoint: "other@example.test", ExpectedRevision: state.Revision,
		Policy: store.DeliveryDraftOnly, Actor: "owner", Reason: "unheld",
	})
	require.ErrorIs(err, store.ErrDeliveryPolicyInvalid)
	assert.Equal("detached_endpoint", store.DeliveryErrorCode(err))
}

func TestDeliveryPolicyMergeAndDeleteRevokeApprovals(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()

	survivor, _ := addDeliveryTestPerson(t, st, "Survivor", "s@example.test")
	absorbed, _ := addDeliveryTestPerson(t, st, "Absorbed", "a@example.test")

	sState, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: survivor.VCardUID})
	require.NoError(err)
	_, err = st.SetDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{
		PersonUID: survivor.VCardUID, ExpectedRevision: sState.Revision,
		Policy: store.DeliverySendAllowed, ScopeAcknowledgement: store.DeliveryPersonAllRoutes,
		Actor: "owner", Reason: "approve survivor",
	})
	require.NoError(err)

	aState, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: absorbed.VCardUID, Endpoint: "a@example.test"})
	require.NoError(err)
	_, err = st.SetDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{
		PersonUID: absorbed.VCardUID, Endpoint: "a@example.test", ExpectedRevision: aState.Revision,
		Policy: store.DeliveryDraftOnly, Actor: "owner", Reason: "keep absorbed draft only",
	})
	require.NoError(err)

	_, err = st.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: survivor.Revision, ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey: "merge-delivery-test", Actor: "owner",
	})
	require.NoError(err)

	afterWide, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: survivor.VCardUID})
	require.NoError(err)
	assert.Equal(store.DeliveryDraftOnly, afterWide.EffectivePolicy)
	assert.Nil(afterWide.StoredPolicy)

	afterRestricted, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: survivor.VCardUID, Endpoint: "a@example.test"})
	require.NoError(err)
	require.NotNil(afterRestricted.StoredPolicy)
	assert.Equal(store.DeliveryDraftOnly, *afterRestricted.StoredPolicy)

	// Merging an absorbed person with an explicit person-wide draft_only policy
	// must override a survivor's earlier per-address send_allowed on an overlapping address.
	survivor2, _ := addDeliveryTestPerson(t, st, "SurvivorOverlap", "shared@example.test")
	s2Addr, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: survivor2.VCardUID, Endpoint: "shared@example.test"})
	require.NoError(err)
	_, err = st.SetDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{
		PersonUID: survivor2.VCardUID, Endpoint: "shared@example.test", ExpectedRevision: s2Addr.Revision,
		Policy: store.DeliverySendAllowed, Actor: "owner", Reason: "approve shared on survivor",
	})
	require.NoError(err)

	absorbed2, _ := addDeliveryTestPerson(t, st, "AbsorbedOverlap", "shared@example.test")
	a2Wide, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: absorbed2.VCardUID})
	require.NoError(err)
	_, err = st.SetDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{
		PersonUID: absorbed2.VCardUID, ExpectedRevision: a2Wide.Revision,
		Policy: store.DeliveryDraftOnly, Actor: "owner", Reason: "restrict absorbed person wide",
	})
	require.NoError(err)

	_, err = st.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: survivor2.ID, AbsorbedID: absorbed2.ID,
		ExpectedSurvivorRevision: survivor2.Revision, ExpectedAbsorbedRevision: absorbed2.Revision,
		IdempotencyKey: "merge-delivery-overlap-wide-draft-only", Actor: "owner",
	})
	require.NoError(err)

	afterOverlap, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: survivor2.VCardUID, Endpoint: "shared@example.test"})
	require.NoError(err)
	require.NotNil(afterOverlap.StoredPolicy)
	assert.Equal(store.DeliveryDraftOnly, *afterOverlap.StoredPolicy)
	assert.Equal(store.DeliveryDraftOnly, afterOverlap.EffectivePolicy)

	delPerson, _ := addDeliveryTestPerson(t, st, "DeleteMe", "del@example.test")
	dState, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: delPerson.VCardUID, Endpoint: "del@example.test"})
	require.NoError(err)
	_, err = st.SetDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{
		PersonUID: delPerson.VCardUID, Endpoint: "del@example.test", ExpectedRevision: dState.Revision,
		Policy: store.DeliverySendAllowed, Actor: "owner", Reason: "approve before delete",
	})
	require.NoError(err)
	require.NoError(st.DeletePersonContext(ctx, delPerson.ID, delPerson.Revision))

	var auditCount int
	require.NoError(st.DB().QueryRowContext(ctx,
		st.Rebind(`SELECT COUNT(*) FROM delivery_policy_audit WHERE person_uid = ? AND reason = 'person_deleted'`),
		delPerson.VCardUID).Scan(&auditCount))
	assert.Equal(1, auditCount)
}

func TestDeliveryPolicyPersonRestrictionSurvivesMergeAndReversal(t *testing.T) {
	const chat = "!merged:example.test"
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	survivor, _ := addDeliveryTestPerson(t, st, "Survivor", "")
	absorbed, peer := messagingPerson(t, st, "absorbed")
	sourceID, _ := messagingConversation(t, st, "account", chat, "direct_chat", peer)
	setDeliveryRule(t, st, store.DeliveryPolicyQuery{SourceID: sourceID}, store.DeliverySendAllowed)
	setPersonDeliveryDefault(t, st, absorbed, store.DeliveryDraftOnly)
	merged, err := st.MergePersonsContext(ctx, store.PersonMergeRequest{
		SurvivorID: survivor.ID, AbsorbedID: absorbed.ID,
		ExpectedSurvivorRevision: survivor.Revision, ExpectedAbsorbedRevision: absorbed.Revision,
		IdempotencyKey: "merge-chat-restriction", Actor: "owner",
	})
	require.NoError(t, err)

	checkRestriction := func(uid, reason string) {
		t.Helper()
		state, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: uid})
		require.NoError(t, err)
		assert.Equal(t, new(store.DeliveryDraftOnly), state.StoredPolicy)
		assert.Equal(t, store.DeliveryDraftOnly, state.EffectivePolicy)
		var count int
		require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT COUNT(*) FROM delivery_policy_audit
			WHERE person_uid=? AND scope=? AND revision=? AND reason=? AND after_policy='draft_only'`),
			uid, store.DeliveryPersonAllRoutes, state.Revision, reason).Scan(&count))
		assert.Equal(t, 1, count)

		// The verified chat must follow its participant, even with an account allow.
		states, err := st.WithChatDeliveryAdmissionContext(ctx, sourceID, chat, func(context.Context) error {
			assert.Fail(t, "send attempted")
			return nil
		})
		var denied *store.DeliveryAdmissionError
		require.ErrorAs(t, err, &denied)
		assert.Equal(t, "draft_required", denied.Reason)
		require.Len(t, states, 1)
		assert.Equal(t, uid, states[0].PersonUID)
		assert.Equal(t, "person_default", states[0].InheritanceSource)
		assert.Equal(t, store.DeliveryDraftOnly, states[0].EffectivePolicy)
	}
	checkRestriction(survivor.VCardUID, "person_merged")

	split, err := st.SplitPersonMergeContext(ctx, store.PersonSplitRequest{
		SourcePersonID: survivor.ID, MergeID: merged.Merge.ID, ParticipantIDs: []int64{peer},
		ExpectedSourceRevision: merged.Person.Revision, IdempotencyKey: "reverse-chat-restriction", Actor: "owner",
	})
	require.NoError(t, err)
	require.True(t, split.ExactReversal)
	checkRestriction(split.NewPerson.VCardUID, "person_split")
}

func TestDeliveryAdmissionEnforcementAndFailureModes(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()

	source, err := st.GetOrCreateSourceContext(ctx, "imap", "sender@example.test")
	require.NoError(err)
	okPerson, _ := addDeliveryTestPerson(t, st, "Allowed", "ok@example.test")
	draftPerson, _ := addDeliveryTestPerson(t, st, "Blocked", "no@example.test")

	stOK, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: okPerson.VCardUID, Endpoint: "ok@example.test"})
	require.NoError(err)
	_, err = st.SetDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{
		PersonUID: okPerson.VCardUID, Endpoint: "ok@example.test", ExpectedRevision: stOK.Revision,
		Policy: store.DeliverySendAllowed, Actor: "owner", Reason: "allow",
	})
	require.NoError(err)

	calls := 0
	payload := []byte("keep-my-draft")
	receipt, err := st.ExecuteDeliveryContext(ctx, source.ID, []store.DeliveryPolicyQuery{
		{PersonUID: okPerson.VCardUID, Endpoint: "ok@example.test"},
		{PersonUID: draftPerson.VCardUID, Endpoint: "no@example.test"},
	}, payload, func(context.Context) error {
		calls++
		return nil
	})
	require.Error(err)
	assert.Zero(calls)
	assert.Equal("draft_required", receipt.Code)
	assert.False(receipt.ProviderAttempted)
	assert.Equal(payload, receipt.Content)

	receipt, err = st.ExecuteDeliveryContext(ctx, source.ID, []store.DeliveryPolicyQuery{
		{PersonUID: okPerson.VCardUID, Endpoint: "ok@example.test"},
	}, payload, func(context.Context) error {
		calls++
		return nil
	})
	require.NoError(err)
	assert.Equal(1, calls)
	assert.Equal("sent", receipt.Code)
	require.Len(receipt.Policies, 1)
	assert.Equal("contact_method", receipt.Policies[0].InheritanceSource)
	assert.True(receipt.ProviderAttempted)

	receipt, err = st.ExecuteDeliveryContext(ctx, source.ID, []store.DeliveryPolicyQuery{
		{PersonUID: okPerson.VCardUID, Endpoint: "ok@example.test"},
	}, payload, func(context.Context) error {
		return errors.New("smtp timeout")
	})
	require.Error(err)
	assert.Equal("delivery_uncertain", receipt.Code)
	assert.True(receipt.ProviderAttempted)

	noSend := func(context.Context) error {
		assert.Fail("send attempted")
		return nil
	}
	_, err = st.WithDeliveryAdmissionContext(ctx, source.ID, nil, noSend)
	var denied *store.DeliveryAdmissionError
	require.ErrorAs(err, &denied)
	assert.Equal("exact_recipients_required", denied.Reason)
	assert.Empty(denied.Policies)

	recipients := []store.DeliveryPolicyQuery{{PersonUID: okPerson.VCardUID, Endpoint: "ok@example.test"}}
	for _, id := range []int64{0, source.ID + 1} {
		states, err := st.WithDeliveryAdmissionContext(ctx, id, recipients, noSend)
		require.Error(err)
		require.Len(states, 1)
		assert.Equal("unknown_source", states[0].Reason)
	}

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	_, err = st.WithDeliveryAdmissionContext(cancelledCtx, source.ID, []store.DeliveryPolicyQuery{
		{PersonUID: okPerson.VCardUID, Endpoint: "ok@example.test"},
	}, func(context.Context) error {
		calls++
		return nil
	})
	require.Error(err)
	assert.Equal("admission_cancelled", store.DeliveryErrorCode(err))
	assert.Equal(1, calls)
}

func setDeliveryRule(t *testing.T, st *store.Store, q store.DeliveryPolicyQuery, policy store.DeliveryPolicy) *store.DeliveryPolicyReceipt {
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

func TestDeliveryPolicyScopePrecedence(t *testing.T) {
	const allow, draft = store.DeliverySendAllowed, store.DeliveryDraftOnly
	for _, tc := range []struct {
		name                             string
		account, domain, person, address store.DeliveryPolicy
		scope, reason                    string
		allowed                          bool
	}{
		{"account off", store.DeliveryOff, allow, allow, allow, "source", "source_off", false},
		{"address veto", allow, allow, allow, draft, "contact_method", "draft_required", false},
		{"address approval", draft, draft, draft, allow, "contact_method", "explicit_approval", true},
		{"person veto", allow, allow, draft, "", "person_default", "draft_required", false},
		{"person approval", draft, draft, allow, "", "person_default", "explicit_person_default", true},
		{"domain veto", allow, draft, "", "", "domain", "draft_required", false},
		{"domain approval", draft, allow, "", "", "domain", "explicit_domain_default", true},
		{"account fallback", allow, "", "", "", "source", "explicit_source_default", true},
		{"account restricted", draft, "", "", "", "source", "draft_required", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			source, err := st.GetOrCreateSourceContext(t.Context(), "imap", "sender@example.test")
			require.NoError(t, err)
			p, _ := addDeliveryTestPerson(t, st, "Peer", "peer@example.test")
			q := store.DeliveryPolicyQuery{PersonUID: p.VCardUID, Endpoint: "Peer@Example.Test"}
			setDeliveryRule(t, st, store.DeliveryPolicyQuery{SourceID: source.ID}, tc.account)
			if tc.domain != "" {
				setDeliveryRule(t, st, store.DeliveryPolicyQuery{Domain: "example.test"}, tc.domain)
			}
			if tc.person != "" {
				setPersonDeliveryDefault(t, st, p, tc.person)
			}
			if tc.address != "" {
				setDeliveryRule(t, st, q, tc.address)
			}
			attempted := false
			states, err := st.WithDeliveryAdmissionContext(t.Context(), source.ID, []store.DeliveryPolicyQuery{q}, func(context.Context) error { attempted = true; return nil })
			assert.Equal(t, tc.allowed, attempted)
			assert.Equal(t, tc.allowed, err == nil)
			require.Len(t, states, 1)
			assert.Equal(t, tc.scope, states[0].InheritanceSource)
			assert.Equal(t, tc.reason, states[0].Reason)
			if !tc.allowed {
				assert.Equal(t, draft, states[0].EffectivePolicy)
			}
		})
	}
}

func TestDeliveryPolicyExactDomains(t *testing.T) {
	st := testutil.NewTestStore(t)
	ctx := t.Context()
	source, err := st.GetOrCreateSourceContext(ctx, "imap", "sender@example.test")
	require.NoError(t, err)
	for _, host := range []string{"example.test", "xn--bcher-kva.test"} {
		setDeliveryRule(t, st, store.DeliveryPolicyQuery{Domain: host}, store.DeliverySendAllowed)
	}
	for _, tc := range []struct{ email, domain string }{
		{"peer@Example.Test", "example.test"}, {"peer@xn--bcher-kva.test", "xn--bcher-kva.test"},
		{"peer@www.example.test", ""}, {"peer@sub.example.test", ""}, {"peer@localhost", ""},
	} {
		p, _ := addDeliveryTestPerson(t, st, "Peer", tc.email)
		q := store.DeliveryPolicyQuery{PersonUID: p.VCardUID, Endpoint: tc.email}
		state, err := st.GetDeliveryPolicyContext(t.Context(), q)
		require.NoError(t, err, tc.email)
		assert.Equal(t, tc.domain, state.Domain)
		states, err := st.WithDeliveryAdmissionContext(ctx, source.ID, []store.DeliveryPolicyQuery{q}, func(context.Context) error { return nil })
		assert.Equal(t, tc.domain != "", err == nil, tc.email)
		require.Len(t, states, 1)
		assert.Equal(t, state.InheritanceSource, states[0].InheritanceSource)
		assert.Equal(t, state.EffectivePolicy, states[0].EffectivePolicy)
		assert.Equal(t, tc.domain != "", states[0].EffectivePolicy == store.DeliverySendAllowed, tc.email)
	}
	for _, host := range []string{"https://example.test", "a@example.test", "example.test:443", "*.example.test", "127.0.0.1", "localhost", "Example.test", "bücher.test", "example.test."} {
		_, err := st.GetDeliveryPolicyContext(t.Context(), store.DeliveryPolicyQuery{Domain: host})
		require.ErrorIs(t, err, store.ErrDeliveryPolicyInvalid, host)
	}
}

func TestDeliveryPolicyInheritedAliases(t *testing.T) {
	const ascii, unicode = "peer@xn--bcher-kva.test", "peer@bücher.test"
	const allow, draft = store.DeliverySendAllowed, store.DeliveryDraftOnly
	for _, tc := range []struct {
		name, email, alias                        string
		domain                                    store.DeliveryPolicy
		restrict, retire, other, observed, person bool
		reason                                    string
	}{
		{name: "restricted twin", email: ascii, alias: unicode, domain: allow, restrict: true, reason: "alias_spelling"},
		{name: "policy only", email: ascii, alias: unicode, domain: allow, restrict: true, retire: true, reason: "alias_spelling"},
		{name: "another owner", email: ascii, alias: unicode, domain: allow, other: true, reason: "alias_spelling"},
		{name: "fullwidth", email: "peer@example.test", alias: "peer@ｅxample.test", reason: "alias_spelling"},
		{name: "unicode domain", email: unicode, domain: allow, reason: "alias_spelling"},
		{name: "other domain", email: ascii, alias: "peer@bücher.example", domain: allow, reason: "explicit_domain_default"},
		{name: "other local part", email: ascii, alias: "another@bücher.test", reason: "explicit_source_default"},
		{name: "observation", email: ascii, alias: unicode, observed: true, reason: "explicit_source_default"},
		{name: "display name", email: ascii, alias: "Peer <peer@bücher.test>", reason: "explicit_source_default"},
		{name: "domain veto", email: unicode, domain: draft, reason: "draft_required"},
		{name: "person approval", email: ascii, alias: unicode, person: true, reason: "explicit_person_default"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			st := testutil.NewTestStore(t)
			source, err := st.GetOrCreateSourceContext(ctx, "imap", "sender@example.test")
			require.NoError(t, err)
			setDeliveryRule(t, st, store.DeliveryPolicyQuery{SourceID: source.ID}, allow)
			if tc.domain != "" {
				setDeliveryRule(t, st, store.DeliveryPolicyQuery{Domain: "xn--bcher-kva.test"}, tc.domain)
			}
			p, _ := addDeliveryTestPerson(t, st, "Peer", tc.email)
			if tc.other {
				addDeliveryTestPerson(t, st, "Other", tc.alias)
			} else if tc.alias != "" {
				provenance := store.ProvenanceUser
				if tc.observed {
					provenance = store.ProvenanceArchiveObservation
				}
				cp, err := st.AddPersonContactPointContext(ctx, p.ID, store.PersonContactPointInput{
					AddressKind: store.ContactAddressEmail, OriginalValue: tc.alias, Envelope: store.ValueEnvelopeInput{Source: provenance},
				})
				require.NoError(t, err)
				if tc.restrict {
					setDeliveryRule(t, st, store.DeliveryPolicyQuery{PersonUID: p.VCardUID, Endpoint: tc.alias}, draft)
				}
				if tc.retire {
					_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE person_contact_points SET active_until=CURRENT_TIMESTAMP WHERE id=?`), cp.Envelope.ID)
					require.NoError(t, err)
				}
			}
			recipients := []store.DeliveryPolicyQuery{{PersonUID: p.VCardUID, Endpoint: tc.email}}
			if tc.person {
				setPersonDeliveryDefault(t, st, p, allow)
				recipients = append(recipients, store.DeliveryPolicyQuery{PersonUID: p.VCardUID, Endpoint: tc.alias})
			}
			const points = "SELECT normalized_value FROM person_contact_points ORDER BY id"
			const rules = "SELECT mailbox || policy FROM delivery_policies ORDER BY mailbox"
			beforePoints, beforeRules := queryStrings(t, st, points), queryStrings(t, st, rules)
			attempted := false
			states, err := st.WithDeliveryAdmissionContext(ctx, source.ID, recipients, func(context.Context) error { attempted = true; return nil })
			allowed := tc.reason != "alias_spelling" && tc.reason != "draft_required"
			assert.Equal(t, allowed, attempted)
			assert.Equal(t, allowed, err == nil)
			require.Len(t, states, len(recipients))
			for _, state := range states {
				assert.Equal(t, tc.reason, state.Reason)
				if tc.reason == "alias_spelling" {
					assert.Equal(t, draft, state.EffectivePolicy)
					assert.Equal(t, "system_default", state.InheritanceSource)
				}
			}
			assert.Equal(t, beforePoints, queryStrings(t, st, points))
			assert.Equal(t, beforeRules, queryStrings(t, st, rules))
		})
	}
}

func TestDeliveryPolicyScopeValidation(t *testing.T) {
	st := testutil.NewTestStore(t)
	for _, w := range []store.DeliveryPolicyWrite{
		{}, {SourceID: -1}, {SourceID: 1, PersonUID: "person"}, {SourceID: 1, Domain: "example.test"},
		{Domain: "example.test", PersonUID: "person"}, {Domain: "example.test", Endpoint: "a@example.test"},
		{SourceID: 1, Endpoint: "a@example.test"}, {SourceID: 1, ScopeAcknowledgement: store.DeliveryPersonAllRoutes},
		{Domain: "example.test", ScopeAcknowledgement: store.DeliveryPersonAllRoutes},
		{Domain: "example.test", Policy: store.DeliveryOff}, {PersonUID: "person", Policy: store.DeliveryOff},
	} {
		w.Actor, w.Reason, w.ExpectedRevision = "owner", "invalid", 1
		if w.Policy == "" {
			w.Policy = store.DeliverySendAllowed
		}
		_, err := st.SetDeliveryPolicyContext(t.Context(), w)
		require.ErrorIs(t, err, store.ErrDeliveryPolicyInvalid, w)
		assert.Equal(t, "invalid_policy", store.DeliveryErrorCode(err))
	}
	_, err := st.GetDeliveryPolicyContext(t.Context(), store.DeliveryPolicyQuery{})
	require.ErrorIs(t, err, store.ErrDeliveryPolicyInvalid)
	_, err = st.SetDeliveryPolicyContext(t.Context(), store.DeliveryPolicyWrite{SourceID: 999, ExpectedRevision: 1, Actor: "owner", Reason: "missing", Policy: store.DeliveryOff})
	require.ErrorIs(t, err, store.ErrSourceNotFound)
	assert.Equal(t, "unknown_source", store.DeliveryErrorCode(err))
}

// Normal writes reject these values. Simulate a corrupt archive to check that
// neither a bad account rule nor a bad domain rule can fall through to an allow.
func TestDeliveryAdmissionInvalidStoredScopes(t *testing.T) {
	for _, tc := range []struct {
		name, policy string
		source       bool
	}{
		{"unknown account rule", "unknown", true},
		{"unknown domain rule", "unknown", false},
		// An empty stored value must not act like a missing rule and inherit the account allow.
		{"empty domain rule", "", false},
		{"account-only rule on domain", "off", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			st := testutil.NewTestStore(t)
			source, err := st.GetOrCreateSourceContext(ctx, "imap", "sender@example.test")
			require.NoError(t, err)
			p, _ := addDeliveryTestPerson(t, st, "Peer", "peer@example.test")
			account := store.DeliveryPolicyQuery{SourceID: source.ID}
			scope := account
			if tc.source {
				setPersonDeliveryDefault(t, st, p, store.DeliverySendAllowed)
				_, err = st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO delivery_source_policies(source_id,policy) VALUES (?,?)`), source.ID, tc.policy)
			} else {
				setDeliveryRule(t, st, account, store.DeliverySendAllowed)
				scope = store.DeliveryPolicyQuery{Domain: "example.test"}
				_, err = st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO delivery_domain_policies(domain,policy) VALUES (?,?)`), scope.Domain, tc.policy)
			}
			require.NoError(t, err)
			_, err = st.GetDeliveryPolicyContext(ctx, scope)
			require.Error(t, err)
			recipients := []store.DeliveryPolicyQuery{{PersonUID: p.VCardUID, Endpoint: "peer@example.test"}}
			_, err = st.WithDeliveryAdmissionContext(ctx, source.ID, recipients, func(context.Context) error {
				assert.Fail(t, "send attempted")
				return nil
			})
			require.Error(t, err)
			assert.Equal(t, "admission_unavailable", store.DeliveryErrorCode(err))
		})
	}
}

func TestDeliveryAdmissionDecisionsInRecipientOrder(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(ctx, "imap", "sender@example.test")
	require.NoError(t, err)
	setDeliveryRule(t, st, store.DeliveryPolicyQuery{SourceID: source.ID}, store.DeliverySendAllowed)
	setDeliveryRule(t, st, store.DeliveryPolicyQuery{Domain: "example.test"}, store.DeliverySendAllowed)
	p, _ := addDeliveryTestPerson(t, st, "Peer", "peer@example.test")
	_, err = st.AddPersonContactPointContext(ctx, p.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "observed@other.test", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation},
	})
	require.NoError(t, err)
	shared, _ := addDeliveryTestPerson(t, st, "Shared", "shared@example.test")
	addDeliveryTestPerson(t, st, "Other", "shared@example.test")
	recipients := []store.DeliveryPolicyQuery{
		{PersonUID: p.VCardUID, Endpoint: "peer@example.test"},
		{PersonUID: "missing", Endpoint: "peer@example.test"},
		{PersonUID: p.VCardUID, Endpoint: "unsaved@example.test"},
		{PersonUID: p.VCardUID, Endpoint: "observed@other.test"},
		{PersonUID: shared.VCardUID, Endpoint: "shared@example.test"},
		{PersonUID: p.VCardUID},
		// A repeated address after a denial still needs its own decision.
		{PersonUID: p.VCardUID, Endpoint: "peer@example.test"},
	}
	noSend := func(context.Context) error {
		assert.Fail(t, "send attempted")
		return nil
	}
	receipt, err := st.ExecuteDeliveryContext(ctx, source.ID, recipients, []byte("draft"), noSend)
	var denied *store.DeliveryAdmissionError
	require.ErrorAs(t, err, &denied)
	assert.Equal(t, "unresolved_recipient", denied.Reason)
	assert.Equal(t, "draft_required", receipt.Code)
	assert.Equal(t, []byte("draft"), receipt.Content)
	assert.Equal(t, denied.Policies, receipt.Policies)
	require.Len(t, receipt.Policies, len(recipients))
	for i, reason := range []string{
		"explicit_domain_default", "unresolved_recipient", "detached_endpoint", "detached_endpoint",
		"ambiguous_endpoint", "unresolved_recipient", "explicit_domain_default",
	} {
		got := receipt.Policies[i]
		assert.Equal(t, reason, got.Reason)
		assert.Equal(t, recipients[i].PersonUID, got.PersonUID)
		assert.Equal(t, recipients[i].Endpoint, got.Endpoint)
		assert.Equal(t, reason == "explicit_domain_default", got.EffectivePolicy == store.DeliverySendAllowed)
	}

	// The account veto must also cover unresolvable and malformed recipients.
	setDeliveryRule(t, st, store.DeliveryPolicyQuery{SourceID: source.ID}, store.DeliveryOff)
	recipients = []store.DeliveryPolicyQuery{
		{PersonUID: "missing", Endpoint: "peer@example.test"},
		{PersonUID: p.VCardUID, Endpoint: "malformed"},
		{},
		{SourceID: source.ID + 1}, // The sending account must still own the veto.
		{PersonUID: p.VCardUID, Endpoint: "peer@example.test"},
	}
	states, err := st.WithDeliveryAdmissionContext(ctx, source.ID, recipients, noSend)
	require.ErrorAs(t, err, &denied)
	assert.Equal(t, "source_off", denied.Reason)
	assert.Equal(t, states, denied.Policies)
	require.Len(t, states, len(recipients))
	for i, state := range states {
		assert.Equal(t, recipients[i].PersonUID, state.PersonUID)
		assert.Equal(t, recipients[i].Endpoint, state.Endpoint)
		assert.Equal(t, source.ID, state.SourceID)
		assert.Equal(t, "source", state.InheritanceSource)
		assert.Equal(t, "source_off", state.Reason)
		assert.Equal(t, store.DeliveryDraftOnly, state.EffectivePolicy)
	}
}

func TestDeliveryPolicyScopeRevisions(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(ctx, "imap", "sender@example.test")
	require.NoError(t, err)
	for _, q := range []store.DeliveryPolicyQuery{{SourceID: source.ID}, {Domain: "example.test"}} {
		receipt := setDeliveryRule(t, st, q, store.DeliverySendAllowed)
		require.NotNil(t, receipt.Audit)
		assert.Nil(t, receipt.Audit.BeforePolicy)
		assert.Equal(t, new(store.DeliverySendAllowed), receipt.Audit.AfterPolicy)
		if q.Domain != "" {
			assert.Equal(t, "domain:example.test", receipt.Audit.Scope)
		} else {
			assert.Equal(t, fmt.Sprintf("source:%d", source.ID), receipt.Audit.Scope)
		}
		noop := setDeliveryRule(t, st, q, store.DeliverySendAllowed)
		assert.Nil(t, noop.Audit)
		assert.Equal(t, int64(2), noop.After.Revision)
		w := store.DeliveryPolicyWrite{Domain: q.Domain, SourceID: q.SourceID, Actor: "owner", Reason: "clear", ExpectedRevision: 1}
		_, err = st.ClearDeliveryPolicyContext(ctx, w)
		require.ErrorIs(t, err, store.ErrDeliveryPolicyRevisionConflict)
		w.ExpectedRevision = 2
		cleared, err := st.ClearDeliveryPolicyContext(ctx, w)
		require.NoError(t, err)
		require.NotNil(t, cleared.Audit)
		assert.Nil(t, cleared.Audit.AfterPolicy)
		assert.Equal(t, new(store.DeliverySendAllowed), cleared.Audit.BeforePolicy)
		assert.Equal(t, int64(3), cleared.After.Revision)
		again := setDeliveryRule(t, st, q, store.DeliverySendAllowed)
		assert.Equal(t, int64(4), again.After.Revision)
	}

	// Only saved addresses inherit the domain grant. Neither target has an account.
	p, _ := addDeliveryTestPerson(t, st, "Peer", "peer@example.test")
	for _, endpoint := range []string{"", "peer@example.test"} {
		q := store.DeliveryPolicyQuery{PersonUID: p.VCardUID, Endpoint: endpoint}
		restricted := setDeliveryRule(t, st, q, store.DeliveryDraftOnly)
		wantSource, wantPolicy := "system_default", store.DeliveryDraftOnly
		if endpoint != "" {
			wantSource, wantPolicy = "domain", store.DeliverySendAllowed
		}
		assert.Equal(t, wantSource, restricted.Before.InheritanceSource)
		cleared, err := st.ClearDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{
			PersonUID: p.VCardUID, Endpoint: endpoint, ExpectedRevision: restricted.After.Revision, Actor: "owner", Reason: "restore",
		})
		require.NoError(t, err)
		assert.Equal(t, wantSource, cleared.After.InheritanceSource)
		assert.Equal(t, wantPolicy, cleared.After.EffectivePolicy)
	}
}

func TestDeliveryPolicySourceRemoval(t *testing.T) {
	for _, withRule := range []bool{true, false} {
		t.Run(fmt.Sprint("rule=", withRule), func(t *testing.T) {
			ctx := t.Context()
			st := testutil.NewTestStore(t)
			source, err := st.GetOrCreateSourceContext(ctx, "imap", "old@example.test")
			require.NoError(t, err)
			q := store.DeliveryPolicyQuery{SourceID: source.ID}
			if withRule {
				setDeliveryRule(t, st, q, store.DeliverySendAllowed)
			}
			before, err := st.GetDeliveryPolicyContext(ctx, q)
			require.NoError(t, err)
			if withRule {
				_, _, err = st.RemoveSourceSerialized(ctx, source.ID)
			} else {
				err = st.RemoveSource(source.ID)
			}
			require.NoError(t, err)
			var reason, actor string
			var policy *store.DeliveryPolicy
			require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT reason,actor,before_policy FROM delivery_policy_audit WHERE scope=? AND revision=? AND after_policy IS NULL`), fmt.Sprintf("source:%d", source.ID), before.Revision+1).Scan(&reason, &actor, &policy))
			assert.Equal(t, "source_removed", reason)
			assert.Equal(t, "system", actor)
			assert.Equal(t, before.StoredPolicy, policy)
			// Exercise SQLite's normal ID reuse and simulate the same reuse on PostgreSQL.
			if st.IsPostgreSQL() {
				_, err = st.DB().ExecContext(ctx, st.Rebind(`INSERT INTO sources(id,source_type,identifier) OVERRIDING SYSTEM VALUE VALUES (?,'imap','new@example.test')`), source.ID)
				require.NoError(t, err)
			}
			replacement, err := st.GetOrCreateSourceContext(ctx, "imap", "new@example.test")
			require.NoError(t, err)
			require.Equal(t, source.ID, replacement.ID)
			state, err := st.GetDeliveryPolicyContext(ctx, q)
			require.NoError(t, err)
			assert.Nil(t, state.StoredPolicy)
			assert.Greater(t, state.Revision, before.Revision)
			_, err = st.SetDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{SourceID: source.ID, ExpectedRevision: before.Revision, Actor: "owner", Reason: "late", Policy: store.DeliverySendAllowed})
			require.ErrorIs(t, err, store.ErrDeliveryPolicyRevisionConflict)
		})
	}
}

func TestDeliveryPolicySourceMerge(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	from, err := st.GetOrCreateSourceContext(ctx, "beeper", "history-example")
	require.NoError(t, err)
	into, err := st.GetOrCreateSourceContext(ctx, "beeper", "live-example")
	require.NoError(t, err)
	q := store.DeliveryPolicyQuery{SourceID: from.ID}
	req := store.MergeSourcesRequest{FromSourceID: from.ID, IntoSourceID: into.ID}
	setDeliveryRule(t, st, q, store.DeliveryOff)
	_, err = st.MergeSourcesContext(ctx, req)
	require.ErrorContains(t, err, "sending is off")
	setDeliveryRule(t, st, q, store.DeliverySendAllowed)
	_, err = st.MergeSourcesContext(ctx, req)
	require.NoError(t, err)
	state, err := st.GetDeliveryPolicyContext(ctx, q)
	require.NoError(t, err)
	assert.Equal(t, "source_retired", state.Reason)
	assert.Equal(t, store.DeliveryDraftOnly, state.EffectivePolicy)
	assert.Equal(t, new(store.DeliverySendAllowed), state.StoredPolicy)
	_, err = st.ClearDeliveryPolicyContext(ctx, store.DeliveryPolicyWrite{SourceID: from.ID, ExpectedRevision: state.Revision, Actor: "owner", Reason: "clear"})
	assert.Equal(t, "source_retired", store.DeliveryErrorCode(err))
	dest, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{SourceID: into.ID})
	require.NoError(t, err)
	assert.Nil(t, dest.StoredPolicy)
	p, _ := addDeliveryTestPerson(t, st, "Peer", "peer@example.test")
	setPersonDeliveryDefault(t, st, p, store.DeliverySendAllowed)
	states, err := st.WithDeliveryAdmissionContext(ctx, from.ID, []store.DeliveryPolicyQuery{{PersonUID: p.VCardUID, Endpoint: "peer@example.test"}}, func(context.Context) error { assert.Fail(t, "send attempted"); return nil })
	require.Error(t, err)
	require.Len(t, states, 1)
	assert.Equal(t, "source_retired", states[0].Reason)
}
