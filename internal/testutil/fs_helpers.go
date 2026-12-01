package testutil

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// validateRelativePath checks that name is a relative path that stays within dir.
// Returns an error if the path is absolute or would escape the directory.
func validateRelativePath(dir, name string) error {
	if filepath.IsAbs(name) {
		return fmt.Errorf("absolute path not allowed: %s", name)
	}

	// Reject rooted paths that filepath.IsAbs may not catch on Windows.
	// On Windows, "\rooted\path" and "/abs/path" are rooted (relative to
	// the current drive) but IsAbs returns false since there's no drive letter.
	if len(name) > 0 && (name[0] == '/' || name[0] == '\\') {
		return fmt.Errorf("rooted path not allowed: %s", name)
	}

	// Reject drive-relative paths on Windows (e.g., "C:foo").
	// These are not absolute but filepath.Join(dir, "C:foo") ignores dir
	// and resolves relative to the current directory on the C: drive.
	if filepath.VolumeName(name) != "" {
		return fmt.Errorf("path with volume name not allowed: %s", name)
	}

	// Join and Clean handles separators and ".." resolution
	targetPath := filepath.Join(dir, name)

	// Verify the resolved path is still inside dir
	rel, err := filepath.Rel(dir, targetPath)
	if err != nil {
		return fmt.Errorf("cannot compute relative path: %w", err)
	}
	// Check for parent directory escape: exactly ".." or starts with "../" (or "..\")
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return fmt.Errorf("path escapes directory: %s", name)
	}

	return nil
}

// WriteFile writes content to a file in the given directory.
// The name must be a relative path without ".." components to ensure
// test isolation. Absolute paths or paths that escape dir will fail the test.
func WriteFile(t *testing.T, dir, name string, content []byte) string {
	t.Helper()

	require.NoError(t, validateRelativePath(dir, name), "WriteFile")

	path := filepath.Join(dir, filepath.Clean(name))
	require.NoError(t, os.MkdirAll(filepath.Dir(path), 0755), "create dir")
	require.NoError(t, os.WriteFile(path, content, 0644), "write file") //nolint:gosec // shared test-fixture writer; 0644 fixtures are not a real-world threat
	return path
}
