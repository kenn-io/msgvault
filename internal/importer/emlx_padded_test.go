package importer

import (
	"bytes"
	"log/slog"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/emlx"
	"go.kenn.io/msgvault/internal/mime"
)

// Older imports miscounted the parts after a padded opening delimiter. A full
// reconcile repairs what they archived, with or without per-part records.
func TestImportEmlxFullReconcileRepairsPaddedDelimiterArchive(t *testing.T) {
	invoice, credit := []byte("%PDF-invoice"), []byte("%PDF-credit!")
	headers := []string{"Message-ID: <padded@example.test>"}
	plain := partialRaw(headers, "invoice.pdf", "credit.pdf")
	padText := func(raw []byte) []byte {
		return bytes.Replace(raw, []byte("--=-b\n"), []byte("--=-b \n"), 1)
	}
	padLast := func(raw []byte) []byte {
		i := bytes.LastIndex(raw, []byte("--=-b\n"))
		return append(append(bytes.Clone(raw[:i]), "--=-b \n"...), raw[i+len("--=-b\n"):]...)
	}
	for _, tc := range []struct {
		name string
		raw  []byte
		// What the older import archived: the message it restored and the
		// cache it read by its own numbering.
		old      []byte
		oldPart  string
		oldName  string
		repadded bool
	}{
		{name: "part dropped", raw: padLast(plain), old: partialRaw(headers, "invoice.pdf"), oldPart: "2", oldName: "invoice.pdf"},
		{name: "parts misnumbered", raw: padText(plain), old: plain, oldPart: "3", oldName: "credit.pdf", repadded: true},
	} {
		for _, records := range []bool{false, true} {
			name := tc.name + "/legacy"
			if records {
				name = tc.name + "/records"
			}
			t.Run(name, func(t *testing.T) {
				r, a := require.New(t), assert.New(t)
				st, tmp := openTestStore(t)
				root := filepath.Join(tmp, "Inbox.mbox")
				opts := EmlxImportOptions{Identifier: "owner@example.test", AttachmentsDir: filepath.Join(tmp, "blobs")}
				mkMailboxDir(t, root, map[string][]byte{"1.partial.emlx": tc.raw})
				cacheAttachment(t, root, "1", "2", "invoice.pdf", invoice)
				cacheAttachment(t, root, "1", "3", "credit.pdf", credit)
				if records {
					_, err := ImportEmlxDir(t.Context(), st, root, opts)
					r.NoError(err)
				}

				oldRoot := filepath.Join(tmp, "Old.mbox")
				cacheAttachment(t, oldRoot, "1", tc.oldPart, tc.oldName, invoice)
				seed, restored, err := emlx.RestoreAttachments(tc.old, filepath.Join(oldRoot, "Messages", "1.partial.emlx"), 128<<20)
				r.NoError(err)
				r.Equal(1, restored)
				if tc.repadded {
					seed = padText(seed)
				}
				source, err := st.GetOrCreateSource("apple-mail", opts.Identifier)
				r.NoError(err)
				label, err := st.EnsureLabel(t.Context(), source.ID, "Inbox", "Inbox", "user")
				r.NoError(err)
				hash := emlxRawDigest(tc.raw)
				r.NoError(IngestRawMessage(t.Context(), st, source.ID, opts.Identifier, opts.AttachmentsDir,
					[]int64{label}, "emlx-"+hash, hash, seed, time.Now(), slog.Default(), nil))

				opts.FullReconcile = true
				summary, err := ImportEmlxDir(t.Context(), st, root, opts)
				r.NoError(err)
				a.Zero(summary.Errors)
				var id int64
				r.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages`).Scan(&id))
				raw, err := st.GetMessageRawContext(t.Context(), id)
				r.NoError(err)
				parsed, err := mime.Parse(raw)
				r.NoError(err)
				got := map[string]string{}
				for _, att := range parsed.Attachments {
					got[att.Filename] = string(att.Content)
				}
				a.Equal(map[string]string{"invoice.pdf": string(invoice), "credit.pdf": string(credit)}, got)
			})
		}
	}
}
