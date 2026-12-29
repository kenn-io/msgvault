package visibility_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/visibility"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestAttachmentBlobHiddenContextIncludesAliasesAndThumbnails(t *testing.T) {
	f := storetest.New(t)
	keep, drop := f.CreateMessage("keep"), f.CreateMessage("drop")
	hash := strings.Repeat("ab", 32)
	thumb := strings.Repeat("cd", 32)
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`
		INSERT INTO attachments (message_id, content_hash, storage_path, thumbnail_hash)
		VALUES (?, '', ?, ?)`), drop, hash[:2]+"/"+hash, strings.ToUpper(thumb))
	require.NoError(t, err)
	_, err = f.Store.MergeDuplicates(t.Context(), keep, []int64{drop}, "batch")
	require.NoError(t, err)
	for _, digest := range []string{hash, thumb} {
		hidden, err := visibility.AttachmentBlobHidden(t.Context(), f.Store, digest)
		require.NoError(t, err)
		assert.True(t, hidden, "hidden reference to %s", digest)
	}
}

func TestCheckMessageUsesReadSnapshot(t *testing.T) {
	f := storetest.New(t)
	keep, drop := f.CreateMessage("keep"), f.CreateMessage("drop")
	ctx, release, err := f.Store.BeginReadSnapshotContext(t.Context())
	require.NoError(t, err)
	defer release()

	_, err = f.Store.GetMessageContext(ctx, drop)
	require.NoError(t, err)
	_, err = f.Store.MergeDuplicates(t.Context(), keep, []int64{drop}, "batch")
	require.NoError(t, err)

	require.ErrorIs(t, visibility.CheckMessage(t.Context(), f.Store, drop), store.ErrMessageNotFound)
	assert.NoError(t, visibility.CheckMessage(ctx, f.Store, drop))
}
