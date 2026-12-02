package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kit/consolewindow"
	"go.kenn.io/msgvault/internal/api"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
)

const daemonCLISubprocessEnv = "MSGVAULT_DAEMON_CLI_PARENT_PID"
const dedupAckEnv = "MSGVAULT_DEDUP_ACK"
const dedupAckPrefix = "\x1eMSGVAULT_DEDUP_UNDO "

// ErrSyncPaused signals a sync that paused until a later run.
var ErrSyncPaused = errors.New("sync paused")

// ErrSyncInterrupted identifies a child sync interrupted while its client is connected.
var ErrSyncInterrupted = errors.New("sync interrupted")

// ExitCodeSyncPaused carries a paused outcome from the CLI child to the daemon.
const ExitCodeSyncPaused = 75

// ExitCodeInterrupted follows the shell convention for an interrupted command.
const ExitCodeInterrupted = 130

var daemonCLIExecutableResolver = os.Executable

func isDaemonCLISubprocess() bool {
	return os.Getenv(daemonCLISubprocessEnv) == strconv.Itoa(os.Getppid())
}

func isDaemonConsoleSubprocess() bool {
	return isDaemonCLISubprocess() || isDaemonBuildCacheChild()
}

func runDaemonCLISubprocessStreamWithEnv(
	ctx context.Context,
	args []string,
	env map[string]string,
	cwd string,
	emit func(stream, data string) error,
) error {
	cmd, err := newDaemonCLISubprocessCommand(ctx, args, env, cwd)
	if err != nil {
		return err
	}
	var dedupInput io.WriteCloser
	if len(args) > 0 && (args[0] == "deduplicate" || args[0] == "dedup" || args[0] == "dedupe") {
		cmd.Env = append(slices.DeleteFunc(cmd.Env, func(entry string) bool { return strings.HasPrefix(entry, dedupAckEnv+"=") }), dedupAckEnv+"=1")
		dedupInput, err = cmd.StdinPipe()
		if err != nil {
			return fmt.Errorf("open dedup subprocess input: %w", err)
		}
		defer dedupInput.Close()
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("open CLI subprocess stdout: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("open CLI subprocess stderr: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start CLI subprocess: %w", err)
	}

	var emitMu sync.Mutex
	emitLocked := func(stream, data string) error {
		if emit == nil {
			return nil
		}
		emitMu.Lock()
		defer emitMu.Unlock()
		return emit(stream, data)
	}

	streamErrCh := make(chan error, 2)
	go func() {
		if dedupInput != nil {
			streamErrCh <- streamDedupCLIPipe(stdout, dedupInput, emitLocked)
		} else {
			streamErrCh <- streamDaemonCLIPipe(stdout, cliStreamStdout, emitLocked)
		}
	}()
	go func() {
		streamErrCh <- streamDaemonCLIPipe(stderr, cliStreamStderr, emitLocked)
	}()

	firstStreamErr := <-streamErrCh
	secondStreamErr := <-streamErrCh
	waitErr := cmd.Wait()
	if firstStreamErr != nil {
		return firstStreamErr
	}
	if secondStreamErr != nil {
		return secondStreamErr
	}
	return classifyDaemonCLIWaitErr(waitErr, args, emitLocked)
}

func streamDedupCLIPipe(stdout io.Reader, input io.WriteCloser, emit func(string, string) error) error {
	r := bufio.NewReader(stdout)
	var firstErr error
	for {
		line, err := r.ReadString('\n')
		if line != "" && firstErr == nil {
			if strings.HasPrefix(line, dedupAckPrefix) {
				firstErr = emit("dedup-undo", strings.TrimPrefix(line, dedupAckPrefix))
				if firstErr == nil {
					_, firstErr = input.Write([]byte{1})
				}
				if firstErr != nil {
					_ = input.Close()
				}
			} else {
				firstErr = emit(cliStreamStdout, line)
				if firstErr != nil {
					_ = input.Close()
				}
			}
		}
		if err != nil {
			if firstErr != nil {
				return firstErr
			}
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
	}
}

// cliSubprocessExitSentinel marks a daemon CLI subprocess that ran and exited
// non-zero. It crosses the daemon→client boundary as a plain string (via the
// NDJSON error event), so both the subprocess runner and the proxy client
// match on this exact value.
const cliSubprocessExitSentinel = "msgvault: cli subprocess exited non-zero"

// classifyDaemonCLIWaitErr maps a subprocess Wait() error to what the proxy
// should report. A paused exit emits its outcome and succeeds; an interrupted
// full sync emits its outcome and fails. Other non-zero exits become the
// sentinel: their real error was already streamed to the caller's stderr, so the
// client must not print a second, redundant "CLI subprocess ...: exit status
// 1" wrapper. Any other failure (couldn't start, signal, etc.) is wrapped with
// context because nothing else surfaced it.
func classifyDaemonCLIWaitErr(waitErr error, args []string, emit func(string, string) error) error {
	if waitErr == nil {
		return nil
	}
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) && exitErr.Exited() {
		if exitErr.ExitCode() == ExitCodeInterrupted && len(args) > 0 && args[0] == "sync-full" {
			if emit != nil {
				if err := emit("outcome", "interrupted"); err != nil {
					return err
				}
			}
			return errors.New(cliSubprocessExitSentinel)
		}
		if exitErr.ExitCode() == ExitCodeSyncPaused {
			if emit != nil {
				return emit("outcome", "paused")
			}
			return nil
		}
		// A normal non-zero exit: the command ran and streamed its own error,
		// so collapse to the silent sentinel. A signal-terminated process
		// (Exited() is false, ExitCode() == -1) streamed nothing, so keep it
		// wrapped with context below.
		return errors.New(cliSubprocessExitSentinel)
	}
	return fmt.Errorf("CLI subprocess %s: %w", strings.Join(api.RedactedCLIRunArgs(args), " "), waitErr)
}

func newDaemonCLISubprocessCommand(ctx context.Context, commandArgs []string, env map[string]string, cwd string) (*exec.Cmd, error) {
	exe, err := daemonCLIExecutableResolver()
	if err != nil {
		return nil, fmt.Errorf("locate msgvault executable: %w", err)
	}
	args := globalConfigFlagArgs(optionsFromContext(ctx))
	args = append(args, "--no-log-file")
	args = append(args, commandArgs...)

	cmd := exec.CommandContext(ctx, exe, args...) //nolint:gosec // exe is os.Executable; args are internally constructed.
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.Env = daemonRuntimeChildEnv(ctx, daemonCLIChildEnv(os.Environ(), os.Getpid(), env))
	cmd.Cancel = func() error {
		if cmd.Process == nil {
			return os.ErrProcessDone
		}
		return signalDaemonProcess(cmd.Process)
	}
	cmd.WaitDelay = 30 * time.Second
	consolewindow.Hide(cmd)
	return cmd, nil
}

func daemonCLIChildEnv(base []string, parentPID int, extra map[string]string) []string {
	out := make([]string, 0, len(base)+1+len(extra))
	prefix := daemonCLISubprocessEnv + "="
	value := prefix + strconv.Itoa(parentPID)
	replaced := false
	extraReplaced := make(map[string]bool, len(extra))
	for _, entry := range base {
		if strings.HasPrefix(entry, prefix) {
			if !replaced {
				out = append(out, value)
				replaced = true
			}
			continue
		}
		if key, ok := splitEnvEntry(entry); ok {
			if strings.EqualFold(key, remoteDeleteEnvVar) {
				continue
			}
			if extraValue, exists := extra[key]; exists {
				if !extraReplaced[key] {
					out = append(out, key+"="+extraValue)
					extraReplaced[key] = true
				}
				continue
			}
		}
		out = append(out, entry)
	}
	if !replaced {
		out = append(out, value)
	}
	for _, key := range sortedEnvKeys(extra) {
		if strings.EqualFold(key, remoteDeleteEnvVar) {
			if key == remoteDeleteEnvVar {
				out = append(out, remoteDeleteEnvVar+"="+extra[key])
			}
			continue
		}
		if !extraReplaced[key] {
			out = append(out, key+"="+extra[key])
		}
	}
	return out
}

func splitEnvEntry(entry string) (string, bool) {
	key, _, ok := strings.Cut(entry, "=")
	return key, ok
}

func sortedEnvKeys(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	return keys
}

func streamDaemonCLIPipe(
	r io.Reader,
	stream string,
	emit func(stream, data string) error,
) error {
	// The decoder holds a rune split across reads until the rest arrives, so
	// every emitted chunk is valid UTF-8. Invalid bytes become U+FFFD, which
	// the NDJSON event encoder would produce anyway.
	r = transform.NewReader(r, unicode.UTF8.NewDecoder())
	buf := make([]byte, 32*1024)
	var firstErr error
	for {
		n, err := r.Read(buf)
		if n > 0 && firstErr == nil {
			if emitErr := emit(stream, string(buf[:n])); emitErr != nil {
				firstErr = emitErr
			}
		}
		if errors.Is(err, io.EOF) {
			return firstErr
		}
		if err != nil {
			if firstErr != nil {
				return firstErr
			}
			return fmt.Errorf("read CLI subprocess %s: %w", stream, err)
		}
	}
}
