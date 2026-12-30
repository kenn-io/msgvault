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
