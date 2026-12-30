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

// View is a result whose type depends on the command's flags. JSON holds the
// public value and Text renders the same result for people.
type View struct {
	JSON any
	Text func(w io.Writer) error
}

// BindView binds a command that returns a View. Prefer BindResult when every
// flag combination returns the same type.
func BindView(command *cobra.Command, run func(cmd *cobra.Command, args []string) (View, error)) {
	BindResult(command, run,
		func(w io.Writer, view View) error { return WriteCompactJSON(w, view.JSON) },
		func(w io.Writer, view View) error { return view.Text(w) })
}

// RunFirst runs before ahead of a bound command. When before reports done, it
// has finished the command itself, for example by forwarding it to the daemon,
// and the bound result does not run.
func RunFirst(command *cobra.Command, before func(cmd *cobra.Command, args []string) (done bool, err error)) {
	run := command.RunE
	command.RunE = func(cmd *cobra.Command, args []string) error {
		if done, err := before(cmd, args); done || err != nil {
			return err
		}
		return run(cmd, args)
	}
}
