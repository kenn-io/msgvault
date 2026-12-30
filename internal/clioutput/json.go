package clioutput

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"io"
)

// WriteCompactJSON emits deterministic JSON for command output.
func WriteCompactJSON[T any](out io.Writer, value T) error {
	return json.MarshalEncode(jsontext.NewEncoder(out), value, json.Deterministic(true))
}

// WriteIndentedJSON emits deterministic JSON indented by two spaces.
func WriteIndentedJSON[T any](out io.Writer, value T) error {
	return json.MarshalEncode(jsontext.NewEncoder(out, jsontext.WithIndent("  ")), value, json.Deterministic(true))
}

// WriteRawJSON forwards a response body unchanged, adding a final newline only
// when the body has none.
func WriteRawJSON(out io.Writer, body []byte) error {
	if _, err := out.Write(body); err != nil {
		return err
	}
	if bytes.HasSuffix(body, []byte("\n")) {
		return nil
	}
	_, err := out.Write([]byte("\n"))
	return err
}
