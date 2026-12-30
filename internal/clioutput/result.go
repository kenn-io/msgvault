package clioutput

import (
	"errors"
	"io"

	"github.com/spf13/cobra"
)

// BindResult makes command print one result as text or JSON. It registers
// --json and sets RunE together, so a command cannot offer the flag without
// the code that honors it. run returns the result and leaves stdout alone;
// writeJSON and writeText each render that result. A failed write to stdout is
// an error even when the renderer ignores it.
func BindResult[T any](
	command *cobra.Command,
	run func(cmd *cobra.Command, args []string) (T, error),
	writeJSON, writeText func(w io.Writer, result T) error,
) {
	asJSON := command.Flags().Bool("json", false, "Output as JSON")
	command.RunE = func(cmd *cobra.Command, args []string) error {
		result, err := run(cmd, args)
		if err != nil {
			return err
		}
		write := writeText
		if *asJSON {
			write = writeJSON
		}
		out := &resultWriter{w: cmd.OutOrStdout()}
		if err := write(out, result); err != nil {
			return err
		}
		return out.err
	}
}

// resultWriter remembers the first write failure and stops writing after it.
type resultWriter struct {
	w   io.Writer
	err error
}

func (r *resultWriter) Write(p []byte) (int, error) {
	if r.err != nil {
		return 0, r.err
	}
	n, err := r.w.Write(p)
	r.err = err
	return n, err
}

// NonEmpty returns value, or an error with message when a response had no body.
func NonEmpty[T any](value *T, message string) (*T, error) {
	if value == nil {
		return nil, errors.New(message)
	}
	return value, nil
}
