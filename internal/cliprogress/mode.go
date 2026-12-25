// Package cliprogress draws the progress output of long-running commands.
package cliprogress

// Mode selects how a command renders updates.
type Mode int

const (
	// ModeAuto detects the mode from stdout on first use.
	ModeAuto Mode = iota
	// ModeTTY redraws a single status line in place with \r.
	ModeTTY
	// ModePlain emits one newline-terminated update at a lower
	// cadence. Used when stdout is a pipe — the daemon CLI subprocess,
	// redirected output, CI — where \r overwriting cannot work and would
	// interleave with stderr into one unreadable blob.
	ModePlain
)
