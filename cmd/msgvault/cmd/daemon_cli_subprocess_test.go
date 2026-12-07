package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
	"time"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestHelperProcess is a cross-platform subprocess used by the classify tests.
// It re-execs the test binary rather than depending on an external shell (sh),
// which may be absent on minimal Linux images and on Windows.
func TestHelperProcess(t *testing.T) {
	if os.Getenv("GO_WANT_HELPER_PROCESS") != "1" {
		return
	}
	switch os.Getenv("GO_HELPER_MODE") {
	case "paused":
		os.Exit(ExitCodeSyncPaused)
	case "interrupted":
		os.Exit(130)
	case "exit3":
		os.Exit(3)
	case "stdout-stderr-ok":
		_, _ = fmt.Fprintln(os.Stdout, "cache build detail")
		_, _ = fmt.Fprintln(os.Stderr, "cache build warning")
		os.Exit(0)
	case "block":
		select {}
	case "wait-daemon-stop":
		// The process root of the CLI: signals and the daemon's stop request
		// both end the context every command runs under.
		os.Exit(func() int {
			ctx, stop := signal.NotifyContext(t.Context(), os.Interrupt, syscall.SIGTERM)
			defer stop()
			ctx, err := WithDaemonStop(ctx)
			if err != nil {
				return 12
			}
			if err := os.WriteFile(os.Getenv("GO_HELPER_READY_PATH"), nil, 0o600); err != nil {
				return 13
			}
			<-ctx.Done()
			return ExitCodeInterrupted
		}())
	case "spawn-blocking-child":
		child := helperProcessCommand(t.Context(), "block")
		if err := child.Start(); err != nil {
			os.Exit(10)
		}
		pidPath := os.Getenv("GO_HELPER_CHILD_PID_PATH")
		if err := os.WriteFile(pidPath, []byte(strconv.Itoa(child.Process.Pid)), 0o600); err != nil {
			_ = child.Process.Kill()
			os.Exit(11)
		}
		_ = child.Wait()
		os.Exit(0)
	default:
		os.Exit(0)
	}
}

func helperProcessCommand(ctx context.Context, mode string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=TestHelperProcess") //nolint:gosec // os.Args[0] is the test binary; args are fixed test flags.
	cmd.Env = append(os.Environ(), "GO_WANT_HELPER_PROCESS=1", "GO_HELPER_MODE="+mode)
	return cmd
}

func TestClassifyDaemonCLIWaitErrExitStatus(t *testing.T) {
	emitErr := errors.New("stream closed")
	for _, tc := range []struct {
		name, mode, command, wantError string
		emitErr                        error
		wantEvents                     []string
	}{
		{name: "other exit", mode: "exit3", command: "sync-omi", wantError: cliSubprocessExitSentinel},
		{name: "paused", mode: "paused", command: "sync-omi", wantEvents: []string{"outcome=paused"}},
		{name: "interrupted", mode: "interrupted", command: "sync-full", wantError: cliSubprocessExitSentinel, wantEvents: []string{"outcome=interrupted"}},
		{name: "interrupted other command", mode: "interrupted", command: "sync-omi", wantError: cliSubprocessExitSentinel},
		{name: "interrupted emit failure", mode: "interrupted", command: "sync-full", emitErr: emitErr},
	} {
		t.Run(tc.name, func(t *testing.T) {
			waitErr := helperProcessCommand(t.Context(), tc.mode).Run()
			require.Error(t, waitErr)
			var events []string
			got := classifyDaemonCLIWaitErr(waitErr, []string{tc.command}, func(stream, data string) error {
				if tc.emitErr != nil {
					return tc.emitErr
				}
				events = append(events, stream+"="+data)
				return nil
			})
			switch {
			case tc.emitErr != nil:
				require.ErrorIs(t, got, tc.emitErr)
			case tc.wantError != "":
				require.EqualError(t, got, tc.wantError)
			default:
				require.NoError(t, got)
			}
			assert.Equal(t, tc.wantEvents, events)
		})
	}
}

// TestClassifyDaemonCLIWaitErrSignalTerminated verifies a signal-terminated
// subprocess (which also surfaces as *exec.ExitError) stays wrapped with
// context rather than collapsing to the silent sentinel — nothing was streamed
// to the caller for a killed process. Unix-only: Windows lacks signal exits
// (TerminateProcess reports a normal exit code).
func TestClassifyDaemonCLIWaitErrSignalTerminated(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("signal-terminated exit semantics are Unix-specific")
	}
	require := require.New(t)

	cmd := helperProcessCommand(t.Context(), "block")
	require.NoError(cmd.Start(), "start blocking helper")
	require.NoError(cmd.Process.Kill(), "kill helper")
	waitErr := cmd.Wait()
	require.Error(waitErr, "killed process should error")
	var exitErr *exec.ExitError
	require.ErrorAs(waitErr, &exitErr, "want *exec.ExitError")
	require.False(exitErr.Exited(), "killed process did not exit normally")

	got := classifyDaemonCLIWaitErr(waitErr, []string{"show-deletion", "0"}, nil)
	require.Error(got, "want error")
	require.ErrorContains(got, "CLI subprocess show-deletion 0",
		"signal termination keeps context instead of the silent sentinel")
	require.ErrorIs(got, waitErr, "wraps the original wait error")
}

func TestClassifyDaemonCLIWaitErrOtherFailure(t *testing.T) {
	require := require.New(t)

	base := errors.New("fork/exec: permission denied")
	got := classifyDaemonCLIWaitErr(base, []string{"logs"}, nil)
	require.Error(got, "want error")
	require.ErrorContains(got, "CLI subprocess logs", "non-exit failures keep context")
	require.ErrorIs(got, base, "wraps the original error")
}

func TestDaemonCLIChildEnvAppliesAllowlistedEnvOverrides(t *testing.T) {
	got := daemonCLIChildEnv(
		[]string{
			"PATH=/usr/bin",
			daemonCLISubprocessEnv + "=old",
			"MSGVAULT_IMAP_PASSWORD=old-secret",
		},
		123,
		map[string]string{"MSGVAULT_IMAP_PASSWORD": "new-secret"},
	)

	assert.Equal(t, []string{
		"PATH=/usr/bin",
		daemonCLISubprocessEnv + "=" + strconv.Itoa(123),
		"MSGVAULT_IMAP_PASSWORD=new-secret",
	}, got)
}

func TestDaemonCLIChildEnvStripsUnforwardedRemoteDeleteConsent(t *testing.T) {
	base := []string{
		"PATH=/usr/bin",
		"msgvault_enable_remote_delete=1",
		"MsgVault_Enable_Remote_Delete=true",
		remoteDeleteEnvVar + "=1",
	}
	tests := []struct {
		name  string
		extra map[string]string
		want  []string
	}{
		{name: "no consent"},
		{name: "lowercase extra ignored", extra: map[string]string{"msgvault_enable_remote_delete": "1"}},
		{name: "mixed case extra ignored", extra: map[string]string{"MsgVault_Enable_Remote_Delete": "1"}},
		{name: "canonical consent", extra: map[string]string{remoteDeleteEnvVar: "1"}, want: []string{remoteDeleteEnvVar + "=1"}},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := daemonCLIChildEnv(base, 123, tt.extra)
			var equivalents []string
			for _, entry := range got {
				key, ok := splitEnvEntry(entry)
				if ok && strings.EqualFold(key, remoteDeleteEnvVar) {
					equivalents = append(equivalents, entry)
				}
			}
			assert.Equal(t, tt.want, equivalents)
		})
	}
}

func TestNewDaemonCLISubprocessCommandAppliesWorkingDirectory(t *testing.T) {
	cwd := t.TempDir()

	cmd, err := newDaemonCLISubprocessCommand(t.Context(), []string{"version"}, nil, cwd)

	require.NoError(t, err, "newDaemonCLISubprocessCommand")
	assert.Equal(t, cwd, cmd.Dir, "working directory")
}

func TestStreamDaemonCLIPipeValidUTF8Chunks(t *testing.T) {
	for _, tc := range []struct {
		value   string
		oneByte bool
	}{
		{"é", true}, {"界", true}, {"😀", true},
		{strings.Repeat("x", 32767) + "😀" + strings.Repeat("y", 32768) + "é界😀", false},
	} {
		t.Run(fmt.Sprintf("%q", tc.value[:min(len(tc.value), 8)]), func(t *testing.T) {
			var got strings.Builder
			reader := io.Reader(strings.NewReader(tc.value))
			if tc.oneByte {
				reader = iotest.OneByteReader(reader)
			}
			err := streamDaemonCLIPipe(reader, cliStreamStdout, func(label, data string) error {
				assert.Equal(t, cliStreamStdout, label)
				assert.NotEmpty(t, data)
				assert.True(t, utf8.ValidString(data), "chunk must be valid UTF-8: %q", data)
				assert.LessOrEqual(t, len(data), 32*1024)
				got.WriteString(data)
				return nil
			})
			require.NoError(t, err)
			assert.Equal(t, tc.value, got.String())
		})
	}
}

func TestStreamDaemonCLIPipeTerminalAndMalformedBytes(t *testing.T) {
	readErr := errors.New("synthetic read failure")
	for _, tc := range []struct {
		name   string
		reader io.Reader
		want   string
		err    error
	}{
		{"data with EOF", iotest.DataErrReader(strings.NewReader("é")), "é", nil},
		{"data with error", iotest.DataErrReader(io.MultiReader(strings.NewReader("界"), iotest.ErrReader(readErr))), "界", readErr},
		{"held suffix then EOF", bytes.NewReader([]byte("prefix\xe2\x82")), "prefix\uFFFD", nil},
		{"held suffix then error", io.MultiReader(bytes.NewReader([]byte("prefix\xf0\x9f")), iotest.ErrReader(readErr)), "prefix", readErr},
		{"malformed bytes", io.MultiReader(bytes.NewReader([]byte("\xe0\x80")), bytes.NewReader([]byte("\x80\xe2")), bytes.NewReader([]byte("a\xff"))), "\uFFFD\uFFFD\uFFFD\uFFFDa\uFFFD", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got bytes.Buffer
			err := streamDaemonCLIPipe(tc.reader, cliStreamStdout, func(_ string, data string) error { _, _ = got.WriteString(data); return nil })
			require.ErrorIs(t, err, tc.err)
			assert.Equal(t, tc.want, got.String())
		})
	}
}

func TestStreamDaemonCLIPipeDrainsAfterEmitFailure(t *testing.T) {
	emitErr, readErr := errors.New("emit failure"), errors.New("read failure")
	r1, r2, r3 := bytes.NewReader([]byte("first")), bytes.NewReader([]byte("second")), bytes.NewReader([]byte("third"))
	reader := io.MultiReader(r1, r2, r3, iotest.ErrReader(readErr))
	calls := 0
	err := streamDaemonCLIPipe(reader, cliStreamStderr, func(label, _ string) error {
		assert.Equal(t, cliStreamStderr, label)
		calls++
		return emitErr
	})
	require.ErrorIs(t, err, emitErr)
	assert.Equal(t, 1, calls)
	assert.Zero(t, r1.Len())
	assert.Zero(t, r2.Len())
	assert.Zero(t, r3.Len())
}

// The daemon must be able to ask a command it runs to stop, and the command
// must see that as the end of its context, so it can save its progress. On
// Windows the daemon cannot send a signal the command can handle.
func TestDaemonStopRequestEndsTheContextOfTheCommandItRuns(t *testing.T) {
	ready := filepath.Join(t.TempDir(), "ready")
	cmd := helperProcessCommand(t.Context(), "wait-daemon-stop")
	cmd.Env = append(daemonCLIChildEnv(cmd.Env, os.Getpid(), nil), "GO_HELPER_READY_PATH="+ready)
	requestStop, releaseStop, err := prepareDaemonCLIStop(cmd)
	require.NoError(t, err)
	defer releaseStop()
	require.NoError(t, cmd.Start())
	waited := false
	defer func() {
		if !waited {
			_ = cmd.Process.Kill()
			_ = cmd.Wait()
		}
	}()
	require.Eventually(t, func() bool {
		_, err := os.Stat(ready)
		return err == nil
	}, 30*time.Second, 10*time.Millisecond, "the command did not start")

	require.NoError(t, requestStop(cmd.Process))

	err = cmd.Wait()
	waited = true
	var exitErr *exec.ExitError
	require.ErrorAs(t, err, &exitErr)
	assert.Equal(t, ExitCodeInterrupted, exitErr.ExitCode())
}
