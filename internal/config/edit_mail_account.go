package config

import (
	"fmt"
	"sort"
	"strings"

	"github.com/BurntSushi/toml"
)

type MailAccountSync struct {
	Schedule       string
	Enabled        bool
	SkipSpamTrash  *bool
	SkipFolders    *[]string
	KeepSchedule   bool
	ScheduleLabel  string
	ScheduleLabels []string
	RuleLabels     []string
}

// EditMailAccountSync preserves unrelated config and checks the supplied ETag.
// sourceIdentifier identifies the account to update.
func EditMailAccountSync(path, ifMatch, sourceIdentifier string, update MailAccountSync) (ConfigFile, error) {
	return editConfigWithMatch(path, ifMatch, nil, true, func(content []byte) ([]byte, error) {
		label := update.ScheduleLabel
		if label == "" {
			label = sourceIdentifier
		}
		result := content
		var err error
		if !update.KeepSchedule {
			result, err = editMailSchedules(result, label, update)
		}
		if err == nil && update.SkipSpamTrash != nil {
			labels := update.RuleLabels
			if *update.SkipSpamTrash && len(labels) == 0 {
				labels = []string{sourceIdentifier}
			}
			for _, ruleLabel := range labels {
				assignments := []providerAssignment{{"email", ruleLabel}, {"gmail_skip_spam_trash", *update.SkipSpamTrash}}
				result, err = replaceArrayTableEntryWhere(result, []string{"accounts"}, assignments, func(entry map[string]any) bool {
					return entry["email"] == ruleLabel && (*update.SkipSpamTrash || entry["gmail_skip_spam_trash"] == true)
				}, "email", false)
				if err != nil {
					break
				}
			}
		}
		if err != nil || update.SkipFolders == nil {
			return result, err
		}
		var cfg struct {
			Sync struct {
				IMAPSkipFolders map[string][]string `toml:"imap_skip_folders"`
			} `toml:"sync"`
		}
		if _, err := toml.Decode(string(result), &cfg); err != nil {
			return nil, fmt.Errorf("decode sync settings: %w", err)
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
			encoded, err := encodeInlineTOML(folders)
			if err != nil {
				return nil, err
			}
			lines, err = editTOMLPath(lines, mapPath, encoded, len(folders) == 0)
			return joinTOMLLines(lines), err
		}
		encoded, err := encodeTOMLValue(*update.SkipFolders)
		if err != nil {
			return nil, err
		}
		lines, err = editTOMLPath(lines, append(mapPath, sourceIdentifier), encoded, len(*update.SkipFolders) == 0)
		if err != nil {
			return nil, err
		}
		if len(*update.SkipFolders) == 0 && len(cfg.Sync.IMAPSkipFolders) == 1 {
			if _, exists := cfg.Sync.IMAPSkipFolders[sourceIdentifier]; exists {
				matches := exactTOMLTableHeaders(lines, mapPath)
				if len(matches) == 1 && !tomlPathHasDescendantContent(lines, mapPath) {
					lines = removeTOMLTable(lines, matches[0], mapPath)
				}
			}
		}
		return joinTOMLLines(lines), nil
	}, defaultConfigFileOps(), true)
}

func editMailSchedules(content []byte, label string, update MailAccountSync) ([]byte, error) {
	for _, other := range update.ScheduleLabels {
		var err error
		content, err = replaceArrayTableEntryWhere(content, []string{"accounts"}, []providerAssignment{{"enabled", false}}, func(entry map[string]any) bool {
			return entry["email"] == other && entry["enabled"] == true && entry["schedule"] != ""
		}, "email", false)
		if err != nil {
			return nil, err
		}
	}
	if !update.Enabled && len(update.ScheduleLabels) > 0 {
		return content, nil
	}
	return editMailSchedule(content, label, update)
}

func editMailSchedule(content []byte, label string, update MailAccountSync) ([]byte, error) {
	assignments := []providerAssignment{{"email", label}, {"schedule", update.Schedule}, {"enabled", update.Enabled}}
	var cfg struct {
		Accounts []AccountSchedule `toml:"accounts"`
	}
	if _, err := toml.Decode(string(content), &cfg); err != nil {
		return nil, fmt.Errorf("decode accounts: %w", err)
	}
	hasActive, hasSchedule := false, false
	for _, account := range cfg.Accounts {
		if account.Email == label && account.Schedule != "" {
			hasSchedule = true
			if account.Enabled {
				hasActive = true
			}
		}
	}
	return replaceArrayTableEntryWhere(content, []string{"accounts"}, assignments, func(entry map[string]any) bool {
		schedule, _ := entry["schedule"].(string)
		return entry["email"] == label && (!hasSchedule || schedule != "") && (!hasActive || entry["enabled"] == true)
	}, "email", false)
}

func encodeInlineTOML(value map[string][]string) (string, error) {
	keys := make([]string, 0, len(value))
	for key := range value {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		encoded, err := encodeTOMLValue(value[key])
		if err != nil {
			return "", err
		}
		parts = append(parts, encodeTOMLPathSuffix([]string{key})+" = "+encoded)
	}
	return "{ " + strings.Join(parts, ", ") + " }", nil
}
