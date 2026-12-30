package store_test

import (
	"strings"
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
	arrived := f.NewMessage().WithSourceMessageID("arrived").Create(t, f.Store)
	require.NoError(t, f.Store.UpsertMessageRaw(arrived, []byte("Subject: arrived\r\n\r\nbody")))
	for _, item := range []store.SyncRunItem{
		{SourceMessageID: "/mail/a.eml", Status: "error", ErrorKind: "directory_read_error"},
		{SourceMessageID: "mbox:/exports/mail.mbox#7", Status: "error", ErrorKind: "mbox_too_large", ErrorMessage: "/exports/mail.mbox, message 7"},
		{SourceMessageID: "missing", Status: "error", ErrorKind: "fetch_error", ErrorMessage: "HTTP 500"},
		{SourceMessageID: "stored", Status: "error", ErrorKind: "attachment_error"},
		{SourceMessageID: "future", Status: "error", ErrorKind: "future_error"},
		// The message's arrival settles a failure to archive it.
		{SourceMessageID: "arrived", Status: "error", ErrorKind: "ingest_error"},
		{SourceMessageID: "/mail/c.eml", Status: "error", ErrorKind: "directory_read_error"},
	} {
		item.SyncRunID, item.Phase = run, "ingest"
		require.NoError(t, f.Store.RecordSyncRunItemContext(t.Context(), item))
	}

	summary, err := f.Store.SummarizeUnresolved(t.Context(), f.Source.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(6), summary.Messages)
	assert.True(t, summary.FromImports, "file import failures remain")
	assert.False(t, summary.FromPst, "no PST import failures")
	assert.True(t, summary.FromSyncs, "sync failures remain")
	assert.False(t, summary.ImportsNeedAttachments, "only a sync misses attachments")
	assert.Equal(t, []store.UnresolvedItemGroup{
		{Cause: store.UnresolvedCauseUnreadable, Count: 2, Examples: []string{"/mail/a.eml", "/mail/c.eml"}},
		{Cause: store.UnresolvedCauseTooLarge, Count: 1, Examples: []string{"/exports/mail.mbox, message 7"}},
		{Cause: store.UnresolvedCauseDownload, Count: 1, Examples: []string{}},
		{Cause: store.UnresolvedCauseAttachments, Count: 1, Examples: []string{"Quarterly plan · 2026-03-04"}},
		{Cause: store.UnresolvedCauseOther, Count: 1, Examples: []string{}},
	}, summary.Groups)
	t.Run("stored message requires raw", func(t *testing.T) {
		f := storetest.New(t)
		id := f.NewMessage().WithSourceMessageID("missing-raw").WithSubject("Example").Create(t, f.Store)
		run := f.StartSync()
		require.NoError(t, f.Store.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: run, SourceMessageID: "missing-raw", Phase: "fetch", Status: "error", ErrorKind: "fetch_error"}))
		summary, err := f.Store.SummarizeUnresolved(t.Context(), f.Source.ID)
		require.NoError(t, err)
		require.Equal(t, int64(1), summary.Messages)
		require.NoError(t, f.Store.UpsertMessageRaw(id, []byte("Subject: Example\r\n\r\nbody")))
		summary, err = f.Store.SummarizeUnresolved(t.Context(), f.Source.ID)
		require.NoError(t, err)
		assert.Empty(t, summary.Groups)
	})
}

func TestSummarizeDiscordSkippedRows(t *testing.T) {
	f := storetest.New(t)
	source, err := f.Store.GetOrCreateSourceContext(t.Context(), "discord_package", "100000000000000001")
	require.NoError(t, err)
	start := func(kind string) int64 {
		t.Helper()
		id, err := f.Store.StartSyncContext(t.Context(), source.ID, kind)
		require.NoError(t, err)
		return id
	}
	record := func(run int64, item store.SyncRunItem) {
		t.Helper()
		item.SyncRunID = run
		require.NoError(t, f.Store.RecordSyncRunItemContext(t.Context(), item))
	}
	complete := func(run int64) {
		t.Helper()
		require.NoError(t, f.Store.CompleteSyncContext(t.Context(), run, ""))
	}
	path := "Messages/c200000000000000001/messages.json"
	skips := []store.SyncRunItem{
		{SourceMessageID: "1", Phase: path, Status: "skipped", ErrorKind: "empty_record", ErrorMessage: "record 1"},
		{Phase: path, Status: "skipped", ErrorKind: "missing_id", ErrorMessage: "record 2"},
		{SourceMessageID: "2", Phase: path, Status: "skipped", ErrorKind: "malformed_record", ErrorMessage: "record 3"},
		{SourceMessageID: "3", Phase: path, Status: "skipped", ErrorKind: "empty_record", ErrorMessage: "record 4"},
	}
	first := start("import-discord-package")
	for _, item := range skips {
		record(first, item)
	}
	complete(first)
	replay := start("import-discord-package")
	record(replay, skips[0])
	record(replay, skips[1])
	complete(replay)
	other := start("import-other")
	record(other, store.SyncRunItem{SourceMessageID: "1", Phase: "ingest", Status: "resolved"})
	complete(other)

	summary, err := f.Store.SummarizeUnresolved(t.Context(), source.ID)
	require.NoError(t, err)
	assert.EqualValues(t, 4, summary.Messages)
	require.Equal(t, []store.UnresolvedItemGroup{{Cause: store.UnresolvedCauseDiscordSkipped, Count: 4, Examples: []string{
		path + " · record 1: empty record", path + " · record 2: missing id", path + " · record 3: malformed record",
	}}}, summary.Groups)
	resolved := start("import-discord-package")
	record(resolved, store.SyncRunItem{SourceMessageID: "1", Phase: "ingest", Status: "resolved"})
	complete(resolved)
	summary, err = f.Store.SummarizeUnresolved(t.Context(), source.ID)
	require.NoError(t, err)
	assert.EqualValues(t, 3, summary.Messages)
	require.Len(t, summary.Groups, 1)
	assert.EqualValues(t, 3, summary.Groups[0].Count)
	assert.Contains(t, summary.Groups[0].Examples, path+" · record 2: missing id")
	later := start("import-discord-package")
	record(later, skips[0])
	record(later, store.SyncRunItem{SourceMessageID: "1", Phase: "fetch", Status: "ignored", ErrorKind: "other"})
	record(later, store.SyncRunItem{Phase: "other.json", Status: "skipped", ErrorKind: "missing_id", ErrorMessage: "record 2"})
	record(later, store.SyncRunItem{Phase: path, Status: "resolved"})
	complete(later)
	summary, err = f.Store.SummarizeUnresolved(t.Context(), source.ID)
	require.NoError(t, err)
	assert.EqualValues(t, 5, summary.Messages)
	ids, err := f.Store.UnresolvedDiscordSkipIDs(t.Context(), source.ID)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"1": true, "2": true, "3": true}, ids)
}

func TestDiscordSkipsSettledByFirstArchive(t *testing.T) {
	f := storetest.New(t)
	source, err := f.Store.GetOrCreateSourceContext(t.Context(), "discord_package", "100000000000000001")
	require.NoError(t, err)
	conversation, err := f.Store.EnsureConversation(t.Context(), source.ID, "channel", "Channel")
	require.NoError(t, err)
	for _, tc := range []struct{ id, archived, format string }{
		{"recovered", "2002-01-01 00:00:00", "discord_package_json"},
		{"earlier", "2000-01-01 00:00:00", "discord_package_json"},
		{"skipped-again", "2002-01-01 00:00:00", "discord_package_json"},
		{"same-time", "2001-01-01 00:00:00", "discord_package_json"},
		{"other-format", "2002-01-01 00:00:00", "mime"},
	} {
		_, err := f.Store.PersistMessageContext(t.Context(), &store.MessagePersistData{
			Message: &store.Message{SourceID: source.ID, ConversationID: conversation, SourceMessageID: tc.id, MessageType: "discord"},
			RawMIME: []byte("synthetic"), RawFormat: tc.format,
		})
		require.NoError(t, err)
		_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET archived_at = ? WHERE source_id = ? AND source_message_id = ?`), tc.archived, source.ID, tc.id)
		require.NoError(t, err)
	}
	otherID := f.CreateMessage("other-source")
	require.NoError(t, f.Store.UpsertMessageRawWithFormat(otherID, []byte("synthetic"), "discord_package_json"))
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET archived_at = ? WHERE id = ?`), "2002-01-01 00:00:00", otherID)
	require.NoError(t, err)
	oldRun, err := f.Store.StartSyncContext(t.Context(), source.ID, "import-discord-package")
	require.NoError(t, err)
	for _, id := range []string{"recovered", "earlier", "skipped-again", "same-time", "other-format", "other-source", ""} {
		require.NoError(t, f.Store.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: oldRun, SourceMessageID: id, Phase: "messages.json", Status: "skipped", ErrorKind: "empty_record", ErrorMessage: "record 1"}))
	}
	require.NoError(t, f.Store.CompleteSyncContext(t.Context(), oldRun, ""))
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE sync_run_items SET created_at = ? WHERE sync_run_id = ?`), "2001-01-01 00:00:00", oldRun)
	require.NoError(t, err)
	laterRun, err := f.Store.StartSyncContext(t.Context(), source.ID, "import-discord-package")
	require.NoError(t, err)
	require.NoError(t, f.Store.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: laterRun, SourceMessageID: "skipped-again", Phase: "messages.json", Status: "skipped", ErrorKind: "empty_record", ErrorMessage: "record 1"}))
	require.NoError(t, f.Store.CompleteSyncContext(t.Context(), laterRun, ""))
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE sync_run_items SET created_at = ? WHERE sync_run_id = ?`), "2003-01-01 00:00:00", laterRun)
	require.NoError(t, err)

	summary, err := f.Store.SummarizeUnresolved(t.Context(), source.ID)
	require.NoError(t, err)
	assert.EqualValues(t, 6, summary.Messages)
	ids, err := f.Store.UnresolvedDiscordSkipIDs(t.Context(), source.ID)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"earlier": true, "skipped-again": true, "same-time": true, "other-format": true, "other-source": true}, ids)
}

func TestDiscordLegacySaveAndUnrelatedUpdateHaveSameTimestampEvidence(t *testing.T) {
	f := storetest.New(t)
	source, err := f.Store.GetOrCreateSourceContext(t.Context(), "discord_package", "100000000000000001")
	require.NoError(t, err)
	conversation, err := f.Store.EnsureConversation(t.Context(), source.ID, "channel", "Channel")
	require.NoError(t, err)
	persist := func(id string) {
		t.Helper()
		_, err := f.Store.PersistMessageContext(t.Context(), &store.MessagePersistData{
			Message: &store.Message{SourceID: source.ID, ConversationID: conversation, SourceMessageID: id, MessageType: "discord"},
			RawMIME: []byte(`{"ID":"` + id + `"}`), RawFormat: "discord_package_json",
		})
		require.NoError(t, err)
	}
	for _, id := range []string{"reimported", "edited"} {
		persist(id)
	}
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET archived_at = ? WHERE source_id = ?`), "2000-01-01 00:00:00", source.ID)
	require.NoError(t, err)
	run, err := f.Store.StartSyncContext(t.Context(), source.ID, "import-discord-package")
	require.NoError(t, err)
	for _, id := range []string{"reimported", "edited"} {
		require.NoError(t, f.Store.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: run, SourceMessageID: id, Phase: "messages.json", Status: "skipped", ErrorKind: "empty_record", ErrorMessage: "record 1"}))
	}
	require.NoError(t, f.Store.CompleteSyncContext(t.Context(), run, ""))
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE sync_run_items SET created_at = ? WHERE sync_run_id = ?`), "2001-01-01 00:00:00", run)
	require.NoError(t, err)
	// Old package imports saved a message without recording a resolved item.
	persist("reimported")
	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET indexing_version = ? WHERE source_id = ? AND source_message_id = ?`), 2, source.ID, "edited")
	require.NoError(t, err)
	for _, id := range []string{"reimported", "edited"} {
		var archivedBefore, modifiedAfter bool
		err := f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`SELECT m.archived_at < i.created_at, m.last_modified > i.created_at FROM messages m JOIN sync_run_items i ON i.source_message_id = m.source_message_id WHERE m.source_id = ? AND i.sync_run_id = ? AND m.source_message_id = ?`), source.ID, run, id).Scan(&archivedBefore, &modifiedAfter)
		require.NoError(t, err)
		assert.True(t, archivedBefore, id)
		assert.True(t, modifiedAfter, id)
	}
	summary, err := f.Store.SummarizeUnresolved(t.Context(), source.ID)
	require.NoError(t, err)
	assert.EqualValues(t, 2, summary.Messages)
}

func TestSummarizeUnresolvedIMAPMembership(t *testing.T) {
	f := newIMAPMembershipFixture(t)
	archived := f.createMessage(t, "Archive|1", "")
	require.NoError(t, f.store.ApplyIMAPMailboxDeltas(f.source.ID, []store.IMAPMailboxDelta{{
		Mailbox: "INBOX", State: store.IMAPFolderState{Mailbox: "INBOX", UIDValidity: 7, UIDNext: 4},
		Memberships: []store.IMAPMembershipObservation{{UID: 1, SourceMessageID: "INBOX|1", CanonicalSourceMessageID: "Archive|1"}},
	}}))
	run, err := f.store.StartSync(f.source.ID, "incremental")
	require.NoError(t, err)
	for _, id := range []string{"INBOX|1", "INBOX|2", "INBOX|4", "Excluded|3"} {
		require.NoError(t, f.store.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: run, SourceMessageID: id, Phase: "fetch", Status: "error", ErrorKind: "fetch_error"}))
	}
	summary, err := f.store.SummarizeUnresolved(t.Context(), f.source.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(4), summary.Messages)
	require.NoError(t, f.store.UpsertMessageRaw(archived, []byte("Subject: archived\r\n\r\nbody")))
	summary, err = f.store.SummarizeUnresolved(t.Context(), f.source.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(3), summary.Messages)
	assert.True(t, summary.FromSyncs)
	assert.False(t, summary.FromImports)
	require.Len(t, summary.Groups, 1)
	assert.Equal(t, int64(3), summary.Groups[0].Count)
	assert.Equal(t, []string{"INBOX", "Excluded"}, summary.Groups[0].Examples)
}

func TestSummarizeUnresolvedKeepsImageGuidanceAfterAnotherFailure(t *testing.T) {
	f := storetest.New(t)
	for _, kind := range []string{"directory_remote_image", "directory_too_large+remote_image"} {
		run := f.StartSync()
		require.NoError(t, f.Store.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: run, SourceMessageID: "/mail/a.eml", Phase: "ingest", Status: "error", ErrorKind: kind}))
		require.NoError(t, f.Store.FailSync(run, "completed with 1 errors"))
	}
	summary, err := f.Store.SummarizeUnresolved(t.Context(), f.Source.ID)
	require.NoError(t, err)
	assert.True(t, summary.PendingImages)
	assert.Equal(t, store.UnresolvedCauseTooLarge, summary.Groups[0].Cause)
}

func TestSummarizeUnresolvedKeepsFileFailuresThroughIncrementalSync(t *testing.T) {
	f := storetest.New(t)
	run, err := f.Store.StartSync(f.Source.ID, "import-eml")
	require.NoError(t, err)
	require.NoError(t, f.Store.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: run, SourceMessageID: "/mail/a.eml", Phase: "ingest", Status: "error", ErrorKind: "directory_attachment"}))
	require.NoError(t, f.Store.FailSync(run, "completed with 1 errors"))
	incremental, err := f.Store.StartSync(f.Source.ID, "incremental")
	require.NoError(t, err)
	require.NoError(t, f.Store.CompleteSync(incremental, ""))
	summary, err := f.Store.SummarizeUnresolved(t.Context(), f.Source.ID)
	require.NoError(t, err)
	assert.EqualValues(t, 1, summary.Messages, "an incremental sync rereads no file")
}

func TestSummarizeUnresolvedSeparatesPstOmissions(t *testing.T) {
	f := storetest.New(t)
	run, err := f.Store.StartSync(f.Source.ID, "import-pst")
	require.NoError(t, err)
	for _, item := range []store.SyncRunItem{
		{SourceMessageID: "pst-a-1", ErrorKind: "pst_too_large", ErrorMessage: `a.pst › "Big" in Inbox`},
		{SourceMessageID: "pst-a-2#attachments", ErrorKind: "pst_attachments_too_large", ErrorMessage: `a.pst › "Same" in Inbox`},
		{SourceMessageID: "pst-a-3#attachments", ErrorKind: "pst_attachments_too_large", ErrorMessage: `a.pst › "Same" in Inbox`},
		{SourceMessageID: "pst-a-1#attachments", ErrorKind: "pst_attachments_too_large", ErrorMessage: `a.pst › "Big" in Inbox`},
		{SourceMessageID: "pst-a-4#attachments", ErrorKind: "pst_attachments_unreadable", ErrorMessage: `a.pst › "Pics" in Inbox`},
		{SourceMessageID: "pst-a-5#attachments", ErrorKind: "pst_attachments_mixed", ErrorMessage: `a.pst › "Files" in Inbox`},
		{SourceMessageID: "pst-folder-a-Archive", ErrorKind: "pst_folder_unreadable", ErrorMessage: "a.pst › Archive"},
	} {
		item.SyncRunID, item.Phase, item.Status = run, "ingest", "error"
		require.NoError(t, f.Store.RecordSyncRunItemContext(t.Context(), item))
	}
	summary, err := f.Store.SummarizeUnresolved(t.Context(), f.Source.ID)
	require.NoError(t, err)
	assert.Equal(t, []store.UnresolvedItemGroup{
		{Cause: store.UnresolvedCauseFolders, Count: 1, Examples: []string{"a.pst › Archive"}},
		{Cause: store.UnresolvedCauseTooLarge, Count: 1, Examples: []string{`a.pst › "Big" in Inbox`}},
		{Cause: store.UnresolvedCauseAttachmentsTooLarge, Count: 3, Examples: []string{`a.pst › "Same" in Inbox`, `a.pst › "Big" in Inbox`}},
		{Cause: store.UnresolvedCauseAttachments, Count: 2, Examples: []string{`a.pst › "Pics" in Inbox`, `a.pst › "Files" in Inbox`}},
	}, summary.Groups)
	assert.Equal(t, int64(5), summary.Messages, "a message in two groups counts once, and folders are not messages")
	assert.False(t, summary.FromImports, "PST omissions are apart from other file imports")
	assert.False(t, summary.FromSyncs)
	assert.True(t, summary.FromPst)
	assert.True(t, summary.ImportsNeedAttachments)
}

func TestSummarizeUnresolvedKeepsOtherImportersSuffixedNames(t *testing.T) {
	f := storetest.New(t)
	run, err := f.Store.StartSync(f.Source.ID, "import-maildir")
	require.NoError(t, err)
	for _, id := range []string{"maildir:/mail/new/message", "maildir:/mail/new/message#attachments"} {
		require.NoError(t, f.Store.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: run, SourceMessageID: id, Phase: "ingest", Status: "error", ErrorKind: "directory_ingest_error"}))
	}
	summary, err := f.Store.SummarizeUnresolved(t.Context(), f.Source.ID)
	require.NoError(t, err)
	assert.Equal(t, int64(2), summary.Messages)
}

func TestSummarizeUnresolvedCountsPstMessageOncePerCause(t *testing.T) {
	f := storetest.New(t)
	for _, item := range []store.SyncRunItem{
		{SourceMessageID: "pst-a-1", ErrorKind: "pst_attachment", ErrorMessage: `a.pst › "Pics" in Inbox`},
		{SourceMessageID: "pst-a-1#attachments", ErrorKind: "pst_attachments_unreadable", ErrorMessage: `a.pst › "Pics" in Inbox`},
	} {
		// Each import records one.
		run, err := f.Store.StartSync(f.Source.ID, "import-pst")
		require.NoError(t, err)
		item.SyncRunID, item.Phase, item.Status = run, "ingest", "error"
		require.NoError(t, f.Store.RecordSyncRunItemContext(t.Context(), item))
		require.NoError(t, f.Store.FailSync(run, "completed with 1 errors"))
	}
	summary, err := f.Store.SummarizeUnresolved(t.Context(), f.Source.ID)
	require.NoError(t, err)
	assert.Equal(t, []store.UnresolvedItemGroup{
		{Cause: store.UnresolvedCauseAttachments, Count: 1, Examples: []string{`a.pst › "Pics" in Inbox`}},
	}, summary.Groups)
	assert.Equal(t, int64(1), summary.Messages)
}

func TestSummarizeUnresolvedCountsPendingPstSaveAsItsMessage(t *testing.T) {
	hash := strings.Repeat("a", 64)
	for _, tc := range []struct {
		name, importer, example string
		items                   []store.SyncRunItem
		groups                  []store.UnresolvedItemGroup
	}{
		{"pst", "import-pst", `a.pst › "Pics" in Inbox`, []store.SyncRunItem{
			{SourceMessageID: "pst-a-1", ErrorKind: "pst_attachment"},
			{SourceMessageID: "pst-a-1#saving", ErrorKind: "pst_attachment"},
		}, []store.UnresolvedItemGroup{{Cause: store.UnresolvedCauseAttachments, Count: 1, Examples: []string{`a.pst › "Pics" in Inbox`}}}},
		{"mbox failure and marker", "import-mbox", "mail#old.mbox, message 1", []store.SyncRunItem{
			{SourceMessageID: "mbox:/mail#old.mbox#1", ErrorKind: "mbox_attachment"},
			{SourceMessageID: "mbox:/mail#old.mbox#1#" + hash + "#saving", ErrorKind: "mbox_ingest"},
		}, []store.UnresolvedItemGroup{{Cause: store.UnresolvedCauseAttachments, Count: 1, Examples: []string{"mail#old.mbox, message 1"}}}},
		{"mbox marker alone", "import-mbox", "mail.mbox, message 1", []store.SyncRunItem{
			{SourceMessageID: "mbox:/mail.mbox#1#" + hash + "#saving", ErrorKind: "mbox_ingest"},
		}, []store.UnresolvedItemGroup{{Cause: store.UnresolvedCauseSave, Count: 1, Examples: []string{"mail.mbox, message 1"}}}},
		{"mbox failure and marker for the message alone", "import-mbox", "mail.mbox, message 1", []store.SyncRunItem{
			{SourceMessageID: "mbox:/mail.mbox#1", ErrorKind: "mbox_attachment"},
			{SourceMessageID: "mbox:/mail.mbox#1#" + hash + store.MboxKeySuffix + "#saving", ErrorKind: "mbox_ingest"},
		}, []store.UnresolvedItemGroup{{Cause: store.UnresolvedCauseAttachments, Count: 1, Examples: []string{"mail.mbox, message 1"}}}},
		{"directory failure and marker", "import-eml", "/mail/a.eml", []store.SyncRunItem{
			{SourceMessageID: "/mail/a.eml", ErrorKind: "directory_attachment"},
			{SourceMessageID: "/mail/a.eml#saving", ErrorKind: "directory_ingest_error+attachment"},
		}, []store.UnresolvedItemGroup{{Cause: store.UnresolvedCauseAttachments, Count: 1, Examples: []string{"/mail/a.eml"}}}},
		{"directory marker alone", "import-eml", "/mail/a.eml", []store.SyncRunItem{
			{SourceMessageID: "/mail/a.eml#saving", ErrorKind: "directory_ingest_error+attachment"},
		}, []store.UnresolvedItemGroup{{Cause: store.UnresolvedCauseSave, Count: 1, Examples: []string{"/mail/a.eml"}}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := storetest.New(t)
			run, err := f.Store.StartSync(f.Source.ID, tc.importer)
			require.NoError(t, err)
			for _, item := range tc.items {
				item.SyncRunID, item.Phase, item.Status, item.ErrorMessage = run, "ingest", "error", tc.example
				require.NoError(t, f.Store.RecordSyncRunItemContext(t.Context(), item))
			}
			summary, err := f.Store.SummarizeUnresolved(t.Context(), f.Source.ID)
			require.NoError(t, err)
			assert.Equal(t, tc.groups, summary.Groups)
			assert.Equal(t, int64(1), summary.Messages)
		})
	}
}

func TestSummarizeUnresolvedNotesImportAttachmentNeeds(t *testing.T) {
	for _, tc := range []struct {
		kind string
		need bool
	}{
		{"mbox_attachment", true},
		{"directory_too_large+remote_image", true},
		{"pst_attachments_unreadable", true},
		{"attachment_error", false},
		{"mbox_too_large", false},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			f := storetest.New(t)
			run := f.StartSync()
			require.NoError(t, f.Store.RecordSyncRunItemContext(t.Context(), store.SyncRunItem{SyncRunID: run, SourceMessageID: "item", Phase: "ingest", Status: "error", ErrorKind: tc.kind}))
			summary, err := f.Store.SummarizeUnresolved(t.Context(), f.Source.ID)
			require.NoError(t, err)
			assert.Equal(t, tc.need, summary.ImportsNeedAttachments)
		})
	}
}
