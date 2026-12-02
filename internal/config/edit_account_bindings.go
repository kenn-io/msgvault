package config

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"

	"github.com/BurntSushi/toml"
)

// BindAccountSchedules rewrites only account entries that need source bindings.
// Each element corresponds to an original account; nil leaves it untouched.
func BindAccountSchedules(path, etag string, bindings [][]AccountSchedule) (ConfigFile, error) {
	return editConfigWithMatch(path, etag, nil, true, func(content []byte) ([]byte, error) {
		lines := splitTOMLLines(string(content))
		if tomlPathAssignedAsValue(lines, []string{"accounts"}) {
			i, end, err := inlineAccountsAssignment(lines)
			if err != nil {
				return nil, err
			}
			raw := string(joinTOMLLines(lines[i : end+1]))
			equal := indexOutsideTOMLEquals(raw)
			start := strings.IndexByte(raw[equal+1:], '[') + equal + 1
			spans, closeAt, err := inlineAccountSpans(raw, start)
			if err != nil {
				return nil, err
			}
			if len(spans) != len(bindings) {
				return nil, errors.New("account count changed")
			}
			value := raw[start : closeAt+1]
			for n := range slices.Backward(spans) {
				if bindings[n] == nil {
					continue
				}
				var parsed struct {
					Account map[string]any `toml:"account"`
				}
				if _, err := toml.Decode("account = "+raw[spans[n][0]:spans[n][1]], &parsed); err != nil {
					return nil, fmt.Errorf("decode account: %w", err)
				}
				parts := make([]string, 0, len(bindings[n]))
				for _, account := range bindings[n] {
					entry := maps.Clone(parsed.Account)
					entry["source_type"], entry["source"] = account.SourceType, account.Source
					preserveGmailRule(entry, account)
					encoded, err := encodeInlineTOML(reflect.ValueOf(entry))
					if err != nil {
						return nil, err
					}
					parts = append(parts, encoded)
				}
				lo, hi := spans[n][0]-start, spans[n][1]-start
				value = value[:lo] + strings.Join(parts, ", ") + value[hi:]
			}
			lines, err = replaceTOMLAssignment(lines, i, value)
			return joinTOMLLines(lines), err
		}
		structural := tomlStructuralLines(lines)
		var starts []int
		for i, line := range lines {
			if !structural[i] {
				continue
			}
			path, array, ok := parseTOMLTable(line.body)
			if ok && array && equalPath(path, []string{"accounts"}) {
				starts = append(starts, i)
			}
		}
		if len(starts) != len(bindings) {
			return nil, errors.New("account count changed")
		}
		for n := range slices.Backward(starts) {
			if bindings[n] == nil {
				continue
			}
			end := len(lines)
			for i := starts[n] + 1; i < len(lines); i++ {
				if structural[i] {
					if _, _, ok := parseTOMLTable(lines[i].body); ok {
						end = i
						break
					}
				}
			}
			block := lines[starts[n]:end]
			var replacement []tomlLine
			for _, account := range bindings[n] {
				copyBlock, err := bindAccountBlock(block, account)
				if err != nil {
					return nil, err
				}
				if len(replacement) > 0 && replacement[len(replacement)-1].eol == "" {
					replacement[len(replacement)-1].eol = preferredEOL(block)
				}
				replacement = append(replacement, copyBlock...)
			}
			result := append([]tomlLine(nil), lines[:starts[n]]...)
			result = append(result, replacement...)
			lines = append(result, lines[end:]...)
		}
		return joinTOMLLines(lines), nil
	}, defaultConfigFileOps(), true)
}

func preserveGmailRule(entry map[string]any, account AccountSchedule) {
	if account.SourceType == "gmail" {
		entry["gmail_skip_spam_trash"] = account.GmailSkipSpamTrash
	}
}

func bindAccountBlock(block []tomlLine, account AccountSchedule) ([]tomlLine, error) {
	block = append([]tomlLine(nil), block...)
	for _, assignment := range []providerAssignment{{"source_type", account.SourceType}, {"source", account.Source}} {
		var err error
		block, err = editProviderBlockAssignment(block, assignment.key, assignment.value)
		if err != nil {
			return nil, err
		}
	}
	if account.SourceType == "gmail" {
		return editProviderBlockAssignment(block, "gmail_skip_spam_trash", account.GmailSkipSpamTrash)
	}
	return block, nil
}
