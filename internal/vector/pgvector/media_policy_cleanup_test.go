//go:build pgvector

package pgvector

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"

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

func TestVisualMissingTableReconcilesFullRoomAndObsoleteTokens(t *testing.T) {
	b, st, sourceID, messageID, _, ctx := newPolicyBackend(t)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, sourceID, "room", conversationpolicy.Full))
	hash := strings.Repeat("a", 64)
	require.NoError(t, st.UpsertAttachmentRecord(ctx, messageID, store.AttachmentWrite{Filename: "image.png", MIMEType: "image/png", StoragePath: hash[:2] + "/" + hash, ContentHash: hash, Size: 10, Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceImporterSemantics, SourcePartKey: "part:1"}))
	var attachment, fence int64
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT id FROM attachments WHERE message_id=$1`, messageID).Scan(&attachment))
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT COALESCE(MAX(sequence),0) FROM attachment_change_log`).Scan(&fence))
	gen, err := st.EnsureVisualGeneration(ctx, store.VisualGenerationSpec{Fingerprint: "recovery", Model: "test", Dimension: 1024})
	require.NoError(t, err)
	owner := store.VisualOwner{MessageID: messageID, BlobHash: hash, MediaInputKey: "original"}
	claim, acquired, err := st.ClaimVisualWork(ctx, store.VisualClaimRequest{GenerationID: gen.ID, Owner: owner, ProposedRevision: "revision", LeaseOwner: "worker", Now: time.Now().UTC(), LeaseDuration: time.Minute, SourceFence: fence})
	require.NoError(t, err)
	require.True(t, acquired)
	token, err := st.PrepareVisualPublication(ctx, store.PreparedVisualPublication{Claim: claim, RepresentativeAttachmentID: attachment, Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceImporterSemantics})
	require.NoError(t, err)
	require.NoError(t, st.CommitVisualPublication(ctx, claim, token))
	_, err = st.DB().ExecContext(ctx, `INSERT INTO visual_obsolete_tokens (generation_id, vector_token) VALUES ($1, 'leftover')`, gen.ID)
	require.NoError(t, err)
	_, err = st.DB().ExecContext(ctx, `DROP TABLE visual_vectors`)
	require.NoError(t, err)
	n, err := b.Visual().PruneIneligibleVisuals(ctx)
	require.NoError(t, err)
	assert.Zero(t, n)
	var current *string
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT current_vector_token FROM visual_publications WHERE generation_id=$1 AND message_id=$2`, gen.ID, messageID).Scan(&current))
	require.Nil(t, current)
	ids, err := st.ListStaleVisualMessageIDs(ctx, gen.ID, 100)
	require.NoError(t, err)
	assert.Contains(t, ids, messageID, "eligible publication must be retried after storage returns")
	var count int
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM visual_obsolete_tokens`).Scan(&count))
	assert.Zero(t, count)
}
