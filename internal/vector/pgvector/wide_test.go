//go:build pgvector

package pgvector

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/vector"
)

func TestWideGenerationSearchAfterReopen(t *testing.T) {
	const dim = 4096
	f := newFusedFixture(t)
	ctx := f.ctx
	for _, id := range []int64{1, 2} {
		f.seedMsg(t, id, "meeting", "notes", id, time.Unix(0, 0), false)
	}
	_, err := f.db.ExecContext(ctx, `ALTER TABLE messages ADD COLUMN account_address TEXT;
		UPDATE messages SET account_address = 'work@example.org' WHERE id = 1`)
	require.NoError(t, err)

	// Only the tail distinguishes these vectors. A shortened candidate or
	// query would lose the nearest neighbor, even with a full-width column.
	query := unitVec(dim, dim-1)
	other := unitVec(dim, dim-2)
	f.embedChunks(t, []vector.Chunk{
		{MessageID: 1, Vector: other},
		{MessageID: 2, Vector: query},
	})
	require.NoError(t, f.b.UpsertPersons(ctx, f.gen, []vector.PersonEmbedding{
		{PersonID: 1, Revision: "a", Vector: other},
		{PersonID: 2, Revision: "b", Vector: query},
	}))
	require.NoError(t, f.b.Close())

	b, err := Open(ctx, Options{DB: f.db, Dimension: dim})
	require.NoError(t, err)
	defer func() { _ = b.Close() }()
	got, err := b.LoadVector(ctx, 2)
	require.NoError(t, err)
	require.Equal(t, query, got)
	people, err := b.SearchPeople(ctx, f.gen, query, 1, nil)
	require.NoError(t, err)
	require.Len(t, people, 1)
	require.Equal(t, int64(2), people[0].PersonID)

	// A concurrent rebuild must not contribute its perfect match for 1.
	next, err := b.CreateGeneration(ctx, "replacement", dim, "")
	require.NoError(t, err)
	require.NoError(t, b.Upsert(ctx, next, []vector.Chunk{{MessageID: 1, Vector: query}}))
	hits, err := b.Search(ctx, f.gen, query, 1, vector.Filter{})
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.Equal(t, int64(2), hits[0].MessageID)
	filter := vector.Filter{SourceIDs: []int64{1}}
	hits, err = b.Search(ctx, f.gen, query, 1, filter)
	require.NoError(t, err)
	require.Len(t, hits, 1)
	require.Equal(t, int64(1), hits[0].MessageID)
	require.Zero(t, hits[0].Score)
	fused, _, err := b.FusedSearch(ctx, vector.FusedRequest{
		Generation: f.gen, QueryVec: query,
		Filter:   vector.Filter{AccountScopes: []search.AccountScope{{Addresses: []string{"work@example.org"}}}},
		FTSTerms: []string{"meeting"}, KPerSignal: 1, Limit: 1, RRFK: 60,
	})
	require.NoError(t, err)
	require.Len(t, fused, 1)
	require.Equal(t, int64(1), fused[0].MessageID)
	require.Zero(t, fused[0].VectorScore)
	_, err = b.Search(ctx, f.gen, query[:2000], 1, vector.Filter{})
	require.ErrorIs(t, err, vector.ErrDimensionMismatch)
}

func TestHNSWDimensionBoundary(t *testing.T) {
	db := openPGTestDB(t)
	ctx := t.Context()
	for _, dim := range []int{2000, 2001, 16000} {
		require.NoError(t, Migrate(ctx, db, dim, false))
		for _, name := range []string{VectorIndexName(dim), PersonVectorIndexName(dim)} {
			var exists bool
			require.NoError(t, db.QueryRowContext(ctx, "SELECT to_regclass($1) IS NOT NULL", name).Scan(&exists))
			require.Equal(t, dim == 2000, exists, name)
		}
	}
	require.ErrorContains(t, Migrate(ctx, db, 16001, false), "16001")
}
