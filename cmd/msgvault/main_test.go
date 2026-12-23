//go:build unix

package main

import (
	"fmt"
	"os"
	"os/exec"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSecondInterruptStopsDrain(t *testing.T) {
	const canceled = "first interrupt canceled context"
	if os.Getenv("MSGVAULT_TEST_INTERRUPT_CHILD") == "1" {
		ctx, stop := interruptContext()
		defer stop()
		require.NoError(t, syscall.Kill(os.Getpid(), syscall.SIGINT))
		<-ctx.Done()
		fmt.Println(canceled)
		repeatInterrupt(t)
	}
	child := exec.CommandContext(t.Context(), os.Args[0], "-test.run=^TestSecondInterruptStopsDrain$") //nolint:gosec // Run this test binary with fixed arguments.
	child.Env = append(os.Environ(), "MSGVAULT_TEST_INTERRUPT_CHILD=1")
	output, err := child.CombinedOutput()
	var exit *exec.ExitError
	require.ErrorAs(t, err, &exit)
	status, ok := exit.Sys().(syscall.WaitStatus)
	require.True(t, ok)
	require.Equal(t, syscall.SIGINT, status.Signal())
	require.Contains(t, string(output), canceled)
}

// The signal handler is unregistered asynchronously.
func repeatInterrupt(t *testing.T) {
	t.Helper()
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
