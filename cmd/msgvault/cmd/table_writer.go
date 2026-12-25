package cmd

import (
	"bytes"
	"fmt"
	"io"
	"strings"

	"go.kenn.io/kit/tui/termtext"
)

// tableWriter takes the tab-separated lines that text/tabwriter takes and writes
// them with termtext.WriteTable, which measures terminal cells, so a wide name
// does not push later columns out of line. Nothing is written until Flush.
type tableWriter struct {
	bytes.Buffer

	out io.Writer
}

func newTableWriter(out io.Writer) *tableWriter {
	return &tableWriter{out: out}
}

// Flush aligns and writes the buffered lines.
func (t *tableWriter) Flush() error {
	var rows [][]string
	for line := range strings.Lines(t.String()) {
		rows = append(rows, strings.Split(strings.TrimSuffix(line, "\n"), "\t"))
	}
	t.Reset()
	if err := termtext.WriteTable(t.out, rows); err != nil {
		return fmt.Errorf("align columns: %w", err)
	}
	return nil
}

// padRight pads s with spaces to width terminal cells. A wider s is unchanged.
func padRight(s string, width int) string {
	return s + strings.Repeat(" ", max(width-termtext.DisplayWidth(s), 0))
}
