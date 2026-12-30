package cmd

import (
	"bytes"
	"flag"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var updateGolden = flag.Bool("update", false, "Update CLI help golden files")

// Help mutates Cobra's registered tree. Isolate the real registry so tests
// that attach global commands to their own roots do not inherit our groups,
// wrappers, parent pointers, parsed help flags, or output writers.
func helpTestSubprocess(t *testing.T) bool {
	t.Helper()
	requirements := require.New(t)
	if os.Getenv("MSGVAULT_HELP_TEST") == t.Name() {
		return false
	}
	executable, err := os.Executable()
	requirements.NoError(err)
	args := []string{"-test.run=^" + regexp.QuoteMeta(t.Name()) + "$", "-test.count=1"}
	if *updateGolden {
		args = append(args, "-update")
	}
	command := exec.CommandContext(t.Context(), executable, args...)
	command.Env = append(os.Environ(), "MSGVAULT_HELP_TEST="+t.Name(), "MSGVAULT_HOME="+t.TempDir())
	output, err := command.CombinedOutput()
	requirements.NoError(err, "%s", output)
	return true
}

func walkVisibleHelp(command *cobra.Command, visit func(*cobra.Command)) {
	if command.Hidden || command.Deprecated != "" || command.Name() == "help" ||
		command.Name() == "completion" || command.Name() == embeddingsOptimizeWorkerName {
		return
	}
	visit(command)
	for _, child := range command.Commands() {
		walkVisibleHelp(child, visit)
	}
}

func helpPath(command *cobra.Command) string {
	return strings.TrimSpace(strings.TrimPrefix(command.CommandPath(), "msgvault"))
}

// TestHelpLayout runs its checks in one child process, since each start of the
// test binary costs more than the checks do.
func TestHelpLayout(t *testing.T) {
	if helpTestSubprocess(t) {
		return
	}
	for _, tc := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"help layout groups top level commands", testHelpLayoutGroupsTopLevelCommands},
		{"group command rejects unknown subcommand", testGroupCommandRejectsUnknownSubcommand},
		{"agent delegated group help bypasses capability gate", testAgentDelegatedGroupHelpBypassesCapabilityGate},
		{"root help golden", testRootHelpGolden},
		{"subcommand help has compact global flags", testSubcommandHelpHasCompactGlobalFlags},
		{"subcommand help describes parent group flags", testSubcommandHelpDescribesParentGroupFlags},
	} {
		t.Run(tc.name, tc.run)
	}
}

func testHelpLayoutGroupsTopLevelCommands(t *testing.T) {
	t.Helper()
	assertions := assert.New(t)
	requirements := require.New(t)

	ensureHelpLayout(rootCmd)
	ensureHelpLayout(rootCmd) // Repeated enrollment must not duplicate groups or wrap handlers.
	assertions.Len(rootCmd.Groups(), 10)
	completion, _, err := rootCmd.Find([]string{"completion"})
	requirements.NoError(err)
	assertions.Equal("ops", completion.GroupID, "app-provided completion must be grouped too")
	groups := make(map[string]bool)
	for _, group := range rootCmd.Groups() {
		groups[group.ID] = true
	}
	for _, command := range rootCmd.Commands() {
		if !command.IsAvailableCommand() {
			continue
		}
		assertions.True(groups[command.GroupID], "top-level command %s must choose a registered group", command.Name())
	}
}

func testGroupCommandRejectsUnknownSubcommand(t *testing.T) {
	t.Helper()
	assertions := assert.New(t)
	requirements := require.New(t)

	ensureHelpLayout(rootCmd)
	groupPaths := [][]string{}
	walkVisibleHelp(rootCmd, func(command *cobra.Command) {
		if command != rootCmd && command.HasSubCommands() &&
			(!command.Runnable() || isHelpOnlyGroup(command)) {
			groupPaths = append(groupPaths, strings.Fields(helpPath(command)))
		}
	})
	requirements.NotEmpty(groupPaths)
	for _, path := range groupPaths {
		t.Run(strings.Join(path, " "), func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)

			for _, unknown := range []bool{true, false} {
				home := filepath.Join(t.TempDir(), "untouched")
				var output bytes.Buffer
				rootCmd.SetOut(&output)
				rootCmd.SetErr(&output)
				args := append([]string{"--config", filepath.Join(t.TempDir(), "invalid.toml"), "--home", home}, path...)
				requirements.NoError(os.WriteFile(args[1], []byte("invalid = ["), 0o600))
				if unknown {
					args = append(args, "bogus-subcmd")
				}
				rootCmd.SetArgs(args)
				err := executeRootContext(t.Context(), rootCmd)
				if unknown {
					requirements.ErrorContains(err, `unknown command "bogus-subcmd"`)
					assertions.NotContains(output.String(), "Usage:")
					assertions.Contains(output.String(), "hint:")
				} else {
					requirements.NoError(err)
					assertions.Contains(output.String(), "Usage:")
					assertions.NotContains(output.String(), "[flags]\n  "+"msgvault "+strings.Join(path, " ")+" [command]")
				}
				_, err = os.Stat(home)
				assertions.ErrorIs(err, os.ErrNotExist, "group help must not create the archive")
			}
		})
	}
	var output bytes.Buffer
	rootCmd.SetOut(&output)
	rootCmd.SetErr(&output)
	rootCmd.SetArgs([]string{"person", "proomte"})
	requirements.ErrorContains(executeRootContext(t.Context(), rootCmd), "Did you mean this?")
	assertions.Contains(output.String(), "promote")
}

// Group help reads nothing, so agent-delegated mode prints it like owner mode
// while still refusing the group's commands that agents may not run.
func testAgentDelegatedGroupHelpBypassesCapabilityGate(t *testing.T) {
	t.Helper()
	requirements := require.New(t)

	ensureHelpLayout(rootCmd)
	tokenFile := filepath.Join(t.TempDir(), "agent-token")
	requirements.NoError(os.WriteFile(tokenFile, []byte("synthetic-token\n"), 0o600))
	for _, test := range []struct {
		name     string
		args     []string
		wantErr  string
		wantExit int
	}{
		{name: "bare group", args: []string{"person"}},
		{name: "unknown subcommand", args: []string{"person", "proomte"}, wantErr: `unknown command "proomte"`, wantExit: 2},
		{name: "gated subcommand", args: []string{"person", "list"}, wantErr: "person list is not available in agent-delegated mode", wantExit: 7},
	} {
		t.Run(test.name, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)

			var output bytes.Buffer
			rootCmd.SetOut(&output)
			rootCmd.SetErr(&output)
			rootCmd.SetArgs(append([]string{"--agent-url", "http://127.0.0.1:9", "--agent-token-file", tokenFile}, test.args...))
			err := executeRootContext(t.Context(), rootCmd)
			if test.wantErr == "" {
				requirements.NoError(err)
				assertions.Contains(output.String(), "msgvault person [command]")
			} else {
				requirements.ErrorContains(err, test.wantErr)
				assertions.Equal(test.wantExit, ExitCode(err))
			}
		})
	}
}

func testRootHelpGolden(t *testing.T) {
	t.Helper()
	assertions := assert.New(t)
	requirements := require.New(t)

	ensureHelpLayout(rootCmd)
	var output bytes.Buffer
	rootCmd.SetOut(&output)
	rootCmd.SetErr(&output)
	rootCmd.SetArgs([]string{"--help"})
	requirements.NoError(executeRootContext(t.Context(), rootCmd))
	file := "testdata/help/root.golden"
	if *updateGolden {
		requirements.NoError(os.MkdirAll(filepath.Dir(file), 0o755))
		requirements.NoError(os.WriteFile(file, output.Bytes(), 0o644))
	}
	want, err := os.ReadFile(file)
	requirements.NoError(err)
	expected := strings.ReplaceAll(string(want), "\r\n", "\n")
	actual := strings.ReplaceAll(output.String(), "\r\n", "\n")
	assertions.Equal(expected, actual)
	_, startHere, found := strings.Cut(actual, "Start here:\n")
	requirements.True(found, "root help must contain the Start here section")
	startHere, _, found = strings.Cut(startHere, "\nOutput:\n")
	requirements.True(found, "root help must contain the Output section after Start here")
	assertions.LessOrEqual(len(startHere), 350, "shorten Start here examples if they exceed the help budget")
	first, _, _ := strings.Cut(output.String(), "\n")
	assertions.Equal(`Agents: find the right command with: msgvault cli search "<what you want to do>"`, first)
	command, rest, err := rootCmd.Find([]string{"cli", "search"})
	requirements.NoError(err)
	assertions.Empty(rest)
	assertions.Equal("msgvault cli search", command.CommandPath())
	assertions.True(command.Runnable())
	assertions.Contains(output.String(), "Start here:")
	assertions.NotContains(output.String(), "/home/")
	assertions.NotContains(output.String(), "/Users/")
}

func testSubcommandHelpHasCompactGlobalFlags(t *testing.T) {
	t.Helper()
	assertions := assert.New(t)
	requirements := require.New(t)

	ensureHelpLayout(rootCmd)
	var output bytes.Buffer
	rootCmd.SetOut(&output)
	rootCmd.SetErr(&output)
	rootCmd.SetArgs([]string{"account", "list", "--help"})
	requirements.NoError(executeRootContext(t.Context(), rootCmd))
	assertions.Contains(output.String(), "Examples:\n  msgvault account list --json\n")
	assertions.Contains(output.String(), "Global Flags: --")
	assertions.NotContains(output.String(), "--log-sql-slow-ms int")
	assertions.Contains(output.String(), "see 'msgvault --help'")
	assertions.NotContains(output.String(), "Inherited Flags:")
}

// Root help documents only root flags, so flags a parent group defines, such
// as calendar's required --account, must keep their descriptions.
func testSubcommandHelpDescribesParentGroupFlags(t *testing.T) {
	t.Helper()
	assertions := assert.New(t)
	requirements := require.New(t)

	ensureHelpLayout(rootCmd)
	var output bytes.Buffer
	rootCmd.SetOut(&output)
	rootCmd.SetErr(&output)
	rootCmd.SetArgs([]string{"calendar", "create", "--help"})
	requirements.NoError(executeRootContext(t.Context(), rootCmd))
	inherited, global, found := strings.Cut(output.String(), "Global Flags: ")
	requirements.True(found, "%s", output.String())
	_, inherited, found = strings.Cut(inherited, "Inherited Flags:\n")
	requirements.True(found, "%s", output.String())
	assertions.Contains(inherited, "--account string")
	assertions.Contains(inherited, "configured calendar source name or OAuth account (required)")
	assertions.Contains(inherited, "--json")
	global, _, _ = strings.Cut(global, "\n")
	assertions.NotContains(global, "--account")
	assertions.NotContains(global, "--json")
	assertions.Contains(global, "-v/--verbose")
}

func TestInheritedHelpFlagsPreserveVisibilityAndOverrides(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)

	root := &cobra.Command{Use: "msgvault"}
	root.PersistentFlags().BoolP("verbose", "v", false, "logging")
	root.PersistentFlags().Bool("hidden", false, "hidden")
	requirements.NoError(root.PersistentFlags().MarkHidden("hidden"))
	root.PersistentFlags().String("scope", "root", "root scope")
	root.PersistentFlags().String("config", "", "config file")
	group := &cobra.Command{Use: "group"}
	group.PersistentFlags().Bool("json", false, "structured output")
	group.PersistentFlags().Bool("group-hidden", false, "hidden group flag")
	requirements.NoError(group.PersistentFlags().MarkHidden("group-hidden"))
	group.PersistentFlags().Bool("verbose", false, "group verbosity")
	child := &cobra.Command{Use: "child", Run: func(*cobra.Command, []string) {}}
	child.Flags().String("scope", "local", "local override")
	root.AddCommand(group)
	group.AddCommand(child)
	child.SetUsageTemplate(compactHelpUsageTemplate)
	// This test can run alone; template functions are normally enrolled at root execution.
	registerHelpTemplateFunctions()
	var output bytes.Buffer
	child.SetOut(&output)
	child.SetErr(&output)
	requirements.NoError(child.Help())
	assertions.Contains(output.String(), "--scope string")
	assertions.Contains(output.String(), "Inherited Flags:\n      --json[=true|false]      structured output\n      --verbose[=true|false]   group verbosity\n")
	assertions.Contains(output.String(), "Global Flags: --config (see 'msgvault --help')")
	assertions.NotContains(output.String(), "hidden")
}
