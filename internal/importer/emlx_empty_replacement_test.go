//go:build linux || darwin

package importer

import (
	"bytes"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/export"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/query"
)

func TestImportEmlxEmptyReplacementUpdatesExportedAttachment(t *testing.T) {
	for _, tc := range []struct {
		name     string
		recorded string
		missing  bool
		want     string
	}{
		{name: "empty sibling", recorded: "0", want: ""},
		{name: "empty sibling with recorded size", recorded: "29", want: "original attachment"},
		{name: "missing sibling", recorded: "29", missing: true, want: "original attachment"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r, a := require.New(t), assert.New(t)
			st, tmp := openTestStore(t)
			root := filepath.Join(tmp, "Inbox.mbox")
			raw := bytes.ReplaceAll(partialRaw(nil, "part.bin", "uncached.bin"),
				[]byte("X-Apple-Content-Length: 12"), []byte("X-Apple-Content-Length: "+tc.recorded))
			mkMailboxDir(t, root, map[string][]byte{"1.partial.emlx": raw})
			cacheAttachment(t, root, "1", "2", "part.bin", []byte("original attachment"))
			opts := EmlxImportOptions{Identifier: "owner@example.test", AttachmentsDir: filepath.Join(tmp, "blobs")}
			first, err := ImportEmlxDir(t.Context(), st, root, opts)
			r.NoError(err)
			r.False(first.HardErrors)
			var messageID int64
			r.NoError(st.DB().QueryRowContext(t.Context(), "SELECT id FROM messages").Scan(&messageID))
			engine := query.NewSQLiteEngine(st.DB())
			before, err := engine.GetMessage(t.Context(), messageID)
			r.NoError(err)
			r.Len(before.Attachments, 1)

			if tc.missing {
				r.NoError(os.Remove(filepath.Join(root, "Attachments", "1", "2", "part.bin")))
			} else {
				cacheAttachment(t, root, "1", "2", "part.bin", []byte{})
			}
			changed, err := ImportEmlxDir(t.Context(), st, root, opts)
			r.NoError(err)
			r.False(changed.HardErrors)
			archived, err := st.GetMessageRawContext(t.Context(), messageID)
			r.NoError(err)
			parsed, err := mime.Parse(archived)
			r.NoError(err)
			r.Len(parsed.Attachments, 2)
			a.Equal(tc.want, string(parsed.Attachments[0].Content))

			after, err := engine.GetMessage(t.Context(), messageID)
			r.NoError(err)
			r.Len(after.Attachments, 1)
			a.Equal(before.Attachments[0].ID, after.Attachments[0].ID)
			a.Equal(int64(len(tc.want)), after.Attachments[0].Size)
			exported := export.AttachmentsToDir(t.TempDir(), opts.AttachmentsDir, after.Attachments)
			r.Empty(exported.Errors)
			r.Len(exported.Files, 1)
			content, err := os.ReadFile(exported.Files[0].Path)
			r.NoError(err)
			a.Equal(tc.want, string(content), "attachment exports must match the accepted MIME replacement")
			a.Equal(1, countEmlxLedgerEntries(t, st, first.SourceID, "emlx-occurrence", "imported"))
			warm, err := ImportEmlxDir(t.Context(), st, root, opts)
			r.NoError(err)
			a.False(warm.HardErrors)
			a.Equal(int64(1), warm.FilesUnchanged)
		})
	}
}

func TestImportEmlxShortCacheKeepsArchivedAttachment(t *testing.T) {
	r, a := require.New(t), assert.New(t)
	st, tmp := openTestStore(t)
	root := filepath.Join(tmp, "Inbox.mbox")
	full := "Item,Amount\nDeposit,100\nRefund,-20\n"
	// 36 bytes are 48 base64 characters and one line break.
	raw := bytes.Replace(partialRaw(nil, "statement.csv"),
		[]byte("X-Apple-Content-Length: 12"), []byte("X-Apple-Content-Length: 49"), 1)
	mkMailboxDir(t, root, map[string][]byte{"1.partial.emlx": raw})
	cached := filepath.Join(root, "Attachments", "1", "2", "statement.csv")
	cacheAttachment(t, root, "1", "2", "statement.csv", []byte(full))
	opts := EmlxImportOptions{Identifier: "owner@example.test", AttachmentsDir: filepath.Join(tmp, "blobs")}
	importOnce := func() *EmlxImportSummary {
		summary, err := ImportEmlxDir(t.Context(), st, root, opts)
		r.NoError(err)
		r.False(summary.HardErrors)
		return summary
	}
	archived := func() string {
		var messageID int64
		r.NoError(st.DB().QueryRowContext(t.Context(), "SELECT id FROM messages").Scan(&messageID))
		stored, err := st.GetMessageRawContext(t.Context(), messageID)
		r.NoError(err)
		parsed, err := mime.Parse(stored)
		r.NoError(err)
		r.Len(parsed.Attachments, 1)
		return string(parsed.Attachments[0].Content)
	}
	importOnce()
	r.NoError(os.Remove(cached))
	importOnce()

	cacheAttachment(t, root, "1", "2", "statement.csv", []byte("Item,Amount\n"))
	for range 2 {
		summary := importOnce()
		a.Equal(int64(0), summary.AttachmentsRestored)
		a.Equal(int64(0), summary.Errors)
		a.Equal(full, archived())
	}

	longer := full + "Fee,-1\n"
	cacheAttachment(t, root, "1", "2", "statement.csv", []byte(longer))
	importOnce()
	a.Equal(longer, archived())
}
