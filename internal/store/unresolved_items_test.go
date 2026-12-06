package store_test

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestSummarizeUnresolvedItems(t *testing.T) {
	f := storetest.New(t)
	run := f.StartSync()
	f.NewMessage().WithSourceMessageID("stored").WithSubject("Quarterly plan").WithSentAt(time.Date(2026, 3, 4, 0, 0, 0, 0, time.UTC)).Create(t, f.Store)
	f.NewMessage().WithSourceMessageID("arrived").Create(t, f.Store)
	for _, item := range []store.SyncRunItem{
		{SourceMessageID: "/mail/a.eml", Status: "error", ErrorKind: "directory_read_error"},
		{SourceMessageID: "mbox:/exports/mail.mbox#7", Status: "error", ErrorKind: "mbox_too_large", ErrorMessage: "/exports/mail.mbox, message 7"},
		{SourceMessageID: "missing", Status: "error", ErrorKind: "fetch_error", ErrorMessage: "HTTP 500"},
		{SourceMessageID: "stored", Status: "error", ErrorKind: "attachment_error"},
		{SourceMessageID: "future", Status: "error", ErrorKind: "future_error"},
		// The message's arrival settles a failure to archive it.
		{SourceMessageID: "arrived", Status: "error", ErrorKind: "ingest_error"},
		// A later outcome supersedes an earlier error.
		{SourceMessageID: "deleted", Status: "error", ErrorKind: "fetch_error"},
		{SourceMessageID: "deleted", Status: "skipped", ErrorKind: "gmail_not_found"},
		{SourceMessageID: "/mail/b.eml", Status: "error", ErrorKind: "directory_ingest_error"},
		{SourceMessageID: "/mail/b.eml", Status: "resolved"},
		{SourceMessageID: "/mail/c.eml", Status: "error", ErrorKind: "directory_read_error"},
	} {
		item.SyncRunID, item.Phase = run, "ingest"
		require.NoError(t, f.Store.RecordSyncRunItemContext(t.Context(), item))
	}

	summary, err := f.Store.SummarizeUnresolved(t.Context(), f.Source.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(6), summary.Messages)
	assert.Equal(t, []int64{run}, summary.RunIDs)
	assert.Equal(t, []store.UnresolvedItemGroup{
		{Cause: store.UnresolvedCauseUnreadable, Count: 2, Examples: []string{"a.eml", "c.eml"}},
		{Cause: store.UnresolvedCauseTooLarge, Count: 1, Examples: []string{"/exports/mail.mbox, message 7"}},
		{Cause: store.UnresolvedCauseDownload, Count: 1, Examples: []string{}},
		{Cause: store.UnresolvedCauseAttachments, Count: 1, Examples: []string{"Quarterly plan · 2026-03-04"}},
		{Cause: store.UnresolvedCauseOther, Count: 1, Examples: []string{}},
	}, summary.Groups)
}
