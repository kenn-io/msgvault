package identitytest

import (
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// Generic packet bounds use independent identifiers; Cold/Full chat eligibility
// is exercised with canonical provider observations in conversation_policy_people_test.go.
func TestPersonMatchPairSummariesContainOnlyTwoBoundedEndpoints(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := storetest.New(t).Store
	left, err := st.EnsureParticipantByIdentifier("signal_aci", "00000000-0000-4000-8000-000000000001", "Pair Left")
	require.NoError(err)
	right, err := st.EnsureParticipantByIdentifier("signal_aci", "00000000-0000-4000-8000-000000000002", "Pair Right")
	require.NoError(err)
	require.NoError(st.SetParticipantIdentifier(left, "imessage", "pair-left"))
	require.NoError(st.SetParticipantIdentifier(right, "imessage", "pair-right"))
	require.NoError(st.SetParticipantIdentifier(left, "signal", "+15555550101"))
	summaries, err := st.PersonMatchPairSummariesContext(t.Context(), left, right)
	require.NoError(err)
	assert.Equal("Pair Left", summaries.Left.DisplayName)
	assert.Equal("Pair Right", summaries.Right.DisplayName)
	assert.Equal("participant", summaries.Left.Kind)
	require.Len(summaries.Left.Identifiers, 1)
	assert.Equal("pair-left", summaries.Left.Identifiers[0].Value)
	require.Len(summaries.Right.Identifiers, 1)
	assert.Equal("pair-right", summaries.Right.Identifiers[0].Value)
	require.Len(summaries.LeftGuardIdentifiers, 1)
	assert.Equal("signal_aci", summaries.LeftGuardIdentifiers[0].Type)
	assert.Equal("signal", summaries.LeftGuardIdentifiers[0].ServiceSlug)
	assert.Equal("00000000-0000-4000-8000-000000000001", summaries.LeftGuardIdentifiers[0].Value)
	require.Len(summaries.RightGuardIdentifiers, 1)
	assert.Equal("signal_aci", summaries.RightGuardIdentifiers[0].Type)
	assert.Equal("signal", summaries.RightGuardIdentifiers[0].ServiceSlug)
	assert.Equal("00000000-0000-4000-8000-000000000002", summaries.RightGuardIdentifiers[0].Value)
}

func TestPersonMatchPairSummariesFlagClippedFields(t *testing.T) {
	for _, tc := range []struct {
		name, query string
		limit       int
	}{
		{"name", "UPDATE participants SET display_name = ? WHERE id = ?", 128},
		{"email", "UPDATE participants SET email_address = ? WHERE id = ?", 256},
		{"phone", "UPDATE participants SET phone_number = ? WHERE id = ?", 64},
		{"identifier", "UPDATE participant_identifiers SET identifier_value = ? WHERE participant_id = ?", 256},
		{"scope", "UPDATE participant_identifiers SET scope_value = ? WHERE participant_id = ?", 128},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st := storetest.New(t).Store
			left, err := st.EnsureParticipantByIdentifier("imessage", "clipped-left", "Clipped Left")
			require.NoError(err)
			right, err := st.EnsureParticipantByIdentifier("imessage", "clipped-right", "Clipped Right")
			require.NoError(err)
			value := strings.Repeat("é", tc.limit)
			_, err = st.DB().ExecContext(t.Context(), st.Rebind(tc.query), value, left)
			require.NoError(err)
			summaries, err := st.PersonMatchPairSummariesContext(t.Context(), left, right)
			require.NoError(err)
			assert.False(summaries.Truncated, "a field at its limit is complete")

			_, err = st.DB().ExecContext(t.Context(), st.Rebind(tc.query), value+"é", left)
			require.NoError(err)
			summaries, err = st.PersonMatchPairSummariesContext(t.Context(), left, right)
			require.NoError(err)
			assert.True(summaries.Truncated, "a clipped field makes the summary incomplete")
		})
	}
}

func TestPersonMatchPairSummariesKeepIdentifiersFromBothEndpoints(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := storetest.New(t).Store
	left, err := st.EnsureParticipantByIdentifier("imessage", "many-identifiers-left", "Many Identifiers Left")
	require.NoError(err)
	right, err := st.EnsureParticipantByIdentifier("imessage", "few-identifiers-right", "Few Identifiers Right")
	require.NoError(err)
	for i := range 65 {
		_, err := st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO participant_identifiers
			(participant_id, identifier_type, identifier_value, display_value, is_primary)
			VALUES (?, 'email', ?, ?, FALSE)`), left, fmt.Sprintf("left-%02d@example.test", i), fmt.Sprintf("left-%02d@example.test", i))
		require.NoError(err)
	}

	summaries, err := st.PersonMatchPairSummariesContext(t.Context(), left, right)
	require.NoError(err)
	assert.Len(summaries.Left.Identifiers, 8)
	require.Len(summaries.Right.Identifiers, 1)
	assert.Equal("few-identifiers-right", summaries.Right.Identifiers[0].Value)
	assert.True(summaries.Truncated)
}
