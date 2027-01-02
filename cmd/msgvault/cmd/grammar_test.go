package cmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/cligrammar"
)

// TestCLIGrammar runs its checks in one child process, since each start of the
// test binary costs more than the checks do.
func TestCLIGrammar(t *testing.T) {
	if helpTestSubprocess(t) {
		return
	}
	for _, tc := range []struct {
		name string
		run  func(*testing.T)
	}{
		{"cligrammar canonical and legacy commands", testCLIGrammarCanonicalAndLegacyCommands},
		{"cligrammar subcommand move preserves beeper reanchor", testCLIGrammarSubcommandMovePreservesBeeperReanchor},
		{"cligrammar legacy notice goes to stderr not stdout", testCLIGrammarLegacyNoticeGoesToStderrNotStdout},
		{"cligrammar daemon forwarding sends legacy wire names", testCLIGrammarDaemonForwardingSendsLegacyWireNames},
		{"cligrammar agent delegated canonical parity", testCLIGrammarAgentDelegatedCanonicalParity},
		{"cligrammar import group validation", testCLIGrammarImportGroupValidation},
		{"commands refuse unused args", testCommandsRefuseUnusedArgs},
		{"aliases for show search and account", testAliasesForShowSearchAndAccount},
	} {
		t.Run(tc.name, tc.run)
	}
}

func testCLIGrammarCanonicalAndLegacyCommands(t *testing.T) {
	t.Helper()
	assert := assert.New(t)
	require := require.New(t)

	ensureHelpLayout(rootCmd)
	ensureSilenceUsageWrapped(rootCmd)

	for _, move := range cligrammar.Moves() {
		legacyCmd := directCommand(rootCmd, move.Legacy)
		require.NotNil(legacyCmd, "legacy command %q must remain registered", move.Legacy)
		assert.True(legacyCmd.Hidden, "legacy command %q must be hidden", move.Legacy)
		assert.Empty(legacyCmd.Deprecated, "legacy command %q must not use Cobra stdout Deprecated", move.Legacy)
		assert.Equal(move.Canonical, legacyCmd.Annotations[legacyCommandAnnotation])

		canonicalPath := strings.Fields(move.Canonical)
		canonicalCmd, rest, err := rootCmd.Find(canonicalPath)
		require.NoError(err, "find canonical %q", move.Canonical)
		assert.Empty(rest, "unexpected remaining args for %q", move.Canonical)
		assert.Equal("msgvault "+move.Canonical, canonicalCmd.CommandPath())
		assert.False(canonicalCmd.Hidden, "canonical command %q must be visible", move.Canonical)

		// Flags must match between legacy and canonical commands.
		legacyFlags := flagNames(legacyCmd.LocalNonPersistentFlags())
		canonicalFlags := flagNames(canonicalCmd.LocalNonPersistentFlags())
		assert.Equal(legacyFlags, canonicalFlags, "flags mismatch for %q -> %q", move.Legacy, move.Canonical)
	}
}

func flagNames(fs *pflag.FlagSet) []string {
	var names []string
	fs.VisitAll(func(f *pflag.Flag) {
		names = append(names, f.Name)
	})
	return names
}

func testCLIGrammarSubcommandMovePreservesBeeperReanchor(t *testing.T) {
	t.Helper()
	assert := assert.New(t)
	require := require.New(t)

	ensureHelpLayout(rootCmd)
	ensureSilenceUsageWrapped(rootCmd)

	cmd, rest, err := rootCmd.Find([]string{"source", "beeper", "sync", "reanchor"})
	require.NoError(err)
	assert.Empty(rest)
	assert.Equal("msgvault source beeper sync reanchor", cmd.CommandPath())
	assert.False(cmd.Hidden)

	wire, err := daemonCLIArgsFromCobra(cmd, nil)
	require.NoError(err)
	assert.Equal([]string{"sync-beeper", "reanchor"}, wire)

	// Legacy subcommand still works and emits stderr deprecation notice naming the canonical path.
	var stdout, stderr bytes.Buffer
	rootCmd.SetOut(&stdout)
	rootCmd.SetErr(&stderr)
	rootCmd.SetArgs([]string{"sync-beeper", "reanchor", "--help"})
	require.NoError(executeRootContext(t.Context(), rootCmd))
	assert.Contains(stderr.String(), `Command "sync-beeper reanchor" is deprecated, use 'msgvault source beeper sync reanchor' instead`)
	assert.Contains(stdout.String(), "reanchor")
}

func testCLIGrammarLegacyNoticeGoesToStderrNotStdout(t *testing.T) {
	t.Helper()
	assert := assert.New(t)
	require := require.New(t)

	ensureHelpLayout(rootCmd)
	ensureSilenceUsageWrapped(rootCmd)

	var stdout, stderr bytes.Buffer
	rootCmd.SetOut(&stdout)
	rootCmd.SetErr(&stderr)
	rootCmd.SetArgs([]string{"schema-version"})
	require.NoError(executeRootContext(t.Context(), rootCmd))
	assert.NotContains(stdout.String(), "deprecated", "stdout must stay clean for scripts and JSON")
	assert.Contains(stderr.String(), `Command "schema-version" is deprecated, use 'msgvault database version' instead`)

	stdout.Reset()
	stderr.Reset()
	rootCmd.SetArgs([]string{"database", "version"})
	require.NoError(executeRootContext(t.Context(), rootCmd))
	assert.Empty(stderr.String(), "canonical command must not emit deprecation notice")
	assert.NotEmpty(stdout.String())
}

func testCLIGrammarDaemonForwardingSendsLegacyWireNames(t *testing.T) {
	t.Helper()
	assert := assert.New(t)
	require := require.New(t)

	ensureHelpLayout(rootCmd)

	cases := []struct {
		canonical []string
		wantWire  []string
	}{
		{[]string{"source", "slack", "add"}, []string{"add-slack"}},
		{[]string{"source", "telegram", "chats"}, []string{"list-telegram-chats"}},
		{[]string{"draft", "reply"}, []string{"draft-reply"}},
		{[]string{"import", "mbox"}, []string{"import-mbox"}},
		{[]string{"deletion", "execute"}, []string{"delete-staged"}},
		{[]string{"cache", "build"}, []string{"build-cache"}},
		{[]string{"source", "feeds", "sync"}, []string{"source", "feeds", "sync"}},
	}
	for _, tc := range cases {
		cmd, rest, err := rootCmd.Find(tc.canonical)
		require.NoError(err, "%v", tc.canonical)
		require.Empty(rest, "%v", tc.canonical)
		got, err := daemonCLIArgsFromCobra(cmd, nil)
		require.NoError(err)
		assert.Equal(tc.wantWire, got, "wire args for %v", tc.canonical)
	}
}

func testCLIGrammarAgentDelegatedCanonicalParity(t *testing.T) {
	t.Helper()
	assert := assert.New(t)
	require := require.New(t)

	ensureHelpLayout(rootCmd)

	for _, path := range [][]string{
		{"show"}, {"thread", "show"},
		{"draft", "reply"}, {"draft", "compose"}, {"draft", "get"},
		{"draft", "edit"}, {"draft", "delete"}, {"draft", "recover"},
		{"archive"}, {"unarchive"}, {"search"}, {"stats"},
	} {
		cmd, rest, err := rootCmd.Find(path)
		require.NoError(err, "%v", path)
		require.Empty(rest)
		assert.True(agentDelegatedCapable(cmd), "canonical command %v must be agent-delegated capable", path)
	}

	for _, path := range [][]string{
		{"account", "list"}, {"source", "slack", "add"}, {"deletion", "execute"},
	} {
		cmd, rest, err := rootCmd.Find(path)
		require.NoError(err, "%v", path)
		require.Empty(rest)
		assert.False(agentDelegatedCapable(cmd), "owner-only command %v must not be agent-delegated capable", path)
	}
}

func testCLIGrammarImportGroupValidation(t *testing.T) {
	t.Helper()
	assert := assert.New(t)
	require := require.New(t)

	ensureHelpLayout(rootCmd)
	ensureSilenceUsageWrapped(rootCmd)

	var stdout, stderr bytes.Buffer
	rootCmd.SetOut(&stdout)
	rootCmd.SetErr(&stderr)
	rootCmd.SetArgs([]string{"import", "not-a-format"})
	err := executeRootContext(t.Context(), rootCmd)
	require.Error(err)
	assert.Equal(2, ExitCode(err))
	assert.Contains(stderr.String(), `unknown import format "not-a-format"`)
	assert.Contains(stderr.String(), "mbox")
	assert.Contains(stderr.String(), "hint: run 'msgvault import --help' for flags and examples")
}

func testCommandsRefuseUnusedArgs(t *testing.T) {
	t.Helper()
	ensureHelpLayout(rootCmd)
	ensureSilenceUsageWrapped(rootCmd)
	home := t.TempDir()
	for _, tc := range []struct{ args, want, hint string }{
		{"deduplicate alice@example.com --yes --content-hash", `"alice@example.com"`, "use --account <name>"},
		{"deduplicate --account alice bob", `"bob"`, "deduplicate --help"},
		{"deduplicate --collection work bob", `"bob"`, "deduplicate --help"},
		{"deduplicate --undo batch1 batch2", `"batch2"`, "repeat --undo <batch-id>"},
		// tui declares no Args, label list declares cobra.NoArgs, and
		// list-labels is a deprecated spelling with its own Args check.
		{"tui x", `unknown command "x" for "msgvault tui"`, ""},
		{"label list x", `unknown command "x" for "msgvault label list"`, ""},
		{"list-labels x", `unknown command "x" for "msgvault list-labels"`, ""},
		{"deletion execute a b", "accepts at most 1 arg(s), received 2", ""},
		{"help source slak", `unknown help topic "source slak"`, "msgvault --help"},
		{"help bogus", `unknown help topic "bogus"`, "msgvault --help"},
	} {
		var stdout, stderr bytes.Buffer
		rootCmd.SetOut(&stdout)
		rootCmd.SetErr(&stderr)
		rootCmd.SetArgs(append(strings.Fields(tc.args), "--home", home))
		err := executeRootContext(t.Context(), rootCmd)
		require.Error(t, err, tc.args)
		assert.Equal(t, 2, ExitCode(err), tc.args)
		assert.Empty(t, stdout.String(), tc.args)
		assert.Contains(t, stderr.String(), tc.want, tc.args)
		assert.Contains(t, stderr.String(), tc.hint, tc.args)
	}
	for _, tc := range []struct{ args, want string }{
		{"help completion bash", "msgvault completion [bash|zsh|fish|powershell]"},
		{"help deduplicate alice@example.com", "msgvault deduplicate"},
	} {
		stdout, stderr, err := runRoot(t, rootCmd, strings.Fields(tc.args)...)
		require.NoError(t, err, tc.args)
		assert.Empty(t, stderr, tc.args)
		assert.Contains(t, stdout, tc.want, tc.args)
	}
	for _, path := range []string{"source feeds add", "source feeds sync", "source caldav sync"} {
		cmd, _, err := rootCmd.Find(strings.Fields(path))
		require.NoError(t, err, path)
		assert.NoError(t, cmd.ValidateArgs([]string{"a", "b"}), path)
	}
}

func TestLauncherArgsMuesliHook(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	assert.Equal([]string{"/usr/local/bin/msgvault-muesli-hook", "source", "muesli", "hook"},
		LauncherArgs([]string{"/usr/local/bin/msgvault-muesli-hook"}))
	assert.Equal([]string{"msgvault-muesli-hook.exe", "source", "muesli", "hook"},
		LauncherArgs([]string{"msgvault-muesli-hook.exe"}))
	assert.Equal([]string{"msgvault", "version"},
		LauncherArgs([]string{"msgvault", "version"}))
}

func TestCanonicalHelpTextAvoidsDoublePrefixAndPreservesPaths(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	assert.Equal("msgvault account export-token", canonicalHelpText("msgvault account export-token"))
	assert.Equal("msgvault account export-token", canonicalHelpText("msgvault export-token"))
	assert.Equal("msgvault database migrate", canonicalHelpText("msgvault migrate"))
	assert.Equal("see /docs/cli-reference.md#add-slack and import-mbox.json",
		canonicalHelpText("see /docs/cli-reference.md#add-slack and import-mbox.json"))
	assert.Equal("--build-cache", canonicalHelpText("--build-cache"))
}

func testAliasesForShowSearchAndAccount(t *testing.T) {
	t.Helper()
	assert := assert.New(t)
	require := require.New(t)

	ensureHelpLayout(rootCmd)

	for _, tc := range []struct {
		args []string
		want string
	}{
		{[]string{"get"}, "msgvault show"},
		{[]string{"find"}, "msgvault search"},
		{[]string{"account", "ls"}, "msgvault account list"},
		{[]string{"account", "rm"}, "msgvault account remove"},
	} {
		cmd, rest, err := rootCmd.Find(tc.args)
		require.NoError(err, "%v", tc.args)
		assert.Empty(rest)
		assert.Equal(tc.want, cmd.CommandPath())
	}
}

func TestCloneCommandDefinitionCopiesAnnotationsAndSubcommands(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	parent := &cobra.Command{
		Use:         "old-cmd <arg>",
		Short:       "short",
		Annotations: map[string]string{"k": "v"},
	}
	child := &cobra.Command{Use: "sub", Short: "sub short"}
	parent.AddCommand(child)

	cloned := cloneCommandDefinition(parent, "new-cmd")
	assert.Equal("new-cmd <arg>", cloned.Use)
	assert.Equal("v", cloned.Annotations["k"])
	cloned.Annotations["k"] = "mutated"
	assert.Equal("v", parent.Annotations["k"], "cloned annotations must not alias source map")

	clonedSub := directCommand(cloned, "sub")
	require.NotNil(clonedSub)
	assert.NotSame(child, clonedSub)
}
