package deletioncmd

import (
	"bufio"
	"fmt"
	"io"
	"strings"
)

// ConfirmPurge prompts for a destructive local action. Closed input cancels it.
func ConfirmPurge(r io.Reader, w io.Writer) (bool, error) {
	_, _ = fmt.Fprint(w, "Proceed? This is irreversible. [y/N]: ")
	scanner := bufio.NewScanner(r)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return false, fmt.Errorf("read confirmation: %w", err)
		}
		return false, nil
	}
	answer := strings.TrimSpace(strings.ToLower(scanner.Text()))
	return answer == "y" || answer == "yes", nil
}
