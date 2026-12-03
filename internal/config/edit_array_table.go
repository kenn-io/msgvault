package config

import (
	"fmt"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// replaceArrayTableEntry edits one identified array-table entry without
// rewriting unrelated entries or comments.
func replaceArrayTableEntry(content []byte, path []string, idKey, id string, assignments []providerAssignment) ([]byte, error) {
	return replaceArrayTableEntryWhere(content, path, assignments, func(entry map[string]any) bool { return entry[idKey] == id }, idKey, true)
}

func replaceArrayTableEntryWhere(content []byte, path []string, assignments []providerAssignment, matches func(map[string]any) bool, idKey string, rejectDuplicates bool) ([]byte, error) {
	return replaceArrayTableEntriesWhere(content, path, assignments, matches, idKey, rejectDuplicates, false)
}

func replaceArrayTableEntriesWhere(content []byte, path []string, assignments []providerAssignment, matches func(map[string]any) bool, idKey string, rejectDuplicates, all bool) ([]byte, error) {
	lines := splitTOMLLines(string(content))
	structural := tomlStructuralLines(lines)
	eol := preferredEOL(lines)
	start, end, count := -1, -1, 0
	var blocks [][2]int
	for index, line := range lines {
		if !structural[index] {
			continue
		}
		parsed, array, ok := parseTOMLTable(line.body)
		if !ok || !array || !equalPath(parsed, path) {
			continue
		}
		count++
		blockEnd := len(lines)
		for next := index + 1; next < len(lines); next++ {
			if structural[next] {
				if _, _, table := parseTOMLTable(lines[next].body); table {
					blockEnd = next
					break
				}
			}
		}
		// Decode the assignments under a synthetic table so the same parser
		// handles quoted keys and multiline values in either array.
		block := append([]tomlLine{{body: "[entry]", eol: eol}}, lines[index+1:blockEnd]...)
		var decoded struct {
			Entry map[string]any `toml:"entry"`
		}
		if _, err := toml.Decode(string(joinTOMLLines(block)), &decoded); err != nil {
			return nil, fmt.Errorf("decode account table: %w", err)
		}
		value, ok := decoded.Entry[idKey].(string)
		if !ok || value == "" {
			return nil, fmt.Errorf("%w: account table requires %s", ErrAmbiguousConfigTarget, idKey)
		}
		if matches(decoded.Entry) {
			if start >= 0 && rejectDuplicates {
				return nil, fmt.Errorf("%w: duplicate account selector", ErrAmbiguousConfigTarget)
			}
			start, end = index, blockEnd
			blocks = append(blocks, [2]int{index, blockEnd})
		}
	}
	if start < 0 && all {
		return content, nil
	}
	if start < 0 {
		var current struct {
			Accounts []AccountSchedule `toml:"accounts"`
			Inline   InlineConfig      `toml:"inline"`
		}
		if _, err := toml.Decode(string(content), &current); err != nil {
			return nil, fmt.Errorf("decode accounts: %w", err)
		}
		total := len(current.Accounts)
		if len(path) == 2 {
			total = len(current.Inline.Accounts)
		}
		if total != count {
			return nil, fmt.Errorf("%w: accounts must use array tables", ErrAmbiguousConfigTarget)
		}
		if len(lines) > 0 {
			if lines[len(lines)-1].eol == "" {
				lines[len(lines)-1].eol = eol
			}
			if strings.TrimSpace(lines[len(lines)-1].body) != "" {
				lines = append(lines, tomlLine{eol: eol})
			}
		}
		start, end = len(lines), len(lines)
	}
	if !all || len(blocks) == 0 {
		blocks = [][2]int{{start, end}}
	}
	for _, bounds := range slices.Backward(blocks) {
		start, end = bounds[0], bounds[1]
		block := append([]tomlLine(nil), lines[start:end]...)
		if len(block) == 0 {
			block = []tomlLine{{body: "[[" + strings.Join(path, ".") + "]]", eol: eol}}
		}
		for _, assignment := range assignments {
			var err error
			block, err = editProviderBlockAssignment(block, assignment.key, assignment.value)
			if err != nil {
				return nil, err
			}
		}
		result := append([]tomlLine(nil), lines[:start]...)
		result = append(result, block...)
		result = append(result, lines[end:]...)
		lines = result
	}
	return joinTOMLLines(lines), nil
}
