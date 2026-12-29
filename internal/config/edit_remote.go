package config

import (
	"fmt"
	"strings"

	"github.com/BurntSushi/toml"
)

// EditRemote replaces the complete default remote, including any delegation.
// A nil remote removes it. Named remotes and unrelated TOML stay in place.
func EditRemote(snapshot ConfigFile, remote *RemoteConfig) error {
	lines, err := withoutRemote(snapshot.Content)
	if err != nil {
		return err
	}
	if remote != nil {
		values := map[string]any{"url": remote.URL}
		if remote.APIKey != "" {
			values["api_key"] = remote.APIKey
		}
		if remote.APIKeyFile != "" {
			values["api_key_file"] = remote.APIKeyFile
		}
		if remote.Certificate != "" {
			values["certificate"] = remote.Certificate
		}
		if remote.CredentialProvider != nil {
			values["credential_provider"] = remote.CredentialProvider
		}
		if remote.AllowInsecure {
			values["allow_insecure"] = true
		}
		lines, err = appendTOMLTable(lines, "remote", values)
		if err != nil {
			return err
		}
	}
	candidate := joinTOMLLines(lines)
	_, err = editConfigWithMatch(snapshot.LogicalPath, snapshot.ETag, nil, remote != nil || len(candidate) != len(snapshot.Content),
		func([]byte) ([]byte, error) { return candidate, nil }, defaultConfigFileOps(), true)
	return err
}

func withoutRemote(content []byte) ([]tomlLine, error) {
	// Never discard a malformed document while looking for the target.
	var original map[string]any
	if err := toml.Unmarshal(content, &original); err != nil {
		return nil, fmt.Errorf("decode config before remote edit: %w", err)
	}
	lines := splitTOMLLines(string(content))
	kept := make([]tomlLine, 0, len(lines))
	root, remote := true, false
	for i := 0; i < len(lines); i++ {
		line := lines[i]
		body := strings.TrimSpace(line.body)
		switch {
		case strings.HasPrefix(body, "["):
			path, _, ok := parseTOMLTable(body)
			if !ok {
				return nil, ErrAmbiguousConfigTarget
			}
			root, remote = false, strings.EqualFold(path[0], "remote")
			if !remote {
				kept = append(kept, line)
			} else if len(kept) > 0 && kept[len(kept)-1].body == "" {
				// Remove the separator inserted by appendTOMLTable.
				kept = kept[:len(kept)-1]
			}
		case body == "" || strings.HasPrefix(body, "#"):
			kept = append(kept, line)
		default:
			// Skip complete values, including arrays and multiline strings
			// that contain text resembling a table header.
			end, _, _, err := assignmentSpan(lines, i)
			if err != nil {
				return nil, fmt.Errorf("find remote setting: %w", err)
			}
			remove := remote
			if root {
				key, ok := assignmentKey(line.body)
				remove = ok && strings.EqualFold(key[0], "remote")
			}
			if !remove {
				kept = append(kept, lines[i:end+1]...)
			}
			i = end
		}
	}
	return kept, nil
}
