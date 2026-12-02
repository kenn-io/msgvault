package config

import (
	"fmt"
	"reflect"
	"strings"

	"github.com/BurntSushi/toml"
)

// BindAccountSchedules rewrites only account entries that need source bindings.
// Each element corresponds to an original account; nil leaves it untouched.
func BindAccountSchedules(path, etag string, bindings [][]AccountSchedule) (ConfigFile, error) {
	return editConfigWithMatch(path, etag, nil, true, func(content []byte) ([]byte, error) {
		lines := splitTOMLLines(string(content))
		if tomlPathAssignedAsValue(lines, []string{"accounts"}) {
			structural := tomlStructuralLines(lines)
			var table []string
			for i, line := range lines {
				if !structural[i] {
					continue
				}
				if p, _, ok := parseTOMLTable(line.body); ok {
					table = p
					continue
				}
				key, ok := assignmentKey(line.body)
				if !ok || !equalPath(appendPath(table, key), []string{"accounts"}) {
					continue
				}
				end, _, _, err := assignmentSpan(lines, i)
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
					return nil, fmt.Errorf("account count changed")
				}
				value := raw[start : closeAt+1]
				for n := len(spans) - 1; n >= 0; n-- {
					if bindings[n] == nil {
						continue
					}
					var parsed struct {
						Account map[string]any `toml:"account"`
					}
					if _, err := toml.Decode("account = "+raw[spans[n][0]:spans[n][1]], &parsed); err != nil {
						return nil, err
					}
					parts := make([]string, 0, len(bindings[n]))
					for _, account := range bindings[n] {
						parsed.Account["source_type"], parsed.Account["source"] = account.SourceType, account.Source
						encoded, err := encodeInlineTOML(reflect.ValueOf(parsed.Account))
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
			return nil, fmt.Errorf("accounts assignment missing")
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
			return nil, fmt.Errorf("account count changed")
		}
		for n := len(starts) - 1; n >= 0; n-- {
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
				copyBlock := append([]tomlLine(nil), block...)
				var err error
				copyBlock, err = editProviderBlockAssignment(copyBlock, "source_type", account.SourceType)
				if err != nil {
					return nil, err
				}
				copyBlock, err = editProviderBlockAssignment(copyBlock, "source", account.Source)
				if err != nil {
					return nil, err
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
