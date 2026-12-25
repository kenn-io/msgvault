package cmd

import (
	"fmt"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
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

type listValue interface {
	pflag.Value
	pflag.SliceValue
}

type blankKeepingList struct{ listValue }

func (list blankKeepingList) Set(value string) error {
	if err := list.listValue.Set(value); err != nil {
		return fmt.Errorf("set list: %w", err)
	}
	if value != "" {
		return nil
	}
	if err := list.Append(value); err != nil {
		return fmt.Errorf("keep blank item: %w", err)
	}
	return nil
}

// keepBlankItems keeps an empty repeat on a StringSlice option, which pflag
// drops, so that refuseBlankFlags sees it in --message-type email --message-type "".
func keepBlankItems(flags *pflag.FlagSet, name string) {
	flag := flags.Lookup(name)
	list, ok := flag.Value.(listValue)
	if !ok {
		panic("keep blank items: --" + name + " is not a list")
	}
	flag.Value = blankKeepingList{list}
	// Help hides an empty list default only for pflag's own types.
	if flag.DefValue == "[]" {
		flag.DefValue = ""
	}
}
