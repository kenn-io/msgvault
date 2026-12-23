//go:build unix

package main

import (
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSecondInterruptStopsDrain(t *testing.T) {
	if os.Getenv("MSGVAULT_TEST_INTERRUPT_CHILD") == "1" {
		ctx, stop := interruptContext()
		defer stop()
		require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGINT))
		<-ctx.Done()
		// The signal handler is unregistered asynchronously.
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		timeout := time.After(3 * time.Second)
		for {
			select {
			case <-ticker.C:
				require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGINT))
			case <-timeout:
				require.FailNow(t, "interrupt still intercepted")
			}
		}
	}
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSecondInterruptStopsDrain$")
	child.Env = append(os.Environ(), "MSGVAULT_TEST_INTERRUPT_CHILD=1")
	var exit *exec.ExitError
	require.ErrorAs(t, child.Run(), &exit)
	require.Equal(t, syscall.SIGINT, exit.Sys().(syscall.WaitStatus).Signal())
}
