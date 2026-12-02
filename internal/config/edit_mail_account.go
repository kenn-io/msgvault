package config

import (
	"fmt"
	"sort"
	"strconv"
	"strings"

	"github.com/BurntSushi/toml"
)

type MailAccountSync struct {
	Schedule      string
	Enabled       bool
	SkipSpamTrash *bool
	SkipFolders   *[]string
}

// EditMailAccountSync preserves unrelated config and checks the supplied ETag.
// selector is the existing account selector or the source identifier for a new entry.
func EditMailAccountSync(path, ifMatch, selector, sourceIdentifier string, update MailAccountSync) (ConfigFile, error) {
	return editConfigWithMatch(path, ifMatch, nil, true, func(content []byte) ([]byte, error) {
		assignments := []providerAssignment{{"email", selector}, {"schedule", update.Schedule}, {"enabled", update.Enabled}}
		if update.SkipSpamTrash != nil {
			assignments = append(assignments, providerAssignment{"gmail_skip_spam_trash", *update.SkipSpamTrash})
		}
		result, err := replaceArrayTableEntry(content, []string{"accounts"}, "email", selector, assignments)
		if err != nil || update.SkipFolders == nil {
			return result, err
		}
		var cfg struct {
			Sync struct {
				IMAPSkipFolders map[string][]string `toml:"imap_skip_folders"`
			} `toml:"sync"`
		}
		if _, err := toml.Decode(string(result), &cfg); err != nil {
			return nil, err
		}
		lines := splitTOMLLines(string(result))
		mapPath := []string{"sync", "imap_skip_folders"}
		if tomlPathAssignedAsValue(lines, mapPath) {
			folders := cfg.Sync.IMAPSkipFolders
			if folders == nil {
				folders = make(map[string][]string)
			}
			if len(*update.SkipFolders) == 0 {
				delete(folders, sourceIdentifier)
			} else {
				folders[sourceIdentifier] = *update.SkipFolders
			}
			encoded, err := encodeTOMLValue(inlineFolderMap(folders))
			if err != nil {
				return nil, err
			}
			lines, err = editTOMLPath(lines, mapPath, encoded, false)
			return joinTOMLLines(lines), err
		}
		encoded, err := encodeTOMLValue(*update.SkipFolders)
		if err != nil {
			return nil, err
		}
		lines, err = editTOMLPath(lines, append(mapPath, sourceIdentifier), encoded, len(*update.SkipFolders) == 0)
		return joinTOMLLines(lines), err
	}, defaultConfigFileOps(), true)
}

type inlineFolderMap map[string][]string

func (m inlineFolderMap) MarshalTOML() ([]byte, error) {
	keys := make([]string, 0, len(m))
	for key := range m {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		value, err := encodeTOMLValue(m[key])
		if err != nil {
			return nil, fmt.Errorf("encode folder list: %w", err)
		}
		parts = append(parts, strconv.Quote(key)+" = "+value)
	}
	return []byte("{ " + strings.Join(parts, ", ") + " }"), nil
}
