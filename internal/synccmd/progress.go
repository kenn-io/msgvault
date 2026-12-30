// Package synccmd runs manual mail syncs and reports progress.
package synccmd

import (
	"fmt"
	"io"
	"os"
	"time"

	"github.com/mattn/go-isatty"
	"go.kenn.io/msgvault/internal/cliprogress"
	"go.kenn.io/msgvault/internal/gmail"
)

const (
	cliProgressTTYInterval   = 2 * time.Second
	cliProgressPlainInterval = 30 * time.Second
	// Folder listing is much faster per item than message fetching, so
	// plain-mode listing updates can come more often without flooding.
	cliListPlainInterval = 15 * time.Second
)

// Progress implements gmail.SyncProgressWithDate for terminal output.
type Progress struct {
	startTime  time.Time
	lastPrint  time.Time
	latestDate time.Time
	// Cache latest stats for combined display
	processed int64
	added     int64
	skipped   int64
	mode      cliprogress.Mode
	out       io.Writer // defaults to os.Stdout; tests inject a buffer

	printedProgress bool      // a sync progress line has been printed
	printedList     bool      // a folder-listing line has been printed
	lastListPrint   time.Time // throttle for intermediate listing updates
}

// NewProgress writes plain lines to a daemon stream, regardless of its terminal.
func NewProgress(out io.Writer) *Progress { return &Progress{out: out, mode: cliprogress.Plain} }

// PrintedAnything reports whether any progress output was emitted,
// so callers can avoid stacking blank lines around silent syncs.
func (p *Progress) PrintedAnything() bool {
	return p.printedProgress || p.printedList
}

func (p *Progress) OnStart(total int64) {
	now := time.Now()
	p.startTime = now
	p.lastPrint = now
	// Don't print Gmail's estimate - it's often wildly inaccurate
}

func (p *Progress) OnProgress(processed, added, skipped int64) {
	if p.startTime.IsZero() {
		now := time.Now()
		p.startTime = now
		p.lastPrint = now
	}
	p.processed = processed
	p.added = added
	p.skipped = skipped
	p.printProgress()
}

func (p *Progress) OnLatestDate(date time.Time) {
	if p.startTime.IsZero() {
		now := time.Now()
		p.startTime = now
		p.lastPrint = now
	}
	// Record only; the next OnProgress renders it. Printing here would
	// consume the throttle window with whatever counters happen to be
	// cached — in plain mode that emits a permanent line with stale (or
	// zero) Scanned/Added values and suppresses the accurate one that
	// follows.
	p.latestDate = date
}

// OnIMAPListProgress renders mailbox-enumeration progress for IMAP
// syncs (the phase before any message is fetched, which is otherwise
// silent). The first and final updates always print; the final one is
// a permanent summary line so even an instant all-skipped resync shows
// what happened.
func (p *Progress) OnIMAPListProgress(done, total int, mailbox string, found, unchanged int) {
	tty := p.outputMode() == cliprogress.TTY

	if done >= total {
		prefix := ""
		if tty && p.printedList {
			prefix = "\r" // overwrite the in-place listing line
		}
		skipNote := ""
		if unchanged > 0 {
			skipNote = fmt.Sprintf(", %d unchanged (skipped)", unchanged)
		}
		// Trailing spaces overwrite leftovers of a longer in-place line.
		_, _ = fmt.Fprintf(p.writer(),
			"%s  Checked %d folders: %d messages to examine%s                    \n",
			prefix, total, found, skipNote)
		p.printedList = true
		return
	}

	interval := cliProgressTTYInterval
	if !tty {
		interval = cliListPlainInterval
	}
	if p.printedList && time.Since(p.lastListPrint) < interval {
		return
	}
	p.printedList = true
	p.lastListPrint = time.Now()

	if tty {
		_, _ = fmt.Fprintf(p.writer(),
			"\r  Checking folders: %d/%d (%s)    ", done, total, mailbox)
		return
	}
	if done == 0 {
		_, _ = fmt.Fprintf(p.writer(), "  Checking %d folders...\n", total)
		return
	}
	_, _ = fmt.Fprintf(p.writer(), "  Checking folders: %d/%d\n", done, total)
}

func (p *Progress) outputMode() cliprogress.Mode {
	if p.mode == cliprogress.Auto {
		if isatty.IsTerminal(os.Stdout.Fd()) || isatty.IsCygwinTerminal(os.Stdout.Fd()) {
			p.mode = cliprogress.TTY
		} else {
			p.mode = cliprogress.Plain
		}
	}
	return p.mode
}

func (p *Progress) writer() io.Writer {
	if p.out == nil {
		return os.Stdout
	}
	return p.out
}

func (p *Progress) printProgress() {
	// Throttle: an in-place line can refresh every 2 seconds, but each
	// plain-mode update is a permanent line, so those come every 30.
	// The first line always prints so a slow fetch (IMAP especially)
	// shows signs of life as soon as the first page completes.
	interval := cliProgressTTYInterval
	if p.outputMode() == cliprogress.Plain {
		interval = cliProgressPlainInterval
	}
	if p.printedProgress && time.Since(p.lastPrint) < interval {
		return
	}
	p.printedProgress = true
	p.lastPrint = time.Now()

	elapsed := time.Since(p.startTime)
	rate := 0.0
	if elapsed.Seconds() >= 1 {
		rate = float64(p.added) / elapsed.Seconds()
	}

	// Format elapsed time nicely
	elapsedStr := cliprogress.FormatDuration(elapsed, cliprogress.DurationSpaced)

	// Format latest message date if available
	dateStr := ""
	if !p.latestDate.IsZero() {
		dateStr = " | Latest: " + p.latestDate.Format("Jan 2006")
	}

	if p.outputMode() == cliprogress.Plain {
		_, _ = fmt.Fprintf(p.writer(),
			"  Scanned: %07d | Added: %07d | Skipped: %07d | Rate: %.1f/s | Elapsed: %s%s\n",
			p.processed, p.added, p.skipped, rate, elapsedStr, dateStr)
		return
	}
	_, _ = fmt.Fprintf(p.writer(),
		"\r  Scanned: %07d | Added: %07d | Skipped: %07d | Rate: %.1f/s | Elapsed: %s%s    ",
		p.processed, p.added, p.skipped, rate, elapsedStr, dateStr)
}

func (p *Progress) OnComplete(summary *gmail.SyncSummary) {
	if p.outputMode() == cliprogress.Plain {
		return // every plain-mode update already ended its line
	}
	_, _ = fmt.Fprintln(p.writer()) // terminate the in-place progress line
}

func (p *Progress) OnError(err error) {
	_, _ = fmt.Fprintf(p.writer(), "\nError: %v\n", err)
}
