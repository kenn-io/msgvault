package mboxzip

import (
	"archive/zip"
	"bytes"
	"context"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type cancelAfterRead struct {
	io.Reader

	cancel context.CancelFunc
}

type cancelDuringExtraction struct {
	context.Context

	cancel context.CancelFunc
	dir    string
}

func (c cancelDuringExtraction) Err() error {
	if files, _ := filepath.Glob(filepath.Join(c.dir, "*.tmp.*", "*.mbox")); len(files) != 0 {
		c.cancel()
	}
	return c.Context.Err()
}

func (r cancelAfterRead) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	r.cancel()
	return n, err
}

func TestCopyWithLimitStopsDuringCopy(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var out bytes.Buffer
	source := cancelAfterRead{Reader: bytes.NewReader(bytes.Repeat([]byte("x"), 64*1024)), cancel: cancel}
	_, err := CopyWithLimit(ctx, &out, source, 128*1024)
	require.ErrorIs(t, err, context.Canceled)
	require.NotEmpty(t, out.Bytes())
	require.Less(t, out.Len(), 64*1024)

	dir := t.TempDir()
	zipPath := filepath.Join(dir, "export.zip")
	f, err := os.Create(zipPath)
	require.NoError(t, err)
	z := zip.NewWriter(f)
	w, err := z.Create("mail.mbox")
	require.NoError(t, err)
	_, err = io.WriteString(w, validMbox)
	require.NoError(t, err)
	require.NoError(t, z.Close())
	require.NoError(t, f.Close())
	extractCtx, stop := context.WithCancel(t.Context())
	defer stop()
	_, err = ExtractMboxFromZip(cancelDuringExtraction{Context: extractCtx, cancel: stop, dir: dir}, zipPath, filepath.Join(dir, "cache"), nil)
	require.ErrorIs(t, err, context.Canceled)
	entries, err := filepath.Glob(filepath.Join(dir, "cache.tmp.*"))
	require.NoError(t, err)
	require.Empty(t, entries)
}

const validMbox = "From sender@example.com Mon Jan 1 12:00:00 2024\n" +
	"From: sender@example.com\n" +
	"Subject: Test\n" +
	"\n" +
	"Body.\n"

func TestResolveMboxExport_MailboxFolder(t *testing.T) {
	dir := t.TempDir()
	folder := filepath.Join(dir, "Mailbox.mbox")
	require.NoError(t, os.Mkdir(folder, 0700))

	_, err := ResolveMboxExport(folder, dir, slog.Default())
	require.ErrorContains(t, err, "is not a regular file")

	inner := filepath.Join(folder, "mbox")
	require.NoError(t, os.WriteFile(inner, []byte(validMbox), 0600))
	_, err = ResolveMboxExport(folder, dir, slog.Default())
	require.ErrorContains(t, err, "enter the path to the mbox file inside: "+inner)
	files, err := ResolveMboxExport(inner, dir, slog.Default())
	require.NoError(t, err)
	assert.Equal(t, []string{inner}, files)
}

func TestResolveMboxExport_NoExtension(t *testing.T) {
	require := require.New(t)
	dir := t.TempDir()
	p := filepath.Join(dir, "maildata")
	require.NoError(os.WriteFile(p, []byte(validMbox), 0600))

	files, err := ResolveMboxExport(t.Context(), p, dir, slog.Default())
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

	files, err := ResolveMboxExport(t.Context(), p, dir, slog.Default())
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

			files, err := ResolveMboxExport(t.Context(), p, dir, slog.Default())
			require.NoError(err)
			require.Len(files, 1)
			abs, _ := filepath.Abs(p)
			assert.Equal(t, abs, files[0])
		})
	}
}

func TestMboxMembersNameExtractedFiles(t *testing.T) {
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "export.zip")
	f, err := os.Create(zipPath)
	require.NoError(t, err)
	zw := zip.NewWriter(f)
	for _, name := range []string{"Inbox/mail.mbox", "Sent/mail.mbox"} {
		w, err := zw.Create(name)
		require.NoError(t, err)
		_, err = w.Write([]byte(validMbox))
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	require.NoError(t, f.Close())

	files, err := ResolveMboxExport(t.Context(), zipPath, filepath.Join(dir, "data"), slog.Default())
	require.NoError(t, err)
	members, err := MboxMembers(zipPath)
	require.NoError(t, err)
	var got []string
	for _, file := range files {
		got = append(got, members[filepath.Base(file)])
	}
	assert.ElementsMatch(t, []string{"Inbox/mail.mbox", "Sent/mail.mbox"}, got)
}

func TestMboxMembersRejectsRepeatedPath(t *testing.T) {
	zipPath := filepath.Join(t.TempDir(), "export.zip")
	f, err := os.Create(zipPath)
	require.NoError(t, err)
	zw := zip.NewWriter(f)
	for range 2 {
		w, err := zw.Create("Inbox/mail.mbox")
		require.NoError(t, err)
		_, err = w.Write([]byte(validMbox))
		require.NoError(t, err)
	}
	require.NoError(t, zw.Close())
	require.NoError(t, f.Close())
	_, err = MboxMembers(zipPath)
	require.ErrorContains(t, err, `more than one entry named "Inbox/mail.mbox"`)
}
