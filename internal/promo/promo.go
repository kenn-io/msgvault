// Package promo holds the one-time notice about the Kenn app private beta.
package promo

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/mattn/go-isatty"
)

const (
	// Text is the notice, shared by the terminal and the web UI.
	Text = "msgvault works even better with the Kenn app. Join the private beta:"
	// URL is the private beta signup. The tag tells kenn.io which app sent the visitor.
	URL = "https://kenn.io/?utm_source=msgvault#waitlist"

	// OptOutEnv turns the notice off in every Kenn tool.
	OptOutEnv = "KENN_NO_PROMO"

	seenFilename = "kenn-app-notice-seen"
)

// Claim reports whether the caller should show the notice now. It records the
// notice as seen first, so only one caller per data directory ever gets true,
// and a directory that cannot be written never shows it. People who opted out
// or have the Kenn app never see it, which leaves the notice unseen.
func Claim(dataDir string, disabled bool) bool {
	if v := os.Getenv(OptOutEnv); disabled || v == "1" || v == "true" || appInstalled() {
		return false
	}
	f, err := os.OpenFile(filepath.Join(dataDir, seenFilename), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return false
	}
	return f.Close() == nil
}

// Show writes the notice to stderr once. It does nothing in CI or unless both
// streams are terminals, and those runs leave the notice unseen.
func Show(dataDir string, disabled bool, stdout, stderr io.Writer) {
	show(dataDir, disabled, stdout, stderr, isTerminal)
}

func show(dataDir string, disabled bool, stdout, stderr io.Writer, isTerminal func(io.Writer) bool) {
	if os.Getenv("CI") != "" || !isTerminal(stdout) || !isTerminal(stderr) {
		return
	}
	if Claim(dataDir, disabled) {
		_, _ = fmt.Fprintln(stderr, Text, URL)
	}
}

func isTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && (isatty.IsTerminal(f.Fd()) || isatty.IsCygwinTerminal(f.Fd()))
}

// appInstalled looks for the folder that the Kenn app creates in the user's
// config directory on every platform, even when its profile lives elsewhere. See
// https://docs.kenn.io/reference/data-storage/. An unreadable location counts
// as installed, so a failed check skips the notice.
func appInstalled() bool {
	dir, err := os.UserConfigDir()
	if err != nil {
		return true
	}
	_, err = os.Stat(filepath.Join(dir, "Kenn"))
	return !errors.Is(err, os.ErrNotExist)
}
