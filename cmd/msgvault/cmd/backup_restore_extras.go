package cmd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
	"go.kenn.io/kit/backup"
	"go.kenn.io/kit/pack"

	"go.kenn.io/msgvault/internal/backupapp"
)

const (
	restoredConfigName = "config.toml"
	clientSecretsGlob  = "client_secret*.json"
)

// restoredCredentialFiles lists the files of a snapshot that can hold
// credentials. tokens has the paths below the token directory, and settings the
// names of the files next to the database.
func restoredCredentialFiles(
	ctx context.Context, repo *backup.Repo, snapshotID string, forceUnlock bool,
) (tokens, settings []string, err error) {
	if err := ctx.Err(); err != nil {
		return nil, nil, err
	}
	manifest, err := repo.LoadManifest(snapshotID)
	if err != nil {
		return nil, nil, fmt.Errorf("load snapshot manifest: %w", err)
	}
	if manifest.Extras.Tree == "" && !manifest.Options.IncludeTokens {
		return nil, nil, nil
	}
	lease, err := repo.AcquireSharedLock("secure restored credentials", forceUnlock)
	if err != nil {
		return nil, nil, fmt.Errorf("lock snapshot repository: %w", err)
	}
	defer func() { err = errors.Join(err, lease.Release()) }()
	if manifest.Extras.Tree == "" {
		return nil, nil, nil
	}
	id, err := pack.ParseBlobID(manifest.Extras.Tree)
	if err != nil {
		return nil, nil, fmt.Errorf("read saved credentials: %w", err)
	}
	index, err := repo.LoadBlobIndex()
	if err != nil {
		return nil, nil, fmt.Errorf("read saved credentials: %w", err)
	}
	raw, err := repo.ReadBlob(index, id, nil, backupapp.New(Version).PackFileExtension())
	if err != nil {
		return nil, nil, fmt.Errorf("read saved credentials: %w", err)
	}
	var tree backup.ExtrasTree
	if err := json.Unmarshal(raw, &tree); err != nil {
		return nil, nil, fmt.Errorf("read saved credentials: %w", err)
	}
	for _, entry := range tree.Entries {
		if name, ok := strings.CutPrefix(entry.Path, "tokens/"); ok {
			if !filepath.IsLocal(filepath.FromSlash(name)) {
				return nil, nil, fmt.Errorf("invalid snapshot token path %q", entry.Path)
			}
			tokens = append(tokens, filepath.FromSlash(name))
			continue
		}
		secret, err := path.Match(clientSecretsGlob, entry.Path)
		if err != nil {
			return nil, nil, fmt.Errorf("match snapshot path: %w", err)
		}
		if secret || entry.Path == restoredConfigName {
			settings = append(settings, entry.Path)
		}
	}
	return tokens, settings, nil
}

// printRestoredConfigNotice names the settings of a restored configuration that
// run a program or lead away from the restored archive. They belong to the
// machine where the snapshot was made.
func printRestoredConfigNotice(w io.Writer, target string) error {
	configPath := filepath.Join(target, restoredConfigName)
	content, err := os.ReadFile(configPath)
	if err != nil {
		return fmt.Errorf("read restored configuration: %w", err)
	}
	var notice strings.Builder
	fmt.Fprintf(&notice, "Configuration: %s was restored; check it before you run other commands\n", configPath)
	var settings map[string]any
	if err := toml.Unmarshal(content, &settings); err != nil {
		notice.WriteString("  the file is not valid TOML\n")
	}
	for _, line := range settingsToCheck("", settings) {
		notice.WriteString("  " + line + "\n")
	}
	if _, err := io.WriteString(w, notice.String()); err != nil {
		return fmt.Errorf("write backup restore output: %w", err)
	}
	return nil
}

// settingsToCheck describes the settings that printRestoredConfigNotice reports.
func settingsToCheck(name string, value any) []string {
	var lines []string
	switch value := value.(type) {
	case map[string]any:
		for key, item := range value {
			lines = append(lines, settingsToCheck(strings.TrimPrefix(name+"."+key, "."), item)...)
		}
		slices.Sort(lines)
		return lines
	case []map[string]any:
		for _, item := range value {
			lines = append(lines, settingsToCheck(name, item)...)
		}
		return lines
	}
	// Loading a configuration ignores the case of its keys.
	folded := strings.ToLower(name)
	key := folded[strings.LastIndex(folded, ".")+1:]
	switch {
	case strings.HasSuffix(key, "_command"), key == "credential_provider", key == "cli_path":
		if text := fmt.Sprintf("%q", value); text != `""` && text != "[]" {
			lines = append(lines, fmt.Sprintf("%q runs a program: %s", name, text))
		}
	case folded == "data.database_url", folded == "data.data_dir", folded == "remote.url":
		// The value is left out, because it can contain a password.
		if value != "" {
			lines = append(lines, fmt.Sprintf("%q can lead to another archive", name))
		}
	}
	return lines
}
