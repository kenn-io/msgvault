// Package logging builds the slog handler used by every msgvault
// command.
//
// Design goals (CLAUDE.md's "Safety ergonomics" principle, applied
// to observability):
//
//  1. When enabled (opt-in via config or CLI flag), every CLI run
//     leaves a durable, structured trail on disk. The default log
//     directory is <data dir>/logs and files are named
//     msgvault-YYYY-MM-DD.log (UTC).
//  2. On-disk logs are structured JSON so they're greppable with
//     jq and mechanically parseable. Interactive stderr output
//     stays human-readable text.
//  3. Every run gets a run_id attribute, attached to every log
//     line, so you can grep one invocation out of a shared file
//     even when two commands run in parallel.
//  4. Failures in the logging subsystem NEVER break the CLI. If
//     the log file can't be opened, BuildHandler degrades to
//     stderr-only logging with a one-line warning.
//
// slog.Handler does not ship a fan-out implementation, so this
// package provides a tiny multiHandler that forwards records to
// any number of child handlers. That lets the stderr text handler
// and the file JSON handler stay independent — different formats,
// potentially different levels — without double-serializing the
// same record.
package logging

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"go.kenn.io/kit/atomicfile"
)

// Options controls how BuildHandler constructs the slog handler.
type Options struct {
	// LogsDir is the directory in which daily log files are
	// written. Required unless FileDisabled is true.
	LogsDir string

	// FilePath, when non-empty, overrides the log file path
	// entirely (bypassing the daily-name convention and LogsDir).
	FilePath string

	// FileDisabled turns off file logging entirely. Stderr
	// output still happens. Use this for one-shot runs or for
	// tests that want to avoid writing to disk.
	FileDisabled bool

	// LevelOverride, when non-nil, forces the level. Otherwise
	// the level is taken from LevelString (config) and falls
	// back to Info.
	LevelOverride *slog.Level

	// LevelString is the textual level from config. Accepts
	// "debug", "info", "warn", "warning", "error". Empty means
	// "info".
	LevelString string

	// MaxFileBytes caps a single log file. When a file exceeds
	// this size at open time, it is rotated to a numbered
	// suffix (.1, .2, ...) before the current run appends. Zero
	// means 50 MiB.
	MaxFileBytes int64

	// KeepRotated caps how many rotated siblings are kept per
	// day. Older ones are deleted. Zero means 5.
	KeepRotated int

	// Stderr is the writer used for interactive output. Nil
	// defaults to os.Stderr. Tests override this to capture.
	Stderr io.Writer

	// HumanConsole renders stderr records for people instead of
	// logfmt: a level prefix and the message, with attributes in
	// parentheses and no timestamp or run_id (those live in the
	// structured file log). Callers enable it when stderr reaches
	// an interactive user — directly or via the daemon CLI
	// subprocess pipe.
	HumanConsole bool

	// Now is injected for deterministic filenames in tests.
	// Nil defaults to time.Now.
	Now func() time.Time
}

// Result holds the constructed handler plus the resolved log file
// path (empty when file logging is disabled) and any teardown
// closures the caller should run at shutdown.
//
// FileHandler is the JSON-to-disk handler in isolation (nil when
// file logging is disabled). TUI-style commands that take over the
// terminal swap their slog.Default() to this handler so slog writes
// don't corrupt the alternate-screen rendering.
type Result struct {
	Handler     slog.Handler
	FileHandler slog.Handler
	Level       slog.Level
	RunID       string
	FilePath    string
	closers     []func()
}

// FileOnlyLogger returns a logger that only writes to the daily
// log file and skips stderr entirely. Returns a discard logger
// when file logging is disabled. The returned logger already
// carries the process-wide run_id attribute so TUI-emitted
// records correlate with the rest of the run in the log file.
func (r *Result) FileOnlyLogger() *slog.Logger {
	if r.FileHandler == nil {
		// No file handler; give the caller a discard logger so
		// their slog.Default() swap keeps the TUI quiet.
		return slog.New(discardHandler{})
	}
	return slog.New(
		r.FileHandler.WithAttrs(
			[]slog.Attr{slog.String("run_id", r.RunID)},
		),
	)
}

// discardHandler silently drops every record. Used as the
// fall-through default when file logging is disabled AND the
// caller wants to suppress stderr too.
type discardHandler struct{}

func (discardHandler) Enabled(context.Context, slog.Level) bool  { return false }
func (discardHandler) Handle(context.Context, slog.Record) error { return nil }
func (d discardHandler) WithAttrs([]slog.Attr) slog.Handler      { return d }
func (d discardHandler) WithGroup(string) slog.Handler           { return d }

// humanConsoleHandler renders records for people, not parsers: a level
// prefix ("Warning:", "Error:"), the message, and any attributes in
// parentheses. Timestamps and run_id are omitted — they only matter in
// the structured file log, and on an interactive console they read as
// noise.
type humanConsoleHandler struct {
	mu    *sync.Mutex
	w     io.Writer
	level slog.Level
	attrs []slog.Attr
}

func newHumanConsoleHandler(w io.Writer, level slog.Level) *humanConsoleHandler {
	return &humanConsoleHandler{mu: &sync.Mutex{}, w: w, level: level}
}

func (h *humanConsoleHandler) Enabled(_ context.Context, level slog.Level) bool {
	return level >= h.level
}

func (h *humanConsoleHandler) Handle(_ context.Context, r slog.Record) error {
	var sb strings.Builder
	switch {
	case r.Level >= slog.LevelError:
		sb.WriteString("Error: ")
	case r.Level >= slog.LevelWarn:
		sb.WriteString("Warning: ")
	case r.Level < slog.LevelInfo:
		sb.WriteString("Debug: ")
	}
	sb.WriteString(r.Message)

	var parts []string
	appendAttr := func(a slog.Attr) {
		if a.Key == "" || a.Key == "run_id" {
			return
		}
		parts = append(parts, a.Key+"="+a.Value.String())
	}
	for _, a := range h.attrs {
		appendAttr(a)
	}
	r.Attrs(func(a slog.Attr) bool {
		appendAttr(a)
		return true
	})
	if len(parts) > 0 {
		sb.WriteString(" (")
		sb.WriteString(strings.Join(parts, ", "))
		sb.WriteString(")")
	}
	sb.WriteString("\n")

	h.mu.Lock()
	defer h.mu.Unlock()
	_, err := io.WriteString(h.w, sb.String())
	return err
}

func (h *humanConsoleHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	next := *h
	next.attrs = append(slices.Clip(h.attrs), attrs...)
	return &next
}

// WithGroup flattens groups: a human line has no nesting, and dropping
// the group prefix keeps the common keys (email, error) readable.
func (h *humanConsoleHandler) WithGroup(string) slog.Handler { return h }

// Close releases file handles held by the handler. Safe to call
// multiple times.
func (r *Result) Close() {
	for _, v := range slices.Backward(r.closers) {
		v()
	}
	r.closers = nil
}

// BuildHandler constructs the slog handler configured according to
// Options. It:
//
//   - creates the logs directory on demand,
//   - rotates the daily file if it exceeds MaxFileBytes,
//   - opens (or creates) today's file in append mode,
//   - generates a 6-byte run_id and attaches it to every record,
//   - returns a multi-handler that fans records out to a human
//     text handler on stderr and a JSON handler on the file.
//
// If the file path can't be prepared, the function continues with
// stderr-only logging and records the degradation in Result.FilePath
// (empty string).
func BuildHandler(opts Options) (*Result, error) {
	stderr := opts.Stderr
	if stderr == nil {
		stderr = os.Stderr
	}
	now := opts.Now
	if now == nil {
		now = time.Now
	}
	if opts.MaxFileBytes <= 0 {
		opts.MaxFileBytes = 50 * 1024 * 1024
	}
	if opts.KeepRotated <= 0 {
		opts.KeepRotated = 5
	}

	level := parseLevel(opts.LevelString)
	if opts.LevelOverride != nil {
		level = *opts.LevelOverride
	}

	res := &Result{Level: level, RunID: newRunID()}

	// Always build the stderr handler: human-readable when the output
	// reaches an interactive user, logfmt otherwise.
	var stderrH slog.Handler
	if opts.HumanConsole {
		stderrH = newHumanConsoleHandler(stderr, level)
	} else {
		stderrH = slog.NewTextHandler(stderr, &slog.HandlerOptions{
			Level: level,
		})
	}
	handlers := []slog.Handler{stderrH}

	// Best-effort file handler.
	if !opts.FileDisabled && (opts.LogsDir != "" || opts.FilePath != "") {
		var path string
		var f io.WriteCloser
		var err error
		if opts.FilePath != "" {
			// Explicit path: use it directly, no rotation.
			if mkErr := os.MkdirAll(filepath.Dir(opts.FilePath), 0o755); mkErr != nil {
				err = fmt.Errorf("mkdir for log file: %w", mkErr)
			} else {
				path = opts.FilePath
				f, err = os.OpenFile(path, os.O_APPEND|os.O_CREATE|os.O_WRONLY, 0o600)
			}
		} else {
			daily := &dailyLogFile{dir: opts.LogsDir, now: now, maxBytes: opts.MaxFileBytes, keepRotated: opts.KeepRotated}
			err = daily.open()
			path, f = daily.path, daily
		}
		switch err {
		case nil:
			fileH := slog.NewJSONHandler(f, &slog.HandlerOptions{
				Level: level,
			})
			handlers = append(handlers, fileH)
			res.FileHandler = fileH
			res.FilePath = path
			res.closers = append(res.closers, func() {
				_ = f.Close()
			})
		default:
			target := path
			if target == "" {
				target = opts.FilePath
			}
			if target == "" {
				target = opts.LogsDir
			}
			_, _ = fmt.Fprintf(stderr,
				"warning: could not open msgvault log file in %s: %v "+
					"(continuing with stderr-only logging)\n",
				target, err,
			)
		}
	}

	var h slog.Handler
	if len(handlers) == 1 {
		h = handlers[0]
	} else {
		h = newMultiHandler(handlers...)
	}

	// Every record in this process carries run_id so users can
	// correlate lines from the shared log file back to a single
	// invocation.
	h = h.WithAttrs([]slog.Attr{slog.String("run_id", res.RunID)})
	res.Handler = h
	return res, nil
}

// ResolveConsoleLevel decides whether the stderr fallback handler
// should be quieter than the default INFO. When file logging is
// disabled the handler writes structured text straight to stderr,
// which is noise for an interactive user. In that case — and only
// when the user has not asked for a specific level (no --verbose,
// no --log-level, no [log].level) and stderr is a real terminal —
// the console defaults to WARN so routine INFO startup/exit lines
// stay out of the way.
//
// It returns nil when the level should be left unchanged. Keeping
// this a pure function (the caller passes the terminal check as a
// bool) makes every branch unit-testable without a real TTY. The
// terminal condition is what preserves INFO for the background
// daemon child, whose stderr is redirected to serve.log (not a
// terminal) and whose startup lines are parsed by the autostart
// progress reporter.
//
// daemonCLISubprocess quiets the same routine INFO noise for non-TTY
// CLI subprocesses the daemon spawns for proxied commands and analytics
// cache builds: their stderr is streamed verbatim to the user's console
// or daemon log, so structured startup/exit lines are noise even though
// stderrIsTerminal is false.
func ResolveConsoleLevel(
	explicitLevel string, verbose, fileDisabled, stderrIsTerminal, daemonCLISubprocess bool,
) *slog.Level {
	if verbose || explicitLevel != "" || !fileDisabled {
		return nil
	}
	if !stderrIsTerminal && !daemonCLISubprocess {
		return nil
	}
	lv := slog.LevelWarn
	return &lv
}

type loggerContextKey struct{}

// WithLogger returns a context whose work logs to logger, so a daemon request
// can show its own warnings to the client that made it.
func WithLogger(ctx context.Context, logger *slog.Logger) context.Context {
	return context.WithValue(ctx, loggerContextKey{}, logger)
}

// FromContext returns the logger set by WithLogger, or the process default.
func FromContext(ctx context.Context) *slog.Logger {
	if logger, ok := ctx.Value(loggerContextKey{}).(*slog.Logger); ok {
		return logger
	}
	return slog.Default()
}

// newRunID returns a 6-byte hex string for attaching to every log
// record in this process. The alphabet and length are picked to
// stay short enough to eyeball in a shared log file but wide
// enough that two concurrent runs effectively never collide.
func newRunID() string {
	var b [6]byte
	if _, err := rand.Read(b[:]); err != nil {
		// Fall back to time-based id; collisions are tolerable
		// because the user never relies on this for uniqueness
		// guarantees — it's a correlation aid, not a key.
		return fmt.Sprintf("%012x", time.Now().UnixNano())
	}
	return hex.EncodeToString(b[:])
}

// dailyLogFile is the current day's log file. It starts a new file when the day
// changes or the file is full, because one daemon can run for months. Other
// msgvault processes write to the same file and can rotate it at any time.
type dailyLogFile struct {
	dir         string
	now         func() time.Time
	maxBytes    int64
	keepRotated int

	mu     sync.Mutex
	closed bool
	path   string
	file   *os.File // nil after a failed reopen, until a later record can open it
	opened os.FileInfo
	limit  int64 // size at which to try the next rotation
}

func (l *dailyLogFile) open() error {
	path, file, err := openDailyLogFile(l.dir, l.now(), l.maxBytes, l.keepRotated)
	if err != nil {
		return err
	}
	return l.use(path, file, 0)
}

// use makes file the open log. It can grow by maxBytes beyond size.
func (l *dailyLogFile) use(path string, file *os.File, size int64) error {
	info, err := file.Stat()
	if err != nil {
		_ = file.Close()
		return fmt.Errorf("stat open log file: %w", err)
	}
	l.path, l.file, l.opened, l.limit = path, file, info, size+l.maxBytes
	return nil
}

// stale reports whether the next record belongs in another file. A file that
// another process rotated is still open here, but it is deleted in the end.
func (l *dailyLogFile) stale() bool {
	if l.path != dailyLogPath(l.dir, l.now()) {
		return true
	}
	current, err := os.Stat(l.path)
	if err != nil {
		return errors.Is(err, os.ErrNotExist)
	}
	return current.Size() >= l.limit || !os.SameFile(current, l.opened)
}

func (l *dailyLogFile) Write(record []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return 0, os.ErrClosed
	}
	if l.file == nil {
		if err := l.open(); err != nil {
			return 0, err
		}
	} else if l.stale() {
		if err := l.reopen(); err != nil {
			return 0, err
		}
	}
	return l.file.Write(record)
}

// reopen moves to a new file. On Windows another program can keep the current
// one from being renamed. The log then continues in the same file until it has
// grown by another maxBytes.
func (l *dailyLogFile) reopen() error {
	previous := l.path
	_ = l.file.Close()
	if err := l.open(); err == nil {
		return nil
	}
	l.file = nil
	file, err := openSharedLog(previous)
	if err != nil {
		return fmt.Errorf("reopen log file: %w", err)
	}
	size, err := file.Seek(0, io.SeekEnd)
	if err != nil {
		_ = file.Close()
		return fmt.Errorf("reopen log file: %w", err)
	}
	return l.use(previous, file, size)
}

func (l *dailyLogFile) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	if l.file == nil {
		return nil
	}
	err := l.file.Close()
	l.file = nil
	return err
}

func dailyLogPath(dir string, now time.Time) string {
	return filepath.Join(dir, fmt.Sprintf("msgvault-%s.log", now.UTC().Format("2006-01-02")))
}

// openDailyLogFile opens (or creates) <dir>/msgvault-YYYY-MM-DD.log
// in append mode. If the file already exists and exceeds maxBytes,
// it is rotated out to a numbered sibling (.1, .2, ...) before
// being reopened fresh. Older siblings beyond keepRotated are
// deleted.
func openDailyLogFile(
	dir string, now time.Time, maxBytes int64, keepRotated int,
) (string, *os.File, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", nil, fmt.Errorf("mkdir logs dir: %w", err)
	}
	path := dailyLogPath(dir, now)

	if fi, err := os.Stat(path); err == nil && fi.Size() >= maxBytes {
		if rotErr := rotate(path, keepRotated); rotErr != nil {
			return "", nil, fmt.Errorf("rotate: %w", rotErr)
		}
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return "", nil, fmt.Errorf("stat log file: %w", err)
	}

	f, err := openSharedLog(path)
	if err != nil {
		return "", nil, fmt.Errorf("open log file: %w", err)
	}
	return path, f, nil
}

// openSharedLog opens a log for appending so that another process can still
// rename it. On Windows a file from os.OpenFile cannot be renamed until every
// process has closed it. Files opened through a folder do not have that limit.
func openSharedLog(path string) (*os.File, error) {
	const flags, mode = os.O_APPEND | os.O_CREATE | os.O_WRONLY, 0o600
	if dir, err := os.OpenRoot(filepath.Dir(path)); err == nil {
		file, err := dir.OpenFile(filepath.Base(path), flags, mode)
		_ = dir.Close()
		if err == nil {
			return file, nil
		}
	}
	// The log can be a link that leads out of its folder.
	return os.OpenFile(path, flags, mode)
}

// rotate moves path -> path.1, path.1 -> path.2, etc., and keeps at most keep
// copies. It moves copies only up to the first free number. When path itself
// cannot be moved, number 1 stays free, so trying again drops no further copy.
func rotate(path string, keep int) error {
	slot := func(i int) string {
		if i == 0 {
			return path
		}
		return fmt.Sprintf("%s.%d", path, i)
	}
	free := 1
	for ; free < keep; free++ {
		if _, err := os.Stat(slot(free)); errors.Is(err, os.ErrNotExist) {
			break
		} else if err != nil {
			return err
		}
	}
	for i := min(free, keep); i >= 1; i-- {
		if err := atomicfile.Replace(slot(i-1), slot(i)); err != nil {
			return err
		}
	}
	return nil
}

// ValidateLevel reports whether s is an accepted log level. The empty string
// is valid and selects the default (info). Matching is case-insensitive and
// ignores surrounding whitespace, mirroring parseLevel. Unknown values return
// an error listing the accepted levels.
func ValidateLevel(s string) error {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "", "debug", "info", "warn", "warning", "error":
		return nil
	default:
		return fmt.Errorf("invalid log level %q (valid: debug, info, warn, error)", s)
	}
}

// parseLevel maps a user-friendly level string to slog.Level.
// Defaults to Info for unknown or empty values.
func parseLevel(s string) slog.Level {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "debug":
		return slog.LevelDebug
	case "warn", "warning":
		return slog.LevelWarn
	case "error":
		return slog.LevelError
	case "info", "":
		return slog.LevelInfo
	default:
		return slog.LevelInfo
	}
}

// multiHandler fans slog records out to several child handlers.
// slog.Handler does not ship a fan-out impl, and wrapping a
// io.MultiWriter forces one serialization format for both sinks;
// we want text on stderr and JSON on disk.
type multiHandler struct {
	children []slog.Handler
}

func newMultiHandler(children ...slog.Handler) slog.Handler {
	copied := make([]slog.Handler, len(children))
	copy(copied, children)
	return &multiHandler{children: copied}
}

func (m *multiHandler) Enabled(
	ctx context.Context, level slog.Level,
) bool {
	for _, h := range m.children {
		if h.Enabled(ctx, level) {
			return true
		}
	}
	return false
}

func (m *multiHandler) Handle(
	ctx context.Context, r slog.Record,
) error {
	var firstErr error
	for _, h := range m.children {
		if !h.Enabled(ctx, r.Level) {
			continue
		}
		if err := h.Handle(ctx, r.Clone()); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

func (m *multiHandler) WithAttrs(
	attrs []slog.Attr,
) slog.Handler {
	nc := make([]slog.Handler, len(m.children))
	for i, h := range m.children {
		nc[i] = h.WithAttrs(attrs)
	}
	return &multiHandler{children: nc}
}

func (m *multiHandler) WithGroup(name string) slog.Handler {
	nc := make([]slog.Handler, len(m.children))
	for i, h := range m.children {
		nc[i] = h.WithGroup(name)
	}
	return &multiHandler{children: nc}
}
