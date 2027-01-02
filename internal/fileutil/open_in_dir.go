package fileutil

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// ErrNotRegularFile reports a name that is a directory, pipe or device.
var ErrNotRegularFile = errors.New("not a regular file")

// StatInRoot calls root.Stat(name) and, on Windows, converts Go 1.27.5's
// os.Root index-out-of-range panic on a symlink to its own folder into
// ErrNotRegularFile.
// https://github.com/golang/go/issues/84122
func StatInRoot(root interface {
	Stat(name string) (os.FileInfo, error)
}, name string) (info os.FileInfo, err error) {
	if runtime.GOOS == "windows" {
		defer func() {
			if r := recover(); r != nil {
				if re, ok := r.(runtime.Error); ok && strings.Contains(re.Error(), "index out of range") {
					err = &os.PathError{Op: "stat", Path: name, Err: ErrNotRegularFile}
					return
				}
				panic(r)
			}
		}()
	}
	return root.Stat(name)
}

// OpenRegularInDir opens the regular file name below dir. A symbolic link is
// followed only if its target is below dir as well, so that a folder from
// somebody else cannot point at the files of the user.
func OpenRegularInDir(dir, name string) (*os.File, os.FileInfo, error) {
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, nil, err
	}
	defer func() { _ = root.Close() }()
	// Opening a pipe that has no writer would block, so check the type first.
	info, err := StatInRoot(root, name)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		// Root refuses every absolute link, also one that stays below dir.
		if target, ok := ResolveInDir(dir, name); ok {
			name = target
			info, err = StatInRoot(root, name)
		}
	}
	if err != nil {
		return nil, nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, nil, &os.PathError{Op: "open", Path: name, Err: ErrNotRegularFile}
	}
	file, err := root.Open(name)
	if err != nil {
		return nil, nil, err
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

// ResolveInDir returns the name below dir that the links in name lead to. It is
// false if there is no such file, or if it is not below dir.
func ResolveInDir(dir, name string) (string, bool) {
	dir, err := filepath.Abs(dir)
	if err != nil {
		return "", false
	}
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
