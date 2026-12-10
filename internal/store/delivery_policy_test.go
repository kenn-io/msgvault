package store_test

import (
	"context"
	"errors"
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
	s2, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: p.VCardUID, Endpoint: "bob2@example.test"})
	require.NoError(err)
	assert.Equal(store.DeliveryDraftOnly, s2.EffectivePolicy)
	assert.Equal("approval_predates_address", s2.Reason)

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
	lapsed, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{PersonUID: alice.VCardUID, Endpoint: "shared@example.test"})
	require.NoError(err)
	assert.Equal(store.DeliveryDraftOnly, lapsed.EffectivePolicy)
	assert.Equal("binding_changed", lapsed.Reason)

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

func TestDeliveryAdmissionEnforcementAndFailureModes(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()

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
	receipt, err := st.ExecuteDeliveryContext(ctx, []store.DeliveryPolicyQuery{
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

	receipt, err = st.ExecuteDeliveryContext(ctx, []store.DeliveryPolicyQuery{
		{PersonUID: okPerson.VCardUID, Endpoint: "ok@example.test"},
	}, payload, func(context.Context) error {
		calls++
		return nil
	})
	require.NoError(err)
	assert.Equal(1, calls)
	assert.Equal("sent", receipt.Code)
	assert.True(receipt.ProviderAttempted)

	receipt, err = st.ExecuteDeliveryContext(ctx, []store.DeliveryPolicyQuery{
		{PersonUID: okPerson.VCardUID, Endpoint: "ok@example.test"},
	}, payload, func(context.Context) error {
		return errors.New("smtp timeout")
	})
	require.Error(err)
	assert.Equal("delivery_uncertain", receipt.Code)
	assert.True(receipt.ProviderAttempted)

	cancelledCtx, cancel := context.WithCancel(ctx)
	cancel()
	err = st.WithDeliveryAdmissionContext(cancelledCtx, []store.DeliveryPolicyQuery{
		{PersonUID: okPerson.VCardUID, Endpoint: "ok@example.test"},
	}, func(context.Context) error {
		calls++
		return nil
	})
	require.Error(err)
	assert.Equal("admission_cancelled", store.DeliveryErrorCode(err))
	assert.Equal(1, calls)
}
