package sync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sqltrace"
	testemail "go.kenn.io/msgvault/internal/testutil/email"
)

func TestIncrementalAttachmentRepairDefersUndecodableRAW(t *testing.T) {
	e := attachmentPersistenceEnv(t)
	ctx := t.Context()
	blocked := filepath.Join(e.TmpDir, "blocked")
	require.NoError(t, os.WriteFile(blocked, []byte("synthetic non-directory"), 0600))
	const broken, decodable = "broken", "decodable"
	brokenRAW := []byte(strings.Replace(string(testMIMEWithAttachment()), "SGVsbG8gV29ybGQh", "S", 1))
	e.Mock.AddMessage(broken, testMIMEWithAttachment(), []string{"INBOX"})
	e.Mock.AddMessage(decodable, testMIMEWithAttachment(), []string{"INBOX"})
	seed, err := New(e.Mock, e.Store, &Options{AttachmentsDir: blocked}).Full(ctx, testEmail)
	require.NoError(t, err)
	require.EqualValues(t, 2, seed.Errors)

	source := e.CreateSource(t)
	ids, err := e.Store.MessageExistsBatchContext(ctx, source.ID, []string{broken, decodable})
	require.NoError(t, err)
	require.Len(t, ids, 2)
	require.NoError(t, e.Store.UpsertMessageRaw(ids[broken], brokenRAW))
	dir := filepath.Join(e.TmpDir, "attachments")
	e.Mock.GetMessageCalls = nil

	replay := func(wantInconclusive int) int64 {
		t.Helper()
		service := New(e.Mock, e.Store, &Options{AttachmentsDir: dir})
		summary, err := service.Incremental(ctx, source)
		require.NoError(t, err)
		assert.Zero(t, summary.Errors)
		run, err := e.Store.GetLastSuccessfulSync(source.ID)
		require.NoError(t, err)
		assert.Zero(t, run.ErrorsCount)
		items, err := e.Store.ListSyncRunItemsContext(ctx, summary.SyncRunID, store.SyncRunItemStatusSkipped, 10)
		require.NoError(t, err)
		require.Len(t, items, wantInconclusive)
		for _, item := range items {
			assert.Equal(t, "attachment_inconclusive", item.ErrorKind)
			assert.Equal(t, broken, item.SourceMessageID)
		}
		return summary.SyncRunID
	}
	assertRestored := func(messageID int64) {
		t.Helper()
		refs, err := e.Store.MessageMIMEAttachmentsContext(ctx, messageID)
		require.NoError(t, err)
		require.Len(t, refs, 1)
		content, err := os.ReadFile(filepath.Join(dir, refs[0].StoragePath))
		require.NoError(t, err)
		assert.Equal(t, []byte("Hello World!"), content)
	}

	assertDormant := func() {
		t.Helper()
		service := New(e.Mock, e.Store, &Options{AttachmentsDir: dir})
		pending, err := service.pendingAcquisitionReplayIDs(ctx, source.ID)
		require.NoError(t, err)
		assert.Empty(t, pending, "unchanged RAW must stay out of the replay loop")
	}

	replay(1)
	assertRestored(ids[decodable])
	items, err := DiagnoseAcquisitionContext(ctx, e.Store, source.ID)
	require.NoError(t, err)
	// Exercise diagnosis against an actual deferred repair.
	assert.Contains(t, items, AcquisitionDiagnosticItem{broken, store.SyncRunItemPhaseAttachmentRepair, syncItemKindAttachmentInconclusive, AcquisitionDeferred})
	assertDormant()
	replay(0)
	assertDormant()
	lastRun := replay(0)

	// Simulate an archive whose last observation came from the previous decoder.
	require.NoError(t, e.Store.RecordSyncRunItemContext(ctx, store.SyncRunItem{
		SyncRunID:       lastRun,
		SourceMessageID: broken,
		Phase:           store.SyncRunItemPhaseAttachmentRepair,
		Status:          store.SyncRunItemStatusSkipped,
		ErrorKind:       syncItemKindAttachmentInconclusive,
		ErrorMessage:    fmt.Sprintf("MIME decoder v%d", mime.DecoderVersion-1),
	}))
	replay(1)
	assertDormant()

	deferred, err := e.Store.ListDeferredAttachmentRepairsContext(ctx, source.ID)
	require.NoError(t, err)
	require.Len(t, deferred, 1)
	assert.Equal(t, fmt.Sprintf("MIME decoder v%d", mime.DecoderVersion), deferred[0].Detail)
	assert.Empty(t, e.Mock.GetMessageCalls, "local repair should never refetch retained RAW")
}

func TestHistoryDefersIncompleteMIMEOnFirstIngest(t *testing.T) {
	e := attachmentPersistenceEnv(t)
	ctx := t.Context()
	source := e.CreateSourceWithHistory(t, "1000")
	opts := &Options{AttachmentsDir: filepath.Join(e.TmpDir, "attachments")}
	const id = "first-in-history"
	raw := []byte(strings.Replace(string(testMIMEWithAttachment()), "SGVsbG8gV29ybGQh", "S", 1))
	e.Mock.AddMessage(id, raw, []string{"INBOX"})
	e.SetHistory(1001, historyAdded(id))

	summary, err := New(e.Mock, e.Store, opts).Incremental(ctx, source)
	require.NoError(t, err)
	assert.Zero(t, summary.Errors)
	items, err := e.Store.ListSyncRunItemsContext(ctx, summary.SyncRunID, store.SyncRunItemStatusSkipped, 10)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, id, items[0].SourceMessageID)
	assert.Equal(t, syncItemKindAttachmentInconclusive, items[0].ErrorKind)
	assert.Equal(t, fmt.Sprintf("MIME decoder v%d", mime.DecoderVersion), items[0].ErrorMessage)
}

func TestIncompleteMIMEAttachmentWriteRetriesWithUnchangedRAW(t *testing.T) {
	e := attachmentPersistenceEnv(t)
	ctx := t.Context()
	dir := filepath.Join(e.TmpDir, "attachments")
	require.NoError(t, os.WriteFile(dir, []byte("synthetic non-directory"), 0600))
	const id = "partially-decoded"
	raw := testemail.NewMessage().
		WithAttachment("good.bin", "application/octet-stream", []byte("recoverable")).
		WithAttachment("bad.bin", "application/octet-stream", []byte("Hello World!")).
		Bytes()
	raw = []byte(strings.Replace(string(raw), "SGVsbG8gV29ybGQh", "S", 1))
	parsed, err := mime.Parse(raw)
	require.NoError(t, err)
	require.True(t, parsed.Incomplete)
	require.Len(t, parsed.Attachments, 2)
	require.Equal(t, []byte("recoverable"), parsed.Attachments[0].Content)
	require.Empty(t, parsed.Attachments[1].Content)
	e.Mock.AddMessage(id, raw, []string{"INBOX"})

	opts := &Options{AttachmentsDir: dir}
	first, err := New(e.Mock, e.Store, opts).Full(ctx, testEmail)
	require.NoError(t, err)
	require.EqualValues(t, 1, first.Errors)
	source := e.CreateSource(t)
	ids, err := e.Store.MessageExistsBatchContext(ctx, source.ID, []string{id})
	require.NoError(t, err)
	require.Contains(t, ids, id)
	messageID := ids[id]
	refs, err := e.Store.MessageMIMEAttachmentsContext(ctx, messageID)
	require.NoError(t, err)
	require.Empty(t, refs)
	attachmentCount := func() int {
		t.Helper()
		var count int
		require.NoError(t, e.Store.DB().QueryRowContext(ctx, e.Store.Rebind(
			"SELECT attachment_count FROM messages WHERE id = ?"), messageID).Scan(&count))
		return count
	}
	require.Equal(t, 2, attachmentCount())
	debt, err := e.Store.ListUnresolvedSyncItemErrors(ctx, source.ID)
	require.NoError(t, err)
	require.Len(t, debt, 1)
	require.Equal(t, syncItemKindAttachmentError, debt[0].ErrorKind)

	require.NoError(t, os.Remove(dir))
	e.Mock.GetMessageCalls = nil
	service := New(e.Mock, e.Store, opts)
	require.ErrorIs(t, service.RepairMessageAttachments(ctx, RepairRequest{Reference: id}), errAttachmentRepairInconclusive)
	refs, err = e.Store.MessageMIMEAttachmentsContext(ctx, messageID)
	require.NoError(t, err)
	require.Empty(t, refs, "manual repair must leave incomplete MIME untouched")

	second, err := service.Incremental(ctx, source)
	require.NoError(t, err)
	assert.Zero(t, second.Errors)
	refs, err = e.Store.MessageMIMEAttachmentsContext(ctx, messageID)
	require.NoError(t, err)
	require.Len(t, refs, 1)
	assert.Equal(t, "good.bin", refs[0].Filename)
	content, err := os.ReadFile(filepath.Join(dir, refs[0].StoragePath))
	require.NoError(t, err)
	assert.Equal(t, []byte("recoverable"), content)
	assert.Equal(t, 2, attachmentCount())
	retained, err := e.Store.GetMessageRawContext(ctx, messageID)
	require.NoError(t, err)
	assert.Equal(t, raw, retained)
	assert.Empty(t, e.Mock.GetMessageCalls)
	deferred, err := e.Store.ListDeferredAttachmentRepairsContext(ctx, source.ID)
	require.NoError(t, err)
	require.Len(t, deferred, 1)
	assert.Equal(t, fmt.Sprintf("MIME decoder v%d", mime.DecoderVersion), deferred[0].Detail)
	pending, err := service.pendingAcquisitionReplayIDs(ctx, source.ID)
	require.NoError(t, err)
	assert.Empty(t, pending, "only the unchanged decode deferral should remain")
}

func TestLegacyCSVAttachmentWriteRetriesWithUnchangedRAW(t *testing.T) {
	e := attachmentPersistenceEnv(t)
	ctx := t.Context()
	dir := filepath.Join(e.TmpDir, "attachments")
	require.NoError(t, os.WriteFile(dir, []byte("synthetic non-directory"), 0600))
	const id = "legacy-csv"
	const payload = "first,last\r\nSample,Person"
	raw := testemail.LegacyCSV(true, testemail.LegacyCSVOptions{Payload: payload})
	e.Mock.AddMessage(id, raw, []string{"INBOX"})

	service := New(e.Mock, e.Store, &Options{AttachmentsDir: dir})
	first, err := service.Full(ctx, testEmail)
	require.NoError(t, err)
	require.EqualValues(t, 1, first.Errors)
	source := e.CreateSource(t)
	ids, err := e.Store.MessageExistsBatchContext(ctx, source.ID, []string{id})
	require.NoError(t, err)
	require.Contains(t, ids, id)
	messageID := ids[id]
	debt, err := e.Store.ListUnresolvedSyncItemErrors(ctx, source.ID)
	require.NoError(t, err)
	require.Len(t, debt, 1)
	require.Equal(t, syncItemKindAttachmentError, debt[0].ErrorKind)

	require.NoError(t, os.Remove(dir))
	e.Mock.GetMessageCalls = nil
	service = New(e.Mock, e.Store, &Options{AttachmentsDir: dir})
	require.ErrorIs(t, service.RepairMessageAttachments(ctx, RepairRequest{Reference: id}), errAttachmentRepairInconclusive)
	refs, err := e.Store.MessageMIMEAttachmentsContext(ctx, messageID)
	require.NoError(t, err)
	require.Empty(t, refs)

	second, err := service.Incremental(ctx, source)
	require.NoError(t, err)
	require.Zero(t, second.Errors)
	refs, err = e.Store.MessageMIMEAttachmentsContext(ctx, messageID)
	require.NoError(t, err)
	require.Len(t, refs, 1)
	assert.Equal(t, "example.csv", refs[0].Filename)
	content, err := os.ReadFile(filepath.Join(dir, refs[0].StoragePath))
	require.NoError(t, err)
	assert.Equal(t, []byte(payload), content)
	retained, err := e.Store.GetMessageRawContext(ctx, messageID)
	require.NoError(t, err)
	assert.Equal(t, raw, retained)
	assert.Empty(t, e.Mock.GetMessageCalls)
}

func TestIncompleteMIMERepairRejectsConflictingAttachment(t *testing.T) {
	buildRAW := func(filename, content string, extra bool) []byte {
		message := testemail.NewMessage().
			WithAttachment(filename, "application/octet-stream", []byte(content)).
			WithAttachment("bad.bin", "application/octet-stream", []byte("Hello World!"))
		if extra {
			message.WithAttachment("new.bin", "application/octet-stream", []byte("new bytes"))
		}
		return []byte(strings.Replace(string(message.Bytes()), "SGVsbG8gV29ybGQh", "S", 1))
	}
	for _, conflict := range []bool{true, false} {
		t.Run(fmt.Sprintf("conflict=%t", conflict), func(t *testing.T) {
			e := attachmentPersistenceEnv(t)
			ctx := t.Context()
			dir := filepath.Join(e.TmpDir, "attachments")
			opts := &Options{AttachmentsDir: dir}
			const id = "part-conflict"
			e.Mock.AddMessage(id, buildRAW("original.bin", "original", false), []string{"INBOX"})
			seed, err := New(e.Mock, e.Store, opts).Full(ctx, testEmail)
			require.NoError(t, err)
			require.Zero(t, seed.Errors)
			source := e.CreateSource(t)
			ids, err := e.Store.MessageExistsBatchContext(ctx, source.ID, []string{id})
			require.NoError(t, err)
			require.Contains(t, ids, id)
			before, err := e.Store.MessageMIMEAttachmentsContext(ctx, ids[id])
			require.NoError(t, err)
			require.Len(t, before, 1)

			if conflict {
				raw := buildRAW("replacement.bin", "replaced", true)
				parsed, err := mime.Parse(raw)
				require.NoError(t, err)
				require.True(t, parsed.Incomplete)
				require.Len(t, parsed.Attachments, 3)
				require.Equal(t, before[0].SourcePartKey, parsed.Attachments[0].PartKey)
				// A changed RAW at the same part key simulates a conflicting decoder result.
				require.NoError(t, e.Store.UpsertMessageRaw(ids[id], raw))
				require.NoError(t, e.Store.RecordSyncRunItemContext(ctx, store.SyncRunItem{
					SyncRunID: seed.SyncRunID, SourceMessageID: id, Phase: store.SyncRunItemPhaseAttachmentRepair,
					Status: store.SyncRunItemStatusSkipped, ErrorKind: syncItemKindAttachmentInconclusive,
					ErrorMessage: fmt.Sprintf("MIME decoder v%d", mime.DecoderVersion-1),
				}))
				e.Mock.GetMessageCalls = nil
				result, err := New(e.Mock, e.Store, opts).Incremental(ctx, source)
				require.NoError(t, err)
				assert.EqualValues(t, 1, result.Errors)
				after, err := e.Store.MessageMIMEAttachmentsContext(ctx, ids[id])
				require.NoError(t, err)
				assert.Equal(t, before, after)
				for _, att := range []mime.Attachment{parsed.Attachments[0], parsed.Attachments[2]} {
					assert.NoFileExists(t, filepath.Join(dir, att.ContentHash[:2], att.ContentHash))
				}
				content, err := os.ReadFile(filepath.Join(dir, before[0].StoragePath))
				require.NoError(t, err)
				assert.Equal(t, []byte("original"), content)
			} else {
				// If that position is unreadable, preserve its evidence and save the new part.
				raw := []byte(strings.Replace(string(buildRAW("original.bin", "original", true)), "b3JpZ2luYWw=", "S", 1))
				require.NoError(t, e.Store.UpsertMessageRaw(ids[id], raw))
				require.NoError(t, e.Store.RecordSyncRunItemContext(ctx, store.SyncRunItem{
					SyncRunID: seed.SyncRunID, SourceMessageID: id, Phase: store.SyncRunItemPhaseAttachmentRepair,
					Status: store.SyncRunItemStatusSkipped, ErrorKind: syncItemKindAttachmentInconclusive,
					ErrorMessage: fmt.Sprintf("MIME decoder v%d", mime.DecoderVersion-1),
				}))
				e.Mock.GetMessageCalls = nil
				result, err := New(e.Mock, e.Store, opts).Incremental(ctx, source)
				require.NoError(t, err)
				assert.Zero(t, result.Errors)
				after, err := e.Store.MessageMIMEAttachmentsContext(ctx, ids[id])
				require.NoError(t, err)
				require.Len(t, after, 2)
				assert.Equal(t, before[0], after[0])
				content, err := os.ReadFile(filepath.Join(dir, after[1].StoragePath))
				require.NoError(t, err)
				assert.Equal(t, []byte("new bytes"), content)
				assert.Empty(t, e.Mock.GetMessageCalls)
			}
		})
	}
}

func TestIncompleteMIMERepairUpdatesAttachmentSummary(t *testing.T) {
	e := attachmentPersistenceEnv(t)
	ctx := t.Context()
	dir := filepath.Join(e.TmpDir, "attachments")
	opts := &Options{AttachmentsDir: dir}
	const id = "newly-decodable"
	e.Mock.AddMessage(id, []byte("not a MIME message\x00"), []string{"INBOX"})
	seed, err := New(e.Mock, e.Store, opts).Full(ctx, testEmail)
	require.NoError(t, err)
	require.Zero(t, seed.Errors)
	source := e.CreateSource(t)
	ids, err := e.Store.MessageExistsBatchContext(ctx, source.ID, []string{id})
	require.NoError(t, err)
	require.Contains(t, ids, id)
	query := search.Parse("has:attachment")
	_, total, err := e.Store.SearchMessagesQuery(query, 0, 10)
	require.NoError(t, err)
	require.Zero(t, total)
	_, err = e.Store.DB().ExecContext(ctx, e.Store.Rebind("UPDATE messages SET attachment_count = ? WHERE id = ?"), 3, ids[id])
	require.NoError(t, err)

	raw := testemail.NewMessage().
		WithAttachment("first.bin", "application/octet-stream", []byte("first bytes")).
		WithAttachment("second.bin", "application/octet-stream", []byte("second bytes")).
		WithAttachment("bad.bin", "application/octet-stream", []byte("Hello World!")).
		Bytes()
	require.NoError(t, e.Store.UpsertMessageRaw(ids[id], []byte(strings.Replace(string(raw), "SGVsbG8gV29ybGQh", "S", 1))))
	require.NoError(t, e.Store.RecordSyncRunItemContext(ctx, store.SyncRunItem{
		SyncRunID: seed.SyncRunID, SourceMessageID: id, Phase: store.SyncRunItemPhaseAttachmentRepair,
		Status: store.SyncRunItemStatusSkipped, ErrorKind: syncItemKindAttachmentInconclusive,
		ErrorMessage: fmt.Sprintf("MIME decoder v%d", mime.DecoderVersion-1),
	}))
	result, err := New(e.Mock, e.Store, opts).Incremental(ctx, source)
	require.NoError(t, err)
	require.Zero(t, result.Errors)
	refs, err := e.Store.MessageMIMEAttachmentsContext(ctx, ids[id])
	require.NoError(t, err)
	require.Len(t, refs, 2)
	_, total, err = e.Store.SearchMessagesQuery(query, 0, 10)
	require.NoError(t, err)
	assert.EqualValues(t, 1, total)
	var count int
	require.NoError(t, e.Store.DB().QueryRowContext(ctx, e.Store.Rebind(
		"SELECT attachment_count FROM messages WHERE id = ?"), ids[id]).Scan(&count))
	assert.Equal(t, 3, count)
}

func TestInconclusiveAttachmentRepairPreservesRemoteImageWork(t *testing.T) {
	e := attachmentPersistenceEnv(t)
	ctx := t.Context()
	dir := filepath.Join(e.TmpDir, "attachments")
	require.NoError(t, os.WriteFile(dir, []byte("synthetic non-directory"), 0600))
	const messageID = "with-image"
	e.Mock.AddMessage(messageID, revisionHTMLMIME(), []string{"INBOX"})
	_, err := New(e.Mock, e.Store, &Options{AttachmentsDir: dir}).Full(ctx, testEmail)
	require.NoError(t, err)
	source := e.CreateSource(t)
	ids, err := e.Store.MessageExistsBatchContext(ctx, source.ID, []string{messageID})
	require.NoError(t, err)
	require.Contains(t, ids, messageID)
	require.NoError(t, e.Store.UpsertMessageRaw(ids[messageID], []byte("not a MIME message\x00")))
	require.NoError(t, os.Remove(dir))

	failingImages := revisionImageFetcher(func(context.Context, string, string) (net.Conn, error) {
		return nil, errors.New("synthetic image network failure")
	})
	first, err := New(e.Mock, e.Store, &Options{AttachmentsDir: dir, RemoteImages: failingImages}).Incremental(ctx, source)
	require.NoError(t, err)
	assert.EqualValues(t, 1, first.Errors)
	debt, err := e.Store.ListUnresolvedSyncItemErrors(ctx, source.ID)
	require.NoError(t, err)
	require.Len(t, debt, 1)
	assert.Equal(t, syncItemKindRemoteImageError, debt[0].ErrorKind)

	fetcher, _ := revisionImageServer(t)
	second, err := New(e.Mock, e.Store, &Options{AttachmentsDir: dir, RemoteImages: fetcher}).Incremental(ctx, source)
	require.NoError(t, err)
	assert.Zero(t, second.Errors)

	require.NoError(t, e.Store.RecomputeRemoteImageAttachmentStatsContext(ctx, ids[messageID]))
	var count int
	require.NoError(t, e.Store.DB().QueryRowContext(ctx, e.Store.Rebind(`
		SELECT attachment_count FROM messages WHERE id = ?
	`), ids[messageID]).Scan(&count))
	assert.Equal(t, 2, count, "keep the expected MIME occurrence alongside the archived image")
}

func TestDeferredAttachmentRepairDecoderVersions(t *testing.T) { //nolint:paralleltest // SQL tracing changes the process-wide logger.
	for _, newer := range []bool{true, false} {
		name := "older"
		version := mime.DecoderVersion - 1
		if newer {
			name, version = "newer", mime.DecoderVersion+1
		}
		t.Run(name, func(t *testing.T) {
			e := attachmentPersistenceEnv(t)
			ctx := t.Context()
			raw := []byte(strings.Replace(string(testMIMEWithAttachment()), "SGVsbG8gV29ybGQh", "S", 1))
			const id = "message"
			e.Mock.AddMessage(id, raw, []string{"INBOX"})
			opts := &Options{AttachmentsDir: filepath.Join(e.TmpDir, "attachments")}
			seed, err := New(e.Mock, e.Store, opts).Full(ctx, testEmail)
			require.NoError(t, err)
			require.Zero(t, seed.Errors)
			source := e.CreateSource(t)
			require.NoError(t, e.Store.RecordSyncRunItemContext(ctx, store.SyncRunItem{
				SyncRunID: seed.SyncRunID, SourceMessageID: id,
				Phase: store.SyncRunItemPhaseAttachmentRepair, Status: store.SyncRunItemStatusSkipped,
				ErrorKind: syncItemKindAttachmentInconclusive, ErrorMessage: fmt.Sprintf("MIME decoder v%d", version),
			}))
			before, err := e.Store.ListDeferredAttachmentRepairsContext(ctx, source.ID)
			require.NoError(t, err)
			require.Len(t, before, 1)
			var trace bytes.Buffer
			previousLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&trace, nil)))
			sqltrace.Configure(sqltrace.Options{FullTrace: true})
			t.Cleanup(func() {
				sqltrace.Configure(sqltrace.Options{})
				slog.SetDefault(previousLogger)
			})
			summary, err := New(e.Mock, e.Store, opts).Incremental(ctx, source)
			require.NoError(t, err)
			assert.Zero(t, summary.Errors)
			after, err := e.Store.ListDeferredAttachmentRepairsContext(ctx, source.ID)
			require.NoError(t, err)
			require.Len(t, after, 1)
			if newer {
				assert.Equal(t, before, after)
				assert.NotContains(t, trace.String(), "FROM message_raw WHERE message_id =")
				items, err := e.Store.ListSyncRunItemsContext(ctx, summary.SyncRunID, store.SyncRunItemStatusSkipped, 10)
				require.NoError(t, err)
				assert.Empty(t, items)
			} else {
				for _, item := range after {
					assert.Equal(t, fmt.Sprintf("MIME decoder v%d", mime.DecoderVersion), item.Detail)
				}
				items, err := e.Store.ListSyncRunItemsContext(ctx, summary.SyncRunID, store.SyncRunItemStatusSkipped, 10)
				require.NoError(t, err)
				assert.Len(t, items, 1)
			}
		})
	}
}

func TestDeferredAttachmentRepairFreshIngest(t *testing.T) {
	for _, complete := range []bool{true, false} {
		name := "incomplete preserves newer outcome"
		if complete {
			name = "complete without attachments resolves outcome"
		}
		t.Run(name, func(t *testing.T) {
			e := attachmentPersistenceEnv(t)
			ctx := t.Context()
			const id = "message"
			broken := []byte(strings.Replace(string(testMIMEWithAttachment()), "SGVsbG8gV29ybGQh", "S", 1))
			e.Mock.AddMessage(id, broken, []string{"INBOX"})
			opts := &Options{AttachmentsDir: filepath.Join(e.TmpDir, "attachments")}
			seed, err := New(e.Mock, e.Store, opts).Full(ctx, testEmail)
			require.NoError(t, err)
			source := e.CreateSource(t)
			require.NoError(t, e.Store.RecordSyncRunItemContext(ctx, store.SyncRunItem{
				SyncRunID: seed.SyncRunID, SourceMessageID: id, Phase: store.SyncRunItemPhaseAttachmentRepair,
				Status: store.SyncRunItemStatusSkipped, ErrorKind: syncItemKindAttachmentInconclusive,
				ErrorMessage: fmt.Sprintf("MIME decoder v%d", mime.DecoderVersion+1),
			}))
			raw := broken
			if complete {
				raw = []byte("From: sender@example.com\r\nTo: recipient@example.com\r\nSubject: complete\r\n\r\nHello\r\n")
			}
			e.Mock.AddMessage(id, raw, []string{"INBOX"})
			message, err := e.Mock.GetMessageRaw(ctx, id)
			require.NoError(t, err)
			service := New(e.Mock, e.Store, opts)
			service.acquisitionSyncID = seed.SyncRunID
			service.deferredAttachmentRepairs = map[string]int{id: mime.DecoderVersion + 1}
			_, err = service.ingestMessage(ctx, source.ID, message, "", nil)
			require.NoError(t, err)
			deferred, err := e.Store.ListDeferredAttachmentRepairsContext(ctx, source.ID)
			require.NoError(t, err)
			if complete {
				assert.Empty(t, deferred)
			} else {
				require.Len(t, deferred, 1)
				assert.Equal(t, fmt.Sprintf("MIME decoder v%d", mime.DecoderVersion+1), deferred[0].Detail)
			}
		})
	}
}

func TestRepairMessageClearsOnlyItsDeferral(t *testing.T) {
	e := attachmentPersistenceEnv(t)
	ctx := t.Context()
	opts := &Options{AttachmentsDir: filepath.Join(e.TmpDir, "attachments")}
	for _, id := range []string{"first", "second"} {
		e.Mock.AddMessage(id, testMIMEWithAttachment(), []string{"INBOX"})
	}
	service := New(e.Mock, e.Store, opts)
	seed, err := service.Full(ctx, testEmail)
	require.NoError(t, err)
	source := e.CreateSource(t)
	for _, id := range []string{"first", "second"} {
		require.NoError(t, e.Store.RecordSyncRunItemContext(ctx, store.SyncRunItem{
			SyncRunID: seed.SyncRunID, SourceMessageID: id,
			Phase: store.SyncRunItemPhaseAttachmentRepair, Status: store.SyncRunItemStatusSkipped,
			ErrorKind: syncItemKindAttachmentInconclusive, ErrorMessage: fmt.Sprintf("MIME decoder v%d", mime.DecoderVersion),
		}))
	}
	_, err = service.RepairMessage(ctx, RepairRequest{Reference: "first", SourceID: source.ID})
	require.NoError(t, err)
	deferred, err := e.Store.ListDeferredAttachmentRepairsContext(ctx, source.ID)
	require.NoError(t, err)
	require.Len(t, deferred, 1)
	assert.Equal(t, "second", deferred[0].SourceMessageID)
}

func TestExplicitAttachmentRepairClearsOnlyItsDeferral(t *testing.T) {
	e := attachmentPersistenceEnv(t)
	ctx := t.Context()
	opts := &Options{AttachmentsDir: filepath.Join(e.TmpDir, "attachments")}
	for _, id := range []string{"first", "second"} {
		e.Mock.AddMessage(id, testMIMEWithAttachment(), []string{"INBOX"})
	}
	service := New(e.Mock, e.Store, opts)
	seed, err := service.Full(ctx, testEmail)
	require.NoError(t, err)
	source := e.CreateSource(t)
	for _, id := range []string{"first", "second"} {
		require.NoError(t, e.Store.RecordSyncRunItemContext(ctx, store.SyncRunItem{
			SyncRunID: seed.SyncRunID, SourceMessageID: id,
			Phase: store.SyncRunItemPhaseAttachmentRepair, Status: store.SyncRunItemStatusSkipped,
			ErrorKind: syncItemKindAttachmentInconclusive, ErrorMessage: fmt.Sprintf("MIME decoder v%d", mime.DecoderVersion),
		}))
	}
	require.NoError(t, service.RepairMessageAttachments(ctx, RepairRequest{Reference: "first", SourceID: source.ID}))
	deferred, err := e.Store.ListDeferredAttachmentRepairsContext(ctx, source.ID)
	require.NoError(t, err)
	require.Len(t, deferred, 1)
	assert.Equal(t, "second", deferred[0].SourceMessageID)
}

func TestPendingAttachmentRepairReplayPreservesNewerDeferral(t *testing.T) {
	t.Run("complete raw preserves newer deferral", func(t *testing.T) {
		e := attachmentPersistenceEnv(t)
		ctx := t.Context()
		const id = "pending"
		e.Mock.AddMessage(id, testMIMEWithAttachment(), []string{"INBOX"})
		blocked := filepath.Join(e.TmpDir, "blocked")
		require.NoError(t, os.WriteFile(blocked, []byte("not a directory"), 0600))
		seed, err := New(e.Mock, e.Store, &Options{AttachmentsDir: blocked}).Full(ctx, testEmail)
		require.NoError(t, err)
		require.EqualValues(t, 1, seed.Errors)
		source := e.CreateSource(t)
		newer := fmt.Sprintf("MIME decoder v%d", mime.DecoderVersion+1)
		require.NoError(t, e.Store.RecordSyncRunItemContext(ctx, store.SyncRunItem{
			SyncRunID: seed.SyncRunID, SourceMessageID: id,
			Phase: store.SyncRunItemPhaseAttachmentRepair, Status: store.SyncRunItemStatusSkipped,
			ErrorKind: syncItemKindAttachmentInconclusive, ErrorMessage: newer,
		}))
		service := New(e.Mock, e.Store, &Options{AttachmentsDir: filepath.Join(e.TmpDir, "attachments")})
		summary, err := service.Incremental(ctx, source)
		require.NoError(t, err)
		assert.Zero(t, summary.Errors)
		ids, err := e.Store.MessageExistsBatchContext(ctx, source.ID, []string{id})
		require.NoError(t, err)
		refs, err := e.Store.MessageMIMEAttachmentsContext(ctx, ids[id])
		require.NoError(t, err)
		assert.Len(t, refs, 1)
		debt, err := e.Store.ListUnresolvedSyncItemErrors(ctx, source.ID)
		require.NoError(t, err)
		assert.Empty(t, debt)
		deferred, err := e.Store.ListDeferredAttachmentRepairsContext(ctx, source.ID)
		require.NoError(t, err)
		require.Len(t, deferred, 1)
		assert.Equal(t, newer, deferred[0].Detail)
	})
	for _, recoverStorage := range []bool{false, true} {
		t.Run(fmt.Sprintf("recoverStorage=%t", recoverStorage), func(t *testing.T) {
			e := attachmentPersistenceEnv(t)
			ctx := t.Context()
			const id = "pending"
			raw := testemail.NewMessage().
				WithAttachment("good.bin", "application/octet-stream", []byte("recoverable")).
				WithAttachment("bad.bin", "application/octet-stream", []byte("Hello World!")).Bytes()
			broken := []byte(strings.Replace(string(raw), "SGVsbG8gV29ybGQh", "S", 1))
			e.Mock.AddMessage(id, broken, []string{"INBOX"})
			blocked := filepath.Join(e.TmpDir, "blocked")
			require.NoError(t, os.WriteFile(blocked, []byte("not a directory"), 0600))
			seed, err := New(e.Mock, e.Store, &Options{AttachmentsDir: blocked}).Full(ctx, testEmail)
			require.NoError(t, err)
			require.EqualValues(t, 1, seed.Errors)
			source := e.CreateSource(t)
			newer := fmt.Sprintf("MIME decoder v%d", mime.DecoderVersion+1)
			require.NoError(t, e.Store.RecordSyncRunItemContext(ctx, store.SyncRunItem{
				SyncRunID: seed.SyncRunID, SourceMessageID: id,
				Phase: store.SyncRunItemPhaseAttachmentRepair, Status: store.SyncRunItemStatusSkipped,
				ErrorKind: syncItemKindAttachmentInconclusive, ErrorMessage: newer,
			}))
			dir := blocked
			if recoverStorage {
				dir = filepath.Join(e.TmpDir, "attachments")
			}
			service := New(e.Mock, e.Store, &Options{AttachmentsDir: dir})
			summary, err := service.Incremental(ctx, source)
			require.NoError(t, err)
			ids, err := e.Store.MessageExistsBatchContext(ctx, source.ID, []string{id})
			require.NoError(t, err)
			refs, err := e.Store.MessageMIMEAttachmentsContext(ctx, ids[id])
			require.NoError(t, err)
			if recoverStorage {
				assert.Zero(t, summary.Errors)
				assert.Len(t, refs, 1)
			} else {
				assert.EqualValues(t, 1, summary.Errors)
				assert.Empty(t, refs)
				service = New(e.Mock, e.Store, &Options{AttachmentsDir: filepath.Join(e.TmpDir, "attachments")})
				retry, err := service.Incremental(ctx, source)
				require.NoError(t, err)
				assert.Zero(t, retry.Errors)
				refs, err = e.Store.MessageMIMEAttachmentsContext(ctx, ids[id])
				require.NoError(t, err)
				assert.Len(t, refs, 1)
			}
			deferred, err := e.Store.ListDeferredAttachmentRepairsContext(ctx, source.ID)
			require.NoError(t, err)
			require.Len(t, deferred, 1)
			assert.Equal(t, newer, deferred[0].Detail)
		})
	}
}
