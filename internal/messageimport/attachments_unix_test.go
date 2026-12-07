//go:build unix

package messageimport

import (
	"path/filepath"
	"syscall"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

// A FIFO with no writer blocks whoever opens it, so it must be recognized
// before it is opened.
func TestImportFileSkipsANamedPipeWithoutOpeningIt(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	files := t.TempDir()
	require.NoError(syscall.Mkfifo(filepath.Join(files, "pipe"), 0o600))

	result, skipped, err := importLinesFrom(t, st, t.TempDir(), files,
		batchLine("chat-a", "a-1", "a pipe, not a file", `, "attachments": [{"path": "pipe"}]`),
		batchLine("chat-a", "a-2", "the next line still imports", ""),
	)
	require.NoError(err)
	assert.Equal(BatchResult{Created: 2, AttachmentsSkipped: 1}, result)
	require.Len(skipped, 1)
	assert.Equal(1, skipped[0].line)
	require.ErrorIs(skipped[0].err, ErrAttachmentUnreadable)
}
