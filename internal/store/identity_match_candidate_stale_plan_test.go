package store

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Checking one candidate must read the observations of its two people, not pair
// all observations in an archive that has no table statistics yet.
func TestAutomaticCandidateCheckReadsOnlyItsPairPG(t *testing.T) {
	skipUnlessPostgresInternal(t)
	require := require.New(t)
	assert := assert.New(t)
	st := newPGStoreInternal(t)
	source, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(err)
	const people = 40
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO participants (display_name) SELECT 'Person ' || n FROM generate_series(1, $1::int) n`, people)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO participant_contact_observations
		(participant_id, address_kind, original_value, normalized_value, source)
		SELECT id, 'email', 'shared@example.test', 'shared@example.test', 'user' FROM participants`)
	require.NoError(err)
	var candidateID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `INSERT INTO identity_match_candidates
		(left_kind, left_id, right_kind, right_id, basis, normalized_value, source)
		SELECT 'participant', MIN(id), 'participant', MAX(id), 'email', 'shared@example.test', 'archive_observation'
		FROM participants RETURNING id`).Scan(&candidateID))
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO identity_match_candidate_sources (candidate_id, source_id) VALUES ($1, $2)`, candidateID, source.ID)
	require.NoError(err)

	var stale bool
	require.NoError(st.db.QueryRowContext(t.Context(), automaticCandidateStaleSQL, candidateID).Scan(&stale))
	assert.False(stale, "both people still have the shared address")

	type node struct {
		Relation string  `json:"Relation Name"`
		Rows     float64 `json:"Actual Rows"`
		Loops    float64 `json:"Actual Loops"`
		Plans    []node  `json:"Plans"`
	}
	var raw string
	require.NoError(st.db.QueryRowContext(t.Context(), "EXPLAIN (ANALYZE, FORMAT JSON) "+automaticCandidateStaleSQL, candidateID).Scan(&raw))
	var plans []struct{ Plan node }
	require.NoError(json.Unmarshal([]byte(raw), &plans))
	read, scans := 0.0, 0
	var visit func(node)
	visit = func(n node) {
		if n.Relation == "participant_contact_observations" {
			read += n.Rows * n.Loops
			scans++
		}
		for _, child := range n.Plans {
			visit(child)
		}
	}
	require.Len(plans, 1)
	visit(plans[0].Plan)
	require.Positive(scans, raw)
	assert.LessOrEqual(read, 2.0, raw)
}
