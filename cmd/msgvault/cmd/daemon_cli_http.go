package cmd

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"os"
	"sort"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cligrammar"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/importcmd"
	"go.uber.org/fx"
)

const (
	cliStreamStdout = "stdout"
	cliStreamStderr = "stderr"
)

// ErrSyncPaused signals a sync that paused until a later run.
var ErrSyncPaused = errors.New("sync paused")

// ErrSyncInterrupted identifies a sync interrupted while its client is connected.
var ErrSyncInterrupted = errors.New("sync interrupted")

// ExitCodeSyncPaused identifies a paused sync.
const ExitCodeSyncPaused = 75

// ExitCodeInterrupted follows the shell convention for an interrupted command.
const ExitCodeInterrupted = 130

// The wire value is shared with older clients. The error was already streamed.
const cliSubprocessExitSentinel = "msgvault: cli subprocess exited non-zero"

var errCLIInterrupted = errors.New(cliSubprocessExitSentinel)

func isMailImportCommand(args []string) bool {
	return len(args) > 0 && (args[0] == "import-mbox" || args[0] == "import-pst")
}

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
	err := runClientCommand(cmd.Context(), func(ctx context.Context, deps commandClient) error {
		return streamDaemonCLICommand(ctx, cmd, args, env, requiresLocalFiles, grantDecided, deps)
	}, fx.Provide(openCommandClient))
	if isMailImportCommand(args) && errors.Is(err, context.Canceled) {
		if _, reported := errors.AsType[*mailImportInterruptedError](err); !reported {
			return reportMailImportInterrupt(cmd, false)
		}
	}
	return err
}

type commandClient struct {
	fx.In

	Client *daemonclient.Client
	Info   HTTPStoreInfo
}

func streamDaemonCLICommand(ctx context.Context, cmd *cobra.Command, args []string, env map[string]string, requiresLocalFiles, grantDecided bool, deps commandClient) error {
	st, info := deps.Client, deps.Info
	mailImport := isMailImportCommand(args)
	cwd, err := daemonCLIRunCwd(info, requiresLocalFiles)
	if err != nil {
		return err
	}
	var sendFailureReported, paused, interrupted bool
	var wroteStdout bool
	var childExitCode int
	isSend := api.IsCLIRunMessageSend(args)
	stderr := &childStderr{w: cmd.ErrOrStderr()}
	runErr := st.RunCLICommand(ctx, daemonclient.CLIRunRequest{
		Args: args, Env: env, Cwd: cwd, GrantDecided: grantDecided,
		DrainOnCancel: mailImport,
	}, func(stream, data string) error {
		switch stream {
		case "outcome":
			paused = paused || data == "paused"
			interrupted = interrupted || data == "interrupted"
		case "exit_code":
			if parsed := parseStreamExitCode(data); parsed > 0 {
				childExitCode = parsed
			}
		case cliStreamStdout:
			wroteStdout = wroteStdout || data != ""
			if _, err := fmt.Fprint(cmd.OutOrStdout(), data); err != nil {
				return fmt.Errorf("write CLI stdout: %w", err)
			}
		case cliStreamStderr:
			if _, err := fmt.Fprint(stderr, data); err != nil {
				return fmt.Errorf("write CLI stderr: %w", err)
			}
			sendFailureReported = isSend && data != ""
		}
		return nil
	})
	if mailImport && (interrupted || errors.Is(runErr, context.Canceled)) {
		return reportMailImportInterrupt(cmd, interrupted && wroteStdout)
	}
	if runErr != nil && sendFailureReported {
		// Message send stderr already contains the structured failure result or fixed code.
		cmd.SilenceErrors = true
	}
	if runErr == nil && !paused && manualSyncCLICommand(args) {
		reportCLISyncFinished(cmd, st)
	}
	return daemonCLIResultWithExit(cmd, stderr, runErr, childExitCode)
}

func parseStreamExitCode(data string) int {
	if parsed, err := strconv.Atoi(strings.TrimSpace(data)); err == nil && parsed > 0 && parsed <= 255 {
		return parsed
	}
	return 0
}

func daemonCLIResultWithExit(cmd *cobra.Command, stderr *childStderr, runErr error, exitCode int) error {
	if runErr == nil {
		return nil
	}
	if strings.Contains(runErr.Error(), cliSubprocessExitSentinel) {
		// The daemon subprocess already streamed its real error to our
		// stderr and exited non-zero. Propagate a non-zero exit without
		// letting cobra print a second, redundant error line.
		cmd.SilenceErrors = true
		if exitCode <= 0 && stderr != nil {
			exitCode = stderrJSONExitCode(stderr.tail)
		}
		return proxiedChildError{stderr: stderr, exitCode: exitCode}
	}
	if exitCode > 0 && exitCode <= 255 {
		return daemonStreamExitError{err: runErr, exitCode: exitCode}
	}
	return runErr
}

// daemonStreamExitError preserves a daemon-streamed exit code alongside the
// original daemon error message when the daemon ran an in-process command
// handler (rather than a subprocess whose stderr was already printed).
type daemonStreamExitError struct {
	err      error
	exitCode int
}

func (e daemonStreamExitError) Error() string { return e.err.Error() }

func (e daemonStreamExitError) Unwrap() error { return e.err }

func (e daemonStreamExitError) ExitCode() int { return e.exitCode }

func stderrJSONExitCode(tail []byte) int {
	trimmed := bytes.TrimSpace(tail)
	if len(trimmed) == 0 {
		return 0
	}
	if idx := bytes.LastIndexByte(trimmed, '\n'); idx >= 0 {
		trimmed = bytes.TrimSpace(trimmed[idx+1:])
	}
	var payload struct {
		Error cliErrorRecord `json:"error"`
	}
	if err := json.Unmarshal(trimmed, &payload); err != nil {
		return 0
	}
	if payload.Error.ExitCode > 0 && payload.Error.ExitCode <= 255 {
		return payload.Error.ExitCode
	}
	return 0
}

func reportMailImportInterrupt(cmd *cobra.Command, reported bool) error {
	if !reported {
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), importcmd.MailInterrupted)
	}
	return &mailImportInterruptedError{}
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
// streamed and its exit code, so the parent preserves the child's exit status
// and can tell which errors the child already showed.
type proxiedChildError struct {
	stderr   *childStderr
	exitCode int
}

func (e proxiedChildError) Error() string { return errCLISubprocessProxied.Error() }

func (e proxiedChildError) Unwrap() error { return errCLISubprocessProxied }

func (e proxiedChildError) ExitCode() int { return e.exitCode }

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
