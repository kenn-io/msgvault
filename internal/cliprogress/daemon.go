package cliprogress

import (
	"io"
	"os"
	"slices"
	"strings"
	"time"

	"go.kenn.io/kit/textcut"
)

// CompactDuration renders a duration without zero-valued trailing units,
// so a 30-minute timeout reads "30m" instead of "30m0s".
func CompactDuration(d time.Duration) string {
	s := d.String()
	if strings.HasSuffix(s, "m0s") {
		s = strings.TrimSuffix(s, "0s")
	}
	if strings.HasSuffix(s, "h0m") {
		s = strings.TrimSuffix(s, "0m")
	}
	return s
}

// daemonStartupStepLabels maps internal startup step names to what a user
// should read while waiting. The label must stay truthful for the fast
// no-op case: init_archive_schema runs idempotent CREATEs and only
// sometimes migrates, so it reads "checking", not "migrating".
var daemonStartupStepLabels = map[string]string{
	"open_archive_database": "opening the archive database",
	"init_archive_schema":   "checking the database schema",
	"build_analytics_cache": "building the analytics cache",
	"init_analytics_engine": "starting the analytics engine",
	"init_vector_backend":   "initializing vector search",
	"skip_vector_backend":   "vector search disabled",
	"start_api_server":      "starting the API server",
}

// DaemonStartup tracks the last log line and any ongoing startup step.
type DaemonStartup struct {
	lastLine   string
	activeStep string
}

func (s *DaemonStartup) Next(line string) string {
	if line == s.lastLine {
		if s.activeStep != "" {
			return "still " + s.activeStep
		}
		return "still waiting"
	}
	s.lastLine = line
	fields, ok := parseLogfmt(strings.TrimSpace(line))
	if ok && fields["step"] != "" {
		switch fields["msg"] {
		case "daemon startup step":
			s.activeStep = daemonStartupStepLabel(fields["step"])
		case "daemon startup step complete", "daemon startup step failed":
			s.activeStep = ""
		}
	}
	return HumanizeDaemonLogLine(line)
}

func daemonStartupStepLabel(step string) string {
	if label, ok := daemonStartupStepLabels[step]; ok {
		return label
	}
	return strings.ReplaceAll(step, "_", " ")
}

// humanizeDaemonLogLineKnownKeys are the logfmt keys the humanizer knows how
// to summarize or safely drop. A line carrying any other key (e.g. a panic
// record's panic/stack attrs) is returned raw instead, so summarizing never
// hides critical diagnostics.
var humanizeDaemonLogLineKnownKeys = map[string]bool{
	"time":   true,
	"level":  true,
	"msg":    true,
	"step":   true,
	"detail": true,
	"error":  true,
	"run_id": true,
	"source": true,
}

// HumanizeDaemonLogLine turns a logfmt serve.log line into something
// readable for an interactive user. It keeps the msg value, appends
// the step (underscores replaced by spaces), and appends any error,
// dropping time/level/run_id/detail. When the line carries any key the
// humanizer does not recognize (e.g. panic/stack), it returns the raw line so
// no information is hidden. On any parse trouble it also returns the raw line.
// Either way the result is capped at maxDaemonLogLineLen — a raw "sql slow"
// record can embed a multi-kilobyte statement — with the full line always
// available in serve.log, whose path the startup progress already prints.
func HumanizeDaemonLogLine(line string) string {
	return truncateDaemonLogLine(summarizeDaemonLogLine(line))
}

func summarizeDaemonLogLine(line string) string {
	line = strings.TrimSpace(line)
	if line == "" {
		return line
	}
	fields, ok := parseLogfmt(line)
	if !ok {
		return line
	}
	msg, hasMsg := fields["msg"]
	if !hasMsg || msg == "" {
		return line
	}
	var sb strings.Builder
	step := fields["step"]
	switch {
	// The startup-step records repeat their own context in msg
	// ("daemon startup step: init archive schema" under a "Daemon
	// startup (2s):" prefix); collapse them to their user-facing
	// label. These records carry arbitrary progress attrs (database,
	// bind, enabled), which are detail — never a reason to fall back
	// to the raw line, so they skip the unknown-key guard below.
	case msg == "daemon startup step" && step != "":
		label := daemonStartupStepLabel(step)
		sb.WriteString(label)
		if step == "build_analytics_cache" && fields["reason"] != "" {
			sb.WriteString(" (")
			if fields["full_rebuild"] == "true" {
				sb.WriteString("full rebuild: ")
			}
			sb.WriteString(fields["reason"])
			sb.WriteString(")")
		}
	case msg == "daemon startup step complete" && step != "":
		sb.WriteString(daemonStartupStepLabel(step))
		sb.WriteString(" (done)")
	case msg == "daemon startup step failed" && step != "":
		sb.WriteString(daemonStartupStepLabel(step))
		sb.WriteString(" (failed)")
	// SQL logger records carry the full statement in stmt — schema
	// migrations dump multiple kilobytes of SQL into a single line.
	// Summarize to the duration; the statement stays in serve.log.
	case msg == "sql slow":
		sb.WriteString("running a slow SQL statement")
		if ms := fields["duration_ms"]; ms != "" {
			sb.WriteString(" (")
			sb.WriteString(ms)
			sb.WriteString("ms)")
		}
	default:
		for key := range fields {
			if !humanizeDaemonLogLineKnownKeys[key] {
				return line
			}
		}
		sb.WriteString(msg)
		if step != "" {
			sb.WriteString(": ")
			sb.WriteString(daemonStartupStepLabel(step))
		}
	}
	if errVal := fields["error"]; errVal != "" {
		sb.WriteString(" : ")
		sb.WriteString(errVal)
	}
	return sb.String()
}

// maxDaemonLogLineLen bounds startup progress lines echoed to the terminal.
// Long enough to keep a panic record's message and value readable, short
// enough that one log line cannot flood the screen.
const maxDaemonLogLineLen = 240

func truncateDaemonLogLine(line string) string {
	if len(line) <= maxDaemonLogLineLen {
		return line
	}
	return textcut.PrefixBytes(line, maxDaemonLogLineLen) + "…"
}

// parseLogfmt is a tolerant parser for slog's text output: space
// separated key=value pairs where values may be bare or double
// quoted with backslash escapes. It returns ok=false when the input
// isn't logfmt-shaped (e.g. a token with no '='), so callers can
// fall back to the raw line.
func parseLogfmt(line string) (map[string]string, bool) {
	fields := map[string]string{}
	i, n := 0, len(line)
	for i < n {
		for i < n && line[i] == ' ' {
			i++
		}
		if i >= n {
			break
		}
		keyStart := i
		for i < n && line[i] != '=' && line[i] != ' ' {
			i++
		}
		if i >= n || line[i] != '=' {
			return nil, false
		}
		key := line[keyStart:i]
		i++ // consume '='
		var val string
		if i < n && line[i] == '"' {
			i++
			var sb strings.Builder
			for i < n {
				c := line[i]
				if c == '\\' && i+1 < n {
					sb.WriteByte(line[i+1])
					i += 2
					continue
				}
				if c == '"' {
					i++
					break
				}
				sb.WriteByte(c)
				i++
			}
			val = sb.String()
		} else {
			valStart := i
			for i < n && line[i] != ' ' {
				i++
			}
			val = line[valStart:i]
		}
		if key != "" {
			fields[key] = val
		}
	}
	return fields, true
}

// LatestDaemonLogLine returns the last non-empty line written at or after offset.
func LatestDaemonLogLine(path string, offset int64) string {
	if path == "" {
		return ""
	}
	f, err := os.Open(path)
	if err != nil {
		return ""
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return ""
	}
	const maxTailBytes int64 = 32 * 1024
	start := max(st.Size()-maxTailBytes, offset)
	if _, err := f.Seek(start, io.SeekStart); err != nil {
		return ""
	}
	data, err := io.ReadAll(f)
	if err != nil {
		return ""
	}
	lines := strings.Split(strings.TrimSpace(string(data)), "\n")
	for _, rawLine := range slices.Backward(lines) {
		if line := strings.TrimSpace(rawLine); line != "" {
			return line
		}
	}
	return ""
}
