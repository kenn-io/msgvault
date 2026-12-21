package textutil

import (
	"net/mail"
	"strings"
)

// NormalizeEmail accepts a single address without a display name.
func NormalizeEmail(value string) (string, bool) {
	value = strings.TrimSpace(value)
	parsed, err := mail.ParseAddress(value)
	if err != nil || parsed.Name != "" {
		return "", false
	}
	comparable := value
	if strings.HasPrefix(value, `"`) {
		var local strings.Builder
		escaped := false
		end := -1
		for i := 1; i < len(value); i++ {
			c := value[i]
			if escaped {
				local.WriteByte(c)
				escaped = false
				continue
			}
			if c == '\\' {
				escaped = true
				continue
			}
			if c == '"' {
				end = i
				break
			}
			local.WriteByte(c)
		}
		if end < 0 || end+1 >= len(value) || value[end+1] != '@' {
			return "", false
		}
		comparable = local.String() + value[end+1:]
	}
	if !strings.EqualFold(parsed.Address, comparable) {
		return "", false
	}
	return strings.ToLower(value), true
}
