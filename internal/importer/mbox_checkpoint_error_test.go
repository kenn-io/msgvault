package importer

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// Two good messages are pending when an oversized message triggers a read error.
// Stopping at that point must not lose the pending messages on resume.
func TestMboxStopAfterReadErrorSkipsUnwrittenMessages(t *testing.T) {
	st, tmp := openTestStore(t)
	data := strings.Join([]string{
		"From a@example.com Mon Jan 1 00:00:00 2024", "Subject: One", "", "B1", "",
		"From a@example.com Mon Jan 1 00:00:01 2024", "Subject: Two", "", "B2", "",
		"From a@example.com Mon Jan 1 00:00:02 2024", "Subject: " + strings.Repeat("x", 300), "", "Big", "",
		"From a@example.com Mon Jan 1 00:00:03 2024", "Subject: Four", "", "B4", "",
	}, "\n")
	path := filepath.Join(tmp, "export.mbox")
	require.NoError(t, os.WriteFile(path, []byte(data), 0o600))

	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	log := slog.New(&cancelOnLogMessageHandler{
		msg: "mbox read error", cancel: cancel,
		next: slog.NewTextHandler(io.Discard, nil), //nolint:sloglint
	})
	opts := MboxImportOptions{
		Identifier: "me@example.com", MaxMessageBytes: 128, CheckpointInterval: 1,
	}
	first := opts
	first.Logger = log
	_, err := ImportMbox(ctx, st, path, first)
	require.NoError(t, err)

	// Resume with the same command.
	_, err = ImportMbox(t.Context(), st, path, opts)
	require.NoError(t, err)
	var count, subjects int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*), COUNT(DISTINCT subject) FROM messages WHERE subject IN ('One', 'Two', 'Four')`).Scan(&count, &subjects))
	assert.Equal(t, 3, count)
	assert.Equal(t, 3, subjects)
}

type cancelOnLogMessageHandler struct {
	msg    string
	cancel func()
	next   slog.Handler
}

func (h *cancelOnLogMessageHandler) Enabled(ctx context.Context, level slog.Level) bool {
	return h.next.Enabled(ctx, level)
}

func (h *cancelOnLogMessageHandler) Handle(ctx context.Context, r slog.Record) error {
	if r.Message == h.msg {
		h.cancel()
	}
	if err := h.next.Handle(ctx, r); err != nil {
		return fmt.Errorf("delegate slog handler: %w", err)
	}
	return nil
}

func (h *cancelOnLogMessageHandler) WithAttrs(attrs []slog.Attr) slog.Handler {
	return &cancelOnLogMessageHandler{
		msg:    h.msg,
		cancel: h.cancel,
		next:   h.next.WithAttrs(attrs),
	}
}

func (h *cancelOnLogMessageHandler) WithGroup(name string) slog.Handler {
	return &cancelOnLogMessageHandler{
		msg:    h.msg,
		cancel: h.cancel,
		next:   h.next.WithGroup(name),
	}
}
