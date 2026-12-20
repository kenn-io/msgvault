//go:build pgvector

package pgvector

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/vector/visual"
)

func TestVisualColdPolicyCleanupBoundsOrphans(t *testing.T) {
	b, st, _, _, _, ctx := newPolicyBackend(t) //nolint:dogsled // orphan cleanup needs only the backend and archive
	st.DB().SetMaxOpenConns(1)
	b.db.SetMaxOpenConns(1)
	// Archive-free native writes model persisted orphan tokens left by an older
	// process. Reconciliation then uses the real bound archive and native tables.
	b.policyStore = nil
	images := b.Visual()
	image := make([]float32, 1024)
	image[0] = 1
	for i := range 501 {
		require.NoError(t, images.PutUnpublished(ctx, visual.VectorToken(fmt.Sprintf("orphan-%04d", i)), image))
	}
	b.policyStore = st
	n, cursor, more, err := images.pruneVisualPolicyBatch(ctx, visualPolicyCursor{}, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(500), n)
	assert.True(t, more)
	n, _, more, err = images.pruneVisualPolicyBatch(ctx, cursor, 2)
	require.NoError(t, err)
	assert.Equal(t, int64(1), n)
	assert.False(t, more)
}

func TestVisualColdPolicyCleanupWithoutVectorTable(t *testing.T) {
	b, st, _, _, _, ctx := newPolicyBackend(t) //nolint:dogsled // cleanup needs only the backend and archive
	var generationID int64
	require.NoError(t, st.DB().QueryRowContext(ctx, `INSERT INTO visual_generations (fingerprint, model, dimension) VALUES ('missing-table', 'test', 1024) RETURNING id`).Scan(&generationID))
	_, err := st.DB().ExecContext(ctx, `INSERT INTO visual_obsolete_tokens (generation_id, vector_token) VALUES ($1, 'leftover')`, generationID)
	require.NoError(t, err)
	b.policyStore = nil
	require.NoError(t, b.Visual().PutUnpublished(ctx, visual.VectorToken("leftover"), make([]float32, 1024)))
	b.policyStore = st
	_, err = st.DB().ExecContext(ctx, `DROP TABLE visual_vectors`)
	require.NoError(t, err)

	n, err := b.Visual().PruneIneligibleVisuals(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
	var count int
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM visual_obsolete_tokens`).Scan(&count))
	assert.Zero(t, count)
}
