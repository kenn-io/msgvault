package emlx

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseFileDoesNotFollowLinksOutOfTheMailbox(t *testing.T) {
	outside := t.TempDir()
	secret := []byte("private key")
	require.NoError(t, os.WriteFile(filepath.Join(outside, "invoice.pdf"), secret, 0o600))
	link := func(t *testing.T, target, name string) {
		t.Helper()
		require.NoError(t, os.MkdirAll(filepath.Dir(name), 0o700))
		if err := os.Symlink(target, name); err != nil {
			t.Skipf("symbolic links are not available: %v", err)
		}
	}
	for name, make := range map[string]func(t *testing.T, root string){
		"file": func(t *testing.T, root string) {
			t.Helper()
			link(t, filepath.Join(outside, "invoice.pdf"), filepath.Join(root, "Attachments", "1", "2", "invoice.pdf"))
		},
		"file of a part": func(t *testing.T, root string) {
			t.Helper()
			link(t, filepath.Join(outside, "invoice.pdf"), filepath.Join(root, "Attachments", "1", "2", "other.pdf"))
		},
		"part folder": func(t *testing.T, root string) {
			t.Helper()
			link(t, outside, filepath.Join(root, "Attachments", "1", "2"))
		},
		"attachment tree": func(t *testing.T, root string) {
			t.Helper()
			require.NoError(t, os.MkdirAll(filepath.Join(outside, "1"), 0o700))
			link(t, outside, filepath.Join(root, "Attachments"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			path := writePartial(t, root, 1, placeholderMIME("\n", "b", "invoice.pdf", len(secret)), nil)
			make(t, root)
			msg, err := ParseFile(path, 1<<20)
			require.NoError(t, err)
			assert.Zero(t, msg.RestoredAttachments)
			assert.Contains(t, string(msg.Raw), applePlaceholderHeader)
		})
	}
	t.Run("message", func(t *testing.T) {
		root := t.TempDir()
		link(t, filepath.Join(outside, "invoice.pdf"), filepath.Join(root, "Messages", "1.emlx"))
		_, err := ParseFile(filepath.Join(root, "Messages", "1.emlx"), 1<<20)
		require.Error(t, err)
		assert.NotContains(t, err.Error(), "private key")
	})
}
