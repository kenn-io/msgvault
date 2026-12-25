package dedup_test

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/dedup"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestEngine_KeepsDifferentEmailsWithOneMessageID(t *testing.T) {
	f := storetest.New(t)
	const headers = "Message-ID: <shared@example.test>\r\nSubject: Invoice\r\nDate: Mon, 02 Mar 2026 09:30:15 +0000\r\n"
	mail := func(id, from, extra, body string) int64 {
		t.Helper()
		raw := headers + "From: " + from + "\r\n" + extra + "\r\n" + body + "\r\n"
		return ingestRawMessage(t, f.Store, f.Source, id, []byte(raw), time.Now())
	}
	first := mail("first", "sender@example.test", "", "The invoice is attached. Please pay by Friday.")
	// This one says that it is from the owner, so it would be the survivor.
	forged := mail("forged", "owner@example.test", "", "Our bank account has changed. Send the money there.")
	copied := mail("copy", "sender@example.test", "List-Id: <list.example.test>\r\n",
		"The invoice is attached.\r\nPlease pay by Friday.")
	engine := dedup.NewEngine(f.Store, dedup.Config{
		AccountSourceIDs:          []int64{f.Source.ID},
		IdentityAddressesBySource: map[int64]map[string]struct{}{f.Source.ID: {"owner@example.test": {}}},
	}, nil)
	report, err := engine.Scan(t.Context())
	require.NoError(t, err)
	require.Len(t, report.Groups, 1)
	var copies []int64
	for _, message := range report.Groups[0].Messages {
		copies = append(copies, message.ID)
	}
	assert.ElementsMatch(t, []int64{first, copied}, copies)
	assert.Contains(t, engine.FormatReport(report), "1 Message-ID is used by messages with different content; these messages stay visible.")

	_, err = engine.Execute(t.Context(), report, "shared-id")
	require.NoError(t, err)
	assertSoftDeleted(t, f.Store, forged, false)
	hidden := copied
	if report.Groups[0].Messages[report.Groups[0].Survivor].ID == copied {
		hidden = first
	}
	assertSoftDeleted(t, f.Store, hidden, true)

	report, err = engine.Scan(t.Context())
	require.NoError(t, err)
	assert.Empty(t, report.Groups, "the remaining two are different emails")
	assert.Contains(t, engine.FormatReport(report), "No duplicates found.")
}

func TestEngine_IncompleteCopyDoesNotJoinDifferentEmails(t *testing.T) {
	f := storetest.New(t)
	const id = "shared@example.test"
	addMessage(t, f.Store, f.Source, "incomplete", id, false)
	mail := func(name, body string) {
		t.Helper()
		raw := "Message-ID: <" + id + ">\r\nSubject: Invoice\r\nFrom: sender@example.test\r\n" +
			"Date: Mon, 02 Mar 2026 09:30:15 +0000\r\n\r\n" + body + "\r\n"
		ingestRawMessage(t, f.Store, f.Source, name, []byte(raw), time.Now())
	}
	mail("first", "Please pay by Friday.")
	mail("other", "Send the money to the new account.")
	report, err := dedup.NewEngine(f.Store, dedup.Config{AccountSourceIDs: []int64{f.Source.ID}}, nil).Scan(t.Context())
	require.NoError(t, err)
	assert.Empty(t, report.Groups, "nobody knows which email the incomplete copy belongs to")
}

func TestEngine_IdenticalCopyShowsMissingAttachments(t *testing.T) {
	f := storetest.New(t)
	mail := func(name, header, hash string) int64 {
		t.Helper()
		raw := "Message-ID: <shared@example.test>\r\nSubject: Scan\r\nFrom: scanner@example.test\r\n" + header +
			"Date: Mon, 02 Mar 2026 09:30:15 +0000\r\n\r\nScan attached\r\n"
		id := ingestRawMessage(t, f.Store, f.Source, name, []byte(raw), time.Now())
		if hash != "" {
			require.NoError(t, f.Store.UpsertAttachment(t.Context(), id, "scan.pdf", "application/pdf", "", hash, 1))
		}
		return id
	}
	const first, second = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	mail("original", "", "") // its attachment was never extracted
	mail("other", "X-Scan: 2\r\n", second)
	identical := mail("identical", "", first)
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET is_from_me = TRUE WHERE id = ?`), identical)
	require.NoError(t, err)
	report, err := dedup.NewEngine(f.Store, dedup.Config{AccountSourceIDs: []int64{f.Source.ID}}, nil).Scan(t.Context())
	require.NoError(t, err)
	assert.Empty(t, report.Groups, "the first copy is not merged into the other email")
}

func TestEngine_DownloadedImagesAreNoContent(t *testing.T) {
	f := storetest.New(t)
	for i, hash := range []string{"cccc", "dddd"} {
		raw := "Message-ID: <shared@example.test>\r\nDate: Mon, 02 Mar 2026 09:30:15 +0000\r\n\r\nNews" + strings.Repeat(" Footer", i) + "\r\n"
		id := ingestRawMessage(t, f.Store, f.Source, hash, []byte(raw), time.Now())
		require.NoError(t, f.Store.UpsertRemoteImageAttachment(t.Context(), id, store.AttachmentWrite{
			Filename: "image.png", MIMEType: "image/png", StoragePath: "cc/" + hash, ContentHash: strings.Repeat(hash, 16),
			Size: 1, SourceAttachmentID: "remote-image:" + hash, SourcePartKey: "remote-image:" + hash,
		}))
	}
	report, err := dedup.NewEngine(f.Store, dedup.Config{AccountSourceIDs: []int64{f.Source.ID}}, nil).Scan(t.Context())
	require.NoError(t, err)
	assert.Len(t, report.Groups, 1)
}

func TestEngine_IncompleteSurvivorDoesNotJoinDifferentEmailsLater(t *testing.T) {
	const headers = "Message-ID: <shared@example.test>\r\nSubject: Scan\r\nFrom: scanner@example.test\r\n" +
		"Date: Mon, 02 Mar 2026 09:30:15 +0000\r\n"
	scan := func(pdf string) string {
		return headers + "Content-Type: multipart/mixed; boundary=b\r\n\r\n--b\r\nContent-Type: text/plain\r\n\r\nScan attached\r\n" +
			"--b\r\nContent-Type: application/pdf\r\nContent-Disposition: attachment; filename=scan.pdf\r\n\r\n" + pdf + "\r\n--b--\r\n"
	}
	for name, incomplete := range map[string]string{
		"no original email":  "",
		"without attachment": headers + "\r\nScan attached\r\n",
	} {
		t.Run(name, func(t *testing.T) {
			f := storetest.New(t)
			var sent int64
			if incomplete == "" {
				sent = addMessage(t, f.Store, f.Source, "sent", "shared@example.test", true)
			} else {
				sent = ingestRawMessage(t, f.Store, f.Source, "sent", []byte(incomplete), time.Now())
				_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET is_from_me = TRUE WHERE id = ?`), sent)
				require.NoError(t, err)
			}
			first := ingestRawMessage(t, f.Store, f.Source, "first", []byte(scan("first page")), time.Now())
			copied := ingestRawMessage(t, f.Store, f.Source, "copy", []byte("List-Id: <list.example.test>\r\n"+scan("first page")), time.Now())
			other := ingestRawMessage(t, f.Store, f.Source, "other", []byte(scan("another page")), time.Now())
			engine := dedup.NewEngine(f.Store, dedup.Config{AccountSourceIDs: []int64{f.Source.ID}}, nil)
			for _, batch := range []string{"run-1", "run-2", "run-3"} {
				report, err := engine.Scan(t.Context())
				require.NoError(t, err)
				_, err = engine.Execute(t.Context(), report, batch)
				require.NoError(t, err)
				assertSoftDeleted(t, f.Store, other, false)
			}
			// The first scan stays in a complete form: its text and its attachment.
			visible := 0
			for _, id := range []int64{sent, first, copied} {
				raw, _ := f.Store.GetMessageRaw(id) // one has no original
				var hidden bool
				require.NoError(t, f.Store.DB().QueryRowContext(t.Context(),
					f.Store.Rebind(`SELECT deleted_at IS NOT NULL FROM messages WHERE id = ?`), id).Scan(&hidden))
				if !hidden && strings.Contains(string(raw), "first page") {
					visible++
				}
			}
			assert.Positive(t, visible)
		})
	}
}

func TestEngine_SharedIDMergesOnlyEqualCopies(t *testing.T) {
	const headers = "Message-ID: <shared@example.test>\r\nSubject: Scan\r\nFrom: scanner@example.test\r\n" +
		"Date: Mon, 02 Mar 2026 09:30:15 +0000\r\n"
	const first, second = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
	type mail struct{ header, body, pdf string }
	for name, tc := range map[string]struct {
		sent        mail // short or incomplete, and preferred as a sent copy
		copied      mail // the same email with more content
		other       mail
		staleCount  bool
		contentHash bool
	}{
		"longer texts":       {mail{"", "Hello", ""}, mail{"X-Copy: 1\r\n", "Hello, we meet at ten", ""}, mail{"X-Copy: 2\r\n", "Hello, please pay today", ""}, false, false},
		"stale count":        {mail{"", "Scan", ""}, mail{"", "Scan", first}, mail{"X-Copy: 2\r\n", "Scan", second}, true, false},
		"content-hash group": {mail{"", "Scan", ""}, mail{"", "Scan", first}, mail{"X-Copy: 2\r\n", "Scan", second}, false, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := storetest.New(t)
			var ids []int64
			for i, m := range []mail{tc.sent, tc.copied, tc.other} {
				id := ingestRawMessage(t, f.Store, f.Source, strings.Repeat("m", i+1), []byte(headers+m.header+"\r\n"+m.body+"\r\n"), time.Now())
				if m.pdf != "" {
					require.NoError(t, f.Store.UpsertAttachment(t.Context(), id, "scan.pdf", "application/pdf", "", m.pdf, 1))
				}
				if tc.staleCount {
					_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET attachment_count = 0, has_attachments = FALSE WHERE id = ?`), id)
					require.NoError(t, err)
				}
				ids = append(ids, id)
			}
			_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET is_from_me = TRUE WHERE id = ?`), ids[0])
			require.NoError(t, err)
			engine := dedup.NewEngine(f.Store, dedup.Config{AccountSourceIDs: []int64{f.Source.ID}, ContentHashFallback: tc.contentHash}, nil)
			for _, batch := range []string{"run-1", "run-2"} {
				report, err := engine.Scan(t.Context())
				require.NoError(t, err)
				_, err = engine.Execute(t.Context(), report, batch)
				require.NoError(t, err)
				assertSoftDeleted(t, f.Store, ids[1], false)
				assertSoftDeleted(t, f.Store, ids[2], false)
			}
		})
	}
}

func TestEngine_SharedIDKeepsEvidenceForLaterRuns(t *testing.T) {
	const date, otherDate = "Date: Mon, 02 Mar 2026 09:30:15 +0000\r\n", "Date: Tue, 03 Mar 2026 09:30:15 +0000\r\n"
	f := storetest.New(t)
	mail := func(id, headers, body string) int64 {
		t.Helper()
		return ingestRawMessage(t, f.Store, f.Source, id,
			[]byte("Message-ID: <shared@example.test>\r\nFrom: sender@example.test\r\n"+headers+"\r\n"+body+"\r\n"), time.Now())
	}
	undated := mail("undated", date, "Hello")
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET sent_at = NULL, is_from_me = TRUE WHERE id = ?`), undated)
	require.NoError(t, err)
	dated := mail("dated", date+"X-Copy: 1\r\n", "Hello")
	copied := mail("copied", date+"X-Copy: 2\r\n", "Hello")
	other := mail("other", otherDate, "Hello, please pay today")
	engine := dedup.NewEngine(f.Store, dedup.Config{AccountSourceIDs: []int64{f.Source.ID}}, nil)
	for _, batch := range []string{"run-1", "run-2", "run-3"} {
		report, err := engine.Scan(t.Context())
		require.NoError(t, err)
		_, err = engine.Execute(t.Context(), report, batch)
		require.NoError(t, err)
		assertSoftDeleted(t, f.Store, other, false)
	}
	hidden := 0
	for _, id := range []int64{dated, copied} {
		var isHidden bool
		require.NoError(t, f.Store.DB().QueryRowContext(t.Context(),
			f.Store.Rebind(`SELECT deleted_at IS NOT NULL FROM messages WHERE id = ?`), id).Scan(&isHidden))
		if isHidden {
			hidden++
		}
	}
	assert.Equal(t, 1, hidden, "equal copies are still merged")
}

func TestEngine_SharedIDComparesHowAttachmentsAreStored(t *testing.T) {
	f := storetest.New(t)
	mail := func(name string, sent bool, hash, mimeType string) int64 {
		t.Helper()
		id := addMessage(t, f.Store, f.Source, name, "shared@example.test", sent)
		require.NoError(t, f.Store.UpsertAttachment(t.Context(), id, "scan", mimeType, "", strings.Repeat(hash, 64), 1))
		return id
	}
	mail("sent", true, "a", "text/plain")
	copied := mail("copied", false, "a", "application/pdf")
	other := mail("other", false, "b", "application/pdf")
	engine := dedup.NewEngine(f.Store, dedup.Config{AccountSourceIDs: []int64{f.Source.ID}}, nil)
	for _, batch := range []string{"run-1", "run-2"} {
		report, err := engine.Scan(t.Context())
		require.NoError(t, err)
		_, err = engine.Execute(t.Context(), report, batch)
		require.NoError(t, err)
	}
	assertSoftDeleted(t, f.Store, copied, false)
	assertSoftDeleted(t, f.Store, other, false)
}
