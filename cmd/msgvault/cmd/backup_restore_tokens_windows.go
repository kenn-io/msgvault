//go:build windows

package cmd

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strings"

	"go.kenn.io/kit/backup"
	"go.kenn.io/msgvault/internal/providercredentials"
)

func escapeRestoreArg(arg string) string { return "'" + strings.ReplaceAll(arg, "'", "''") + "'" }

// secureRestoredTokens lets only the current user open the restored credentials,
// and returns their paths below target.
func secureRestoredTokens(ctx context.Context, repo *backup.Repo, snapshotID, target string, forceUnlock bool) ([]string, error) {
	tokens, settings, err := restoredCredentialFiles(ctx, repo, snapshotID, forceUnlock)
	if err != nil {
		return nil, err
	}
	files := slices.Clone(settings)
	for _, name := range tokens {
		files = append(files, filepath.Join("tokens", name))
	}
	for _, name := range settings {
		if err := providercredentials.SecureRestoredFile(filepath.Join(target, name)); err != nil {
			return files, fmt.Errorf("secure restored %s: %w", name, err)
		}
	}
	err = providercredentials.SecureRestored(filepath.Join(target, "tokens"), tokens)
	if errors.Is(err, providercredentials.ErrRestorePermissionsConflict) {
		return files, fmt.Errorf("%w; selected token files were secured, but token directory permissions were not changed; resolve the conflict or move the omitted entry aside", err)
	}
	if err != nil {
		return files, fmt.Errorf("%w; credentials may be unreadable and permissions may have changed", err)
	}
	return files, nil
}
