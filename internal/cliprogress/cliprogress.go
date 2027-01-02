// Package cliprogress formats the progress bars and durations that commands print.
package cliprogress

import (
	"fmt"
	"io"
	"strings"
	"time"
)

// Mode selects how a terminal or pipe receives progress updates.
type Mode int

const (
	// Auto detects the mode from the output writer on first use.
	Auto Mode = iota
	// TTY redraws a single status line in place with \r.
	TTY
	// Plain emits one newline-terminated update at a lower
	// cadence. Used when stdout is a pipe — the daemon CLI subprocess,
	// redirected output, CI — where \r overwriting cannot work and would
	// interleave with stderr into one unreadable blob.
	Plain
)

const BarWidth = 30

type BarStyle struct {
	Width  int
	Filled string
	Empty  string
}

type DurationStyle int

const (
	DurationSpaced DurationStyle = iota
	DurationCompactMinutes
)

var (
	percentStyle = BarStyle{
		Width:  BarWidth,
		Filled: "=",
		Empty:  " ",
	}
	DeletionStyle = BarStyle{
		Width:  BarWidth,
		Filled: "#",
		Empty:  "-",
	}
)

func FormatDuration(d time.Duration, style DurationStyle) string {
	d = d.Round(time.Second)
	h := d / time.Hour
	m := (d % time.Hour) / time.Minute
	s := (d % time.Minute) / time.Second

	if style == DurationCompactMinutes {
		if d < time.Minute {
			return fmt.Sprintf("%ds", int(d.Seconds()))
		}
		return fmt.Sprintf("%dm%02ds", int(d.Minutes()), int(d.Seconds())%60)
	}

	if h > 0 {
		return fmt.Sprintf("%dh %dm", h, m)
	}
	if m > 0 {
		return fmt.Sprintf("%dm %ds", m, s)
	}
	return fmt.Sprintf("%ds", s)
}

func FormatBar(pct float64, style BarStyle) string {
	if style.Width <= 0 {
		style.Width = BarWidth
	}
	if style.Filled == "" {
		style.Filled = "="
	}
	if style.Empty == "" {
		style.Empty = " "
	}
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}

	filled := min(int(pct/100*float64(style.Width)), style.Width)
	var b strings.Builder
	b.WriteString("[")
	for i := range style.Width {
		if i < filled {
			b.WriteString(style.Filled)
		} else {
			b.WriteString(style.Empty)
		}
	}
	b.WriteString("]")
	return b.String()
}

func WritePercent(w io.Writer, done, total int64) {
	if total <= 0 {
		return
	}
	if done < 0 {
		done = 0
	}
	if done > total {
		done = total
	}
	pct := int(done * 100 / total)
	_, _ = fmt.Fprintf(w,
		"\r  %s %3d%%",
		FormatBar(float64(pct), percentStyle),
		pct,
	)
}

func WriteIndexedComplete(w io.Writer, indexed int64) {
	_, _ = fmt.Fprintf(w,
		"\r  %s 100%%  %d messages indexed.\n",
		FormatBar(100, percentStyle), indexed)
}
