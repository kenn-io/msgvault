package cmd

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/cliflag"
)

// refuseBlankFlags returns a PreRunE that refuses the named options when set to
// a blank value, which the command would read as leaving the filter off.
func refuseBlankFlags(flags ...string) func(*cobra.Command, []string) error {
	return func(cmd *cobra.Command, _ []string) error {
		return usageErr(cmd, cliflag.RejectBlank(cmd, flags...))
	}
}

// refuseBlankSelector is refuseBlankFlags for a command whose optional
// argument, named arg, narrows it too.
func refuseBlankSelector(arg string, flags ...string) func(*cobra.Command, []string) error {
	refuseFlags := refuseBlankFlags(flags...)
	return func(cmd *cobra.Command, args []string) error {
		if len(args) > 0 && strings.TrimSpace(args[0]) == "" {
			return usageErr(cmd, fmt.Errorf("invalid %s: blank value", arg))
		}
		return refuseFlags(cmd, args)
	}
}
