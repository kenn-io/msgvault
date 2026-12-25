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

func TestCLIGrammarCanonicalAndLegacyCommands(t *testing.T) {
	if helpTestSubprocess(t) {
		return
	}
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

func TestCLIGrammarSubcommandMovePreservesBeeperReanchor(t *testing.T) {
	if helpTestSubprocess(t) {
		return
	}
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

func TestCLIGrammarLegacyNoticeGoesToStderrNotStdout(t *testing.T) {
	if helpTestSubprocess(t) {
		return
	}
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

func TestCLIGrammarDaemonForwardingSendsLegacyWireNames(t *testing.T) {
	if helpTestSubprocess(t) {
		return
	}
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

func TestCLIGrammarAgentDelegatedCanonicalParity(t *testing.T) {
	if helpTestSubprocess(t) {
		return
	}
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

func TestCLIGrammarImportGroupValidation(t *testing.T) {
	if helpTestSubprocess(t) {
		return
	}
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

func TestCommandsRefuseUnusedArgs(t *testing.T) {
	if helpTestSubprocess(t) {
		return
	}
	assert := assert.New(t)
	require := require.New(t)

	ensureHelpLayout(rootCmd)
	ensureSilenceUsageWrapped(rootCmd)

	var stdout, stderr bytes.Buffer
	rootCmd.SetOut(&stdout)
	rootCmd.SetErr(&stderr)
	rootCmd.SetArgs([]string{"deduplicate", "alice@example.com", "--yes", "--content-hash", "--home", t.TempDir()})
	err := executeRootContext(t.Context(), rootCmd)
	require.Error(err)
	assert.Equal(2, ExitCode(err))
	assert.Empty(stdout.String())
	assert.Contains(stderr.String(), `"alice@example.com"`)
	assert.Contains(stderr.String(), "--account")

	for _, scope := range []string{"--account", "--collection"} {
		stderr.Reset()
		rootCmd.SetArgs([]string{"deduplicate", scope, "alice@example.com", "bob@example.com", "--home", t.TempDir()})
		err = executeRootContext(t.Context(), rootCmd)
		require.Error(err)
		assert.Equal(2, ExitCode(err))
		assert.Contains(stderr.String(), `"bob@example.com"`)
		assert.NotContains(stderr.String(), "use --account", scope)
	}

	// One command declares no Args and the other declares cobra.NoArgs.
	for _, path := range []string{"tui", "label list"} {
		stderr.Reset()
		rootCmd.SetArgs(append(strings.Fields(path), "x", "--home", t.TempDir()))
		err = executeRootContext(t.Context(), rootCmd)
		require.Error(err)
		assert.Equal(2, ExitCode(err))
		assert.Contains(stderr.String(), `"msgvault `+path+`" takes no arguments, got "x"`)
		assert.NotContains(stderr.String(), "unknown command")
	}

	stderr.Reset()
	rootCmd.SetArgs([]string{"deduplicate", "--undo", "batch1", "batch2", "--home", t.TempDir()})
	err = executeRootContext(t.Context(), rootCmd)
	require.Error(err)
	assert.Equal(2, ExitCode(err))
	assert.Contains(stderr.String(), "repeat --undo <batch-id>")

	// A real help topic followed by an extra word.
	stdout.Reset()
	stderr.Reset()
	rootCmd.SetArgs([]string{"help", "search", "extra"})
	err = executeRootContext(t.Context(), rootCmd)
	require.Error(err)
	assert.Equal(2, ExitCode(err))
	assert.Empty(stdout.String())
	assert.Contains(stderr.String(), `unknown help topic "search extra"`)

	// Commands that take any number of words. Every other command must have a limit.
	variadic := map[string]bool{
		"chat find": true, "cli search": true, "deletion stage": true,
		"import google-chat": true, "media search": true, "multimodal search": true,
		"person search": true, "person track": true, "person untrack": true,
		"repair message": true, "search": true, "source caldav sync": true,
		"source feeds add": true, "source feeds remove": true, "source feeds sync": true,
	}
	words := []string{"a", "b", "c", "d", "e", "f"}
	var unlimited []string
	var check func(*cobra.Command)
	check = func(command *cobra.Command) {
		path := strings.TrimPrefix(command.CommandPath(), "msgvault ")
		if replacement := command.Annotations[legacyCommandAnnotation]; replacement != "" {
			path = replacement
		}
		if command.Runnable() && !isHelpOnlyGroup(command) && !variadic[path] && command.ValidateArgs(words) == nil {
			unlimited = append(unlimited, command.CommandPath())
		}
		for _, child := range command.Commands() {
			check(child)
		}
	}
	stderr.Reset()
	check(rootCmd)
	assert.Empty(unlimited, "commands that accept words they do not use")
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

func TestAliasesForShowSearchAndAccount(t *testing.T) {
	if helpTestSubprocess(t) {
		return
	}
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
