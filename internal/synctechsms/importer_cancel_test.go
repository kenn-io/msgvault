package synctechsms

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// Ctrl-C after a message commits leaves that message in its conversation.
// The failed import must still refresh the conversation's statistics, or the
// conversation keeps a message_count of zero.
// Not parallel: it replaces the process-wide slog default and SQL log options.
func TestImportPathCancelAfterMessageCommitRecomputesStats(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := storetest.New(t)
	dir := t.TempDir()
	var xml strings.Builder
	xml.WriteString(`<smses count="51">`)
	// Text-only MMS share the SMS batch even with attachment capture on.
	for j := range 2 {
		fmt.Fprintf(&xml, `<mms date="1717214460000" msg_box="2" m_id="mms-%d"><parts><part ct="text/plain" text="body" /></parts><addrs><addr address="+15551234567" type="151" /></addrs></mms>`, j)
	}
	for j := range 49 {
		fmt.Fprintf(&xml, `<sms address="+15551234567" date="1717214400000" type="1" body="message %d" read="1" status="-1" contact_name="Alice" />`, j)
	}
	xml.WriteString("</smses>")
	writeFile(t, filepath.Join(dir, "messages.xml"), xml.String())

	queryCtx := context.WithoutCancel(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := testutil.CancelAfterCommit(t, cancel, func() bool {
		var count int
		require.NoError(f.Store.DB().QueryRowContext(queryCtx, `SELECT COUNT(*) FROM messages`).Scan(&count))
		return count > 0
	})

	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true, IncludeMMS: true, IncludeAttachments: true, AttachmentsDir: t.TempDir()})
	_, err := imp.ImportPath(ctx, dir)
	require.ErrorIs(err, context.Canceled)
	require.True(canceled(), "the cancel must land after the message commits")

	var messageCount int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(),
		`SELECT COALESCE(MAX(message_count), 0) FROM conversations`).Scan(&messageCount))
	assert.Equal(50, messageCount, "conversation message_count")
	var status string
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT status FROM sync_runs`).Scan(&status))
	assert.Equal(store.SyncStatusFailed, status)
	var rawCount int
	require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM message_raw`).Scan(&rawCount))
	require.Equal(50, rawCount)
	summary, err := imp.ImportPath(t.Context(), dir)
	require.NoError(err)
	assert.Equal(1, summary.SMSImported)
}

// Ctrl-C right after an SMS's last recipient row commits must not leave
// that saved message out of full-text search while the import reports
// success.
// Not parallel: it replaces the process-wide slog default and SQL log options.
func TestImportPathCancelAfterRecipientsCommitIndexesMessage(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	if !f.Store.FTS5Available() {
		t.Skip("FTS5 not available")
	}
	dir := t.TempDir()
	writeFile(t, filepath.Join(dir, "messages.xml"), `<smses count="1">
  <sms address="+15551234567" date="1717214400000" type="1" body="searchablemarker text" read="1" status="-1" contact_name="Alice" />
</smses>`)

	queryCtx := context.WithoutCancel(t.Context())
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := testutil.CancelAfterCommit(t, cancel, func() bool {
		var count int
		require.NoError(f.Store.DB().QueryRowContext(queryCtx,
			`SELECT COUNT(*) FROM message_recipients WHERE recipient_type = 'to'`).Scan(&count))
		return count > 0
	})

	imp := NewImporter(f.Store, ImportOptions{OwnerPhone: "+15550000001", IncludeSMS: true})
	_, err := imp.ImportPath(ctx, dir)
	require.True(canceled(), "the cancel must land after the recipient rows commit")
	require.NoError(err)

	ids, total, err := f.Store.SearchMessageIDsQueryContext(t.Context(), &search.Query{TextTerms: []string{"searchablemarker"}}, 10)
	require.NoError(err)
	require.Equal(int64(1), total, "the saved message must be searchable")
	require.Len(ids, 1)
}
