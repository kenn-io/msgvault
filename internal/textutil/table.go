package textutil

import (
	"bytes"
	"fmt"
	"io"
	"strings"

	"go.kenn.io/kit/tui/termtext"
)

// TableWriter takes the tab-separated lines that text/tabwriter takes and writes
// them with termtext.WriteTable, which measures terminal cells, so a wide name
// does not push later columns out of line. Nothing is written until Flush.
type TableWriter struct {
	bytes.Buffer

	out io.Writer
}

// NewTableWriter returns a TableWriter that writes to out.
func NewTableWriter(out io.Writer) *TableWriter {
	return &TableWriter{out: out}
}

// Flush aligns and writes the buffered lines.
func (t *TableWriter) Flush() error {
	var rows [][]string
	for line := range strings.Lines(t.String()) {
		cells := strings.Split(strings.TrimSuffix(line, "\n"), "\t")
		for i, cell := range cells {
			// termtext alone can end an OSC string inside a wide character.
			cells[i] = SanitizeTerminal(cell)
		}
		rows = append(rows, cells)
	}
	t.Reset()
	if err := termtext.WriteTable(t.out, rows); err != nil {
		return fmt.Errorf("align columns: %w", err)
	}
	return nil
}

// PadRight pads s with spaces to width terminal cells. A wider s is unchanged.
func PadRight(s string, width int) string {
	return s + strings.Repeat(" ", max(width-termtext.DisplayWidth(s), 0))
}

// TableText removes terminal controls and folds whitespace into single spaces.
func TableText(text string) string {
	return strings.Join(strings.Fields(SanitizeTerminal(text)), " ")
}
