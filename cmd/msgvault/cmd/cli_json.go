package cmd

import (
	"strconv"
	"strings"

	"github.com/spf13/cobra"
)

// cliJSONRequested reports whether the command declared --json and the caller
// enabled it, including when flag parsing aborted on an earlier unknown flag.
func cliJSONRequested(cmd *cobra.Command, args []string) bool {
	if cmd == nil {
		return false
	}
	flag := cmd.Flags().Lookup("json")
	if flag == nil {
		return false
	}
	if flag.Changed {
		value, _ := cmd.Flags().GetBool("json")
		return value
	}
	value, _ := strconv.ParseBool(flag.DefValue)
	for _, token := range args {
		if token == "--" {
			break
		}
		if token == "--json" {
			value = true
		} else if raw, ok := strings.CutPrefix(token, "--json="); ok {
			if parsed, err := strconv.ParseBool(raw); err == nil {
				value = parsed
			}
		}
	}
	return value
}
