package store_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestOwnerInstructionNestedSplitOrders(t *testing.T) {
	for _, confirmed := range []bool{false, true} {
		for _, detached := range []bool{false, true} {
			for _, reverse := range []bool{false, true} {
				t.Run(fmt.Sprintf("confirmed=%v/detached=%v/reverse=%v", confirmed, detached, reverse), func(t *testing.T) {
					st := testutil.NewTestStore(t)
					people := []*store.Person{mustPromotedPerson(t.Context(), t, st, "first@example.com", "First"), mustPromotedPerson(t.Context(), t, st, "second@example.com", "Second"), mustPromotedPerson(t.Context(), t, st, "third@example.com", "Third")}
					if detached {
						for _, p := range people {
							_, err := st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM person_participants WHERE person_id=?`), p.ID)
							require.NoError(t, err)
							p.ParticipantIDs = nil
						}
					}
					rows := make([]*store.PersonInstruction, 3)
					for i, word := range []string{"Vee", "VEE", "vee"} {
						until := time.Now().UTC().Add(time.Duration(i+1) * 24 * time.Hour).Truncate(time.Microsecond)
						row, err := st.AddPersonInstructionContext(t.Context(), store.PersonInstructionInput{PersonID: people[i].ID, Kind: personfacts.InstructionKindAddressAs, ValueText: word, Text: "Call me " + word, ValidUntil: &until, Actor: "owner"})
						require.NoError(t, err)
						rows[i] = row
					}
					first, err := mergeInstructionPeople(t.Context(), t, st, people[0].ID, people[1].ID)
					require.NoError(t, err)

					if confirmed {
						current := testInstruction(t, st, rows[0].ID)
						_, err := st.DecidePersonInstructionContext(t.Context(), store.PersonInstructionDecision{InstructionID: current.ID, ExpectedRevision: current.Revision, Action: personfacts.InstructionActionConfirm, Actor: "owner"})
						require.NoError(t, err)
					}
					second, err := mergeInstructionPeople(t.Context(), t, st, people[0].ID, people[2].ID)
					require.NoError(t, err)
					order := []int{0, 1}
					if reverse {
						order = []int{1, 0}
					}
					merges := []*store.PersonMergeResult{first, second}
					for _, index := range order {
						current, err := st.GetPerson(people[0].ID)
						require.NoError(t, err)
						split, err := st.SplitPersonMergeContext(t.Context(), store.PersonSplitRequest{SourcePersonID: current.ID, MergeID: merges[index].Merge.ID, ParticipantIDs: people[index+1].ParticipantIDs, ExpectedSourceRevision: current.Revision, IdempotencyKey: fmt.Sprintf("split-%d", index), Actor: "owner"})
						require.NoError(t, err)
						// Earlier-first bound splits retain main's non-exact lineage classification.
						assert.Equal(t, detached || reverse || index == 0, split.ExactReversal)
					}
					if !detached && !reverse {
						return
					}
					for _, before := range rows {
						after := testInstruction(t, st, before.ID)
						want := before
						if confirmed && before.ID == rows[0].ID {
							want = rows[1]
						}
						assert.Equal(t, want.Text, after.Text)
						require.NotNil(t, after.ValidUntil)
						assert.True(t, want.ValidUntil.Equal(*after.ValidUntil))
					}
				})
			}
		}
	}
}

func TestOwnerInstructionEditAndDetachedRejectionSurviveSplit(t *testing.T) {
	st := testutil.NewTestStore(t)
	first := mustPromotedPerson(t.Context(), t, st, "first@example.com", "First")
	second := mustPromotedPerson(t.Context(), t, st, "second@example.com", "Second")
	older := addTestInstruction(t, st, second.ID, "Old")
	edited := addTestInstruction(t, st, second.ID, "New")
	require.Equal(t, older.ID, *edited.SupersedesID)
	rejected, err := st.AddPersonInstructionContext(t.Context(), store.PersonInstructionInput{PersonID: second.ID, Kind: personfacts.InstructionKindTopic, Text: "Avoid work", Actor: "owner"})
	require.NoError(t, err)
	_, err = st.DecidePersonInstructionContext(t.Context(), store.PersonInstructionDecision{InstructionID: rejected.ID, ExpectedRevision: rejected.Revision, Action: personfacts.InstructionActionReject, Actor: "owner"})
	require.NoError(t, err)
	// Event history deliberately survives removal of its instruction (ON DELETE SET NULL).
	// No current owner command detaches history; DELETE exercises the FK recovery
	// state explicitly required by the controller brief.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM person_instructions WHERE id=?`), rejected.ID)
	require.NoError(t, err)
	merged, err := mergeInstructionPeople(t.Context(), t, st, first.ID, second.ID)
	require.NoError(t, err)
	current := testInstruction(t, st, edited.ID)
	kind := personfacts.InstructionKindTopic
	text := "Avoid meetings"
	_, err = st.DecidePersonInstructionContext(t.Context(), store.PersonInstructionDecision{InstructionID: edited.ID, ExpectedRevision: current.Revision, Action: personfacts.InstructionActionConfirm, Edit: &store.PersonInstructionEdit{Kind: &kind, Text: &text}, Actor: "owner"})
	require.NoError(t, err)
	split := splitInstructionMerge(t, st, merged, second.ParticipantIDs)
	restored := testInstruction(t, st, edited.ID)
	assert.Equal(t, kind, restored.Kind)
	assert.Equal(t, text, restored.Text)
	assert.Nil(t, restored.SupersedesID)
	var personID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT person_id FROM person_instruction_events WHERE instruction_key=? AND action='reject' AND instruction_id IS NULL`), rejected.InstructionKey).Scan(&personID))
	assert.Equal(t, split.NewPerson.ID, personID)
}

func TestInstructionSplitRejectsUnsupportedRecoveryEventVersion(t *testing.T) {
	st := testutil.NewTestStore(t)
	alice := mustPromotedPerson(t.Context(), t, st, "alice@example.com", "Alice")
	bob := mustPromotedPerson(t.Context(), t, st, "bob@example.com", "Bob")
	first := addTestInstruction(t, st, alice.ID, "Vee")
	addTestInstruction(t, st, bob.ID, "Vee")
	merged, err := mergeInstructionPeople(t.Context(), t, st, alice.ID, bob.ID)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE person_instruction_events SET detail_json=? WHERE instruction_id=? AND action='merge_moved'`), `{"version":2}`, first.ID)
	require.NoError(t, err)
	_, err = st.SplitPersonMergeContext(t.Context(), store.PersonSplitRequest{
		SourcePersonID: merged.Person.ID, MergeID: merged.Merge.ID, ParticipantIDs: bob.ParticipantIDs,
		ExpectedSourceRevision: merged.Person.Revision, IdempotencyKey: "future-instruction-detail", Actor: "owner",
	})
	require.ErrorIs(t, err, store.ErrPersonMergeSnapshotCorrupt)
	current := testInstruction(t, st, first.ID)
	assert.Equal(t, merged.Person.ID, current.PersonID)
}

func TestInstructionUnsureSurvivesConflictAndSplit(t *testing.T) {
	for _, unsureAbsorbed := range []bool{false, true} {
		t.Run(fmt.Sprintf("unsure_absorbed=%v", unsureAbsorbed), func(t *testing.T) {
			st := testutil.NewTestStore(t)
			alice := mustPromotedPerson(t.Context(), t, st, "alice@example.com", "Alice")
			bob := mustPromotedPerson(t.Context(), t, st, "bob@example.com", "Bob")
			first := addTestInstruction(t, st, alice.ID, "Vee")
			second := addTestInstruction(t, st, bob.ID, "Vale")
			unsure, other := first, second
			if unsureAbsorbed {
				unsure, other = second, first
			}
			_, err := st.DecidePersonInstructionContext(t.Context(), store.PersonInstructionDecision{
				InstructionID: unsure.ID, ExpectedRevision: unsure.Revision, Action: personfacts.InstructionActionUnsure, Actor: "owner",
			})
			require.NoError(t, err)
			merged, err := mergeInstructionPeople(t.Context(), t, st, alice.ID, bob.ID)
			require.NoError(t, err)
			current := testInstruction(t, st, unsure.ID)
			assert.Equal(t, personfacts.InstructionReviewUnsure, current.ReviewState)
			alternative := testInstruction(t, st, other.ID)
			_, err = st.DecidePersonInstructionContext(t.Context(), store.PersonInstructionDecision{
				InstructionID: alternative.ID, ExpectedRevision: alternative.Revision, Action: personfacts.InstructionActionReject, Actor: "owner",
			})
			require.NoError(t, err)
			assert.Equal(t, personfacts.InstructionReviewUnsure, testInstruction(t, st, unsure.ID).ReviewState)
			splitInstructionMerge(t, st, merged, bob.ParticipantIDs)
			after := testInstruction(t, st, unsure.ID)
			assert.Equal(t, personfacts.InstructionStatusActive, after.Status)
			assert.Equal(t, personfacts.InstructionReviewUnsure, after.ReviewState)
			assert.Greater(t, after.Revision, unsure.Revision)
		})
	}
}

func TestInstructionEndingAlternativeClearsConflict(t *testing.T) {
	st := testutil.NewTestStore(t)
	alice := mustPromotedPerson(t.Context(), t, st, "alice@example.com", "Alice")
	bob := mustPromotedPerson(t.Context(), t, st, "bob@example.com", "Bob")
	first := addTestInstruction(t, st, alice.ID, "Vee")
	second := addTestInstruction(t, st, bob.ID, "Vale")
	_, err := mergeInstructionPeople(t.Context(), t, st, alice.ID, bob.ID)
	require.NoError(t, err)
	before := testInstruction(t, st, first.ID)
	require.Equal(t, personfacts.InstructionReviewConflict, before.ReviewState)
	alternative := testInstruction(t, st, second.ID)
	_, err = st.DecidePersonInstructionContext(t.Context(), store.PersonInstructionDecision{InstructionID: alternative.ID, ExpectedRevision: alternative.Revision, Action: personfacts.InstructionActionReject, Actor: "owner"})
	require.NoError(t, err)
	after := testInstruction(t, st, first.ID)
	assert.Equal(t, personfacts.InstructionStatusActive, after.Status)
	assert.Equal(t, personfacts.InstructionReviewNone, after.ReviewState)
	assert.Greater(t, after.Revision, before.Revision)
	review, err := st.ListPersonInstructionReviewContext(t.Context(), 20)
	require.NoError(t, err)
	assert.Empty(t, review)
}

func TestInstructionConflictClearsWhenAlternativeChangesKindOrExpires(t *testing.T) {
	for _, route := range []string{"edit kind", "elapsed", "elapsed then add", "elapsed then edit"} {
		t.Run(route, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			alice := mustPromotedPerson(t.Context(), t, st, "alice@example.com", "Alice")
			bob := mustPromotedPerson(t.Context(), t, st, "bob@example.com", "Bob")
			first := addTestInstruction(t, st, alice.ID, "Vee")
			second := addTestInstruction(t, st, bob.ID, "Vale")
			_, err := mergeInstructionPeople(t.Context(), t, st, alice.ID, bob.ID)
			require.NoError(t, err)
			before := testInstruction(t, st, first.ID)
			require.Equal(t, personfacts.InstructionReviewConflict, before.ReviewState)
			alternative := testInstruction(t, st, second.ID)
			if route == "edit kind" {
				kind := personfacts.InstructionKindTopic
				_, err = st.DecidePersonInstructionContext(t.Context(), store.PersonInstructionDecision{InstructionID: alternative.ID, ExpectedRevision: alternative.Revision, Action: personfacts.InstructionActionConfirm, Edit: &store.PersonInstructionEdit{Kind: &kind}, Actor: "owner"})
				require.NoError(t, err)
			} else {
				// Model the temporary alternative's deadline elapsing without a clock wait.
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE person_instructions SET valid_from=?,valid_until=? WHERE id=?`), time.Now().UTC().Add(-2*time.Hour), time.Now().UTC().Add(-time.Hour), alternative.ID)
				require.NoError(t, err)
				if route == "elapsed then edit" {
					text := "Call me VEE"
					_, err = st.DecidePersonInstructionContext(t.Context(), store.PersonInstructionDecision{InstructionID: first.ID, ExpectedRevision: before.Revision, Action: personfacts.InstructionActionConfirm, Edit: &store.PersonInstructionEdit{Text: &text}, Actor: "owner"})
					require.NoError(t, err)
				}
				if route == "elapsed then add" {
					_, err = st.AddPersonInstructionContext(t.Context(), store.PersonInstructionInput{PersonID: alice.ID, Kind: personfacts.InstructionKindTopic, Text: "Avoid work discussions", Actor: "owner"})
					require.NoError(t, err)
				}
			}
			review, err := st.ListPersonInstructionReviewContext(t.Context(), 200)
			require.NoError(t, err)
			for _, row := range review {
				assert.NotEqual(t, first.ID, row.ID, "resolved conflict must leave review")
			}
			current, err := st.GetPersonInstructionContext(t.Context(), first.ID)
			require.NoError(t, err)
			assert.Equal(t, personfacts.InstructionReviewNone, current.ReviewState)
			if route == "elapsed" {
				assert.Equal(t, before.Revision, current.Revision, "reads must not rewrite lifecycle state")
			}
			if route == "edit kind" || route == "elapsed then add" {
				assert.Greater(t, current.Revision, before.Revision, "a lifecycle change must advance the revision")
			}
			listed, err := st.ListPersonInstructionsContext(t.Context(), alice.ID, store.PersonInstructionFilter{})
			require.NoError(t, err)
			for _, row := range listed {
				if row.ID == first.ID {
					assert.Equal(t, personfacts.InstructionReviewNone, row.ReviewState)
				}
			}
		})
	}
}

func TestInstructionSplitInvalidatesEarlierOwnerRevision(t *testing.T) {
	st := testutil.NewTestStore(t)
	alice := mustPromotedPerson(t.Context(), t, st, "alice@example.com", "Alice")
	bob := mustPromotedPerson(t.Context(), t, st, "bob@example.com", "Bob")
	row := addTestInstruction(t, st, bob.ID, "Vee")
	merged, err := mergeInstructionPeople(t.Context(), t, st, alice.ID, bob.ID)
	require.NoError(t, err)
	before := testInstruction(t, st, row.ID)
	splitInstructionMerge(t, st, merged, bob.ParticipantIDs)
	after := testInstruction(t, st, row.ID)
	assert.Equal(t, personfacts.InstructionReviewSplit, after.ReviewState)
	assert.Greater(t, after.Revision, before.Revision)
	_, err = st.DecidePersonInstructionContext(t.Context(), store.PersonInstructionDecision{InstructionID: row.ID, ExpectedRevision: before.Revision, Action: personfacts.InstructionActionConfirm, Actor: "owner"})
	require.ErrorIs(t, err, store.ErrInstructionRevisionConflict)
}

func TestInstructionSplitAfterConflictCleanupRestoresBaseline(t *testing.T) {
	for _, conflictFirst := range []bool{false, true} {
		for _, action := range []personfacts.InstructionAction{"", personfacts.InstructionActionConfirm, personfacts.InstructionActionUnsure} {
			t.Run(fmt.Sprintf("conflict_first=%v/decision=%s", conflictFirst, action), func(t *testing.T) {
				st := testutil.NewTestStore(t)
				alice := mustPromotedPerson(t.Context(), t, st, "alice@example.com", "Alice")
				bob := mustPromotedPerson(t.Context(), t, st, "bob@example.com", "Bob")
				carol := mustPromotedPerson(t.Context(), t, st, "carol@example.com", "Carol")
				rows := make([]*store.PersonInstruction, 2)
				for i, person := range []*store.Person{alice, bob} {
					word := []string{"Vee", "VEE"}[i]
					until := time.Now().UTC().Add(time.Duration(i+1) * 24 * time.Hour).Truncate(time.Microsecond)
					row, err := st.AddPersonInstructionContext(t.Context(), store.PersonInstructionInput{PersonID: person.ID, Kind: personfacts.InstructionKindAddressAs, Text: "Call me " + word, ValueText: word, ValidUntil: &until, Actor: "owner"})
					require.NoError(t, err)
					rows[i] = row
				}
				conflict := addTestInstruction(t, st, carol.ID, "Vale")
				order := []*store.Person{bob, carol}
				if conflictFirst {
					order = []*store.Person{carol, bob}
				}
				var bobMerge *store.PersonMergeResult
				for _, person := range order {
					merged, err := mergeInstructionPeople(t.Context(), t, st, alice.ID, person.ID)
					require.NoError(t, err)
					if person.ID == bob.ID {
						bobMerge = merged
					}
				}
				decideTestInstructionEvent(t, st, conflict, string(personfacts.InstructionActionReject))
				require.Equal(t, personfacts.InstructionReviewNone, testInstruction(t, st, rows[0].ID).ReviewState)
				if action != "" {
					decideTestInstructionEvent(t, st, rows[0], string(action))
				}
				current, err := st.GetPersonContext(t.Context(), alice.ID)
				require.NoError(t, err)
				split, err := st.SplitPersonMergeContext(t.Context(), store.PersonSplitRequest{SourcePersonID: alice.ID, MergeID: bobMerge.Merge.ID, ParticipantIDs: bob.ParticipantIDs, ExpectedSourceRevision: current.Revision, IdempotencyKey: "cleanup-split", Actor: "owner"})
				require.NoError(t, err)
				require.True(t, split.ExactReversal)
				want := rows[0]
				if action != "" {
					want = rows[1]
				}
				after := testInstruction(t, st, rows[0].ID)
				assert.Equal(t, want.Text, after.Text)
				require.NotNil(t, after.ValidUntil)
				assert.True(t, want.ValidUntil.Equal(*after.ValidUntil))
				if action == personfacts.InstructionActionUnsure {
					assert.Equal(t, personfacts.InstructionReviewUnsure, after.ReviewState)
				}
			})
		}
	}
}

func TestInstructionSplitRetainsLaterOwnerDecisionOrder(t *testing.T) {
	for _, tc := range []struct {
		name         string
		action       personfacts.InstructionAction
		priorUnsure  bool
		survivorLast bool
	}{
		{name: "no_later_decision"},
		{name: "confirm", action: personfacts.InstructionActionConfirm},
		{name: "unsure", action: personfacts.InstructionActionUnsure},
		{name: "both_previously_unsure", priorUnsure: true},
		{name: "repeated_unsure", priorUnsure: true, action: personfacts.InstructionActionUnsure},
		{name: "repeated_unsure_survivor_won", priorUnsure: true, survivorLast: true, action: personfacts.InstructionActionUnsure},
		{name: "prior_unsure_survivor_won", priorUnsure: true, survivorLast: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			alice := mustPromotedPerson(t.Context(), t, st, "alice@example.com", "Alice")
			bob := mustPromotedPerson(t.Context(), t, st, "bob@example.com", "Bob")
			carol := mustPromotedPerson(t.Context(), t, st, "carol@example.com", "Carol")
			first := addTestInstruction(t, st, alice.ID, "Vee")
			second := addTestInstruction(t, st, bob.ID, "VEE")
			if tc.priorUnsure {
				decideTestInstructionEvent(t, st, first, string(personfacts.InstructionActionUnsure))
				decideTestInstructionEvent(t, st, second, string(personfacts.InstructionActionUnsure))
				if tc.survivorLast {
					decideTestInstructionEvent(t, st, first, string(personfacts.InstructionActionUnsure))
				}
			}
			third := addTestInstruction(t, st, carol.ID, "vee")
			merged, err := mergeInstructionPeople(t.Context(), t, st, alice.ID, bob.ID)
			require.NoError(t, err)
			if tc.action != "" {
				decideTestInstructionEvent(t, st, first, string(tc.action))
			}
			split := splitInstructionMerge(t, st, merged, bob.ParticipantIDs)
			require.True(t, split.ExactReversal)
			if tc.action == personfacts.InstructionActionUnsure || tc.priorUnsure {
				assert.Equal(t, personfacts.InstructionReviewUnsure, testInstruction(t, st, second.ID).ReviewState)
			}
			_, err = mergeInstructionPeople(t.Context(), t, st, split.NewPerson.ID, carol.ID)
			require.NoError(t, err)
			want := third
			if tc.action != "" {
				want = second
			}
			assert.Equal(t, want.Text, testInstruction(t, st, second.ID).Text)
		})
	}
}

func TestInstructionNestedSplitDoesNotPinReversedSurvivorOrder(t *testing.T) {
	for _, reverse := range []bool{false, true} {
		t.Run(fmt.Sprintf("reverse=%v", reverse), func(t *testing.T) {
			st := testutil.NewTestStore(t)
			people := make([]*store.Person, 4)
			for i, name := range []string{"Alice", "Bob", "Dana", "Carol"} {
				people[i] = mustPromotedPerson(t.Context(), t, st, fmt.Sprintf("person%d@example.com", i), name)
				// Participantless profiles let both split orders reverse exactly.
				_, err := st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM person_participants WHERE person_id=?`), people[i].ID)
				require.NoError(t, err)
				people[i].ParticipantIDs = nil
			}
			instructions := make([]*store.PersonInstruction, 4)
			for i, word := range []string{"Vee", "VEE", "vEe", "vee"} {
				instructions[i] = addTestInstruction(t, st, people[i].ID, word)
			}
			first, err := mergeInstructionPeople(t.Context(), t, st, people[0].ID, people[1].ID)
			require.NoError(t, err)
			second, err := mergeInstructionPeople(t.Context(), t, st, people[0].ID, people[3].ID)
			require.NoError(t, err)
			merges := []*store.PersonMergeResult{first, second}
			if reverse {
				merges = []*store.PersonMergeResult{second, first}
			}
			for i, merged := range merges {
				current, err := st.GetPersonContext(t.Context(), people[0].ID)
				require.NoError(t, err)
				split, err := st.SplitPersonMergeContext(t.Context(), store.PersonSplitRequest{SourcePersonID: current.ID, MergeID: merged.Merge.ID, ExpectedSourceRevision: current.Revision, IdempotencyKey: fmt.Sprintf("order-split-%d", i), Actor: "owner"})
				require.NoError(t, err)
				require.True(t, split.ExactReversal)
			}
			require.Equal(t, instructions[0].Text, testInstruction(t, st, instructions[0].ID).Text)
			_, err = mergeInstructionPeople(t.Context(), t, st, people[0].ID, people[2].ID)
			require.NoError(t, err)
			assert.Equal(t, instructions[2].Text, testInstruction(t, st, instructions[0].ID).Text)
		})
	}
}

func TestInstructionRepeatedUnsureBetweenMerges(t *testing.T) {
	for _, repeat := range []bool{false, true} {
		for _, reverse := range []bool{false, true} {
			t.Run(fmt.Sprintf("repeat=%v/reverse=%v", repeat, reverse), func(t *testing.T) {
				st := testutil.NewTestStore(t)
				people := make([]*store.Person, 4)
				for i, name := range []string{"Alice", "Bob", "Carol", "Dana"} {
					people[i] = mustPromotedPerson(t.Context(), t, st, fmt.Sprintf("person%d@example.com", i), name)
					_, err := st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM person_participants WHERE person_id=?`), people[i].ID)
					require.NoError(t, err)
					people[i].ParticipantIDs = nil
				}
				a := addTestInstruction(t, st, people[0].ID, "Vee")
				b := addTestInstruction(t, st, people[1].ID, "VEE")
				decideTestInstructionEvent(t, st, b, string(personfacts.InstructionActionUnsure))
				decideTestInstructionEvent(t, st, a, string(personfacts.InstructionActionUnsure))
				addTestInstruction(t, st, people[2].ID, "vee")
				d := addTestInstruction(t, st, people[3].ID, "vEe")
				first, err := mergeInstructionPeople(t.Context(), t, st, people[0].ID, people[1].ID)
				require.NoError(t, err)
				if repeat {
					decideTestInstructionEvent(t, st, a, string(personfacts.InstructionActionUnsure))
				}
				second, err := mergeInstructionPeople(t.Context(), t, st, people[0].ID, people[2].ID)
				require.NoError(t, err)
				merges := []*store.PersonMergeResult{first, second}
				if reverse {
					merges = []*store.PersonMergeResult{second, first}
				}
				for i, merged := range merges {
					current, err := st.GetPersonContext(t.Context(), people[0].ID)
					require.NoError(t, err)
					split, err := st.SplitPersonMergeContext(t.Context(), store.PersonSplitRequest{SourcePersonID: current.ID, MergeID: merged.Merge.ID, ExpectedSourceRevision: current.Revision, IdempotencyKey: fmt.Sprintf("between-split-%d", i), Actor: "owner"})
					require.NoError(t, err)
					require.True(t, split.ExactReversal)
				}
				restored := testInstruction(t, st, b.ID)
				_, err = mergeInstructionPeople(t.Context(), t, st, restored.PersonID, people[3].ID)
				require.NoError(t, err)
				want := d.Text
				if repeat {
					want = b.Text
				}
				assert.Equal(t, want, testInstruction(t, st, b.ID).Text)
			})
		}
	}
}

func TestInstructionSurvivingUnsureRestorationPreservesDecisionLifecycle(t *testing.T) {
	cases := []struct {
		name, prior          string
		post, expectDecision bool
	}{
		{name: "prior_b_post_true", prior: "b", post: true, expectDecision: true},
		{name: "prior_both_post_true", prior: "both", post: true, expectDecision: true},
		{name: "prior_none_post_true_control", prior: "none", post: true, expectDecision: true},
		{name: "prior_a_post_false_control", prior: "a"},
		{name: "prior_a_post_true_control", prior: "a", post: true, expectDecision: true},
		{name: "prior_b_post_false_baseline", prior: "b"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			alice := mustPromotedPerson(t.Context(), t, st, "alice@example.com", "Alice")
			bob := mustPromotedPerson(t.Context(), t, st, "bob@example.com", "Bob")
			untilA := time.Now().UTC().Add(24 * time.Hour).Truncate(time.Microsecond)
			untilB := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Microsecond)
			a, err := st.AddPersonInstructionContext(t.Context(), store.PersonInstructionInput{PersonID: alice.ID, Kind: personfacts.InstructionKindAddressAs, Text: "Call me Vee", ValueText: "Vee", ValidUntil: &untilA, Actor: "owner"})
			require.NoError(t, err)
			b, err := st.AddPersonInstructionContext(t.Context(), store.PersonInstructionInput{PersonID: bob.ID, Kind: personfacts.InstructionKindAddressAs, Text: "Call me VEE", ValueText: "VEE", ValidUntil: &untilB, Actor: "owner"})
			require.NoError(t, err)
			if tc.prior == "a" || tc.prior == "both" {
				decideTestInstructionEvent(t, st, a, string(personfacts.InstructionActionUnsure))
			}
			if tc.prior == "b" || tc.prior == "both" {
				decideTestInstructionEvent(t, st, b, string(personfacts.InstructionActionUnsure))
			}
			merged, err := mergeInstructionPeople(t.Context(), t, st, alice.ID, bob.ID)
			require.NoError(t, err)
			live := testInstruction(t, st, a.ID)
			if tc.post {
				decideTestInstructionEvent(t, st, live, string(personfacts.InstructionActionUnsure))
			}
			before := testInstruction(t, st, a.ID)
			current, err := st.GetPersonContext(t.Context(), alice.ID)
			require.NoError(t, err)
			split, err := st.SplitPersonMergeContext(t.Context(), store.PersonSplitRequest{SourcePersonID: current.ID, MergeID: merged.Merge.ID, ParticipantIDs: bob.ParticipantIDs, ExpectedSourceRevision: current.Revision, IdempotencyKey: "survivor-repair-" + tc.name, Actor: "owner"})
			require.NoError(t, err)
			require.True(t, split.ExactReversal)
			after := testInstruction(t, st, a.ID)
			wantText, wantReview, wantUntil := before.Text, before.ReviewState, before.ValidUntil
			if !tc.expectDecision {
				wantText, wantReview, wantUntil = "Call me Vee", personfacts.InstructionReviewNone, &untilA
				if tc.prior == "a" {
					wantReview = personfacts.InstructionReviewUnsure
				}
			}
			assert.Equal(t, wantText, after.Text)
			assert.Equal(t, wantReview, after.ReviewState)
			require.NotNil(t, wantUntil)
			require.NotNil(t, after.ValidUntil)
			assert.True(t, wantUntil.Equal(*after.ValidUntil))
		})
	}
}
