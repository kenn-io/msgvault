package deletioncmd

import (
	"bytes"
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/deletion"
)

func TestListDeletions_ShowsCancelled(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	mgr, err := deletion.NewManager(tmpDir)
	require.NoError(err, "NewManager")

	manifest := deletion.NewManifest("test cancel", []string{"abc123"})
	require.NoError(manifest.Save(filepath.Join(tmpDir, "pending", manifest.ID+".json")), "save manifest")
	require.NoError(mgr.CancelManifest(manifest.ID), "CancelManifest")

	var buf bytes.Buffer
	batches, err := listBatches(mgr)
	require.NoError(err)
	require.NoError(writeDeletionsTable(&buf, batches))

	assert.Contains(buf.String(), "Cancelled", "output missing 'Cancelled' header")
	// The full batch ID must appear untruncated so it can be fed to
	// show-deletion / delete-staged (F6).
	assert.Contains(buf.String(), manifest.ID, "output missing full manifest ID %q", manifest.ID)
}

func TestListDeletions_JSONEmitsFullIDs(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	mgr, err := deletion.NewManager(tmpDir)
	require.NoError(err, "NewManager")

	manifest := deletion.NewManifest("a very long description that would otherwise be truncated in the table", []string{"abc123", "def456"})
	require.NoError(manifest.Save(filepath.Join(tmpDir, "pending", manifest.ID+".json")), "save manifest")

	var buf bytes.Buffer
	batches, err := listBatches(mgr)
	require.NoError(err)
	require.NoError(writeDeletionsJSON(&buf, batches))

	var out []map[string]any
	require.NoError(json.Unmarshal(buf.Bytes(), &out), "decode JSON output")
	require.Len(out, 1, "one batch")
	assert.Equal(manifest.ID, out[0]["id"], "full id")
	assert.Equal("pending", out[0]["status"], "status")
	count, ok := out[0]["message_count"].(float64)
	require.True(ok, "message_count is a JSON number")
	assert.Equal(2, int(count), "message_count")
}
