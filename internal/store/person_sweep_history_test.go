package store_test

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sweep"
)

func TestPersonSweepShowWithheldEvidence(t *testing.T) {
	for _, scenario := range []string{"removed", "merged twice", "merged cold", "deleted upstream", "deleted locally", "unknown ref"} {
		t.Run(scenario, func(t *testing.T) {
			f, worker, _ := newProjectionFreshnessSweep(t)
			ctx := t.Context()
			st := f.store
			attempts, err := sweep.New(st.Core()).ListPersonSweepAttempts(ctx, peoplesweep.AttemptFilter{Limit: 2})
			require.NoError(t, err)
			require.Len(t, attempts, 1)
			check := func(visible bool) *peoplesweep.AttemptChanges {
				t.Helper()
				got, err := st.GetPersonSweepAttemptChangesContext(ctx, attempts[0].ID)
				require.NoError(t, err)
				require.Len(t, got.Targets, 1)
				require.Len(t, got.Targets[0].Decisions, 1)
				evidence := got.Targets[0].Decisions[0].Evidence
				require.Len(t, evidence, 1)
				assert.Equal(t, !visible, evidence[0].ExcerptRemoved)
				assert.Equal(t, visible, evidence[0].Supported)
				data, err := json.Marshal(got)
				require.NoError(t, err)
				assert.Equal(t, visible, strings.Contains(string(data), "I live in Lisbon"))
				assert.NotContains(t, string(data), "source_ref")
				assert.NotContains(t, string(data), "person-sweep/")
				return got
			}
			check(true)
			switch scenario {
			case "removed":
				require.NoError(t, st.SetConversationPolicyOverride(ctx, f.sourceID, "person-sweep-chat", conversationpolicy.Cold))
				check(false)
				require.NoError(t, st.SetConversationPolicyOverride(ctx, f.sourceID, "person-sweep-chat", conversationpolicy.Full))
				require.NoError(t, st.RemoveSource(f.sourceID))
				check(false)
				later := worker.Clock().Add(time.Second)
				worker.Clock = func() time.Time { return later }
				runFreshnessSweep(t, worker, f.alicePersonID)
				got := check(false)
				assert.Empty(t, got.EvidenceStatusEvents, "later support events belong to another generation")
				return
			case "merged twice":
				var destinations [2]int64
				for i := range destinations {
					dest, err := st.GetOrCreateSource("slack", fmt.Sprintf("sweep-destination-%d", i))
					require.NoError(t, err)
					destinations[i] = dest.ID
				}
				_, err = st.MergeSourcesContext(ctx, store.MergeSourcesRequest{FromSourceID: f.sourceID, IntoSourceID: destinations[0]})
				require.NoError(t, err)
				// A sweep between the merges cites the account in the middle.
				var id int64
				var stored string
				require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT id, source_ref FROM person_fact_evidence WHERE source_class='archive'`).Scan(&id, &stored))
				ref, err := peoplesweep.DecodePersonSweepEvidenceRef(stored)
				require.NoError(t, err)
				ref.SourceMessageID = fmt.Sprintf("msgvault-archive:%d:%d", f.sourceID, ref.MessageID)
				ref.SourceID = destinations[0]
				stored, err = peoplesweep.EncodePersonSweepEvidenceRef(ref)
				require.NoError(t, err)
				_, err = st.DB().ExecContext(ctx, st.Rebind(`UPDATE person_fact_evidence SET source_ref=? WHERE id=?`), stored, id)
				require.NoError(t, err)
				_, err = st.MergeSourcesContext(ctx, store.MergeSourcesRequest{FromSourceID: destinations[0], IntoSourceID: destinations[1]})
				require.NoError(t, err)
				check(true)
				return
			case "merged cold":
				dest, err := st.GetOrCreateSource("slack", "sweep-destination")
				require.NoError(t, err)
				_, err = st.MergeSourcesContext(ctx, store.MergeSourcesRequest{FromSourceID: f.sourceID, IntoSourceID: dest.ID})
				require.NoError(t, err)
				var room string
				require.NoError(t, st.DB().QueryRowContext(ctx, st.Rebind(
					`SELECT source_conversation_id FROM conversations WHERE source_id = ? AND id = ?`),
					dest.ID, f.conversationID).Scan(&room))
				require.NoError(t, st.SetConversationPolicyOverride(ctx, dest.ID, room, conversationpolicy.Full))
				check(true)
				require.NoError(t, st.SetConversationPolicyOverride(ctx, dest.ID, room, conversationpolicy.Cold))
			case "deleted upstream":
				require.NoError(t, st.MarkMessageDeletedBySourceMessageID(ctx, f.sourceID, false, "M1"))
				check(true)
				return
			case "deleted locally":
				_, err := st.DB().ExecContext(ctx, st.Rebind(`UPDATE messages SET deleted_at = CURRENT_TIMESTAMP
					WHERE source_id = ? AND source_message_id = 'M1'`), f.sourceID)
				require.NoError(t, err)
			case "unknown ref":
				_, err := st.DB().ExecContext(ctx, st.Rebind(`UPDATE person_fact_evidence
					SET source_ref = replace(source_ref, 'person-sweep/v1:', 'person-sweep/v2:') WHERE person_id = ?`), f.alicePersonID)
				require.NoError(t, err)
			}
			check(false)
		})
	}
}

func TestPersonSweepShowFailedAfterStatusCommit(t *testing.T) {
	testSweepStatusCommit(t, false)
}

func TestPersonSweepShowSharedStatusCommit(t *testing.T) {
	testSweepStatusCommit(t, true)
}

func testSweepStatusCommit(t *testing.T, shared bool) {
	t.Helper()
	f, worker, _ := newProjectionFreshnessSweep(t)
	var others []string
	if shared {
		prior, err := sweep.New(f.store.Core()).ListPersonSweepAttempts(t.Context(), peoplesweep.AttemptFilter{Limit: 1})
		require.NoError(t, err)
		require.Len(t, prior, 1)
		others = []string{prior[0].ID}
	} else {
		later := worker.Clock().Add(time.Second)
		worker.Clock = func() time.Time { return later }
	}
	addFreshnessRetractionAndMessage(t, f, worker.Clock())
	worker.Runner = failingFreshnessRunner{capturingSweepRunner: emptyFreshnessRunner()}
	run, err := worker.Run(t.Context(), peoplesweep.RunRequest{
		Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: f.alicePersonID, Limit: 1,
	})
	require.ErrorIs(t, err, errFreshnessProvider)
	attempts, err := sweep.New(f.store.Core()).ListPersonSweepAttempts(t.Context(), peoplesweep.AttemptFilter{RunID: run.RunID, Limit: 1})
	require.NoError(t, err)
	require.Len(t, attempts, 1)
	got, err := f.store.GetPersonSweepAttemptChangesContext(t.Context(), attempts[0].ID)
	require.NoError(t, err)
	assert.Equal(t, peoplesweep.AttemptFailed, got.Status)
	assert.Equal(t, 1, got.ProjectedWriteCount)
	assert.Equal(t, "no_generation_bound", got.Generation.Reason)
	require.NotEmpty(t, got.Targets)
	assert.Equal(t, others, got.Targets[0].OtherAttemptIDs)
	require.NotEmpty(t, got.EvidenceStatusEvents)
	assert.False(t, got.EvidenceStatusEvents[0].Supported)
	assert.Equal(t, others, got.EvidenceStatusEvents[0].OtherAttemptIDs)
}

func TestPersonSweepShowNamesStatusRetirement(t *testing.T) {
	for _, shared := range []bool{false, true} {
		t.Run(fmt.Sprintf("shared time %t", shared), func(t *testing.T) {
			f, worker, _ := newProjectionFreshnessSweep(t)
			ctx := t.Context()
			prior, err := sweep.New(f.store.Core()).ListPersonSweepAttempts(ctx, peoplesweep.AttemptFilter{Limit: 1})
			require.NoError(t, err)
			require.Len(t, prior, 1)
			if !shared {
				later := worker.Clock().Add(time.Second)
				worker.Clock = func() time.Time { return later }
			}
			addFreshnessRetractionAndMessage(t, f, worker.Clock())
			worker.Runner = failingFreshnessRunner{capturingSweepRunner: emptyFreshnessRunner()}
			run, err := worker.Run(ctx, peoplesweep.RunRequest{
				Kind: peoplesweep.RunManual, Mode: peoplesweep.RunIncremental, PersonID: f.alicePersonID, Limit: 1,
			})
			require.ErrorIs(t, err, errFreshnessProvider)
			failed, err := sweep.New(f.store.Core()).ListPersonSweepAttempts(ctx, peoplesweep.AttemptFilter{RunID: run.RunID, Limit: 1})
			require.NoError(t, err)
			require.Len(t, failed, 1)

			got, err := f.store.GetPersonSweepAttemptChangesContext(ctx, prior[0].ID)
			require.NoError(t, err)
			require.NotEmpty(t, got.Targets)
			// A shared start time also lists the status step under this attempt.
			var projection *peoplesweep.AttemptProjection
			for _, d := range got.Targets[len(got.Targets)-1].Decisions {
				if d.Reason == personfacts.ReasonAppliedProjection {
					projection = d.Projection
				}
			}
			require.NotNil(t, projection)
			assert.Equal(t, "superseded", projection.State)
			want := failed[0].ID
			if shared {
				want = ""
			}
			assert.Equal(t, want, projection.SupersededByAttemptID)
		})
	}
}

func TestPersonSweepShowBoundStatusAtSharedStart(t *testing.T) {
	ctx := t.Context()
	f, worker, _ := newProjectionFreshnessSweep(t)
	prior, err := sweep.New(f.store.Core()).ListPersonSweepAttempts(ctx, peoplesweep.AttemptFilter{Limit: 1})
	require.NoError(t, err)
	require.Len(t, prior, 1)

	require.NoError(t, f.store.MarkMessageDeletedBySourceMessageID(ctx, f.sourceID, false, "M1"))
	run := runFreshnessSweep(t, worker, f.alicePersonID)
	require.Len(t, run.People, 1)
	deletion, err := f.store.GetPersonSweepAttemptChangesContext(ctx, run.People[0].AttemptID)
	require.NoError(t, err)
	require.NotNil(t, deletion.Generation.ID)
	require.Len(t, deletion.EvidenceStatusEvents, 1)

	extraction, err := f.store.GetPersonSweepAttemptChangesContext(ctx, prior[0].ID)
	require.NoError(t, err)
	require.True(t, extraction.StartedAt.Equal(deletion.StartedAt))
	assert.Empty(t, extraction.EvidenceStatusEvents)
}
