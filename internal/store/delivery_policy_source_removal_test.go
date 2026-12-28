package store_test

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestDeliveryPolicySourceRemoval(t *testing.T) {
	for _, serialized := range []bool{true, false} {
		t.Run(fmt.Sprint("serialized=", serialized), func(t *testing.T) {
			ctx := t.Context()
			st := testutil.NewTestStore(t)
			remove := func(id int64) {
				t.Helper()
				var err error
				if serialized {
					_, _, err = st.RemoveSourceSerialized(ctx, id)
				} else {
					err = st.RemoveSource(id)
				}
				require.NoError(t, err)
			}
			audits := func(id int64) (count int) {
				t.Helper()
				require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT COUNT(*) FROM delivery_policy_audit WHERE scope=?`), fmt.Sprintf("source:%d", id)).Scan(&count))
				return count
			}
			plain, err := st.GetOrCreateSourceContext(ctx, "imap", "plain@example.test")
			require.NoError(t, err)
			remove(plain.ID)
			assert.Zero(t, audits(plain.ID))

			source, err := st.GetOrCreateSourceContext(ctx, "imap", "old@example.test")
			require.NoError(t, err)
			q := store.DeliveryPolicyQuery{SourceID: source.ID}
			storetest.SetDeliveryRule(t, st, q, store.DeliverySendAllowed)
			before, err := st.GetDeliveryPolicyContext(ctx, q)
			require.NoError(t, err)
			remove(source.ID)
			var reason, actor string
			var policy *store.DeliveryPolicy
			require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`SELECT reason,actor,before_policy FROM delivery_policy_audit WHERE scope=? AND revision=? AND after_policy IS NULL`), fmt.Sprintf("source:%d", source.ID), before.Revision+1).Scan(&reason, &actor, &policy))
			assert.Equal(t, "source_removed", reason)
			assert.Equal(t, "system", actor)
			assert.Equal(t, before.StoredPolicy, policy)

			again, err := st.GetOrCreateSourceContext(ctx, "imap", "old@example.test")
			require.NoError(t, err)
			state, err := st.GetDeliveryPolicyContext(ctx, store.DeliveryPolicyQuery{SourceID: again.ID})
			require.NoError(t, err)
			assert.Nil(t, state.StoredPolicy)
		})
	}
}
