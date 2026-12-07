//go:build windows

package cmd

import (
	"context"
	"crypto/rand"
	"fmt"
	"os"
	"os/exec"

	"golang.org/x/sys/windows"
)

// daemonCLIStopEventEnv names the event that asks a command run by the daemon
// to stop. Windows has no signal a process can handle the way it handles
// SIGTERM: the only thing the daemon could do to a running command was end it,
// which loses the progress the command would have saved.
const daemonCLIStopEventEnv = "MSGVAULT_DAEMON_CLI_STOP_EVENT"

// prepareDaemonCLIStop returns how the daemon asks the command it is about to
// start to stop, and a function that frees what the request needs. It creates
// an event, tells the command its name, and sets the event to make the
// request. The command watches the event through WithDaemonStop.
func prepareDaemonCLIStop(cmd *exec.Cmd) (request func(*os.Process) error, release func(), err error) {
	name := `Local\msgvault-cli-stop-` + rand.Text()
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, nil, fmt.Errorf("name command stop event: %w", err)
	}
	// Manual reset, so the request stays visible to a command that starts to
	// watch after the daemon made it.
	event, err := windows.CreateEvent(nil, 1, 0, namePtr)
	if err != nil {
		return nil, nil, fmt.Errorf("create command stop event: %w", err)
	}
	cmd.Env = append(cmd.Env, daemonCLIStopEventEnv+"="+name)
	request = func(*os.Process) error {
		if err := windows.SetEvent(event); err != nil {
			return fmt.Errorf("set command stop event: %w", err)
		}
		return nil
	}
	return request, func() { _ = windows.CloseHandle(event) }, nil
}

// WithDaemonStop returns a context that ends when ctx ends or when the daemon
// that runs this command asks it to stop. A process the daemon did not start
// gets ctx back unchanged, as does a child of such a command, which inherits
// the event name but is not the command the daemon asked.
func WithDaemonStop(ctx context.Context) (context.Context, error) {
	name := os.Getenv(daemonCLIStopEventEnv)
	if name == "" || !isDaemonCLISubprocess() {
		return ctx, nil
	}
	namePtr, err := windows.UTF16PtrFromString(name)
	if err != nil {
		return nil, fmt.Errorf("name daemon stop event: %w", err)
	}
	event, err := windows.OpenEvent(windows.SYNCHRONIZE, false, namePtr)
	if err != nil {
		return nil, fmt.Errorf("open daemon stop event: %w", err)
	}
	ctx, cancel := context.WithCancel(ctx)
	// The wait cannot be interrupted, so the goroutine and the handle last
	// until the process exits.
	go func() {
		if state, err := windows.WaitForSingleObject(event, windows.INFINITE); err == nil && state == windows.WAIT_OBJECT_0 {
			cancel()
		}
	}()
	return ctx, nil
}
