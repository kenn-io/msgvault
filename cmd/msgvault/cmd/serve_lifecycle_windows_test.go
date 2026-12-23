//go:build windows

package cmd

import (
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/windows"
)

const suspendedProcessObservationBudget = 500 * time.Millisecond

func TestWindowsBackgroundRestartSurvivesDaemonExit(t *testing.T) {
	const markerEnv = "GO_HELPER_RESTART_MARKER"
	if marker := os.Getenv(markerEnv); marker != "" {
		if os.Getenv("GO_HELPER_REPLACEMENT") == "1" {
			require.Eventually(t, func() bool {
				_, err := os.Stat(marker + ".exited")
				return err == nil
			}, serveLifecycleTestTimeout, 25*time.Millisecond)
			require.NoError(t, os.WriteFile(marker, nil, 0o600))
			return
		}
		// TestMain removes this process's temp directory on exit.
		t.Setenv("GOTMPDIR", filepath.Dir(marker))
		t.Setenv(serveBackgroundChildEnv, "1")
		require.NoError(t, reexecServe(t.Context(), os.Args, append(os.Environ(), "GO_HELPER_REPLACEMENT=1")))
		return
	}

	marker := filepath.Join(t.TempDir(), "restarted")
	child := newServeBackgroundCommandForRun(os.Args[0], "-test.run=^TestWindowsBackgroundRestartSurvivesDaemonExit$")
	child.Env = append(os.Environ(), markerEnv+"="+marker)
	proc, err := launchBackgroundServe(child)
	require.NoError(t, err)
	require.NoError(t, proc.releaseProcessTree())
	require.NoError(t, <-proc.Wait)
	require.NoError(t, os.WriteFile(marker+".exited", nil, 0o600))
	require.Eventually(t, func() bool {
		_, err := os.Stat(marker)
		return err == nil
	}, serveLifecycleTestTimeout, 25*time.Millisecond)
}

func TestWindowsBackgroundProcessDoesNotRunBeforeJobAttachment(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	pidPath := filepath.Join(t.TempDir(), "child.pid")
	cmd := helperProcessCommand(t.Context(), "spawn-blocking-child")
	cmd.Env = append(cmd.Env, "GO_HELPER_CHILD_PID_PATH="+pidPath)
	commandConfig, err := configureServeBackgroundCommand(cmd)
	require.NoError(err, "configure process tree")
	tree := commandConfig.ProcessTree
	require.NotNil(tree, "Windows background daemon must own a process tree")
	require.NoError(cmd.Start(), "start suspended parent helper")
	t.Cleanup(func() {
		_ = tree.Terminate()
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = tree.Close()
	})

	assert.Never(func() bool {
		_, statErr := os.Stat(pidPath)
		return statErr == nil || !errors.Is(statErr, os.ErrNotExist)
	}, suspendedProcessObservationBudget, 10*time.Millisecond,
		"daemon work must not begin before Job Object attachment")

	require.NoError(tree.Attach(cmd.Process), "attach and resume parent helper")
	require.Eventually(func() bool {
		_, statErr := os.Stat(pidPath)
		return statErr == nil
	}, serveLifecycleTestTimeout, 25*time.Millisecond, "blocking child PID")
}

func TestStopBackgroundServeStartupTerminatesWindowsProcessTree(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	pidPath := filepath.Join(t.TempDir(), "child.pid")
	cmd := helperProcessCommand(t.Context(), "spawn-blocking-child")
	cmd.Env = append(cmd.Env, "GO_HELPER_CHILD_PID_PATH="+pidPath)
	commandConfig, err := configureServeBackgroundCommand(cmd)
	require.NoError(err, "configure process tree")
	tree := commandConfig.ProcessTree
	require.NotNil(tree, "Windows background daemon must own a process tree")
	require.NoError(cmd.Start(), "start parent helper")
	t.Cleanup(func() {
		_ = tree.Terminate()
		_ = tree.Close()
		_ = cmd.Process.Kill()
	})
	require.NoError(tree.Attach(cmd.Process), "attach parent helper to job")

	var childPID int
	require.Eventually(func() bool {
		contents, readErr := os.ReadFile(pidPath)
		if readErr != nil {
			return false
		}
		childPID, readErr = strconv.Atoi(strings.TrimSpace(string(contents)))
		return readErr == nil && childPID > 0
	}, serveLifecycleTestTimeout, 25*time.Millisecond, "blocking child PID")
	child, err := windows.OpenProcess(windows.SYNCHRONIZE, false, uint32(childPID))
	require.NoError(err, "open blocking child")
	t.Cleanup(func() { _ = windows.CloseHandle(child) })

	waitCh := make(chan error, 1)
	go func() { waitCh <- cmd.Wait() }()
	proc := &backgroundServeProcess{
		PID:         cmd.Process.Pid,
		Process:     cmd.Process,
		ProcessTree: tree,
		Wait:        waitCh,
	}

	require.NoError(stopBackgroundServeStartup(proc, 5*time.Second))
	waitResult, err := windows.WaitForSingleObject(child, 5_000)
	require.NoError(err, "wait for blocking child")
	assert.Equal(uint32(windows.WAIT_OBJECT_0), waitResult,
		"terminating daemon startup must terminate its blocking child")
}

func TestReleaseWindowsProcessTreeLeavesDetachedDaemonRunning(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	cmd := helperProcessCommand(t.Context(), "block")
	commandConfig, err := configureServeBackgroundCommand(cmd)
	require.NoError(err, "configure process tree")
	tree := commandConfig.ProcessTree
	require.NotNil(tree, "Windows background daemon must own a process tree")
	require.NoError(cmd.Start(), "start daemon helper")
	t.Cleanup(func() {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		_ = tree.Close()
	})
	require.NoError(tree.Attach(cmd.Process), "attach daemon helper to job")
	require.NoError(tree.Close(), "release launcher Job handle")

	var waitResult uint32
	var waitErr error
	require.NoError(cmd.Process.WithHandle(func(handle uintptr) {
		waitResult, waitErr = windows.WaitForSingleObject(windows.Handle(handle), 250)
	}), "access daemon helper handle")
	require.NoError(waitErr, "probe daemon helper")
	assert.Equal(uint32(windows.WAIT_TIMEOUT), waitResult,
		"the daemon's inherited Job handle must keep it running after launcher release")
}
