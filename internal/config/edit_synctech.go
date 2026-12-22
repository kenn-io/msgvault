package config

import (
	"bytes"
	"fmt"
	"strings"

	"github.com/BurntSushi/toml"
)

// AddSynctechSMSSource appends one source without rewriting existing settings.
func AddSynctechSMSSource(path string, source SynctechSMSSource) error {
	snapshot, err := ReadConfigFile(path)
	if err != nil {
		return err
	}
	_, err = editConfigWithMatch(path, snapshot.ETag, nil, true, func(content []byte) ([]byte, error) {
		var current Config
		meta, err := toml.Decode(string(content), &current)
		if err != nil {
			return nil, fmt.Errorf("decode config: %w", err)
		}
		lines := splitTOMLLines(string(content))
		eol := []byte(preferredEOL(lines))
		target := []string{"synctech_sms", "sources"}
		if tomlPathAssignedAsValue(lines, target) {
			if len(current.SynctechSMS.Sources) != 0 {
				return nil, fmt.Errorf("%w: synctech_sms sources must use array tables ([[synctech_sms.sources]])", ErrAmbiguousConfigTarget)
			}
			content, err = removeEmptySynctechSources(lines, target, meta)
			if err != nil {
				return nil, err
			}
		}
		if current.GetSynctechSMSSource(source.Name) != nil {
			return nil, fmt.Errorf("synctech-sms source %q already exists", source.Name)
		}
		var entry bytes.Buffer
		entry.WriteString("[[synctech_sms.sources]]\n")
		if err := toml.NewEncoder(&entry).Encode(source); err != nil {
			return nil, fmt.Errorf("encode synctech_sms source: %w", err)
		}
		if len(content) > 0 {
			if !bytes.HasSuffix(content, []byte("\n")) {
				content = append(content, eol...)
			}
			content = append(content, eol...)
		}
		return append(content, bytes.ReplaceAll(entry.Bytes(), []byte("\n"), eol)...), nil
	}, defaultConfigFileOps(), true)
	return err
}

func removeEmptySynctechSources(lines []tomlLine, target []string, meta toml.MetaData) ([]byte, error) {
	if tomlPathAssignedAsValue(lines, target[:1]) {
		target = target[:1]
		for _, key := range meta.Undecoded() {
			if pathPrefix(target, key) {
				return nil, fmt.Errorf("%w: inline synctech_sms contains %s", ErrAmbiguousConfigTarget, key)
			}
		}
	}
	return removeEmptySourcesAssignment(lines, target)
}

func removeEmptySourcesAssignment(lines []tomlLine, target []string) ([]byte, error) {
	family := dottedTOMLFamily(lines, target)
	if len(family) != 1 || !equalPath(family[0].fullPath(), target) {
		return nil, ErrAmbiguousConfigTarget
	}
	start := family[0].line
	end, _, _, err := assignmentSpan(lines, start)
	if err != nil {
		return nil, err
	}
	// An empty source list has no string values, so every # starts a comment.
	kept := lines[:start]
	for _, line := range lines[start : end+1] {
		if i := strings.IndexByte(line.body, '#'); i >= 0 {
			if strings.TrimSpace(line.body[:i]) != "" {
				line.body = line.body[i:]
			}
			kept = append(kept, line)
		}
	}
	return joinTOMLLines(append(kept, lines[end+1:]...)), nil
}
