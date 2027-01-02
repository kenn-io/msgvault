package whatsapp

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/packstore"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/packcatalog"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestTextImportOmittedMedia(t *testing.T) {
	for _, tc := range []struct {
		body    string
		omitted int
	}{
		{"\u200eimage omitted", 1},
		{"<Media omitted>", 1},
		{"image omitted from the list", 0},
		{"image omitted", 0},
		{"asters \u200eimage omitted", 1},
		{"\u200eContact card omitted", 1},
		{"asters \u200eimage omitted \u200e<This message was edited>", 1},
	} {
		t.Run(tc.body, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			var summary TextSummary
			err := importTextMedia(t.Context(), nil, nil, nil, 0, tc.body, TextOptions{}, &summary)
			require.NoError(err)
			assert.Equal(tc.omitted, summary.MediaOmitted)
			assert.Zero(summary.MediaSkipped)
		})
	}
}

func packTextMedia(t *testing.T, st *store.Store, dir string) {
	t.Helper()
	require := require.New(t)
	layout, err := packstore.NewLayout(dir, packstore.LayoutOptions{Staging: packstore.StagingSameDirectory})
	require.NoError(err)
	maintainer, err := packstore.NewMaintainer(packcatalog.New(st), layout, packstore.MaintainerOptions{})
	require.NoError(err)
	stats, err := maintainer.Pack(t.Context(), packstore.PackOptions{})
	require.NoError(err)
	require.Equal(1, stats.BlobsPacked)
	require.NoError(maintainer.Close())
}

func TestTextImportReplayChecksArchivedMedia(t *testing.T) {
	for _, tc := range []struct {
		name   string
		packed bool
	}{{"loose file", false}, {"pack file", true}} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			st := testutil.NewTestStore(t)
			imp := NewImporter(st, nil)
			opts := textOptions()
			opts.AttachmentsDir, opts.MediaDir = t.TempDir(), t.TempDir()
			media := filepath.Join(opts.MediaDir, "budget.txt")
			require.NoError(os.WriteFile(media, []byte("fictional budget"), 0600))
			chat := textFile(t, "13/6/26, 10:00 - Mira: <attached: budget.txt>\n")
			replay := func(mediaDir string) [2]int {
				opts := opts
				opts.MediaDir = mediaDir
				s, err := importTextForTest(t.Context(), imp, chat, opts)
				require.NoError(err)
				return [2]int{s.MediaStored, s.MediaMissing}
			}
			require.Equal([2]int{1, 0}, replay(opts.MediaDir))
			var hash, storagePath string
			require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT content_hash,storage_path FROM attachments").Scan(&hash, &storagePath))
			loose := filepath.Join(opts.AttachmentsDir, storagePath)
			archived := loose
			if tc.packed {
				packTextMedia(t, st, opts.AttachmentsDir)
				require.NoFileExists(loose)
				entry, err := packcatalog.New(st).GetAttachmentPackEntry(t.Context(), hash)
				require.NoError(err)
				archived = filepath.Join(opts.AttachmentsDir, "packs", entry.PackID[:2], entry.PackID+packstore.PackExt)
				assert.Equal([2]int{1, 0}, replay(""), "packed media is stored")
				assert.Equal([2]int{1, 0}, replay(opts.MediaDir))
				assert.NoFileExists(loose, "packed media needs no loose copy")
			}

			require.NoError(os.Remove(archived))
			assert.Equal([2]int{0, 1}, replay(""), "no media directory")
			assert.Equal([2]int{0, 1}, replay(t.TempDir()), "file not in the media directory")
			require.NoError(os.WriteFile(media, []byte("fictional revised budget"), 0600))
			assert.Equal([2]int{0, 1}, replay(opts.MediaDir), "different bytes under the same name")
			strays, err := filepath.Glob(filepath.Join(opts.AttachmentsDir, "??", "*"))
			require.NoError(err)
			assert.Empty(strays, "different bytes are not archived")

			require.NoError(os.WriteFile(media, []byte("fictional budget"), 0600))
			assert.Equal([2]int{1, 0}, replay(opts.MediaDir))
			assert.Equal([2]int{1, 0}, replay(""), "restored media is stored")
			blobs, err := attachmentstore.New(packcatalog.New(st), opts.AttachmentsDir)
			require.NoError(err)
			t.Cleanup(func() { assert.NoError(blobs.Close()) })
			content, _, err := blobs.ReadBounded(hash, 100)
			require.NoError(err)
			assert.Equal("fictional budget", string(content))
			assert.Equal(1, textCount(t, st, "attachments"))
		})
	}
}
