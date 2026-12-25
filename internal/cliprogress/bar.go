package cliprogress

import (
	"fmt"
	"io"
	"strings"
	"time"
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
	PercentStyle = BarStyle{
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
		FormatBar(float64(pct), PercentStyle),
		pct,
	)
}

func WriteIndexedComplete(w io.Writer, indexed int64) {
	_, _ = fmt.Fprintf(w,
		"\r  %s 100%%  %d messages indexed.\n",
		FormatBar(100, PercentStyle), indexed)
}

// FormatSize formats a byte count in binary units, such as 1.5M.
func FormatSize(bytes int64) string {
	const (
		KB = 1024
		MB = 1024 * KB
		GB = 1024 * MB
		TB = 1024 * GB
	)

	switch {
	case float64(bytes) >= 1023.95*GB:
		return fmt.Sprintf("%.1fT", float64(bytes)/float64(TB))
	case float64(bytes) >= 1023.95*MB:
		return fmt.Sprintf("%.1fG", float64(bytes)/float64(GB))
	case float64(bytes) >= 1023.95*KB:
		return fmt.Sprintf("%.1fM", float64(bytes)/float64(MB))
	case bytes >= KB:
		return fmt.Sprintf("%.1fK", float64(bytes)/float64(KB))
	default:
		return fmt.Sprintf("%dB", bytes)
	}
}
