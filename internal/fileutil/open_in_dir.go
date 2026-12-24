package fileutil

import (
	"errors"
	"os"
	"path/filepath"
)

// ErrNotRegularFile reports a name that is a directory, pipe or device.
var ErrNotRegularFile = errors.New("not a regular file")

// OpenRegularInDir opens the regular file name below dir. A symbolic link is
// followed only if its target is below dir as well, so that a folder from
// somebody else cannot point at the files of the user.
func OpenRegularInDir(dir, name string) (*os.File, os.FileInfo, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // The path error names the folder.
	}
	defer func() { _ = root.Close() }()
	// Opening a pipe that has no writer would block, so check the type first.
	info, err := root.Stat(name)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		// Root refuses every absolute link, also one that stays below dir.
		if target, ok := resolveInDir(dir, name); ok {
			name = target
			info, err = root.Stat(name)
		}
	}
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // The path error names the file.
	}
	if !info.Mode().IsRegular() {
		return nil, nil, &os.PathError{Op: "open", Path: name, Err: ErrNotRegularFile}
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, nil, err //nolint:wrapcheck // The path error names the file.
	}
	info, err = file.Stat()
	if err == nil && !info.Mode().IsRegular() {
		err = &os.PathError{Op: "open", Path: name, Err: ErrNotRegularFile}
	}
	if err != nil {
		return nil, nil, errors.Join(err, file.Close())
	}
	return file, info, nil
}

// resolveInDir returns the name below dir that the links in name lead to.
func resolveInDir(dir, name string) (string, bool) {
	base, err := filepath.EvalSymlinks(dir)
	if err != nil {
		return "", false
	}
	target, err := filepath.EvalSymlinks(filepath.Join(base, name))
	if err != nil {
		return "", false
	}
	rel, err := filepath.Rel(base, target)
	return rel, err == nil && filepath.IsLocal(rel)
}
