package store_test

import (
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personobs"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func observationSuppressionSubset(t *testing.T, source *store.Store) *store.Store {
	t.Helper()
	testutil.SkipIfPostgres(t, "subset export reads a SQLite archive")
	var sequence int
	var database, sourcePath string
	require.NoError(t, source.DB().QueryRowContext(t.Context(), `PRAGMA database_list`).Scan(&sequence, &database, &sourcePath))
	require.NoError(t, source.Close())
	destinationDir := t.TempDir()
	copied, err := store.CopySubsetWithOptions(t.Context(), sourcePath, destinationDir, 100, store.CopySubsetOptions{IncludeIdentity: true, IncludeProfiles: true, IncludeAttributes: true, IncludeVCardResources: true})
	require.NoError(t, err)
	assert.Zero(t, copied.PersonMergePackets)
	assert.Positive(t, copied.OmittedPersonMergePackets)
	destination, err := store.Open(filepath.Join(destinationDir, "msgvault.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, destination.Close()) })
	return destination
}

func TestObservationSplitRetainsLatestDecisionPerTarget(t *testing.T) {
	f, in, _ := observationBatchFixture(t, "I run")
	const content = "[PERSON] runs"
	survivor := observationOwnerRow(t, f.store, f.bobPersonID, content)
	absorbed := observationOwnerRow(t, f.store, in.PersonID, content)
	merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
	observationDecideAsActor(t, f.store, survivor, personobs.DecisionActionReject, "old-survivor")
	observationDecideAsActor(t, f.store, absorbed, personobs.DecisionActionForget, "absorbed-owner")
	current := observationGet(t, f.store, survivor)
	_, err := f.store.DecidePersonObservation(t.Context(), personobs.Decision{ObservationID: survivor, Action: personobs.DecisionActionReject, Reason: "outdated", Actor: "latest-survivor", ExpectedUpdatedAt: current.UpdatedAt})
	require.NoError(t, err)
	restoredID := observationSplit(t, f.store, merge, f.aliceID)
	for _, expected := range []struct {
		personID      int64
		actor, reason string
	}{{f.bobPersonID, "latest-survivor", "outdated"}, {restoredID, "absorbed-owner", "owner-forgotten"}} {
		blocks, err := f.store.ListObservationSuppressions(t.Context(), expected.personID)
		require.NoError(t, err)
		require.Len(t, blocks, 1)
		assert.Equal(t, expected.actor, blocks[0].Actor)
		assert.Equal(t, expected.reason, blocks[0].Reason)
	}
}

func TestObservationNestedSplitPreservesDistinctForgottenTargets(t *testing.T) {
	for _, mode := range []string{"after", "before", "tied"} {
		beforeMerge := mode == "before"
		for _, newestFirst := range []bool{false, true} {
			t.Run(fmt.Sprintf("decisions=%s/newest-first=%t", mode, newestFirst), func(t *testing.T) {
				f, in, _ := observationBatchFixture(t, "I run")
				third := mustPromotedPerson(t.Context(), t, f.store, "third@example.test", "Third")
				const content = "[PERSON] runs"
				survivor := observationOwnerRow(t, f.store, f.bobPersonID, content)
				absorbed := observationOwnerRow(t, f.store, in.PersonID, content)
				last := observationOwnerRow(t, f.store, third.ID, content)
				mergePerson := func(absorbedID int64) *store.PersonMergeResult {
					source, err := f.store.GetPersonContext(t.Context(), f.bobPersonID)
					require.NoError(t, err)
					target, err := f.store.GetPersonContext(t.Context(), absorbedID)
					require.NoError(t, err)
					merged, err := f.store.MergePersonsContext(t.Context(), store.PersonMergeRequest{SurvivorID: source.ID, AbsorbedID: target.ID, ExpectedSurvivorRevision: source.Revision, ExpectedAbsorbedRevision: target.Revision, IdempotencyKey: fmt.Sprintf("nested-merge-%d", target.ID), Actor: "owner"})
					require.NoError(t, err)
					return merged
				}
				firstMerge := mergePerson(in.PersonID)
				forgetAll := func() {
					targets := []struct {
						id    int64
						actor string
					}{{survivor, "survivor-owner"}, {absorbed, "absorbed-owner"}, {last, "third-owner"}}
					if mode == "tied" {
						targets[0], targets[2] = targets[2], targets[0]
					}
					for _, target := range targets {
						observationDecideAsActor(t, f.store, target.id, personobs.DecisionActionForget, target.actor)
					}
				}
				if beforeMerge {
					forgetAll()
				}
				lastMerge := mergePerson(third.ID)
				if !beforeMerge {
					forgetAll()
				}
				if mode == "tied" {
					// Model equal persisted timestamps while keeping the last owner
					// decision authoritative, even when its observation ID is smaller.
					var raw string
					require.NoError(t, f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`SELECT prior_decisions FROM person_observation_suppressions WHERE person_id=? AND cleared_at IS NULL`), f.bobPersonID).Scan(&raw))
					var payload map[string]any
					require.NoError(t, json.Unmarshal([]byte(raw), &payload))
					boundary := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)
					items, ok := payload["decisions"].([]any)
					require.True(t, ok)
					for _, item := range items {
						decision, ok := item.(map[string]any)
						require.True(t, ok)
						decision["rejected_at"] = boundary.Format(time.RFC3339Nano)
					}
					encoded, err := json.Marshal(payload)
					require.NoError(t, err)
					_, err = f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE person_observation_suppressions SET rejected_at=?,prior_decisions=? WHERE person_id=? AND cleared_at IS NULL`), boundary, string(encoded), f.bobPersonID)
					require.NoError(t, err)
				}
				splits := []struct {
					merge         *store.PersonMergeResult
					participantID int64
					actor         string
				}{{firstMerge, f.aliceID, "absorbed-owner"}, {lastMerge, third.ParticipantIDs[0], "third-owner"}}
				if newestFirst {
					splits[0], splits[1] = splits[1], splits[0]
				}
				for _, selected := range splits {
					source, err := f.store.GetPersonContext(t.Context(), f.bobPersonID)
					require.NoError(t, err)
					result, err := f.store.SplitPersonMergeContext(t.Context(), store.PersonSplitRequest{SourcePersonID: source.ID, ExpectedSourceRevision: source.Revision, MergeID: selected.merge.Merge.ID, ParticipantIDs: []int64{selected.participantID}, IdempotencyKey: fmt.Sprintf("nested-split-%d", selected.merge.Merge.ID), Actor: "owner"})
					require.NoError(t, err)
					blocks, err := f.store.ListObservationSuppressions(t.Context(), result.NewPerson.ID)
					require.NoError(t, err)
					require.Len(t, blocks, 1)
					assert.Equal(t, selected.actor, blocks[0].Actor)
					assert.Equal(t, "owner-forgotten", blocks[0].Reason)
					if mode == "tied" {
						remaining, err := f.store.ListObservationSuppressions(t.Context(), f.bobPersonID)
						require.NoError(t, err)
						require.Len(t, remaining, 1)
						assert.Equal(t, "survivor-owner", remaining[0].Actor)
					}
				}
				blocks, err := f.store.ListObservationSuppressions(t.Context(), f.bobPersonID)
				require.NoError(t, err)
				require.Len(t, blocks, 1)
				assert.Equal(t, "survivor-owner", blocks[0].Actor)
			})
		}
	}
}

func TestSubsetObservationSuppressionRecovery(t *testing.T) {
	testutil.SkipIfPostgres(t, "subset export reads a SQLite archive")
	f, in, _ := observationBatchFixture(t, "I run")
	const content = "[PERSON] runs"
	survivor := observationOwnerRow(t, f.store, f.bobPersonID, content)
	absorbed := observationOwnerRow(t, f.store, in.PersonID, content)
	observationMerge(t, f.store, f.bobPersonID, in.PersonID)
	observationDecideAsActor(t, f.store, survivor, personobs.DecisionActionForget, "survivor-owner")
	observationDecideAsActor(t, f.store, absorbed, personobs.DecisionActionForget, "absorbed-owner")
	key := personobs.ContentKey(personobs.LevelExplicit, "", content)
	var original sql.NullString
	require.NoError(t, f.store.DB().QueryRowContext(t.Context(), `SELECT prior_decisions FROM person_observation_suppressions WHERE person_id=? AND content_key=? AND cleared_at IS NULL`, f.bobPersonID, key).Scan(&original))
	require.True(t, original.Valid)
	require.NotEmpty(t, original.String)
	assert.NotContains(t, original.String, content)
	destination := observationSuppressionSubset(t, f.store)
	var copied sql.NullString
	require.NoError(t, destination.DB().QueryRowContext(t.Context(), `SELECT prior_decisions FROM person_observation_suppressions WHERE person_id=? AND content_key=? AND cleared_at IS NULL`, f.bobPersonID, key).Scan(&copied))
	assert.Equal(t, original, copied)
	blocks, err := destination.ListObservationSuppressions(t.Context(), f.bobPersonID)
	require.NoError(t, err)
	require.Len(t, blocks, 1)
	assert.Equal(t, key, blocks[0].ContentKey)
	require.NoError(t, destination.ClearObservationSuppression(t.Context(), f.bobPersonID, key, "owner"))
	blocks, err = destination.ListObservationSuppressions(t.Context(), f.bobPersonID)
	require.NoError(t, err)
	assert.Empty(t, blocks)
}

func TestObservationSuppressionUnknownRecoveryVersionIsAtomic(t *testing.T) {
	f, in, _ := observationBatchFixture(t, "I run")
	const content = "[PERSON] runs"
	survivor := observationOwnerRow(t, f.store, f.bobPersonID, content)
	absorbed := observationOwnerRow(t, f.store, in.PersonID, content)
	merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
	observationDecideAsActor(t, f.store, survivor, personobs.DecisionActionReject, "survivor-owner")
	const unknown = `{"v":99,"decisions":[]}`
	_, err := f.store.DB().ExecContext(t.Context(), f.store.Rebind(`UPDATE person_observation_suppressions SET prior_decisions=? WHERE person_id=? AND cleared_at IS NULL`), unknown, f.bobPersonID)
	require.NoError(t, err)
	row := observationGet(t, f.store, absorbed)
	_, err = f.store.DecidePersonObservation(t.Context(), personobs.Decision{ObservationID: absorbed, Action: personobs.DecisionActionForget, Actor: "absorbed-owner", ExpectedUpdatedAt: row.UpdatedAt})
	require.ErrorContains(t, err, "unsupported observation prior decisions version")
	assert.Equal(t, row, observationGet(t, f.store, absorbed))
	source, err := f.store.GetPersonContext(t.Context(), f.bobPersonID)
	require.NoError(t, err)
	_, err = f.store.SplitPersonMergeContext(t.Context(), store.PersonSplitRequest{SourcePersonID: source.ID, ExpectedSourceRevision: source.Revision, MergeID: merge.Merge.ID, ParticipantIDs: []int64{f.aliceID}, IdempotencyKey: "unknown-suppression", Actor: "owner"})
	require.ErrorContains(t, err, "unsupported observation prior decisions version")
	after, err := f.store.GetPersonContext(t.Context(), f.bobPersonID)
	require.NoError(t, err)
	assert.Equal(t, source.Revision, after.Revision)
	assert.Equal(t, row, observationGet(t, f.store, absorbed))
	var retained string
	require.NoError(t, f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`SELECT prior_decisions FROM person_observation_suppressions WHERE person_id=? AND cleared_at IS NULL`), f.bobPersonID).Scan(&retained))
	assert.JSONEq(t, unknown, retained)
}

func TestObservationSplitDoesNotReviveClearedPreMergeBlocksAfterReadd(t *testing.T) {
	for _, mode := range []string{"no-clear", "clear-only", "clear-readd-forget", "readd-forget"} {
		t.Run(mode, func(t *testing.T) {
			f, in, _ := observationBatchFixture(t, "I run")
			const content = "[PERSON] runs"
			survivor := observationOwnerRow(t, f.store, f.bobPersonID, content)
			absorbed := observationOwnerRow(t, f.store, in.PersonID, content)
			observationDecideAsActor(t, f.store, survivor, personobs.DecisionActionForget, "old-survivor")
			observationDecideAsActor(t, f.store, absorbed, personobs.DecisionActionForget, "old-absorbed")
			merge := observationMerge(t, f.store, f.bobPersonID, in.PersonID)
			key := personobs.ContentKey(personobs.LevelExplicit, "", content)
			if mode == "clear-only" || mode == "clear-readd-forget" {
				require.NoError(t, f.store.ClearObservationSuppression(t.Context(), f.bobPersonID, key, "owner"))
			}
			if mode == "clear-readd-forget" || mode == "readd-forget" {
				added, err := f.store.AddOwnerObservation(t.Context(), personobs.OwnerInput{PersonID: f.bobPersonID, Content: content, Actor: "new-owner"})
				require.NoError(t, err)
				observationDecideAsActor(t, f.store, added.ID, personobs.DecisionActionForget, "new-owner")
			}
			restoredID := observationSplit(t, f.store, merge, f.aliceID)
			for _, original := range []struct {
				personID int64
				actor    string
			}{{f.bobPersonID, "old-survivor"}, {restoredID, "old-absorbed"}} {
				wantCount, wantActor := 0, ""
				if mode == "no-clear" {
					wantCount, wantActor = 1, original.actor
				}
				if (mode == "clear-readd-forget" || mode == "readd-forget") && original.personID == f.bobPersonID {
					wantCount, wantActor = 1, "new-owner"
				}
				var count int
				var actor string
				require.NoError(t, f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`SELECT COUNT(*),COALESCE(MAX(actor),'') FROM person_observation_suppressions WHERE person_id=? AND content_key=? AND cleared_at IS NULL`), original.personID, key).Scan(&count, &actor))
				assert.Equal(t, wantCount, count)
				assert.Equal(t, wantActor, actor)
			}
		})
	}
}
