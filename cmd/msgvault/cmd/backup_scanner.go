package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"go.kenn.io/kit/consolewindow"
	"golang.org/x/text/encoding/unicode"
	"golang.org/x/text/transform"
)

const backupScannerEnv = "MSGVAULT_BACKUP_SCANNER_PARENT_PID"

func isBackupScanner() bool {
	return os.Getenv(backupScannerEnv) == strconv.Itoa(os.Getppid())
}

func isDaemonConsoleSubprocess() bool {
	return isBackupScanner() || isDaemonBuildCacheChild()
}

func runBackupScanner(
	ctx context.Context,
	args []string,
	cwd string,
	emit func(stream, data string) error,
) error {
	cmd, err := newBackupScanner(ctx, args, cwd)
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("open backup scanner stdout: %w", err)
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return fmt.Errorf("open backup scanner stderr: %w", err)
	}
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start backup scanner: %w", err)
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
		streamErrCh <- streamBackupPipe(stdout, cliStreamStdout, emitLocked)
	}()
	go func() {
		streamErrCh <- streamBackupPipe(stderr, cliStreamStderr, emitLocked)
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
	var exitErr *exec.ExitError
	if errors.As(waitErr, &exitErr) && exitErr.Exited() {
		return errors.New(cliSubprocessExitSentinel)
	}
	if waitErr != nil {
		return fmt.Errorf("backup scanner: %w", waitErr)
	}
	return nil
}

// Kit backup/create.go:329 (acquireScanSession) opens the live SQLite file
// outside SQLite. Closing that descriptor in the daemon can drop its POSIX
// record locks on the same inode, so only the scanner process may do it.
func newBackupScanner(ctx context.Context, flags []string, cwd string) (*exec.Cmd, error) {
	exe, err := daemonCLIExecutableResolver()
	if err != nil {
		return nil, fmt.Errorf("locate msgvault executable: %w", err)
	}
	args := globalConfigFlagArgs(optionsFromContext(ctx))
	args = append(args, "--no-log-file", "backup", "create")
	args = append(args, flags...)

	cmd := exec.CommandContext(ctx, exe, args...) //nolint:gosec // exe is os.Executable; args are internally constructed.
	if cwd != "" {
		cmd.Dir = cwd
	}
	cmd.Env = daemonRuntimeChildEnv(ctx, append(os.Environ(), backupScannerEnv+"="+strconv.Itoa(os.Getpid())))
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

func streamBackupPipe(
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
			return fmt.Errorf("read backup scanner %s: %w", stream, err)
		}
	}
}
