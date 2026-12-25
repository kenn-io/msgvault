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
	for name, add := range map[string]func(t *testing.T, root string){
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
			tree := t.TempDir()
			require.NoError(t, os.MkdirAll(filepath.Join(tree, "1", "2"), 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(tree, "1", "2", "invoice.pdf"), secret, 0o600))
			link(t, tree, filepath.Join(root, "Attachments"))
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			path := writePartial(t, root, 1, placeholderMIME("\n", "b", "invoice.pdf", len(secret)), nil)
			add(t, root)
			msg, err := ParseFile(path, 1<<20)
			require.NoError(t, err)
			assert.Zero(t, msg.RestoredAttachments)
			assert.Contains(t, string(msg.Raw), applePlaceholderHeader)
		})
	}
	t.Run("message", func(t *testing.T) {
		root := t.TempDir()
		other := writePartial(t, t.TempDir(), 1, "From: a@example.com\n\nprivate mail\n", nil)
		link(t, other, filepath.Join(root, "Messages", "1.emlx"))
		_, err := ParseFile(filepath.Join(root, "Messages", "1.emlx"), 1<<20)
		require.ErrorContains(t, err, "path escapes")
	})
	for name, add := range map[string]func(t *testing.T, root, cached string){
		"absolute link to a file": func(t *testing.T, root, cached string) {
			t.Helper()
			link(t, filepath.Join(cached, "invoice.pdf"), filepath.Join(root, "Attachments", "1", "2", "invoice.pdf"))
		},
		"absolute link to a file with another name": func(t *testing.T, root, cached string) {
			t.Helper()
			link(t, filepath.Join(cached, "invoice.pdf"), filepath.Join(root, "Attachments", "1", "2", "other.pdf"))
		},
		"absolute link to a folder": func(t *testing.T, root, cached string) {
			t.Helper()
			link(t, cached, filepath.Join(root, "Attachments", "1", "2"))
		},
	} {
		t.Run(name+" in the mailbox", func(t *testing.T) {
			root := t.TempDir()
			cached := filepath.Join(root, "Cache")
			require.NoError(t, os.Mkdir(cached, 0o700))
			require.NoError(t, os.WriteFile(filepath.Join(cached, "invoice.pdf"), secret, 0o600))
			path := writePartial(t, root, 1, placeholderMIME("\n", "b", "invoice.pdf", len(secret)), nil)
			add(t, root, cached)
			msg, err := ParseFile(path, 1<<20)
			require.NoError(t, err)
			assert.Equal(t, 1, msg.RestoredAttachments)
		})
	}
}
