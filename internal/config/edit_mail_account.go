package config

import (
	"fmt"
	"reflect"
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
	KeepSchedule  bool
}

// EditMailAccountSync preserves unrelated config and checks the supplied ETag.
// sourceType and sourceIdentifier identify the account to update.
func EditMailAccountSync(path, ifMatch, sourceType, sourceIdentifier string, update MailAccountSync) (ConfigFile, error) {
	return editConfigWithMatch(path, ifMatch, nil, true, func(content []byte) ([]byte, error) {
		var existing struct {
			Accounts []AccountSchedule `toml:"accounts"`
		}
		if _, err := toml.Decode(string(content), &existing); err != nil {
			return nil, err
		}
		hasAccount := false
		for _, account := range existing.Accounts {
			if account.SourceType == sourceType && account.Source == sourceIdentifier {
				hasAccount = true
				break
			}
		}
		result := content
		var err error
		if hasAccount && (!update.KeepSchedule || update.SkipSpamTrash != nil) ||
			!hasAccount && ((!update.KeepSchedule && (update.Enabled || update.Schedule != "")) || (update.SkipSpamTrash != nil && *update.SkipSpamTrash)) {
			result, err = editMailSchedule(content, existing.Accounts, sourceType, sourceIdentifier, update, hasAccount)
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
			return nil, err
		}
		lines := splitTOMLLines(string(result))
		if tomlPathAssignedAsValue(lines, []string{"sync"}) {
			return editInlineSyncFolders(result, sourceIdentifier, *update.SkipFolders)
		}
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

func editMailSchedule(content []byte, accounts []AccountSchedule, sourceType, identifier string, update MailAccountSync, hasAccount bool) ([]byte, error) {
	result := content
	var err error
	if hasAccount && !update.KeepSchedule {
		result, err = disableEarlierMailSchedules(result, accounts, sourceType, identifier)
		if err != nil {
			return nil, err
		}
	}
	matches := func(entry map[string]any) bool {
		return entry["source_type"] == sourceType && entry["source"] == identifier
	}

	assignments := []providerAssignment{{"source_type", sourceType}, {"source", identifier}}
	if !hasAccount {
		assignments = append(assignments, providerAssignment{"email", identifier})
	}
	if !update.KeepSchedule {
		assignments = append(assignments, providerAssignment{"schedule", update.Schedule}, providerAssignment{"enabled", update.Enabled})
	}
	if update.SkipSpamTrash != nil {
		assignments = append(assignments, providerAssignment{"gmail_skip_spam_trash", *update.SkipSpamTrash})
	}
	if tomlPathAssignedAsValue(splitTOMLLines(string(content)), []string{"accounts"}) {
		result, err = editInlineMailAccounts(result, matches, assignments)
	} else {
		result, err = replaceArrayTableEntryWhere(result, []string{"accounts"}, assignments, matches, "email", false)
	}
	return result, err
}

func editInlineSyncFolders(content []byte, identifier string, folders []string) ([]byte, error) {
	var cfg struct {
		Sync map[string]any `toml:"sync"`
	}
	if _, err := toml.Decode(string(content), &cfg); err != nil {
		return nil, err
	}
	values, _ := cfg.Sync["imap_skip_folders"].(map[string]any)
	if values == nil {
		values = make(map[string]any)
	}
	if len(folders) == 0 {
		delete(values, identifier)
	} else {
		values[identifier] = folders
	}
	if len(values) == 0 {
		delete(cfg.Sync, "imap_skip_folders")
	} else {
		cfg.Sync["imap_skip_folders"] = values
	}
	encoded, err := encodeInlineTOML(reflect.ValueOf(cfg.Sync))
	if err != nil {
		return nil, err
	}
	lines, err := editTOMLPath(splitTOMLLines(string(content)), []string{"sync"}, encoded, false)
	return joinTOMLLines(lines), err
}

func disableEarlierMailSchedules(content []byte, accounts []AccountSchedule, sourceType, identifier string) ([]byte, error) {
	count := 0
	for _, account := range accounts {
		if account.SourceType == sourceType && account.Source == identifier {
			count++
		}
	}
	ordinal := 0
	for _, account := range accounts {
		if account.SourceType != sourceType || account.Source != identifier {
			continue
		}
		ordinal++
		if ordinal == count || !account.Enabled {
			continue
		}
		n := 0
		matches := func(entry map[string]any) bool {
			if entry["source_type"] != sourceType || entry["source"] != identifier {
				return false
			}
			n++
			return n == ordinal
		}
		var err error
		assignments := []providerAssignment{{"enabled", false}}
		if tomlPathAssignedAsValue(splitTOMLLines(string(content)), []string{"accounts"}) {
			content, err = editInlineMailAccounts(content, matches, assignments)
		} else {
			content, err = replaceArrayTableEntryWhere(content, []string{"accounts"}, assignments, matches, "email", false)
		}
		if err != nil {
			return nil, err
		}
	}
	return content, nil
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

// editInlineMailAccounts keeps the inline-array representation and every
// unrelated value while updating just the selected table.
func editInlineMailAccounts(content []byte, matches func(map[string]any) bool, assignments []providerAssignment) ([]byte, error) {
	lines := splitTOMLLines(string(content))
	structural := tomlStructuralLines(lines)
	index := -1
	var table []string
	for i, line := range lines {
		if !structural[i] {
			continue
		}
		if path, _, ok := parseTOMLTable(line.body); ok {
			table = path
			continue
		}
		key, ok := assignmentKey(line.body)
		if ok && equalPath(appendPath(table, key), []string{"accounts"}) {
			if index >= 0 {
				return nil, fmt.Errorf("%w: duplicate accounts", ErrAmbiguousConfigTarget)
			}
			index = i
		}
	}
	if index < 0 {
		return nil, fmt.Errorf("%w: accounts assignment missing", ErrAmbiguousConfigTarget)
	}
	end, _, _, err := assignmentSpan(lines, index)
	if err != nil {
		return nil, err
	}
	raw := string(joinTOMLLines(lines[index : end+1]))
	equal := indexOutsideTOMLEquals(raw)
	start := strings.IndexByte(raw[equal+1:], '[') + equal + 1
	spans, closeAt, err := inlineAccountSpans(raw, start)
	if err != nil {
		return nil, err
	}
	var selected map[string]any
	selectedStart, selectedEnd := -1, -1
	for _, span := range spans {
		var parsed struct {
			Account map[string]any `toml:"account"`
		}
		if _, err := toml.Decode("account = "+raw[span[0]:span[1]], &parsed); err != nil {
			return nil, err
		}
		if matches(parsed.Account) {
			selected, selectedStart, selectedEnd = parsed.Account, span[0], span[1]
		}
	}
	if selected == nil {
		selected = map[string]any{}
	}
	for _, assignment := range assignments {
		selected[assignment.key] = assignment.value
	}
	encoded, err := encodeInlineTOML(reflect.ValueOf(selected))
	if err != nil {
		return nil, err
	}
	value := raw[start : closeAt+1]
	if selectedStart >= 0 {
		value = raw[start:selectedStart] + encoded + raw[selectedEnd:closeAt+1]
	} else if len(spans) > 0 {
		insert := spans[len(spans)-1][1]
		value = raw[start:insert] + ", " + encoded + raw[insert:closeAt+1]
	} else {
		value = raw[start:start+1] + encoded + raw[start+1:closeAt+1]
	}
	lines, err = replaceTOMLAssignment(lines, index, value)
	return joinTOMLLines(lines), err
}

// inlineAccountSpans finds top-level inline tables without interpreting
// brackets, braces, or comments inside TOML strings.
func inlineAccountSpans(raw string, start int) ([][2]int, int, error) {
	if start < 0 || start >= len(raw) || raw[start] != '[' {
		return nil, 0, fmt.Errorf("invalid accounts array")
	}
	var spans [][2]int
	arrayDepth, braceDepth, elementStart := 0, 0, -1
	var quote byte
	triple, escaped, comment := false, false, false
	for i := start; i < len(raw); i++ {
		c := raw[i]
		if comment {
			if c == '\n' {
				comment = false
			}
			continue
		}
		if quote != 0 {
			if escaped {
				escaped = false
				continue
			}
			if quote == '"' && c == '\\' {
				escaped = true
				continue
			}
			if c == quote {
				if triple {
					if i+2 < len(raw) && raw[i+1] == quote && raw[i+2] == quote {
						i += 2
						quote = 0
						triple = false
					}
				} else {
					quote = 0
				}
			}
			continue
		}
		switch c {
		case '#':
			comment = true
		case '\'', '"':
			quote = c
			if i+2 < len(raw) && raw[i+1] == c && raw[i+2] == c {
				triple = true
				i += 2
			}
		case '[':
			arrayDepth++
		case ']':
			arrayDepth--
			if arrayDepth == 0 {
				return spans, i, nil
			}
		case '{':
			if arrayDepth == 1 && braceDepth == 0 {
				elementStart = i
			}
			braceDepth++
		case '}':
			braceDepth--
			if arrayDepth == 1 && braceDepth == 0 && elementStart >= 0 {
				spans = append(spans, [2]int{elementStart, i + 1})
				elementStart = -1
			}
		}
	}
	return nil, 0, fmt.Errorf("unterminated accounts array")
}

func encodeInlineTOML(value reflect.Value) (string, error) {
	if value.Kind() == reflect.Interface {
		return encodeInlineTOML(value.Elem())
	}
	switch value.Kind() {
	case reflect.Map:
		keys := value.MapKeys()
		sort.Slice(keys, func(i, j int) bool { return keys[i].String() < keys[j].String() })
		parts := make([]string, 0, len(keys))
		for _, key := range keys {
			encoded, err := encodeInlineTOML(value.MapIndex(key))
			if err != nil {
				return "", err
			}
			parts = append(parts, encodeTOMLPathSuffix([]string{key.String()})+" = "+encoded)
		}
		return "{ " + strings.Join(parts, ", ") + " }", nil
	case reflect.Slice, reflect.Array:
		parts := make([]string, value.Len())
		for i := range parts {
			encoded, err := encodeInlineTOML(value.Index(i))
			if err != nil {
				return "", err
			}
			parts[i] = encoded
		}
		return "[" + strings.Join(parts, ", ") + "]", nil
	default:
		return encodeTOMLValue(value.Interface())
	}
}
