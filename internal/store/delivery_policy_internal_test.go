package store

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestDeliveryAdmissionRefusesInheritedSnapshot(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	ctx := t.Context()
	st, err := OpenForTest(ctx, filepath.Join(t.TempDir(), "delivery-snap.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(st.Close()) })
	require.NoError(st.InitSchema())

	p, err := st.CreateStandalonePersonContext(ctx, PersonCreateInput{Name: "Allowed"})
	require.NoError(err)
	_, err = st.AddPersonContactPointContext(ctx, p.ID, PersonContactPointInput{
		AddressKind: ContactAddressEmail, OriginalValue: "ok@example.test",
		Envelope: ValueEnvelopeInput{Source: ProvenanceUser},
	})
	require.NoError(err)
	state, err := st.GetDeliveryPolicyContext(ctx, DeliveryPolicyQuery{PersonUID: p.VCardUID, Endpoint: "ok@example.test"})
	require.NoError(err)
	_, err = st.SetDeliveryPolicyContext(ctx, DeliveryPolicyWrite{
		PersonUID: p.VCardUID, Endpoint: "ok@example.test", ExpectedRevision: state.Revision,
		Policy: DeliverySendAllowed, Actor: "owner", Reason: "allow",
	})
	require.NoError(err)

	err = st.withReadSnapshotContext(ctx, func(_ *loggedTx) error {
		snapCtx := context.WithValue(ctx, readSnapshotKey{}, &readSnapshot{db: st.db.DB})
		_, err := st.WithDeliveryAdmissionContext(snapCtx, 1, []DeliveryPolicyQuery{
			{PersonUID: p.VCardUID, Endpoint: "ok@example.test"},
		}, func(context.Context) error { return nil })
		return err
	})
	require.Error(err)
	assert.Contains(err.Error(), "admission_snapshot_inherited")
}

func TestDeliveryPolicyAuditLookupUsesIndexSQLite(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, err := OpenForTest(t.Context(), filepath.Join(t.TempDir(), "delivery-plan.db"))
	require.NoError(err)
	t.Cleanup(func() { require.NoError(st.Close()) })
	require.NoError(st.InitSchema())

	rows, err := st.DB().QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+st.deliveryApprovalCoversPointsQuery(),
		"example-person", DeliveryPersonAllRoutes, 1)
	require.NoError(err)
	defer func() { require.NoError(rows.Close()) }()
	var details []string
	for rows.Next() {
		var id, parent, unused int
		var detail string
		require.NoError(rows.Scan(&id, &parent, &unused, &detail))
		details = append(details, detail)
	}
	require.NoError(rows.Err())
	plan := strings.Join(details, "\n")
	assert.Contains(plan, "SEARCH delivery_policy_audit USING INDEX idx_delivery_policy_audit_latest")
	assert.NotContains(plan, "USE TEMP B-TREE")
}
