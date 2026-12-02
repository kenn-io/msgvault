package importer

import (
	"context"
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
	var subjects []string
	rows, err := st.DB().QueryContext(t.Context(), `SELECT subject FROM messages ORDER BY subject`)
	require.NoError(t, err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var s string
		require.NoError(t, rows.Scan(&s))
		subjects = append(subjects, s)
	}
	require.NoError(t, rows.Err())
	assert.Equal(t, []string{"Four", "One", "Two"}, subjects)
}
