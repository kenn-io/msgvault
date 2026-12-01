package testutil

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func invalidRelativePaths() []struct{ name, path string } {
	cases := []struct{ name, path string }{
		{"rooted path", string(filepath.Separator) + "rooted" + string(filepath.Separator) + "path.txt"},
		{"escape dot dot", "../escape.txt"},
		{"escape dot dot nested", "subdir/../../escape.txt"},
		{"escape just dot dot", ".."},
	}
	if runtime.GOOS == "windows" {
		cases = append(cases,
			struct{ name, path string }{"absolute drive path", `C:\Windows\system32`},
			struct{ name, path string }{"UNC path", `\\server\share\file.txt`},
			struct{ name, path string }{"drive-relative path", `C:foo`},
			struct{ name, path string }{"drive-relative nested", `D:subdir\file.txt`},
		)
	} else {
		cases = append(cases,
			struct{ name, path string }{"absolute path", "/etc/passwd"},
		)
	}
	return cases
}

// validRelativePaths returns a fresh slice of relative paths that should pass
// validation and be writable. Used by TestValidateRelativePath and
// TestWriteFileWithValidPaths.
func validRelativePaths() []string {
	paths := []string{
		"simple.txt",
		"subdir/file.txt",
		"a/b/c/deep.txt",
		"file-with-dots.test.txt",
		"./current.txt",
		// Paths that look like ".." but are actually valid filenames
		"..foo",           // starts with dots but is a valid filename
		"subdir/..hidden", // hidden-style name in subdir
	}
	// "…." (four dots) is valid on Unix but Windows strips trailing dots,
	// treating it like ".." which escapes the directory.
	if runtime.GOOS != "windows" {
		paths = append(paths, "....") // four dots - valid filename, not parent escape
	}
	return paths
}

func TestValidateRelativePath(t *testing.T) {
	dir := t.TempDir()

	for _, tt := range invalidRelativePaths() {
		t.Run(tt.name, func(t *testing.T) {
			err := validateRelativePath(dir, tt.path)
			assert.Error(t, err, "validateRelativePath(%q) expected error", tt.path)
		})
	}

	for _, path := range validRelativePaths() {
		t.Run("valid "+path, func(t *testing.T) {
			err := validateRelativePath(dir, path)
			assert.NoError(t, err, "validateRelativePath(%q)", path)
		})
	}
}

func TestWriteFileWithValidPaths(t *testing.T) {
	dir := t.TempDir()

	for _, name := range validRelativePaths() {
		t.Run(name, func(t *testing.T) {
			path := WriteFile(t, dir, name, []byte("data"))
			got, err := os.ReadFile(path)
			require.NoError(t, err)
			assert.Equal(t, "data", string(got))
		})
	}
}
