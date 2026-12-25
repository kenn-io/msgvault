// Package vectortest checks shared search behavior across vector backends.
package vectortest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/internal/vector"
)

// CheckIdentityGroups verifies that both search paths apply every group before ranking.
func CheckIdentityGroups(t *testing.T, f *storetest.Fixture, b vector.FusingBackend) {
	t.Helper()
	ctx := t.Context()
	person := f.EnsureParticipant("ann@example.com", "Ann", "example.com")
	other := f.EnsureParticipant("bob@example.org", "Bob", "example.org")
	ids := f.CreateMessages(2)
	_, err := f.Store.DB().ExecContext(ctx, f.Store.Rebind("UPDATE messages SET sender_id = ? WHERE id = ?"), person, ids[0])
	require.NoError(t, err)
	for _, id := range ids {
		require.NoError(t, f.Store.UpsertFTS(id, "meeting", "meeting", "", "", ""))
	}
	require.NoError(t, f.Store.ReplaceMessageRecipients(ids[0], "to", []int64{person}, nil))
	require.NoError(t, f.Store.ReplaceMessageRecipients(ids[1], "to", []int64{person, other}, nil))
	gen, err := b.CreateGeneration(ctx, "test", 4, "")
	require.NoError(t, err)
	vectors := [][]float32{{1, 0, 0, 0}, {0, 1, 0, 0}}
	for i, id := range ids {
		require.NoError(t, b.Upsert(ctx, gen, []vector.Chunk{{MessageID: id, Vector: vectors[i]}}))
	}
	for _, filter := range []vector.Filter{
		{ParticipantGroups: [][]int64{{person}, {other}}},
		{DomainGroups: [][]string{{"example.com"}, {"example.org"}}},
		{DomainGroups: [][]string{{"", "missing.example"}}},
	} {
		hits, err := b.Search(ctx, gen, vectors[0], 1, filter)
		require.NoError(t, err)
		require.Len(t, hits, 1)
		assert.Equal(t, ids[1], hits[0].MessageID)
		fused, _, err := b.FusedSearch(ctx, vector.FusedRequest{Generation: gen, QueryVec: vectors[0], FTSTerms: []string{"meeting"}, KPerSignal: 1, Limit: 1, RRFK: 60, Filter: filter})
		require.NoError(t, err)
		require.Len(t, fused, 1)
		assert.Equal(t, ids[1], fused[0].MessageID)
	}
}
