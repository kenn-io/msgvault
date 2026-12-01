package store_test

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func instructionTextForTest(t *testing.T, instruction *store.PersonInstruction) any {
	t.Helper()
	data, err := json.Marshal(instruction)
	require.NoError(t, err)
	var encoded map[string]any
	require.NoError(t, json.Unmarshal(data, &encoded))
	return encoded["text"]
}

func instructionEventDetailForTest(t *testing.T, st *store.Store, id int64, action string) map[string]any {
	t.Helper()
	var data string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT detail_json FROM person_instruction_events
		WHERE instruction_id=? AND action=? ORDER BY id DESC LIMIT 1`), id, action).Scan(&data))
	var detail map[string]any
	require.NoError(t, json.Unmarshal([]byte(data), &detail))
	return detail
}

func addTestInstruction(t *testing.T, st *store.Store, personID int64, value string) *store.PersonInstruction {
	t.Helper()
	row, err := st.AddPersonInstructionContext(t.Context(), store.PersonInstructionInput{PersonID: personID, Kind: personfacts.InstructionKindAddressAs, ValueText: value, Text: "call me " + value, Actor: "owner"})
	require.NoError(t, err)
	return row
}
func insertTestPersonInstruction(t *testing.T, st *store.Store, personID int64, kind personfacts.InstructionKind, value, text string, status personfacts.InstructionStatus) int64 {
	t.Helper()
	row, err := st.AddPersonInstructionContext(t.Context(), store.PersonInstructionInput{PersonID: personID, Kind: kind, ValueText: value, Text: text, Actor: "owner"})
	require.NoError(t, err)
	if status != personfacts.InstructionStatusActive {
		action := personfacts.InstructionActionRevoke
		if status == personfacts.InstructionStatusRejected {
			action = personfacts.InstructionActionReject
		}
		_, err = st.DecidePersonInstructionContext(t.Context(), store.PersonInstructionDecision{InstructionID: row.ID, ExpectedRevision: row.Revision, Action: action, Actor: "owner"})
		require.NoError(t, err)
	}
	return row.ID
}
func instructionEventCount(t *testing.T, st *store.Store, id int64, action string) int {
	t.Helper()
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM person_instruction_events WHERE instruction_id=? AND action=?`), id, action).Scan(&count))
	return count
}
func TestPersonInstructionIDsNeverReused(t *testing.T) {
	st := testutil.NewTestStore(t)
	if st.IsPostgreSQL() {
		t.Skip("SQLite AUTOINCREMENT")
	}
	alice := mustPromotedPerson(t.Context(), t, st, "alice@example.com", "alice")
	first := addTestInstruction(t, st, alice.ID, "Vee")
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM person_instructions WHERE id=?`), first.ID)
	require.NoError(t, err)
	second := addTestInstruction(t, st, alice.ID, "Val")
	assert.Greater(t, second.ID, first.ID)
}
func TestAddInstructionOwnerRowIsActive(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	alice := mustPromotedPerson(t.Context(), t, st, "alice@example.com", "alice")
	row := addTestInstruction(t, st, alice.ID, "Vee")
	assert.Equal(personfacts.InstructionStatusActive, row.Status)
	assert.Equal(int64(1), row.Revision)
	assert.Equal(1, instructionEventCount(t, st, row.ID, "propose"))
	// Removing participants leaves the independent person profile intact.
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM person_participants WHERE person_id=?`), alice.ID)
	require.NoError(err)
	addTestInstruction(t, st, alice.ID, "Val")
	_, err = st.AddPersonInstructionContext(t.Context(), store.PersonInstructionInput{PersonID: alice.ID, Kind: personfacts.InstructionKindAddressAs, ValueText: "Val", Text: "call me Val", Actor: "owner"})
	require.ErrorIs(err, store.ErrInstructionDuplicate)
}

func TestAddPersonInstructionPreservesOriginalCapitalization(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	alice := mustPromotedPerson(t.Context(), t, st, "alice@example.com", "alice")
	text := "Use the spelling iPhone"

	row, err := st.AddPersonInstructionContext(t.Context(), store.PersonInstructionInput{
		PersonID: alice.ID, Kind: personfacts.InstructionKindTopic, Text: text, Actor: "owner",
	})
	requirements.NoError(err)
	checks.Equal(text, instructionTextForTest(t, row))
	checks.Equal("use the spelling iphone", row.NormalizedText)
	checks.Equal(text, instructionEventDetailForTest(t, st, row.ID, "propose")["text"])

	loaded, err := st.GetPersonInstructionContext(t.Context(), row.ID)
	requirements.NoError(err)
	checks.Equal(text, instructionTextForTest(t, loaded))
	listed, err := st.ListPersonInstructionsContext(t.Context(), alice.ID, store.PersonInstructionFilter{})
	requirements.NoError(err)
	requirements.Len(listed, 1)
	checks.Equal(text, instructionTextForTest(t, &listed[0]))
}

func TestAddInstructionRejectsForeignContactPoint(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	alice := mustPromotedPerson(t.Context(), t, st, "alice@example.com", "alice")
	bob := mustPromotedPerson(t.Context(), t, st, "bob@example.com", "bob")
	point, err := st.AddPersonContactPointContext(t.Context(), bob.ID, store.PersonContactPointInput{AddressKind: store.ContactAddressEmail, OriginalValue: "bob@example.com", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser}})
	require.NoError(err)
	_, err = st.AddPersonInstructionContext(t.Context(), store.PersonInstructionInput{PersonID: alice.ID, Kind: personfacts.InstructionKindAvoidAddress, ContactPointID: &point.Envelope.ID, Text: "avoid bob@example.com", Actor: "owner"})
	require.ErrorIs(err, store.ErrInstructionInvalid)
	assert.ErrorContains(err, "unsupported-target")
}
func TestAddInstructionPreservesRestrictiveWording(t *testing.T) {
	st := testutil.NewTestStore(t)
	alice := mustPromotedPerson(t.Context(), t, st, "alice@example.com", "Alice")
	for _, input := range []store.PersonInstructionInput{
		{Kind: personfacts.InstructionKindOther, Text: "Do not cc anyone"},
		{Kind: personfacts.InstructionKindAddressAs, Text: "Call me CC", ValueText: "CC"},
		{Kind: personfacts.InstructionKindFormat, Text: "Use e.g. bullets"},
	} {
		input.PersonID, input.Actor = alice.ID, "owner"
		row, err := st.AddPersonInstructionContext(t.Context(), input)
		require.NoError(t, err)
		assert.Equal(t, input.Text, row.Text)
		assert.Equal(t, input.ValueText, row.ValueText)
	}
	for _, input := range []store.PersonInstructionInput{
		{Kind: personfacts.InstructionKindOther, Text: "c", ValueText: "a\x00b"},
		{Kind: personfacts.InstructionKindOther, Text: "b\x00c", ValueText: "a"},
	} {
		input.PersonID, input.Actor = alice.ID, "owner"
		_, err := st.AddPersonInstructionContext(t.Context(), input)
		require.ErrorIs(t, err, store.ErrInstructionInvalid)
	}
}

func TestAddPersonInstructionSeparatesContactServiceAndScope(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	alice := mustPromotedPerson(t.Context(), t, st, "alice@example.com", "alice")
	scopes := []struct {
		service string
		kind    string
		value   string
	}{
		{service: "irc", kind: "network", value: "irc.example.net"},
		{service: "irc", kind: "network", value: "irc.example.org"},
		{service: "slack", kind: "workspace", value: "T0EXAMPLE"},
	}
	rows := make([]store.PersonInstruction, 0, len(scopes))
	for _, scope := range scopes {
		point, err := st.AddPersonContactPointContext(t.Context(), alice.ID, store.PersonContactPointInput{
			AddressKind:   store.ContactAddressUsername,
			ServiceSlug:   new(scope.service),
			ScopeKind:     new(scope.kind),
			ScopeValue:    new(scope.value),
			OriginalValue: "alice",
			Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceUser},
		})
		require.NoError(err)
		row, err := st.AddPersonInstructionContext(t.Context(), store.PersonInstructionInput{
			PersonID: alice.ID, Kind: personfacts.InstructionKindAddressAs,
			ContactPointID: &point.Envelope.ID, ValueText: "Vee", Text: "call me Vee", Actor: "owner",
		})
		require.NoError(err)
		rows = append(rows, *row)
	}
	assert.Len(rows, len(scopes))
	assert.NotEqual(rows[0].ScopeKey, rows[1].ScopeKey)
	assert.NotEqual(rows[0].ScopeKey, rows[2].ScopeKey)
	assert.NotEqual(rows[1].ScopeKey, rows[2].ScopeKey)
	for _, row := range rows {
		current, err := st.GetPersonInstructionContext(t.Context(), row.ID)
		require.NoError(err)
		assert.Equal(personfacts.InstructionStatusActive, current.Status)
	}
}

func TestInstructionEditUsesNormalizedContactAddress(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	alice := mustPromotedPerson(t.Context(), t, st, "alice@example.com", "alice")
	point, err := st.AddPersonContactPointContext(t.Context(), alice.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressEmail, OriginalValue: "alice1234567@example.com",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)
	row, err := st.AddPersonInstructionContext(t.Context(), store.PersonInstructionInput{
		PersonID: alice.ID, Kind: personfacts.InstructionKindAvoidAddress,
		ContactPointID: &point.Envelope.ID, Text: "avoid alice1234567@example.com", Actor: "owner",
	})
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE person_instructions SET review_state='merged' WHERE id=?`), row.ID)
	require.NoError(err)
	text := row.NormalizedText
	result, err := st.DecidePersonInstructionContext(t.Context(), store.PersonInstructionDecision{
		InstructionID: row.ID, ExpectedRevision: row.Revision, Action: personfacts.InstructionActionConfirm,
		Edit: &store.PersonInstructionEdit{Text: &text}, Actor: "owner",
	})
	require.NoError(err)
	assert.Equal(personfacts.InstructionReviewNone, result.Instruction.ReviewState)
}

func TestAddAddressAsSupersedesPrevious(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	alice := mustPromotedPerson(t.Context(), t, st, "alice@example.com", "alice")
	first := addTestInstruction(t, st, alice.ID, "Vee")
	second := addTestInstruction(t, st, alice.ID, "Val")
	require.NotNil(second.SupersedesID)
	assert.Equal(first.ID, *second.SupersedesID)
	old, err := st.GetPersonInstructionContext(t.Context(), first.ID)
	require.NoError(err)
	assert.Equal(personfacts.InstructionStatusSuperseded, old.Status)
	assert.Equal(1, instructionEventCount(t, st, first.ID, "supersede"))
	rows, err := st.ListPersonInstructionsContext(t.Context(), alice.ID, store.PersonInstructionFilter{})
	require.NoError(err)
	require.Len(rows, 1)
	assert.Equal(second.ID, rows[0].ID)
	_, err = st.DecidePersonInstructionContext(t.Context(), store.PersonInstructionDecision{
		InstructionID: second.ID, ExpectedRevision: second.Revision, Action: personfacts.InstructionActionReject, Actor: "owner",
	})
	require.NoError(err)
	rows, err = st.ListPersonInstructionsContext(t.Context(), alice.ID, store.PersonInstructionFilter{})
	require.NoError(err)
	assert.Empty(rows, "ending the replacement does not reinstate an instruction the owner superseded")
	old, err = st.GetPersonInstructionContext(t.Context(), first.ID)
	require.NoError(err)
	assert.Equal(personfacts.InstructionStatusSuperseded, old.Status)
}
func TestAddInstructionAfterRevokeCreatesNewRow(t *testing.T) {
	st := testutil.NewTestStore(t)
	alice := mustPromotedPerson(t.Context(), t, st, "alice@example.com", "alice")
	first := addTestInstruction(t, st, alice.ID, "Vee")
	_, err := st.DecidePersonInstructionContext(t.Context(), store.PersonInstructionDecision{InstructionID: first.ID, ExpectedRevision: first.Revision, Action: personfacts.InstructionActionRevoke, Actor: "owner"})
	require.NoError(t, err)
	second := addTestInstruction(t, st, alice.ID, "Vee")
	assert.NotEqual(t, first.ID, second.ID)
	rejected := insertTestPersonInstruction(t, st, alice.ID, personfacts.InstructionKindAddressAs, "Val", "call me Val", personfacts.InstructionStatusRejected)
	third := addTestInstruction(t, st, alice.ID, "Val")
	assert.NotEqual(t, rejected, third.ID)
}
func TestListInstructionsHidesExpiredWithoutWorker(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	alice := mustPromotedPerson(t.Context(), t, st, "alice@example.com", "alice")
	until := time.Now().UTC().Add(24 * time.Hour)
	row, err := st.AddPersonInstructionContext(t.Context(), store.PersonInstructionInput{PersonID: alice.ID, Kind: personfacts.InstructionKindTiming, Text: "no calls before 9am", ValidUntil: &until, Actor: "owner"})
	require.NoError(err)
	asOf := time.Now().In(time.FixedZone("test-offset", -7*60*60))
	rows, err := st.ListPersonInstructionsContext(t.Context(), alice.ID, store.PersonInstructionFilter{AsOf: asOf})
	require.NoError(err)
	assert.Len(rows, 1)
	rows, err = st.ListPersonInstructionsContext(t.Context(), alice.ID, store.PersonInstructionFilter{AsOf: until.Add(time.Hour)})
	require.NoError(err)
	assert.Empty(rows)
	got, err := st.GetPersonInstructionContext(t.Context(), row.ID)
	require.NoError(err)
	assert.Equal(personfacts.InstructionStatusActive, got.Status)
	rows, err = st.ListPersonInstructionsContext(t.Context(), alice.ID, store.PersonInstructionFilter{AsOf: until.Add(time.Hour), IncludeExpired: true})
	require.NoError(err)
	require.Len(rows, 1)
}
func TestInstructionConfirmDoesNotReviveTerminalReviewedRows(t *testing.T) {
	for _, status := range []personfacts.InstructionStatus{personfacts.InstructionStatusRevoked, personfacts.InstructionStatusRejected, personfacts.InstructionStatusSuperseded, personfacts.InstructionStatusExpired} {
		for _, review := range []personfacts.InstructionReviewState{personfacts.InstructionReviewMerged, personfacts.InstructionReviewSplit} {
			t.Run(string(status)+"/"+string(review), func(t *testing.T) {
				assert := assert.New(t)
				require := require.New(t)
				st := testutil.NewTestStore(t)
				alice := mustPromotedPerson(t.Context(), t, st, "alice@example.com", "alice")
				row := addTestInstruction(t, st, alice.ID, "Vee")
				_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE person_instructions SET status=?,review_state=? WHERE id=?`), status, review, row.ID)
				require.NoError(err)
				_, err = st.DecidePersonInstructionContext(t.Context(), store.PersonInstructionDecision{InstructionID: row.ID, ExpectedRevision: row.Revision, Action: personfacts.InstructionActionConfirm, Actor: "owner"})
				require.ErrorIs(err, store.ErrInstructionTransition)
				got, err := st.GetPersonInstructionContext(t.Context(), row.ID)
				require.NoError(err)
				assert.Equal(status, got.Status)
				assert.Equal(row.Revision, got.Revision)
				assert.Equal(0, instructionEventCount(t, st, row.ID, "confirm"))
			})
		}
	}
}

// Expiry is materialized here as elapsed time, without waiting for wall-clock time.
func TestInstructionReviewExcludesExpiredAndIncludesMissingScopes(t *testing.T) {
	for _, removed := range []bool{false, true} {
		t.Run(fmt.Sprintf("deleted=%v", removed), func(t *testing.T) {
			st := testutil.NewTestStore(t)
			alice := mustPromotedPerson(t.Context(), t, st, "alice@example.com", "Alice")
			until := time.Now().UTC().Add(time.Hour)
			expired, err := st.AddPersonInstructionContext(t.Context(), store.PersonInstructionInput{
				PersonID: alice.ID, Kind: personfacts.InstructionKindTiming, Text: "No calls before 9am", ValidUntil: &until, Actor: "owner",
			})
			require.NoError(t, err)
			_, err = st.DecidePersonInstructionContext(t.Context(), store.PersonInstructionDecision{
				InstructionID: expired.ID, ExpectedRevision: expired.Revision, Action: personfacts.InstructionActionUnsure, Actor: "owner",
			})
			require.NoError(t, err)
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE person_instructions SET valid_from=?,valid_until=? WHERE id=?`), time.Now().UTC().Add(-2*time.Hour), time.Now().UTC().Add(-time.Hour), expired.ID)
			require.NoError(t, err)
			point, err := st.AddPersonContactPointContext(t.Context(), alice.ID, store.PersonContactPointInput{
				AddressKind: store.ContactAddressEmail, OriginalValue: "work@example.com", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
			})
			require.NoError(t, err)
			scoped, err := st.AddPersonInstructionContext(t.Context(), store.PersonInstructionInput{
				PersonID: alice.ID, Kind: personfacts.InstructionKindAvoidAddress, ContactPointID: &point.Envelope.ID, Text: "Do not use work email", Actor: "owner",
			})
			require.NoError(t, err)
			_, err = st.DecidePersonInstructionContext(t.Context(), store.PersonInstructionDecision{
				InstructionID: scoped.ID, ExpectedRevision: scoped.Revision, Action: personfacts.InstructionActionConfirm, Actor: "owner",
			})
			require.NoError(t, err)
			if removed {
				_, err = st.DB().ExecContext(t.Context(), st.Rebind(`DELETE FROM person_contact_points WHERE id=?`), point.Envelope.ID)
			} else {
				err = st.SupersedePersonContactPointContext(t.Context(), alice.ID, point.Envelope.ID, nil)
			}
			require.NoError(t, err)
			queue, err := st.ListPersonInstructionReviewContext(t.Context(), 1)
			require.NoError(t, err)
			require.Len(t, queue, 1)
			assert.Equal(t, scoped.ID, queue[0].ID)
			assert.True(t, queue[0].ScopeMissing)
			assert.Equal(t, personfacts.InstructionReviewNone, queue[0].ReviewState)
		})
	}
}

func TestAddAddressAsExpiresElapsedAlternative(t *testing.T) {
	st := testutil.NewTestStore(t)
	person := mustPromotedPerson(t.Context(), t, st, "alice@example.com", "Alice")
	first := addTestInstruction(t, st, person.ID, "Vee")
	// Model the deadline passing before the next owner add.
	_, err := st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE person_instructions SET valid_from=?,valid_until=? WHERE id=?`), time.Now().UTC().Add(-2*time.Hour), time.Now().UTC().Add(-time.Hour), first.ID)
	require.NoError(t, err)
	second := addTestInstruction(t, st, person.ID, "Vale")
	old := testInstruction(t, st, first.ID)
	assert.Equal(t, personfacts.InstructionStatusExpired, old.Status)
	assert.Equal(t, 1, instructionEventCount(t, st, first.ID, "expire"))
	assert.Equal(t, 0, instructionEventCount(t, st, first.ID, "supersede"))
	assert.Nil(t, second.SupersedesID)
}
