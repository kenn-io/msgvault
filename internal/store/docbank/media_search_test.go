package docbank_test

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/docbank"
	"go.kenn.io/msgvault/internal/store/docbank/ledger"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestDocumentSearchVersionsAndOccurrences(t *testing.T) {
	t.Run("versions and occurrences", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		f := storetest.New(t)
		repo := docbank.New(f.Store)
		participant := f.EnsureParticipant("reader@example.com", "Reader", "example.com")
		versionIDs := map[string]string{
			"old":                   "00000000-0000-4000-8000-000000000001",
			"new":                   "00000000-0000-4000-8000-000000000004",
			"undated":               "00000000-0000-4000-8000-000000000002",
			"deleted":               "00000000-0000-4000-8000-000000000005",
			"hidden":                "00000000-0000-4000-8000-000000000006",
			"other person":          "00000000-0000-4000-8000-000000000007",
			"storage path fallback": "00000000-0000-4000-8000-000000000003",
			"dated tie":             "00000000-0000-4000-8000-000000000008",
			"undated tie":           "00000000-0000-4000-8000-000000000009",
			"new earlier":           "00000000-0000-4000-8000-000000000004",
		}
		var visible []int64
		for i, name := range []string{"old", "new", "undated", "deleted", "hidden", "other person", "storage path fallback", "dated tie", "undated tie", "new earlier"} {
			mid := f.CreateMessage(name)
			hash := fmt.Sprintf("%064x", i+1)
			if name == "new earlier" {
				hash = fmt.Sprintf("%064x", 2)
			}
			require.NoError(f.Store.UpsertAttachmentRecord(t.Context(), mid, store.AttachmentWrite{ContentHash: hash, Filename: name + ".pdf", StoragePath: hash[:2] + "/" + hash, State: "stored"}))
			var date any
			if name != "undated" && name != "undated tie" {
				date = time.Date(2026, 1, i+1, 0, 0, 0, 0, time.UTC)
			}
			if name == "dated tie" {
				date = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			}
			if name == "new earlier" {
				date = time.Date(2025, 12, 1, 0, 0, 0, 0, time.UTC)
			}
			_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET sent_at=?,received_at=NULL,internal_date=NULL,sender_id=? WHERE id=?`), date, participant, mid)
			require.NoError(err)
			switch name {
			case "deleted":
				_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET deleted_from_source_at=? WHERE id=?`), time.Now().UTC(), mid)
			case "hidden":
				_, err = f.Store.MergeDuplicates(t.Context(), f.CreateMessage("survivor"), []int64{mid}, "hidden")
			case "other person":
				_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET sender_id=NULL WHERE id=?`), mid)
			case "storage path fallback":
				_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE attachments SET content_hash=NULL,attachment_state=NULL,source_attachment_id='slack:file' WHERE message_id=?`), mid)
			}
			require.NoError(err)
			require.NoError(repo.RecordDocbankAttachment(t.Context(), "attachments", docbank.DocbankAttachmentDelivery{ContentHash: hash, MIMEType: "application/pdf"}, ledger.DocbankAttachmentRef{NodeID: 7, VersionID: versionIDs[name]}, ""))
			if name != "deleted" && name != "hidden" && name != "other person" {
				visible = append(visible, mid)
			}
		}
		scope := &personscope.Scope{ParticipantIDs: []int64{participant}, Directions: []personscope.Direction{personscope.FromPerson}}
		ids, err := repo.DocumentSearchVersions(t.Context(), "attachments", scope)
		require.NoError(err)
		assert.Equal([]string{"00000000-0000-4000-8000-000000000003", "00000000-0000-4000-8000-000000000004", "00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000008", "00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000009"}, ids)
		occurrences, err := repo.DocumentSearchOccurrences(t.Context(), "attachments", scope, ids, 100)
		require.NoError(err)
		var mids []int64
		for _, o := range occurrences {
			mids = append(mids, o.MessageID)
		}
		assert.Equal([]int64{visible[3], visible[1], visible[0], visible[4], visible[6], visible[2], visible[5]}, mids)
		other, err := repo.DocumentSearchOccurrences(t.Context(), "other", scope, ids, 100)
		require.NoError(err)
		assert.Empty(other)
		onlyNew, err := repo.DocumentSearchOccurrences(t.Context(), "attachments", scope, []string{"00000000-0000-4000-8000-000000000004"}, 100)
		require.NoError(err)
		require.Len(onlyNew, 2)
		assert.Equal("new.pdf", onlyNew[0].Filename)
		assert.Equal("new earlier.pdf", onlyNew[1].Filename)
	})
	t.Run("cold rooms are left out", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		f := storetest.New(t)
		repo := docbank.New(f.Store)
		source, err := f.Store.GetOrCreateSource("slack", "T0SYNTHETIC")
		require.NoError(err)
		versions := map[conversationpolicy.Tier]string{
			conversationpolicy.Full: "00000000-0000-4000-8000-000000000011",
			conversationpolicy.Cold: "00000000-0000-4000-8000-000000000012",
		}
		for i, tier := range []conversationpolicy.Tier{conversationpolicy.Full, conversationpolicy.Cold} {
			room, err := f.Store.EnsureConversation(t.Context(), source.ID, string(tier), string(tier))
			require.NoError(err)
			require.NoError(f.Store.SetConversationPolicyOverride(t.Context(), source.ID, string(tier), tier))
			mid, err := f.Store.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: room, SourceMessageID: string(tier), MessageType: "slack"})
			require.NoError(err)
			hash := fmt.Sprintf("%064x", 100+i)
			require.NoError(f.Store.UpsertAttachmentRecord(t.Context(), mid, store.AttachmentWrite{ContentHash: hash, Filename: string(tier) + ".pdf", StoragePath: hash[:2] + "/" + hash, State: "stored"}))
			require.NoError(repo.RecordDocbankAttachment(t.Context(), "attachments", docbank.DocbankAttachmentDelivery{ContentHash: hash, MIMEType: "application/pdf"}, ledger.DocbankAttachmentRef{NodeID: int64(20 + i), VersionID: versions[tier]}, ""))
		}
		ids, err := repo.DocumentSearchVersions(t.Context(), "attachments", nil)
		require.NoError(err)
		assert.Equal([]string{versions[conversationpolicy.Full]}, ids)
		occurrences, err := repo.DocumentSearchOccurrences(t.Context(), "attachments", nil, []string{versions[conversationpolicy.Full], versions[conversationpolicy.Cold]}, 10)
		require.NoError(err)
		require.Len(occurrences, 1)
		assert.Equal("full.pdf", occurrences[0].Filename)
	})
	t.Run("per-version limit and duplicate collapse", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		f := storetest.New(t)
		repo := docbank.New(f.Store)
		versions := []string{"00000000-0000-4000-8000-000000000001", "00000000-0000-4000-8000-000000000002"}
		want := make(map[string][]int64)
		for i, version := range versions {
			hash := fmt.Sprintf("%064x", i+1)
			require.NoError(repo.RecordDocbankAttachment(t.Context(), "attachments", docbank.DocbankAttachmentDelivery{ContentHash: hash, MIMEType: "application/pdf"}, ledger.DocbankAttachmentRef{NodeID: int64(i + 1), VersionID: version}, ""))
			for day := 5; day >= 1; day-- {
				mid := f.CreateMessage(fmt.Sprintf("version-%d-day-%d", i, day))
				require.NoError(f.Store.UpsertAttachmentRecord(t.Context(), mid, store.AttachmentWrite{SourcePartKey: "original", ContentHash: hash, Filename: "report.pdf", StoragePath: hash[:2] + "/" + hash, State: "stored"}))
				// The same file can appear twice under separate source attachment IDs.
				require.NoError(f.Store.UpsertAttachmentRecord(t.Context(), mid, store.AttachmentWrite{SourcePartKey: "duplicate", SourceAttachmentID: "duplicate", ContentHash: hash, Filename: "copy.pdf", StoragePath: hash[:2] + "/" + hash, State: "stored"}))
				_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET sent_at=? WHERE id=?`), time.Date(2026, 1, day, 0, 0, 0, 0, time.UTC), mid)
				require.NoError(err)
				if day >= 3 {
					want[version] = append(want[version], mid)
				}
			}
		}
		var attachments int
		require.NoError(f.Store.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM attachments`).Scan(&attachments))
		require.Equal(20, attachments)
		occurrences, err := repo.DocumentSearchOccurrences(t.Context(), "attachments", nil, versions, 2)
		require.NoError(err)
		got := make(map[string][]int64)
		for _, occurrence := range occurrences {
			got[occurrence.VersionID] = append(got[occurrence.VersionID], occurrence.MessageID)
		}
		assert.Equal(want, got)
	})
}

func TestDocumentSearchVersionsOrdersTimestampOffsets(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	repo := docbank.New(f.Store)
	for i, timestamp := range []string{"2026-01-01T00:30:00+02:00", "2025-12-31T23:30:00Z"} {
		mid := f.CreateMessage(fmt.Sprintf("timestamp-offset-%d", i))
		hash := fmt.Sprintf("%064x", i+1)
		require.NoError(f.Store.UpsertAttachmentRecord(t.Context(), mid, store.AttachmentWrite{ContentHash: hash, Filename: "report.pdf", StoragePath: hash[:2] + "/" + hash, State: "stored"}))
		require.NoError(repo.RecordDocbankAttachment(t.Context(), "attachments", docbank.DocbankAttachmentDelivery{ContentHash: hash, MIMEType: "application/pdf"}, ledger.DocbankAttachmentRef{NodeID: int64(i + 1), VersionID: fmt.Sprintf("00000000-0000-4000-8000-%012x", i+1)}, ""))
		_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET sent_at=?,received_at=NULL,internal_date=NULL WHERE id=?`), timestamp, mid)
		require.NoError(err)
	}
	ids, err := repo.DocumentSearchVersions(t.Context(), "attachments", nil)
	require.NoError(err)
	assert.Equal(t, []string{"00000000-0000-4000-8000-000000000002", "00000000-0000-4000-8000-000000000001"}, ids)
}

func TestDocumentSearchVersionsTextFormatsExcludeRecordings(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	repo := docbank.New(f.Store)
	mid := f.CreateMessage("text-formats")
	formats := []storetest.DocumentAttachment{
		{MIMEType: "application/pdf", VersionID: "00000000-0000-4000-8000-000000000001"},
		{MIMEType: "text/csv", VersionID: "00000000-0000-4000-8000-000000000002"},
		{MIMEType: "application/json", VersionID: "00000000-0000-4000-8000-000000000003"},
		{MIMEType: "message/rfc822", VersionID: "00000000-0000-4000-8000-000000000004"},
		{MIMEType: "application/vnd.openxmlformats-officedocument.wordprocessingml.document", VersionID: "00000000-0000-4000-8000-000000000005"},
		{MIMEType: "application/jsonl", VersionID: "00000000-0000-4000-8000-000000000007"},
		{MIMEType: "application/zip", VersionID: "00000000-0000-4000-8000-000000000008"},
		{MIMEType: "application/octet-stream", VersionID: "00000000-0000-4000-8000-000000000009"},
		{MIMEType: "", VersionID: "00000000-0000-4000-8000-00000000000a"},
		{MIMEType: "image/tiff", VersionID: "00000000-0000-4000-8000-00000000000b"},
		{MIMEType: "audio/mpeg", VersionID: "00000000-0000-4000-8000-00000000000c"},
		{MIMEType: "video/mp4", VersionID: "00000000-0000-4000-8000-00000000000d"},
	}
	want := []string{
		"00000000-0000-4000-8000-000000000001",
		"00000000-0000-4000-8000-000000000002",
		"00000000-0000-4000-8000-000000000003",
		"00000000-0000-4000-8000-000000000004",
		"00000000-0000-4000-8000-000000000005",
		"00000000-0000-4000-8000-000000000007",
		"00000000-0000-4000-8000-000000000008",
		"00000000-0000-4000-8000-000000000009",
		"00000000-0000-4000-8000-00000000000a",
		"00000000-0000-4000-8000-00000000000b",
	}
	f.SeedDocumentAttachments(mid, formats)
	ids, err := repo.DocumentSearchVersions(t.Context(), "attachments", nil)
	require.NoError(err)
	assert.Equal(want, ids)
	// DocumentSearchOccurrences also excludes audio and video versions even when
	// Docbank returns them from a folder-scoped search.
	occurrences, err := repo.DocumentSearchOccurrences(t.Context(), "attachments", nil, []string{
		"00000000-0000-4000-8000-000000000001",
		"00000000-0000-4000-8000-00000000000c",
		"00000000-0000-4000-8000-00000000000d",
	}, 10)
	require.NoError(err)
	require.Len(occurrences, 1)
	assert.Equal("00000000-0000-4000-8000-000000000001", occurrences[0].VersionID)
}

func TestHasVisibleDocumentSearchVersion(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := storetest.New(t)
	repo := docbank.New(f.Store)
	seed := func(mid int64, idx int, mimeType, versionID string) {
		t.Helper()
		hash := fmt.Sprintf("%064x", idx)
		require.NoError(f.Store.UpsertAttachmentRecord(t.Context(), mid, store.AttachmentWrite{
			ContentHash: hash, Filename: fmt.Sprintf("f-%d.bin", idx), StoragePath: hash[:2] + "/" + hash, State: "stored",
		}))
		require.NoError(repo.RecordDocbankAttachment(t.Context(), "attachments", docbank.DocbankAttachmentDelivery{
			ContentHash: hash, MIMEType: mimeType,
		}, ledger.DocbankAttachmentRef{NodeID: int64(idx), VersionID: versionID}, ""))
	}

	has, err := repo.HasVisibleDocumentSearchVersion(t.Context(), "attachments")
	require.NoError(err)
	assert.False(has, "empty destination has no visible versions")

	mid := f.CreateMessage("audio-only")
	seed(mid, 1, "audio/mpeg", "00000000-0000-4000-8000-000000000001")
	seed(mid, 2, "video/mp4", "00000000-0000-4000-8000-000000000002")
	has, err = repo.HasVisibleDocumentSearchVersion(t.Context(), "attachments")
	require.NoError(err)
	assert.False(has, "audio and video deliveries do not count as document search versions")

	source, err := f.Store.GetOrCreateSource("slack", "T0HASVISIBLE")
	require.NoError(err)
	coldRoom, err := f.Store.EnsureConversation(t.Context(), source.ID, "cold", "cold")
	require.NoError(err)
	require.NoError(f.Store.SetConversationPolicyOverride(t.Context(), source.ID, "cold", conversationpolicy.Cold))
	coldMid, err := f.Store.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: coldRoom, SourceMessageID: "cold-msg", MessageType: "slack"})
	require.NoError(err)
	seed(coldMid, 3, "application/pdf", "00000000-0000-4000-8000-000000000003")
	has, err = repo.HasVisibleDocumentSearchVersion(t.Context(), "attachments")
	require.NoError(err)
	assert.False(has, "cold room attachment is not visible")

	liveMid := f.CreateMessage("live-doc")
	seed(liveMid, 4, "application/pdf", "00000000-0000-4000-8000-000000000004")
	has, err = repo.HasVisibleDocumentSearchVersion(t.Context(), "attachments")
	require.NoError(err)
	assert.True(has, "live document attachment is visible")

	has, err = repo.HasVisibleDocumentSearchVersion(t.Context(), "other")
	require.NoError(err)
	assert.False(has, "other destination has no visible versions")

	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET deleted_from_source_at=? WHERE id=?`), time.Now().UTC(), liveMid)
	require.NoError(err)
	has, err = repo.HasVisibleDocumentSearchVersion(t.Context(), "attachments")
	require.NoError(err)
	assert.False(has, "deleted message attachment is no longer visible")
}
