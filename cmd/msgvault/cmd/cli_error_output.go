package cmd

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"io"
	"strings"
)

// cliError separates a diagnostic from its recovery guidance, retaining causes.
type cliError struct {
	Kind     string
	Code     string
	Message  string
	Hint     string
	ExitCode int
	Err      error
}

func (e *cliError) Error() string {
	if e.Message != "" {
		return e.Message
	}
	if e.Err != nil {
		return e.Err.Error()
	}
	return e.Code
}

func (e *cliError) Unwrap() error { return e.Err }

func renderCLIError(w io.Writer, err *cliError, jsonMode bool) {
	if jsonMode {
		record := cliErrorRecord{
			Code:     err.Code,
			Message:  err.Error(),
			Hint:     err.Hint,
			ExitCode: err.ExitCode,
		}
		encoded, encodeErr := json.Marshal(struct {
			Error cliErrorRecord `json:"error"`
		}{record}, jsontext.AllowInvalidUTF8(true))
		if encodeErr == nil {
			_, _ = fmt.Fprintf(w, "%s\n", encoded)
			return
		}
		// Report the original error as text rather than lose it.
	}
	var out strings.Builder
	out.WriteString("Error: ")
	out.WriteString(err.Error())
	out.WriteByte('\n')
	if err.Hint != "" {
		out.WriteString("hint: ")
		out.WriteString(err.Hint)
		out.WriteByte('\n')
	}
	_, _ = io.WriteString(w, out.String())
}

type cliErrorRecord struct {
	Code     string `json:"code"`
	Message  string `json:"message"`
	Hint     string `json:"hint,omitempty"`
	ExitCode int    `json:"exit_code"`
}
