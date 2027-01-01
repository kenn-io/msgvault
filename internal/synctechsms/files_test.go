package synctechsms

import (
	"archive/zip"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestDiscoverBackupFilesFromDirectory(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "sms-2024.xml"), `<smses count="0"></smses>`)
	writeFile(t, filepath.Join(dir, "sms-2015.xml"), `<allsms count="0"></allsms>`)
	writeFile(t, filepath.Join(dir, "calls-2024.xml"), `<calls count="0"></calls>`)
	writeFile(t, filepath.Join(dir, "notes.txt"), `ignore`)

	files, err := DiscoverBackupFiles(dir)
	require.NoError(err, "DiscoverBackupFiles")
	require.Len(files, 3, "files: %#v", files)
	assert.Equal(KindCalls, files[0].Kind, "files sorted/classified incorrectly: %#v", files)
	assert.Equal(KindMessages, files[1].Kind, "files sorted/classified incorrectly: %#v", files)
	assert.Equal(KindMessages, files[2].Kind, "files sorted/classified incorrectly: %#v", files)
}

func TestDiscoverBackupFilesFromZip(t *testing.T) {
	zipPath := filepath.Join(t.TempDir(), "backup.zip")
	createZip(t, zipPath, map[string]string{
		"SMS.xml":      `<smses count="0"></smses>`,
		"SMS-2015.xml": `<allsms count="0"></allsms>`,
		"Calls.xml":    `<calls count="0"></calls>`,
	})
	files, err := DiscoverBackupFiles(zipPath)
	require.NoError(t, err, "DiscoverBackupFiles")
	require.Len(t, files, 3)
	assert.Equal(t, KindCalls, files[0].Kind)
	assert.Equal(t, KindMessages, files[1].Kind)
	assert.Equal(t, "SMS-2015.xml", files[1].Name)
	assert.Equal(t, KindMessages, files[2].Kind)
	assert.NotNil(t, files[0].Opener, "zip file opener is nil")
}

func TestImportReportsDamagedFileAfterOthers(t *testing.T) {
	files := map[string]string{
		"a-damaged.xml": `<?xml version="1.0"?><sms`,
		"b-good.xml":    `<smses><sms address="+15551234567" date="1717214400000" type="1" body="saved" /></smses>`,
		"c-other.xml":   `<feed></feed>`,
	}
	folder := t.TempDir()
	for name, body := range files {
		writeFile(t, filepath.Join(folder, name), body)
	}
	zipPath := filepath.Join(t.TempDir(), "backup.zip")
	createZip(t, zipPath, files)
	for name, path := range map[string]string{"folder": folder, "zip": zipPath} {
		t.Run(name, func(t *testing.T) {
			st := storetest.New(t).Store
			summary, err := NewImporter(st, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true}).ImportPath(t.Context(), path)
			require.ErrorContains(t, err, "a-damaged.xml")
			assert.NotContains(t, err.Error(), "c-other.xml", "XML of another kind is not a damaged backup")
			assert.Equal(t, 1, summary.FilesImported)
			assertMessageCount(t, st, 1)
		})
	}
}

func TestDiscoverRejectsEncryptedZip(t *testing.T) {
	require := require.New(t)
	zipPath := filepath.Join(t.TempDir(), "encrypted.zip")
	f, err := os.Create(zipPath)
	require.NoError(err, "create zip")
	zw := zip.NewWriter(f)
	w, err := zw.CreateHeader(&zip.FileHeader{Name: "sms.xml", Method: zip.Store, Flags: 0x1})
	require.NoError(err, "create encrypted zip entry")
	_, err = w.Write([]byte(`<smses count="0"></smses>`))
	require.NoError(err, "write encrypted zip entry")
	require.NoError(zw.Close(), "close zip")
	require.NoError(f.Close(), "close file")

	_, err = DiscoverBackupFiles(zipPath)
	require.ErrorIs(err, ErrEncryptedBackup)
}

func writeFile(t *testing.T, path, body string) {
	t.Helper()
	require.NoError(t, os.WriteFile(path, []byte(body), 0o600), "write %s", path)
}

func createZip(t *testing.T, path string, entries map[string]string) {
	t.Helper()
	f, err := os.Create(path)
	require.NoError(t, err, "create zip")
	defer func() { _ = f.Close() }()
	zw := zip.NewWriter(f)
	for name, body := range entries {
		w, err := zw.Create(name)
		require.NoError(t, err, "create zip entry")
		_, err = w.Write([]byte(body))
		require.NoError(t, err, "write zip entry")
	}
	require.NoError(t, zw.Close(), "close zip")
}
