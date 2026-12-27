package clirun

import (
	"fmt"
	"io"
	"slices"
	"strings"

	"github.com/spf13/pflag"
)

// AddLoggingFlags declares the root logging flags. The CLI forwards these
// after the command words when it runs a command through the daemon, so the
// root command and the daemon's argument checks share this definition.
func AddLoggingFlags(flags *pflag.FlagSet) {
	flags.BoolP("verbose", "v", false, "verbose output (implies --log-level=debug)")
	flags.String("log-level", "",
		"log level: debug, info, warn, error (default: info)")
	flags.Bool("log-sql", false,
		"log every SQL query at info level (verbose; for debugging)")
	flags.Int64("log-sql-slow-ms", 0,
		"threshold in ms above which a SQL query is logged as slow "+
			"(default 100; 0 uses the default)")
}

// daemonFlags are the root flags that the daemon sets for the commands it runs.
// They choose its configuration, home directory, and log file.
var daemonFlags = []string{"config", "home", "local", "remote", "log-file", "no-log-file"}

// DaemonFlagIn returns the first argument that gives a flag only the daemon may
// set, or "". The subprocess keeps the last value of a repeated flag, so one in
// the request would replace the daemon's own. It reads past "--", because "--"
// can also be the value of the flag before it.
func DaemonFlagIn(args []string) string {
	for _, arg := range args {
		name, isFlag := strings.CutPrefix(arg, "--")
		name, _, _ = strings.Cut(name, "=")
		if isFlag && slices.Contains(daemonFlags, name) {
			return "--" + name
		}
	}
	return ""
}

// InlineCLIPathFlag names the program that add-inline runs on the daemon host.
const InlineCLIPathFlag = "cli-path"

// NeedsOwnerProof reports whether args choose a program for the daemon to run.
// Reaching a daemon without an API key does not prove who sent the request.
func NeedsOwnerProof(args []string) bool {
	return slices.ContainsFunc(args, func(arg string) bool {
		name, _, _ := strings.Cut(arg, "=")
		return name == "--"+InlineCLIPathFlag
	})
}

// IsLoggingFlag reports whether name is a flag AddLoggingFlags declares.
func IsLoggingFlag(name string) bool {
	return NewFlagSet().Lookup(name) != nil
}

// NewFlagSet returns a flag set for checking the arguments of a command
// run through the daemon. It already declares the forwarded logging flags;
// callers declare the command's own flags and then call Parse, which
// rejects any flag that is not declared.
func NewFlagSet() *pflag.FlagSet {
	flags := pflag.NewFlagSet("msgvault", pflag.ContinueOnError)
	flags.SetOutput(io.Discard)
	AddLoggingFlags(flags)
	return flags
}

// Parse parses args into flags and rejects a flag given more than once. A
// check validates one value, but the subprocess's Cobra keeps the last and
// the original arguments still reach it, so a repeated flag could carry a
// value the check never saw.
func Parse(flags *pflag.FlagSet, args []string) error {
	seen := make(map[string]bool)
	err := flags.ParseAll(args, func(flag *pflag.Flag, value string) error {
		if seen[flag.Name] {
			return fmt.Errorf("flag --%s is given more than once", flag.Name)
		}
		seen[flag.Name] = true
		return flags.Set(flag.Name, value)
	})
	if err != nil {
		return fmt.Errorf("parse command arguments: %w", err)
	}
	return nil
}
