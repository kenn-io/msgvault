package config

import (
	"bytes"
	"fmt"

	"github.com/BurntSushi/toml"
)

// AddSynctechSMSSource appends one source without rewriting existing settings.
func AddSynctechSMSSource(path string, source SynctechSMSSource) error {
	snapshot, err := ReadConfigFile(path)
	if err != nil {
		return err
	}
	_, err = editConfigWithTransform(path, snapshot.ETag, true, func(content []byte) ([]byte, error) {
		var current Config
		if _, err := toml.Decode(string(content), &current); err != nil {
			return nil, err
		}
		if current.GetSynctechSMSSource(source.Name) != nil {
			return nil, fmt.Errorf("synctech-sms source %q already exists", source.Name)
		}

		var entry bytes.Buffer
		entry.WriteString("[[synctech_sms.sources]]\n")
		if err := toml.NewEncoder(&entry).Encode(source); err != nil {
			return nil, err
		}
		lines := splitTOMLLines(string(content))
		eol := []byte(preferredEOL(lines))
		if len(current.SynctechSMS.Sources) == 0 {
			// An explicit sources = [] conflicts with the first array of tables.
			lines, err := editTOMLPath(lines, []string{"synctech_sms", "sources"}, "", true)
			if err != nil {
				return nil, err
			}
			content = joinTOMLLines(lines)
		}
		if len(content) > 0 {
			if !bytes.HasSuffix(content, []byte("\n")) {
				content = append(content, eol...)
			}
			content = append(content, eol...)
		}
		return append(content, bytes.ReplaceAll(entry.Bytes(), []byte("\n"), eol)...), nil
	}, defaultConfigFileOps())
	return err
}
