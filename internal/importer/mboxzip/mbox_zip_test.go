package mboxzip

import (
	"archive/zip"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const validMbox = "From sender@example.com Mon Jan 1 12:00:00 2024\n" +
	"From: sender@example.com\n" +
	"Subject: Test\n" +
	"\n" +
	"Body.\n"

func TestResolveMboxExport_NoExtension(t *testing.T) {
	require := require.New(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "maildata")
	require.NoError(os.WriteFile(p, []byte(validMbox), 0600))

	files, err := ResolveMboxExport(p, dir, slog.Default())
	require.NoError(err)
	require.Len(files, 1)
	abs, _ := filepath.Abs(p)
	assert.Equal(t, abs, files[0])
}

func TestResolveMboxExport_NonStandardExtension(t *testing.T) {
	require := require.New(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "archive.mail")
	require.NoError(os.WriteFile(p, []byte(validMbox), 0600))

	files, err := ResolveMboxExport(p, dir, slog.Default())
	require.NoError(err)
	require.Len(files, 1)
	abs, _ := filepath.Abs(p)
	assert.Equal(t, abs, files[0])
}

func TestResolveMboxExport_StandardExtensionsStillWork(t *testing.T) {
	for _, ext := range []string{".mbox", ".mbx"} {
		t.Run(ext, func(t *testing.T) {
			require := require.New(t)
			dir := t.TempDir()
			p := filepath.Join(dir, "archive"+ext)
			require.NoError(os.WriteFile(p, []byte(validMbox), 0600))

			files, err := ResolveMboxExport(p, dir, slog.Default())
			require.NoError(err)
			require.Len(files, 1)
			abs, _ := filepath.Abs(p)
			assert.Equal(t, abs, files[0])
		})
	}
}

func TestExtractLongMemberNames(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "mail.zip")
	f, err := os.Create(zipPath)
	require.NoError(t, err)
	zw := zip.NewWriter(f)
	name := strings.Repeat("é", 122) + ".mbox"
	for range 2 {
		w, err := zw.Create(name)
		require.NoError(t, err)
		_, err = w.Write([]byte(validMbox))
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	require.NoError(t, f.Close())
	files, err := ResolveMboxExport(zipPath, dir, nil)
	require.NoError(t, err)
	require.Len(t, files, 2)
	for _, file := range files {
		assert.LessOrEqual(t, len(filepath.Base(file)), 255)
		assert.True(t, utf8.ValidString(filepath.Base(file)))
		assert.Equal(t, ".mbox", filepath.Ext(file))
	}
	assert.NotEqual(t, files[0], files[1])
	cached, err := ResolveMboxExport(zipPath, dir, nil)
	require.NoError(t, err)
	assert.Equal(t, files, cached)
}
