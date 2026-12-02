package importer

import (
	"context"
	"errors"
	"log/slog"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/email"
)

func TestImportMaildirReportsFileFailures(t *testing.T) {
	st := testutil.NewTestStore(t)
	root := filepath.Join(t.TempDir(), "mail")
	email.Maildir(t, root)
	large := filepath.Join(root, "new", "large")
	bad := filepath.Join(root, "new", "bad")
	good := filepath.Join(root, "new", "good")
	require.NoError(t, os.WriteFile(large, make([]byte, 201), 0600))
	require.NoError(t, os.WriteFile(bad, []byte("Subject: bad\r\n\r\nbody"), 0600))
	require.NoError(t, os.WriteFile(good, []byte("Subject: good\r\n\r\nbody"), 0600))
	opts := MaildirImportOptions{Identifier: "user@example.com", MaxMessageBytes: 200, IngestFunc: func(ctx context.Context, st *store.Store, sourceID int64, identifier, attachmentsDir string, labelIDs []int64, sourceMsgID, rawHash string, raw []byte, fallbackDate time.Time, log *slog.Logger) error {
		if string(raw) == "Subject: bad\r\n\r\nbody" {
			return errors.New("ingest failed")
		}
		return IngestRawMessage(ctx, st, sourceID, identifier, attachmentsDir, labelIDs, sourceMsgID, rawHash, raw, fallbackDate, log, nil)
	}}
	result, err := ImportMaildir(t.Context(), st, root, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), result.MessagesAdded)
	assert.ElementsMatch(t, []string{large + ": message exceeds 200-byte limit", bad + ": ingest failed"}, result.Failures)
	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), result.SourceID)
	require.NoError(t, err)
	require.Len(t, items, 2)
	phases := map[string]string{}
	for _, item := range items {
		phases[item.SourceMessageID] = item.Phase
	}
	assert.Equal(t, map[string]string{large: "fetch", bad: "ingest"}, phases)
}

func TestImportEMLDirResolvesFileFailures(t *testing.T) {
	st := testutil.NewTestStore(t)
	root := filepath.Join(t.TempDir(), "Inbox.mailbox")
	require.NoError(t, os.MkdirAll(root, 0700))
	first := filepath.Join(root, "first.eml")
	second := filepath.Join(root, "second.eml")
	raw := []byte("Subject: duplicate\r\n\r\nbody")
	require.NoError(t, os.WriteFile(first, raw, 0600))
	require.NoError(t, os.WriteFile(second, raw, 0600))
	opts := EMLImportOptions{Identifier: "user@example.com", MaxMessageBytes: 1}
	failed, err := ImportEMLDir(t.Context(), st, root, opts)
	require.NoError(t, err)
	require.Len(t, failed.Failures, 2)
	require.NoError(t, os.Remove(second))
	opts.MaxMessageBytes = 200
	opts.NoResume = true
	recovered, err := ImportEMLDir(t.Context(), st, root, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), recovered.MessagesAdded)
	items, err := st.ListUnresolvedSyncItemErrors(t.Context(), failed.SourceID)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, second, items[0].SourceMessageID)
	require.NoError(t, os.WriteFile(second, raw, 0600))
	recovered, err = ImportEMLDir(t.Context(), st, root, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(2), recovered.MessagesSkipped)
	items, err = st.ListUnresolvedSyncItemErrors(t.Context(), failed.SourceID)
	require.NoError(t, err)
	assert.Empty(t, items)
	var before, after int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM sync_run_items").Scan(&before))
	_, err = ImportEMLDir(t.Context(), st, root, opts)
	require.NoError(t, err)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM sync_run_items").Scan(&after))
	assert.Equal(t, before, after)
	var messages int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&messages))
	assert.Equal(t, 1, messages)
}
