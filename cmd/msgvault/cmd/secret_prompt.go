package cmd

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"charm.land/huh/v2"
)

// passwordMethod describes how to read the password.
type passwordMethod int

const (
	// passwordInteractive uses huh masked input with asterisk echo.
	passwordInteractive passwordMethod = iota
	// passwordNoPrompt means stdin is a TTY but no output TTY is
	// available for the prompt. Fail with a clear error.
	passwordNoPrompt
	// passwordPipe reads from piped (non-terminal) stdin.
	passwordPipe
)

// choosePasswordStrategy selects the password input method based on
// which file descriptors are terminals. Returns the method and, for
// passwordInteractive, the output file to render the TUI to.
func choosePasswordStrategy(
	stdinNative, stdinCygwin, stderrTTY, stdoutTTY bool,
) (passwordMethod, *os.File) {
	stdinTTY := stdinNative || stdinCygwin
	if !stdinTTY {
		return passwordPipe, nil
	}
	// Prefer stderr (keeps stdout clean); fall back to stdout.
	switch {
	case stderrTTY:
		return passwordInteractive, os.Stderr
	case stdoutTTY:
		return passwordInteractive, os.Stdout
	default:
		return passwordNoPrompt, nil
	}
}

// readPasswordFromPipe reads a password from a non-terminal reader
// (e.g. piped stdin). Uses only the first line.
func readPasswordFromPipe(r io.Reader) (string, error) {
	scanner := bufio.NewScanner(r)
	if !scanner.Scan() {
		if err := scanner.Err(); err != nil {
			return "", fmt.Errorf("read password: %w", err)
		}
		return "", errors.New("password is required")
	}
	password := strings.TrimRight(scanner.Text(), "\r\n")
	if strings.TrimSpace(password) == "" {
		return "", errors.New("password is required")
	}
	return password, nil
}

// readPasswordInteractive prompts for a password using a masked
// input field with asterisk echo. The output writer controls where
// the TUI renders (typically stderr to avoid polluting stdout).
func readPasswordInteractive(prompt string, output io.Writer, allowBlank bool) (string, error) {
	var password string
	input := huh.NewInput().
		Title(prompt).
		EchoMode(huh.EchoModePassword).
		Value(&password)
	err := huh.NewForm(huh.NewGroup(input)).
		WithOutput(output).
		Run()
	if err != nil {
		return "", fmt.Errorf("read password: %w", err)
	}
	if strings.TrimSpace(password) == "" && !allowBlank {
		return "", errors.New("password is required")
	}
	return password, nil
}
