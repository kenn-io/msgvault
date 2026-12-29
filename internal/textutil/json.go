package textutil

import (
	"encoding/json/jsontext"
	"strings"
)

// JSONString encodes s as a JSON string. It replaces invalid UTF-8 with the
// Unicode replacement character, so unlike json.Marshal it cannot fail and
// return nothing. Keys and digests can use the result without an error path.
func JSONString(s string) string {
	quoted, _ := jsontext.AppendQuote(nil, s) // the error only reports that invalid UTF-8 was replaced
	return string(quoted)
}

// JSONStrings encodes parts as a JSON array of strings, as JSONString does for
// each part. For valid UTF-8 the result is identical to json.Marshal's.
func JSONStrings(parts ...string) string {
	var out strings.Builder
	out.WriteByte('[')
	for i, part := range parts {
		if i > 0 {
			out.WriteByte(',')
		}
		out.WriteString(JSONString(part))
	}
	out.WriteByte(']')
	return out.String()
}
