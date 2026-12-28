package synctechsms

import (
	"context"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestDriveImportSkipsUnstableAndAlreadyImportedFiles(t *testing.T) {
	now := time.Date(2026, 5, 22, 4, 30, 0, 0, time.UTC)
	files := []DriveFile{
		{ID: "new", Name: "new.xml", Size: 100, Checksum: "newsum", ModifiedTime: now.Add(-2 * time.Minute)},
		{ID: "old", Name: "old.xml", Size: 100, Checksum: "oldsum", ModifiedTime: now.Add(-30 * time.Minute)},
	}
	got := SelectStableDriveFiles(files, now, 10*time.Minute, map[string]string{"old": "oldsum"})
	assert.Empty(t, got, "stable selection should be empty when only old is already imported")
	got = SelectStableDriveFiles(files, now, 10*time.Minute, map[string]string{})
	require.Len(t, got, 1, "stable selection should pick only old")
	assert.Equal(t, "old", got[0].ID)
}

type fakeDrive struct {
	files     []DriveFile
	contents  map[string]string
	downloads []string
}

func (f *fakeDrive) add(id, content string) {
	f.files = append(f.files, DriveFile{ID: id, Name: id, Checksum: id, ModifiedTime: time.Now().Add(-time.Hour)})
	f.contents[id] = content
}

func (f *fakeDrive) ListBackupFiles(context.Context, string) ([]DriveFile, error) {
	return f.files, nil
}

func (f *fakeDrive) DownloadToFile(_ context.Context, id, path string) error {
	f.downloads = append(f.downloads, id)
	if f.contents[id] == "" {
		return errors.New("synthetic download failure")
	}
	return os.WriteFile(path, []byte(f.contents[id]), 0o600)
}

func TestDriveImportContinuesPastBadFiles(t *testing.T) {
	st := storetest.New(t).Store
	src, err := st.GetOrCreateSource(SourceType, "+15550000001")
	require.NoError(t, err)
	client := &fakeDrive{contents: map[string]string{}}
	client.add("undownloadable.xml", "")
	client.add("garbage.zip", "not a ZIP file")
	client.add("no-root.xml", "<?xml version='1.0'?><sms")
	client.add("truncated.xml", `<smses><sms address="+15551234567" date="1717214400000" type="1" body="saved" /><sms addr`)
	client.add("good.xml", `<smses><sms address="+15551234567" date="1717214500000" type="1" body="newer" /></smses>`)
	imp := NewImporter(st, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true})

	summary, err := imp.ImportDriveFolder(t.Context(), client, src.ID, "folder", "1m", t.TempDir())
	for _, name := range []string{"undownloadable.xml", "garbage.zip", "no-root.xml", "truncated.xml"} {
		require.ErrorContains(t, err, name)
	}
	assert.NotContains(t, err.Error(), "good.xml")
	assert.Equal(t, 1, summary.FilesImported)
	assertMessageCount(t, st, 2)
	run, err := st.GetLatestSync(src.ID)
	require.NoError(t, err)
	assert.Equal(t, store.SyncStatusFailed, run.Status, "the owner must see that files are missing")

	client.downloads = nil
	_, err = imp.ImportDriveFolder(t.Context(), client, src.ID, "folder", "1m", t.TempDir())
	require.Error(t, err)
	assert.Equal(t, []string{"undownloadable.xml", "garbage.zip", "no-root.xml", "truncated.xml"}, client.downloads)
	assertMessageCount(t, st, 2)
}

func TestDriveImportStopsWhenTheArchiveFails(t *testing.T) {
	st := storetest.New(t).Store
	src, err := st.GetOrCreateSource(SourceType, "+15550000001")
	require.NoError(t, err)
	client := &fakeDrive{contents: map[string]string{}}
	for _, id := range []string{"first.xml", "second.xml"} {
		client.add(id, `<smses><mms date="1" msg_box="1" m_id="`+id+`"><parts><part ct="image/png" data="YQ==" /></parts></mms></smses>`)
	}
	// Without a folder for attachments no file can be saved.
	imp := NewImporter(st, ImportOptions{OwnerPhone: "+15550000001", IncludeMMS: true, IncludeAttachments: true})
	_, err = imp.ImportDriveFolder(t.Context(), client, src.ID, "folder", "1m", t.TempDir())
	require.ErrorContains(t, err, "attachments directory is required")
	assert.Equal(t, []string{"first.xml"}, client.downloads)
}
