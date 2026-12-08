package store_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// linkAppreciationThanksBrief gives key a proof-of-thanks link to a real
// brief, so transfers can be checked for leaving that link behind.
func linkAppreciationThanksBrief(t *testing.T, st *store.Store, key string) int64 {
	t.Helper()
	ctx := t.Context()
	participant, err := st.EnsureParticipant("thanks-"+key[:8]+"@example.test", "Thanks", "example.test")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipant(participant)
	require.NoError(t, err)
	now := time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC)
	fp := strings.Repeat("a", 64)
	var genID, briefID int64
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`
		INSERT INTO person_fact_generations
			(person_id, generation_key, source_cursors_json, program_id, program_version,
			 program_fingerprint, catalog_fingerprint, provider, provider_version,
			 model, model_version, provider_policy_fingerprint, resolved_at)
		VALUES (?, 'thanks-gen', '{}', 'prog', '1', ?, 'cat', 'prov', '1', 'model', '1', 'policy', ?)
		RETURNING id`), person.ID, fp, now).Scan(&genID))
	require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(`
		INSERT INTO person_briefs
			(person_id, version, generation_id, status, program_id, program_version,
			 program_fingerprint, provider, provider_version, model, model_version,
			 provider_policy_fingerprint, boundary_json, structured_json, rendered_text,
			 renderer_policy, generated_at)
		VALUES (?, 1, ?, 'current', 'prog', '1', ?, 'prov', '1', 'model', '1', 'policy',
		        '{}', '{}', 'brief text', 'v1', ?)
		RETURNING id`), person.ID, genID, fp, now).Scan(&briefID))
	result, err := st.DB().ExecContext(ctx, st.Rebind(`UPDATE person_appreciation_state SET thanks_brief_id = ? WHERE contribution_key = ?`), briefID, key)
	require.NoError(t, err)
	updated, err := result.RowsAffected()
	require.NoError(t, err)
	require.Equal(t, int64(1), updated)
	return briefID
}

func TestTeamsMigrationTransfersAppreciationDismissal(t *testing.T) {
	for _, tc := range []struct {
		name                            string
		duplicate, destinationDismissed bool
	}{{name: "rename"}, {name: "duplicate-copy", duplicate: true}, {name: "duplicate-preserves-first", duplicate: true, destinationDismissed: true}} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			source, err := st.GetOrCreateSource("teams", "owner@example.test")
			require.NoError(t, err)
			conversation, err := st.EnsureConversationWithType(source.ID, "direct", "direct_chat", "Direct")
			require.NoError(t, err)
			insertStoreTestMessage(t, st, source.ID, conversation, "legacy")
			if tc.duplicate {
				insertStoreTestMessage(t, st, source.ID, conversation, "scoped")
			}
			oldKey, err := peoplesweep.AppreciationContributionKey("teams", source.Identifier, "legacy")
			require.NoError(t, err)
			newKey, err := peoplesweep.AppreciationContributionKey("teams", source.Identifier, "scoped")
			require.NoError(t, err)
			at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
			_, err = st.RecordPersonAppreciationDismissalContext(t.Context(), oldKey, "person-test", "owner", at)
			require.NoError(t, err)
			briefID := linkAppreciationThanksBrief(t, st, oldKey)
			if tc.destinationDismissed {
				_, err = st.RecordPersonAppreciationDismissalContext(t.Context(), newKey, "other-person", "first-owner", at.Add(-time.Hour))
				require.NoError(t, err)
			}
			_, err = st.MigrateSourceMessageID(t.Context(), source.ID, conversation, "legacy", "scoped")
			require.NoError(t, err)
			states, err := st.GetPersonAppreciationStatesContext(t.Context(), []string{oldKey, newKey})
			require.NoError(t, err)
			require.Len(t, states, 2)
			require.NotNil(t, states[newKey].DismissedBy)
			wantActor := "owner"
			if tc.destinationDismissed {
				wantActor = "first-owner"
			}
			assert.Equal(t, wantActor, *states[newKey].DismissedBy)
			assert.Nil(t, states[newKey].ThanksBriefID)
			assert.NotNil(t, states[oldKey].DismissedAt)
			require.NotNil(t, states[oldKey].ThanksBriefID)
			assert.Equal(t, briefID, *states[oldKey].ThanksBriefID)
		})
	}
}
