package clioutput

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
)

// WriteCompactJSON emits deterministic JSON for command output.
func WriteCompactJSON(out io.Writer, value any) error {
	return json.MarshalEncode(jsontext.NewEncoder(out), value, json.Deterministic(true))
}

// WriteIndentedJSON emits deterministic JSON with two spaces per level.
func WriteIndentedJSON(w io.Writer, value any) error {
	encoder := jsontext.NewEncoder(w, jsontext.WithIndentPrefix(""), jsontext.WithIndent("  "))
	return json.MarshalEncode(encoder, value, json.Deterministic(true))
}
