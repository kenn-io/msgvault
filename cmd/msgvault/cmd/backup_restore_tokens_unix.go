//go:build !windows

package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"

	"go.kenn.io/kit/backup"
)

func escapeRestoreArg(arg string) string { return arg }

// secureRestoredTokens takes the access of other users from the restored
// credentials and returns their paths below target. Restore uses the recorded file modes, and a snapshot from Windows
// records that everyone can read and write.
func secureRestoredTokens(
	ctx context.Context, repo *backup.Repo, snapshotID, target string, forceUnlock bool,
) ([]string, error) {
	tokens, files, err := restoredCredentialFiles(ctx, repo, snapshotID, forceUnlock)
	if err != nil || len(tokens)+len(files) == 0 {
		return files, err
	}
	directories := make(map[string]bool)
	for _, name := range tokens {
		name = filepath.Join("tokens", name)
		files = append(files, name)
		for parent := filepath.Dir(name); parent != "."; parent = filepath.Dir(parent) {
			directories[parent] = true
		}
	}
	root, err := os.OpenRoot(target)
	if err != nil {
		return files, fmt.Errorf("open restore target: %w", err)
	}
	defer func() { _ = root.Close() }()
	for directory := range directories {
		if err := removeOtherAccess(root, directory); err != nil {
			return files, err
		}
	}
	for _, name := range files {
		if err := removeOtherAccess(root, name); err != nil {
			return files, err
		}
	}
	return files, nil
}

func removeOtherAccess(root *os.Root, name string) error {
	info, err := root.Lstat(name)
	if err != nil {
		return fmt.Errorf("inspect restored credentials: %w", err)
	}
	if !info.IsDir() && !info.Mode().IsRegular() {
		return fmt.Errorf("restored %s is not a file", name)
	}
	if err := root.Chmod(name, info.Mode().Perm()&0o700); err != nil {
		return fmt.Errorf("secure restored credentials: %w", err)
	}
	return nil
}
