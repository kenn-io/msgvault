package export

import (
	"archive/zip"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"golang.org/x/text/cases"
)

type closeErrorReader struct {
	io.Reader

	err error
}

func (r *closeErrorReader) Close() error { return r.err }

// createAttachmentFile creates a file in the content-addressed storage layout
// (root/<hash[:2]>/<hash>) and returns the SHA-256 hex hash of the content.
func createAttachmentFile(t *testing.T, root string, content []byte) string {
	t.Helper()
	hash := fmt.Sprintf("%x", sha256.Sum256(content))
	dir := filepath.Join(root, hash[:2])
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, hash), content, 0o644))
	return hash
}

func TestFormatExportResult_WriteErrorWithCount(t *testing.T) {
	assert := assert.New(t)
	// Test that WriteError flag causes failure message even when Count > 0
	stats := ExportStats{
		Count:      5,
		Size:       1024,
		WriteError: true,
		Errors:     []string{"zip finalization error: disk full"},
		ZipPath:    "", // Empty because zip was removed
	}

	result := FormatExportResult(stats)

	// Should report failure, not success
	assert.Contains(result, "Export failed due to write errors", "expected failure message")
	assert.Contains(result, "Zip file removed", "expected 'Zip file removed'")
	assert.NotContains(result, "Exported 5 attachment",
		"should not report success count when WriteError is true")
	assert.NotContains(result, "Saved to:",
		"should not show 'Saved to:' when WriteError is true")
}

func TestPathTraversalInContentHash(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	// This test verifies that malicious content hashes with path traversal
	// sequences are rejected and cannot be used to read arbitrary files.

	// Create a "secret" file outside the attachments directory
	secretDir := t.TempDir()
	secretFile := filepath.Join(secretDir, "secret.txt")
	secretContent := []byte("TOP SECRET DATA")
	require.NoError(os.WriteFile(secretFile, secretContent, 0o644))

	// Create attachments directory (subdirectory to enable traversal)
	attachDir := filepath.Join(t.TempDir(), "attachments")
	require.NoError(os.MkdirAll(attachDir, 0o755))

	// Craft a malicious content hash that would traverse to the secret file
	// The path construction is: root/<hash[:2]>/<hash>
	// We need to escape from root/../ to reach secretDir
	// Since hash[:2] is used as subdir, we use ".." as the prefix
	maliciousHash := "../" + secretFile

	zipPath := filepath.Join(t.TempDir(), "test.zip")
	inputs := []query.AttachmentInfo{
		{Filename: "stolen.txt", ContentHash: maliciousHash},
	}

	stats := Attachments(zipPath, attachDir, inputs)

	// The export should fail - path traversal should be detected and rejected
	assert.Zero(stats.Count, "path traversal attack succeeded: exported %d files", stats.Count)

	// Should report an error about the invalid content hash
	found := false
	for _, errMsg := range stats.Errors {
		if strings.Contains(errMsg, "invalid content hash") {
			found = true
			break
		}
	}
	assert.True(found, "expected 'invalid content hash' error, got errors: %v", stats.Errors)
}

func TestAttachmentsWithOpenerNeverReplacesAnExistingZip(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	const hash = "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"
	dir := t.TempDir()
	zipPath := filepath.Join(dir, "export.zip")
	require.NoError(os.WriteFile(zipPath, []byte("someone else's file"), 0o600))
	open := func(string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("data")), nil
	}

	stats := AttachmentsWithOpener(zipPath, []query.AttachmentInfo{
		{Filename: "a.pdf", ContentHash: hash},
	}, open)

	assert.Equal(1, stats.Count)
	assert.Equal(filepath.Join(dir, "export_1.zip"), stats.ZipPath)
	kept, err := os.ReadFile(zipPath)
	require.NoError(err)
	assert.Equal("someone else's file", string(kept))
}

func TestAttachmentsRejectsShortRead(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	dir := t.TempDir()
	full := createAttachmentFile(t, dir, []byte("complete"))
	short := createAttachmentFile(t, dir, []byte("partial data"))
	path, err := StoragePath(dir, short)
	require.NoError(err)
	require.NoError(os.Truncate(path, 4))

	// Keep a good entry first so that zero successful entries cannot
	// account for the incomplete ZIP being removed.
	zipPath := filepath.Join(t.TempDir(), "export.zip")
	require.NoError(os.WriteFile(zipPath, []byte("existing"), 0o600))
	stats := Attachments(zipPath, dir, []query.AttachmentInfo{
		{Filename: "complete.txt", ContentHash: full, Size: 8},
		{Filename: "truncated.txt", ContentHash: short, Size: 12},
	})

	assert.True(stats.WriteError)
	assert.Empty(stats.ZipPath)
	assert.Equal(1, stats.Count)
	assert.Equal(int64(8), stats.Size)
	assert.Equal([]string{"truncated.txt: zip write error: expected 12 bytes, read 4"}, stats.Errors)
	assert.NoFileExists(filepath.Join(filepath.Dir(zipPath), "export_1.zip"))
	kept, err := os.ReadFile(zipPath)
	require.NoError(err)
	assert.Equal("existing", string(kept))
}

func TestAttachmentsStopsOpeningAfterShortRead(t *testing.T) {
	first := strings.Repeat("a", 64)
	second := strings.Repeat("b", 64)
	secondCalls := 0
	stats := AttachmentsWithOpener(filepath.Join(t.TempDir(), "export.zip"), []query.AttachmentInfo{
		{Filename: "short.txt", ContentHash: first, Size: 10},
		{Filename: "later.txt", ContentHash: second, Size: 5},
	}, func(hash string) (io.ReadCloser, error) {
		if hash == second {
			secondCalls++
		}
		return io.NopCloser(strings.NewReader("short")), nil
	})
	assert.True(t, stats.WriteError)
	assert.Zero(t, secondCalls)
}

func TestAttachmentsReportsZipRemovalFailure(t *testing.T) {
	dir := t.TempDir()
	probe := filepath.Join(dir, "probe")
	require.NoError(t, os.WriteFile(probe, nil, 0o600))
	t.Cleanup(func() { _ = os.Chmod(dir, 0o700) })
	require.NoError(t, os.Chmod(dir, 0o500))
	if err := os.Remove(probe); err == nil {
		t.Skip("directory permissions do not prevent removal")
	}
	require.NoError(t, os.Chmod(dir, 0o700))
	const hash = "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"
	path := filepath.Join(dir, "export.zip")
	stats := AttachmentsWithOpener(path, []query.AttachmentInfo{{Filename: "short.txt", ContentHash: hash, Size: 10}}, func(string) (io.ReadCloser, error) {
		require.NoError(t, os.Chmod(dir, 0o500))
		return io.NopCloser(strings.NewReader("short")), nil
	})
	assert.True(t, stats.WriteError)
	assert.True(t, stats.RemoveError)
	assert.Empty(t, stats.ZipPath)
	assert.Contains(t, strings.Join(stats.Errors, "\n"), "remove incomplete zip")
	assert.NotContains(t, FormatExportResult(stats), "Zip file removed.")
	assert.FileExists(t, path)
}

func TestAttachmentsToDirRejectsShortRead(t *testing.T) {
	const hash = "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2"
	dir := t.TempDir()
	result := AttachmentsToDirWithOpener(dir, []query.AttachmentInfo{
		{Filename: "short.txt", ContentHash: hash, Size: 10},
		{Filename: "good.txt", ContentHash: hash, Size: 5},
		{Filename: "unknown.txt", ContentHash: hash},
	}, func(string) (io.ReadCloser, error) {
		return io.NopCloser(strings.NewReader("short")), nil
	})
	require.Equal(t, []string{"short.txt: expected 10 bytes, read 5"}, result.Errors)
	assert.NoFileExists(t, filepath.Join(dir, "short.txt"))
	require.Len(t, result.Files, 2)
	assert.Equal(t, filepath.Join(dir, "good.txt"), result.Files[0].Path)
	assert.Equal(t, filepath.Join(dir, "unknown.txt"), result.Files[1].Path)
	assert.FileExists(t, result.Files[0].Path)
	assert.FileExists(t, result.Files[1].Path)
}

func TestContentHashValidation(t *testing.T) {
	tests := []struct {
		name    string
		hash    string
		wantErr bool
	}{
		{"valid sha256 lowercase", "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2", false},
		{"valid sha256 uppercase", "A1B2C3D4E5F6A1B2C3D4E5F6A1B2C3D4E5F6A1B2C3D4E5F6A1B2C3D4E5F6A1B2", false},
		{"valid sha256 mixed case", "A1b2C3d4E5f6A1b2C3d4E5f6A1b2C3d4E5f6A1b2C3d4E5f6A1b2C3d4E5f6A1b2", false},
		{"path traversal ../", "../../../etc/passwd", true},
		{"path traversal ..\\", "..\\..\\windows\\system32", true},
		{"contains slash", "abc/def", true},
		{"contains backslash", "abc\\def", true},
		{"too short", "abc123", true},
		{"too long", "a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2extra", true},
		{"non-hex characters", "g1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2", true},
		{"empty string", "", true},
		{"null bytes", "a1b2c3d4\x00e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2c3d4e5f6a1b2", true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			err := ValidateContentHash(tt.hash)
			if tt.wantErr {
				assert.Error(t, err, "ValidateContentHash(%q)", tt.hash)
			} else {
				assert.NoError(t, err, "ValidateContentHash(%q)", tt.hash)
			}
		})
	}
}

func TestAttachmentsToDir(t *testing.T) {
	tests := []struct {
		name       string
		setup      func(t *testing.T, attachDir string) []query.AttachmentInfo
		wantFiles  int
		wantErrors int
		wantSkips  int
		wantNames  []string // basenames of expected output files
	}{
		{
			name: "single file exported",
			setup: func(t *testing.T, attachDir string) []query.AttachmentInfo {
				t.Helper()
				hash := createAttachmentFile(t, attachDir, []byte("hello world"))
				return []query.AttachmentInfo{{Filename: "greeting.txt", ContentHash: hash}}
			},
			wantFiles: 1,
			wantNames: []string{"greeting.txt"},
		},
		{
			name: "multiple files exported",
			setup: func(t *testing.T, attachDir string) []query.AttachmentInfo {
				t.Helper()
				h1 := createAttachmentFile(t, attachDir, []byte("file one"))
				h2 := createAttachmentFile(t, attachDir, []byte("file two"))
				return []query.AttachmentInfo{
					{Filename: "one.txt", ContentHash: h1},
					{Filename: "two.txt", ContentHash: h2},
				}
			},
			wantFiles: 2,
			wantNames: []string{"one.txt", "two.txt"},
		},
		{
			name: "invalid hash is skipped",
			setup: func(_ *testing.T, _ string) []query.AttachmentInfo {
				return []query.AttachmentInfo{{Filename: "bad.txt", ContentHash: "short"}}
			},
			wantErrors: 1,
			wantSkips:  1,
		},
		{
			name: "url backed attachment is reported as link",
			setup: func(_ *testing.T, _ string) []query.AttachmentInfo {
				return []query.AttachmentInfo{{Filename: "deck.pptx", URL: "https://sp/deck.pptx"}}
			},
			wantErrors: 1,
			wantSkips:  1,
		},
		{
			name: "missing content file is reported",
			setup: func(_ *testing.T, _ string) []query.AttachmentInfo {
				return []query.AttachmentInfo{{
					Filename:    "gone.txt",
					ContentHash: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa",
				}}
			},
			wantErrors: 1,
		},
		{
			name: "mix of valid and invalid",
			setup: func(t *testing.T, attachDir string) []query.AttachmentInfo {
				t.Helper()
				hash := createAttachmentFile(t, attachDir, []byte("good"))
				return []query.AttachmentInfo{
					{Filename: "bad.txt", ContentHash: ""},
					{Filename: "good.txt", ContentHash: hash},
				}
			},
			wantFiles:  1,
			wantErrors: 1,
			wantSkips:  1,
			wantNames:  []string{"good.txt"},
		},
		{
			name: "duplicate filenames get deduped within batch",
			setup: func(t *testing.T, attachDir string) []query.AttachmentInfo {
				t.Helper()
				h1 := createAttachmentFile(t, attachDir, []byte("content A"))
				h2 := createAttachmentFile(t, attachDir, []byte("content B"))
				return []query.AttachmentInfo{
					{Filename: "same.txt", ContentHash: h1},
					{Filename: "same.txt", ContentHash: h2},
				}
			},
			wantFiles: 2,
			wantNames: []string{"same.txt", "same_2.txt"},
		},
		{
			name: "empty filename falls back to content hash",
			setup: func(t *testing.T, attachDir string) []query.AttachmentInfo {
				t.Helper()
				hash := createAttachmentFile(t, attachDir, []byte("no name"))
				return []query.AttachmentInfo{{Filename: "", ContentHash: hash}}
			},
			wantFiles: 1,
		},
		{
			name: "nil attachments",
			setup: func(_ *testing.T, _ string) []query.AttachmentInfo {
				return nil
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			attachDir := t.TempDir()
			outputDir := t.TempDir()

			inputs := tt.setup(t, attachDir)
			result := AttachmentsToDir(outputDir, attachDir, inputs)

			require.Len(result.Files, tt.wantFiles, "files; errors: %v", result.Errors)
			require.Len(result.Errors, tt.wantErrors, "errors: %v", result.Errors)
			assert.Equal(tt.wantSkips, result.Skipped, "skipped")

			// Verify expected filenames
			for i, wantName := range tt.wantNames {
				if i >= len(result.Files) {
					break
				}
				gotName := filepath.Base(result.Files[i].Path)
				assert.Equal(wantName, gotName, "file[%d] name", i)
			}

			// Verify all exported files exist on disk and have correct content size
			for _, f := range result.Files {
				info, err := os.Stat(f.Path)
				require.NoError(err, "exported file %s does not exist", f.Path)
				assert.Equal(f.Size, info.Size(), "file %s size", f.Path)
			}
		})
	}
}

func TestAttachmentsToDirWithOpener(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	content := []byte("opener-served content")
	sum := sha256.Sum256(content)
	hash := hex.EncodeToString(sum[:])

	outDir := t.TempDir()
	atts := []query.AttachmentInfo{{Filename: "doc.txt", ContentHash: hash}}
	res := AttachmentsToDirWithOpener(outDir, atts, func(contentHash string) (io.ReadCloser, error) {
		require.Equal(hash, contentHash)
		return io.NopCloser(bytes.NewReader(content)), nil
	})

	require.Empty(res.Errors)
	require.Len(res.Files, 1)
	got, err := os.ReadFile(res.Files[0].Path)
	require.NoError(err)
	assert.Equal(content, got)
}

func TestAttachmentsToDirWithOpenerKeepsDotNamesInsideOutputDir(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	content := []byte("untrusted content")
	hash := fmt.Sprintf("%x", sha256.Sum256(content))
	root := t.TempDir()

	for _, filename := range []string{".", ".."} {
		t.Run(filename, func(t *testing.T) {
			outDir := filepath.Join(root, strings.ReplaceAll(filename, ".", "dot"))
			require.NoError(os.Mkdir(outDir, 0o700))
			result := AttachmentsToDirWithOpener(outDir,
				[]query.AttachmentInfo{{Filename: filename, ContentHash: hash}},
				func(string) (io.ReadCloser, error) {
					return io.NopCloser(bytes.NewReader(content)), nil
				})

			require.Empty(result.Errors)
			require.Len(result.Files, 1)
			assert.Equal(filepath.Join(outDir, hash), result.Files[0].Path)
			assert.FileExists(result.Files[0].Path)
		})
	}
}

func TestAttachmentsToDirWithOpenerRejectsCloseVerificationError(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	content := []byte("streamed content with terminal verification")
	hash := fmt.Sprintf("%x", sha256.Sum256(content))
	verificationErr := errors.New("terminal verification failed")
	outDir := t.TempDir()

	result := AttachmentsToDirWithOpener(outDir,
		[]query.AttachmentInfo{{Filename: "doc.txt", ContentHash: hash}},
		func(string) (io.ReadCloser, error) {
			return &closeErrorReader{Reader: bytes.NewReader(content), err: verificationErr}, nil
		})

	require.Empty(result.Files)
	require.Len(result.Errors, 1)
	assert.Contains(result.Errors[0], verificationErr.Error())
	entries, err := os.ReadDir(outDir)
	require.NoError(err)
	assert.Empty(entries, "a stream that fails terminal verification must not leave exported content")
}

func TestAttachmentFilename(t *testing.T) {
	a := strings.Repeat("a", 300)
	tests := []struct {
		name, input, want string
	}{
		{"short", "file:name.pdf", "file_name.pdf"},
		{"directory", "dir/report.pdf", "report.pdf"},
		{"at the limit", a[:236] + ".pdf", a[:236] + ".pdf"},
		{"over the limit", a[:237] + ".pdf", a[:236] + ".pdf"},
		{"no extension", a, a[:240]},
		{"multi-byte", strings.Repeat("報", 100) + ".pdf", strings.Repeat("報", 78) + ".pdf"},
		{"dot inside the text", "v1." + a, "v1." + a[:237]},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, AttachmentFilename(tt.input, "hash"))
		})
	}
}

func TestAttachmentsToDirShortensLongNames(t *testing.T) {
	root, out := t.TempDir(), t.TempDir()
	first := createAttachmentFile(t, root, []byte("first"))
	second := createAttachmentFile(t, root, []byte("second"))
	long := strings.Repeat("報告", 150)

	for range 2 {
		result := AttachmentsToDir(out, root, []query.AttachmentInfo{
			{Filename: long + " 1.pdf", ContentHash: first},
			{Filename: long + " 2.pdf", ContentHash: second},
		})
		require.Empty(t, result.Errors)
		require.Len(t, result.Files, 2)
		for i, want := range []string{"first", "second"} {
			path := result.Files[i].Path
			assert.Equal(t, ".pdf", filepath.Ext(path))
			assert.Contains(t, filepath.Base(path), "報告報告")
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, want, string(got))
		}
	}
}

func TestAttachmentsToDir_FilePermissions(t *testing.T) {
	attachDir := t.TempDir()
	outputDir := t.TempDir()

	hash := createAttachmentFile(t, attachDir, []byte("secret content"))
	inputs := []query.AttachmentInfo{{Filename: "doc.pdf", ContentHash: hash}}

	result := AttachmentsToDir(outputDir, attachDir, inputs)
	require.Len(t, result.Files, 1, "expected 1 file")

	// Windows does not support Unix permissions.
	if runtime.GOOS != "windows" {
		info, err := os.Stat(result.Files[0].Path)
		require.NoError(t, err)
		assert.Equal(t, os.FileMode(0600), info.Mode().Perm(), "file permissions")
	}
}

func TestAttachmentsToDir_DiskConflict(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	// Pre-existing file on disk should trigger _1 suffix
	attachDir := t.TempDir()
	outputDir := t.TempDir()

	// Create a pre-existing file
	require.NoError(os.WriteFile(filepath.Join(outputDir, "report.pdf"), []byte("old"), 0644))

	hash := createAttachmentFile(t, attachDir, []byte("new content"))
	inputs := []query.AttachmentInfo{{Filename: "report.pdf", ContentHash: hash}}

	result := AttachmentsToDir(outputDir, attachDir, inputs)
	require.Len(result.Files, 1, "expected 1 file; errors: %v", result.Errors)

	gotName := filepath.Base(result.Files[0].Path)
	assert.Equal("report_1.pdf", gotName)

	// Verify original file is untouched
	orig, _ := os.ReadFile(filepath.Join(outputDir, "report.pdf"))
	assert.Equal("old", string(orig), "original file was overwritten")
}

func TestCreateExclusiveFile(t *testing.T) {
	dir := t.TempDir()

	t.Run("new file", func(t *testing.T) {
		p := filepath.Join(dir, "new.txt")
		f, path, err := CreateExclusiveFile(p, 0600)
		require.NoError(t, err)
		_ = f.Close()
		assert.Equal(t, p, path, "path")
		// Windows does not support Unix permissions.
		if runtime.GOOS != "windows" {
			info, _ := os.Stat(path)
			assert.Equal(t, os.FileMode(0600), info.Mode().Perm(), "permissions")
		}
	})

	t.Run("conflict appends suffix", func(t *testing.T) {
		p := filepath.Join(dir, "existing.txt")
		require.NoError(t, os.WriteFile(p, []byte("x"), 0644))

		f, path, err := CreateExclusiveFile(p, 0600)
		require.NoError(t, err)
		_ = f.Close()
		assert.Equal(t, "existing_1.txt", filepath.Base(path), "path")
	})

	t.Run("multiple conflicts", func(t *testing.T) {
		require := require.New(t)
		p := filepath.Join(dir, "multi.txt")
		require.NoError(os.WriteFile(p, []byte("x"), 0644))
		require.NoError(os.WriteFile(filepath.Join(dir, "multi_1.txt"), []byte("x"), 0644))

		f, path, err := CreateExclusiveFile(p, 0600)
		require.NoError(err)
		_ = f.Close()
		assert.Equal(t, "multi_2.txt", filepath.Base(path), "path")
	})

	t.Run("no extension", func(t *testing.T) {
		p := filepath.Join(dir, "noext")
		require.NoError(t, os.WriteFile(p, []byte("x"), 0644))

		f, path, err := CreateExclusiveFile(p, 0644)
		require.NoError(t, err)
		_ = f.Close()
		assert.Equal(t, "noext_1", filepath.Base(path), "path")
	})
}

func TestAttachments(t *testing.T) {
	tests := []struct {
		name           string
		setup          func(t *testing.T, attachDir string) []query.AttachmentInfo
		wantCount      int
		wantSkips      int
		wantSubstrings []string
		wantFiles      []string // files expected in the zip
	}{
		{
			name: "valid file is exported",
			setup: func(t *testing.T, attachDir string) []query.AttachmentInfo {
				t.Helper()
				hash := createAttachmentFile(t, attachDir, []byte("hello world"))
				return []query.AttachmentInfo{{Filename: "greeting.txt", ContentHash: hash}}
			},
			wantCount:      1,
			wantSubstrings: []string{"Exported 1 attachment(s)"},
			wantFiles:      []string{"greeting.txt"},
		},
		{
			name: "multiple valid files exported",
			setup: func(t *testing.T, attachDir string) []query.AttachmentInfo {
				t.Helper()
				h1 := createAttachmentFile(t, attachDir, []byte("file one"))
				h2 := createAttachmentFile(t, attachDir, []byte("file two"))
				return []query.AttachmentInfo{
					{Filename: "one.txt", ContentHash: h1},
					{Filename: "two.txt", ContentHash: h2},
				}
			},
			wantCount:      2,
			wantSubstrings: []string{"Exported 2 attachment(s)"},
			wantFiles:      []string{"one.txt", "two.txt"},
		},
		{
			name: "empty content hash is skipped",
			setup: func(_ *testing.T, _ string) []query.AttachmentInfo {
				return []query.AttachmentInfo{{Filename: "file.txt", ContentHash: ""}}
			},
			wantSkips:      1,
			wantSubstrings: []string{"file.txt: invalid content hash"},
		},
		{
			name: "url backed attachment reports link",
			setup: func(_ *testing.T, _ string) []query.AttachmentInfo {
				return []query.AttachmentInfo{{Filename: "deck.pptx", URL: "https://sp/deck.pptx"}}
			},
			wantSkips:      1,
			wantSubstrings: []string{"deck.pptx: URL-backed attachment is available at https://sp/deck.pptx"},
		},
		{
			name: "single-char content hash is skipped",
			setup: func(_ *testing.T, _ string) []query.AttachmentInfo {
				return []query.AttachmentInfo{{Filename: "file2.txt", ContentHash: "a"}}
			},
			wantSkips:      1,
			wantSubstrings: []string{"file2.txt: invalid content hash"},
		},
		{
			name: "mixed short hashes all reported",
			setup: func(_ *testing.T, _ string) []query.AttachmentInfo {
				return []query.AttachmentInfo{
					{Filename: "file.txt", ContentHash: ""},
					{Filename: "file2.txt", ContentHash: "a"},
				}
			},
			wantSkips: 2,
			wantSubstrings: []string{
				"No attachments exported",
				"file.txt: invalid content hash",
				"file2.txt: invalid content hash",
			},
		},
		{
			name: "nil inputs produces no panic",
			setup: func(_ *testing.T, _ string) []query.AttachmentInfo {
				return nil
			},
			wantSubstrings: []string{"No attachments exported"},
		},
		{
			name: "mix of valid and invalid attachments",
			setup: func(t *testing.T, attachDir string) []query.AttachmentInfo {
				t.Helper()
				hash := createAttachmentFile(t, attachDir, []byte("good content"))
				return []query.AttachmentInfo{
					{Filename: "bad.txt", ContentHash: ""},
					{Filename: "good.txt", ContentHash: hash},
				}
			},
			wantCount:      1,
			wantSkips:      1,
			wantSubstrings: []string{"Exported 1 attachment(s)", "bad.txt: invalid content hash"},
			wantFiles:      []string{"good.txt"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			attachDir := t.TempDir()
			zipPath := filepath.Join(t.TempDir(), "test.zip")

			inputs := tt.setup(t, attachDir)
			stats := Attachments(zipPath, attachDir, inputs)

			require.Equal(tt.wantCount, stats.Count, "Attachments() count")
			assert.Equal(tt.wantSkips, stats.Skipped, "Attachments() skipped")

			formatted := FormatExportResult(stats)
			for _, sub := range tt.wantSubstrings {
				assert.Contains(formatted, sub)
			}

			// Verify exported files exist in the zip
			if len(tt.wantFiles) > 0 {
				zr, err := zip.OpenReader(zipPath)
				require.NoError(err, "failed to open zip")
				defer func() { _ = zr.Close() }()

				zipEntries := make(map[string]bool)
				for _, f := range zr.File {
					zipEntries[f.Name] = true
				}
				for _, want := range tt.wantFiles {
					assert.True(zipEntries[want],
						"expected file %q in zip, got entries: %v", want, zipEntries)
				}
			}
		})
	}
}

func TestAttachmentsReservesGeneratedZipNames(t *testing.T) {
	contents := [][]byte{
		[]byte("revision 0\n"),
		[]byte("revision 1\n"),
		[]byte("revision 2\n"),
	}
	tests := []struct {
		name      string
		filenames []string
		wantNames []string
	}{
		{
			name:      "generated name precedes original",
			filenames: []string{"draft.txt", "draft.txt", "draft_2.txt"},
			wantNames: []string{"draft.txt", "draft_2.txt", "draft_2_2.txt"},
		},
		{
			name:      "original name precedes generated name",
			filenames: []string{"draft.txt", "draft_2.txt", "draft.txt"},
			wantNames: []string{"draft.txt", "draft_2.txt", "draft_3.txt"},
		},
		{
			name:      "names differ only in case",
			filenames: []string{"Invoice.txt", "invoice.txt", "INVOICE.TXT"},
			wantNames: []string{"Invoice.txt", "invoice_2.txt", "INVOICE_3.TXT"},
		},
		{
			name:      "generated name differs only in case",
			filenames: []string{"Invoice.txt", "invoice.txt", "Invoice_2.txt"},
			wantNames: []string{"Invoice.txt", "invoice_2.txt", "Invoice_2_2.txt"},
		},
		{
			name:      "final sigma folds with capital sigma",
			filenames: []string{"Σ.txt", "ς.txt", "σ.txt"},
			wantNames: []string{"Σ.txt", "ς_2.txt", "σ_3.txt"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			attachments := make([]query.AttachmentInfo, len(contents))
			attachDir := t.TempDir()
			for i, content := range contents {
				hash := createAttachmentFile(t, attachDir, content)
				attachments[i] = query.AttachmentInfo{
					Filename:    tt.filenames[i],
					ContentHash: hash,
				}
			}

			zipPath := filepath.Join(t.TempDir(), "attachments.zip")
			stats := Attachments(zipPath, attachDir, attachments)

			require.Equal(3, stats.Count)
			require.Empty(stats.Errors)
			reader, err := zip.OpenReader(stats.ZipPath)
			require.NoError(err)
			t.Cleanup(func() { _ = reader.Close() })
			require.Len(reader.File, len(contents))

			entries := make(map[string]*zip.File, len(reader.File))
			folded := make(map[string]bool, len(reader.File))
			fold := cases.Fold()
			for _, file := range reader.File {
				key := fold.String(file.Name)
				assert.False(folded[key], "ZIP entry %q collides on a case-insensitive volume", file.Name)
				folded[key] = true
				entries[file.Name] = file
			}

			for i, wantName := range tt.wantNames {
				entry, ok := entries[wantName]
				require.True(ok, "expected ZIP entry %q, got %v", wantName, entries)
				file, err := entry.Open()
				require.NoError(err)
				content, err := io.ReadAll(file)
				require.NoError(err)
				require.NoError(file.Close())
				assert.Equal(contents[i], content, "payload for %q", wantName)
			}
		})
	}
}

func TestAttachmentsToDirWithOpenerWritesVisibleNames(t *testing.T) {
	content := []byte("untrusted content")
	hash := fmt.Sprintf("%x", sha256.Sum256(content))
	outDir := t.TempDir()
	attachments := []query.AttachmentInfo{
		{Filename: ".zshenv", ContentHash: hash},
		{Filename: "_zshenv", ContentHash: hash},
		{Filename: "report.pdf", ContentHash: hash},
	}
	result := AttachmentsToDirWithOpener(outDir, attachments, func(string) (io.ReadCloser, error) {
		return io.NopCloser(bytes.NewReader(content)), nil
	})
	require.Empty(t, result.Errors)
	entries, err := os.ReadDir(outDir)
	require.NoError(t, err)
	var names []string
	for _, entry := range entries {
		names = append(names, entry.Name())
	}
	assert.Equal(t, []string{"_zshenv", "_zshenv_2", "report.pdf"}, names)
}
