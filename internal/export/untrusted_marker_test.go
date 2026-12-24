//go:build darwin || windows

package export

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
)

func TestAttachmentsToDirMarksFilesAsDownloaded(t *testing.T) {
	attachmentsDir := t.TempDir()
	hash := createAttachmentFile(t, attachmentsDir, []byte("example"))
	result := AttachmentsToDir(t.TempDir(), attachmentsDir, []query.AttachmentInfo{{Filename: "example.txt", ContentHash: hash}})
	require.Empty(t, result.Errors)
	require.Empty(t, result.Warnings)
	require.Len(t, result.Files, 1)
	assert.Contains(t, readDownloadMarker(t, result.Files[0].Path), downloadMarkerText)
}
