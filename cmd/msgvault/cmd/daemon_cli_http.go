package cmd

import (
	"bytes"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"sort"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cligrammar"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/daemonclient"
)

const (
	cliStreamStdout = "stdout"
	cliStreamStderr = "stderr"
)

func runDaemonCLICommandHTTPFromCobra(cmd *cobra.Command, args []string) error {
	return runDaemonCLICommandHTTPFromCobraWithEnv(cmd, args, nil)
}

func runDaemonCLICommandHTTPFromCobraWithEnv(cmd *cobra.Command, args []string, env map[string]string) error {
	runArgs, err := daemonCLIArgsFromCobra(cmd, args)
	if err != nil {
		return err
	}
	return runDaemonCLICommandHTTPWithEnv(cmd, runArgs, env, false, false)
}

func runDaemonCLICommandHTTPFromCobraWithGrantDecision(
	cmd *cobra.Command,
	args []string,
	grantDecided bool,
) error {
	runArgs, err := daemonCLIArgsFromCobra(cmd, args)
	if err != nil {
		return err
	}
	return runDaemonCLICommandHTTPWithEnv(cmd, runArgs, nil, false, grantDecided)
}

func runDaemonCLICommandHTTPFromCobraWithLocalFiles(cmd *cobra.Command, args []string) error {
	runArgs, err := daemonCLIArgsFromCobra(cmd, args)
	if err != nil {
		return err
	}
	return runDaemonCLICommandHTTPWithEnv(cmd, runArgs, nil, true, false)
}

func runDaemonCLICommandHTTPWithEnv(
	cmd *cobra.Command,
	args []string,
	env map[string]string,
	requiresLocalFiles bool,
	grantDecided bool,
) error {
	st, info, err := OpenHTTPStore(cmd.Context())
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()

	cwd, err := daemonCLIRunCwd(info, requiresLocalFiles)
	if err != nil {
		return err
	}
	if api.IsCLIRunDraftCreate(args) || api.IsCLIRunDraftLifecycle(args) || api.IsCLIRunDraftSendAs(args) {
		cwd = ""
	}

	var draftFailureReported, paused bool
	isDraft := api.IsCLIRunDraftCreate(args) || api.IsCLIRunDraftLifecycle(args) || api.IsCLIRunDraftSendAs(args)
	stderr := &childStderr{w: cmd.ErrOrStderr()}
	runErr := st.RunCLICommand(cmd.Context(), daemonclient.CLIRunRequest{
		Args: args, Env: env, Cwd: cwd, GrantDecided: grantDecided,
	}, func(stream, data string) error {
		switch stream {
		case "outcome":
			paused = paused || data == "paused"
		case cliStreamStdout:
			if _, err := fmt.Fprint(cmd.OutOrStdout(), data); err != nil {
				return fmt.Errorf("write CLI stdout: %w", err)
			}
		case cliStreamStderr:
			if _, err := fmt.Fprint(stderr, data); err != nil {
				return fmt.Errorf("write CLI stderr: %w", err)
			}
			draftFailureReported = isDraft && data != ""
		}
		return nil
	})
	if runErr != nil && draftFailureReported {
		// Draft stderr already contains the structured failure result or fixed code.
		cmd.SilenceErrors = true
	}
	if runErr != nil && strings.Contains(runErr.Error(), cliSubprocessExitSentinel) {
		// The daemon subprocess already streamed its real error to our
		// stderr and exited non-zero. Propagate a non-zero exit without
		// letting cobra print a second, redundant error line.
		cmd.SilenceErrors = true
		return proxiedChildError{stderr: stderr, code: ExitCode(runErr)}
	}
	if runErr == nil && !paused && manualSyncCLICommand(args) {
		reportCLISyncFinished(cmd, st)
	}
	return runErr
}

// errCLISubprocessProxied signals that a daemon-proxied CLI subprocess ran and
// failed. The real error was already shown to the user via streamed stderr, so
// callers exit non-zero without printing anything further.
var errCLISubprocessProxied = errors.New("cli subprocess failed")

// childStderrTail bounds the proxied child stderr kept in memory. The child
// prints its final error last, so the tail holds it.
const childStderrTail = 64 << 10

// childStderr forwards a proxied child's stderr and keeps its tail.
type childStderr struct {
	w    io.Writer
	tail []byte
}

func (s *childStderr) Write(p []byte) (int, error) {
	s.tail = append(s.tail, p...)
	if over := len(s.tail) - childStderrTail; over > 0 {
		s.tail = s.tail[over:]
	}
	return s.w.Write(p)
}

// proxiedChildError is errCLISubprocessProxied plus the stderr the child
// streamed, so the parent can tell which errors the child already showed.
type proxiedChildError struct {
	stderr *childStderr
	code   int
}

func (e proxiedChildError) ExitCode() int {
	if e.code > 0 {
		return e.code
	}
	return 1
}

func (e proxiedChildError) alreadyReported() bool {
	if e.stderr == nil {
		return false
	}
	lines := strings.Split(strings.TrimSpace(string(e.stderr.tail)), "\n")
	if len(lines) == 0 {
		return false
	}
	last := strings.TrimSpace(lines[len(lines)-1])
	var record struct {
		Error struct {
			Code     string `json:"code"`
			Message  string `json:"message"`
			Hint     string `json:"hint"`
			ExitCode int    `json:"exit_code"`
		} `json:"error"`
	}
	if json.Unmarshal([]byte(last), &record) == nil && record.Error.Code != "" && record.Error.Hint != "" && record.Error.ExitCode > 0 {
		return true
	}
	if strings.HasPrefix(last, "hint:") {
		for _, line := range slices.Backward(lines[:len(lines)-1]) {
			if strings.HasPrefix(line, "Error:") {
				return true
			}
		}
	}
	return false
}

// legacyMessage finds the final human diagnostic from a pre-hint daemon.
func (e proxiedChildError) legacyMessage() string {
	if e.stderr == nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(e.stderr.tail)), "\n")
	for _, line := range slices.Backward(lines) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "time=") && strings.Contains(line, `msg="msgvault exit"`) {
			continue
		}
		if message, ok := strings.CutPrefix(line, "Error: "); ok {
			return message
		}
		return ""
	}
	return ""
}

func (e proxiedChildError) Error() string { return errCLISubprocessProxied.Error() }

func (e proxiedChildError) Unwrap() error { return errCLISubprocessProxied }

// reported reports whether the child's streamed stderr named err's setting.
// It matches only the text before the first ": ", which names the setting,
// because an older daemon's child may word the cause differently.
func (e proxiedChildError) reported(err error) bool {
	setting, _, _ := strings.Cut(err.Error(), ": ")
	return bytes.Contains(e.stderr.tail, []byte(setting))
}

func daemonCLIRunCwd(info HTTPStoreInfo, requiresLocalFiles bool) (string, error) {
	if info.Kind != HTTPStoreLocalDaemon {
		if requiresLocalFiles {
			return "", errors.New("this command uses local files and cannot run through a configured remote daemon; run it on the daemon host with --local")
		}
		return "", nil
	}
	cwd, err := os.Getwd()
	if err != nil {
		return "", fmt.Errorf("get current directory: %w", err)
	}
	return cwd, nil
}

func daemonCLIArgsFromCobra(cmd *cobra.Command, args []string) ([]string, error) {
	return cobraCommandArgs(cmd, args, false)
}

func cobraCommandArgs(cmd *cobra.Command, args []string, includeRoot bool) ([]string, error) {
	if cmd == nil {
		return nil, errors.New("missing command")
	}
	var runArgs []string
	if includeRoot {
		cmd.Root().PersistentFlags().VisitAll(func(flag *pflag.Flag) {
			if flag.Changed {
				runArgs = appendDaemonCLIFlag(runArgs, flag)
			}
		})
	}
	cmdPath := daemonCLICommandPath(cmd)
	if !includeRoot {
		cmdPath = cligrammar.Legacy(cmdPath)
	}
	runArgs = append(runArgs, cmdPath...)

	flags := make([]*pflag.Flag, 0)
	cmd.Flags().Visit(func(flag *pflag.Flag) {
		if !flag.Changed {
			return
		}
		if flag.Name == addAccountGrantDecidedFlag {
			return
		}
		if includeRoot && isRootPersistentFlag(cmd, flag) {
			return
		}
		// Forwarding strips root persistent flags except the logging flags,
		// because the daemon re-resolves configuration from its own
		// environment. The logging flags express per-invocation intent, so
		// an explicit `msgvault --log-level debug <cmd>` reaches the
		// daemon-spawned CLI subprocess.
		if !includeRoot && isRootPersistentFlag(cmd, flag) && !clirun.IsLoggingFlag(flag.Name) {
			return
		}
		flags = append(flags, flag)
	})
	sort.Slice(flags, func(i, j int) bool {
		return flags[i].Name < flags[j].Name
	})
	for _, flag := range flags {
		runArgs = appendDaemonCLIFlag(runArgs, flag)
	}

	if n := cmd.ArgsLenAtDash(); n >= 0 {
		runArgs = append(append(runArgs, args[:n]...), "--")
		args = args[n:]
	}
	runArgs = append(runArgs, args...)
	return runArgs, nil
}

func daemonCLICommandPath(cmd *cobra.Command) []string {
	if !cmd.HasParent() {
		return []string{cmd.Name()}
	}
	var parts []string
	for c := cmd; c != nil && c.HasParent(); c = c.Parent() {
		parts = append(parts, c.Name())
	}
	for i, j := 0, len(parts)-1; i < j; i, j = i+1, j-1 {
		parts[i], parts[j] = parts[j], parts[i]
	}
	return parts
}

func isRootPersistentFlag(cmd *cobra.Command, flag *pflag.Flag) bool {
	if cmd == nil || flag == nil || cmd.Root() == nil {
		return false
	}
	return cmd.Root().PersistentFlags().Lookup(flag.Name) != nil
}

func appendDaemonCLIFlag(args []string, flag *pflag.Flag) []string {
	name := "--" + flag.Name
	if flag.Value.Type() == "bool" {
		if flag.Value.String() == "true" {
			return append(args, name)
		}
		return append(args, name+"="+flag.Value.String())
	}
	if sliceValue, ok := flag.Value.(pflag.SliceValue); ok {
		values := sliceValue.GetSlice()
		if len(values) == 0 {
			return append(args, name+"=")
		}
		for _, value := range values {
			args = append(args, name+"="+value)
		}
		return args
	}
	return append(args, name+"="+flag.Value.String())
}
