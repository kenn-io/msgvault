package beeper

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/beeper/wire"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/beepertest"
)

func TestRepairAfterMergePreservesCopiedAttachmentClassification(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	const (
		liveAccount     = "signal-live"
		historyAccount  = "signal-history"
		liveMediaRef    = "mxc://beeper.local/live-photo"
		historyMediaRef = "mxc://beeper.local/history-photo"
	)
	mediaBytes := []byte("same synthetic media bytes")
	base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	chat := func(accountID, mediaRef string) *beepertest.Chat {
		return &beepertest.Chat{
			ID: "!merge-repair:beeper.local", AccountID: accountID, Network: "Signal",
			Title: "Merge repair", Type: "single", LastActivity: base,
			Participants: []map[string]any{
				{"id": "@self:beeper.local", "fullName": "Example Owner", "isSelf": true},
				{"id": "@sender:beeper.local", "fullName": "Example Sender", "email": "sender@example.test"},
			},
			Msgs: []beepertest.Message{{
				ID: "message-1", SortKey: 1, Timestamp: base, Text: "same synthetic message",
				SenderID: "@sender:beeper.local", SenderName: "Example Sender",
				Attachments: []map[string]any{{
					"id": mediaRef, "type": "img", "mimeType": "image/png",
					"fileName": "photo.png", "fileSize": len(mediaBytes),
				}},
			}},
		}
	}

	f := beepertest.New(t)
	ch := chat(liveAccount, liveMediaRef)
	f.AddChat(ch)
	f.SetAsset(liveMediaRef, mediaBytes)
	f.SetAsset(historyMediaRef, mediaBytes)
	imp, st, done := newTestImporter(t, f)
	defer done()
	attachmentsDir := t.TempDir()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: liveAccount, AttachmentsDir: attachmentsDir})
	require.NoError(err)
	ch.AccountID = historyAccount
	ch.Msgs[0].Attachments[0]["id"] = historyMediaRef
	ch.Msgs[0].Attachments[0]["fileName"] = "historical-photo.png"
	_, err = imp.Import(t.Context(), ImportOptions{AccountID: historyAccount, AttachmentsDir: attachmentsDir})
	require.NoError(err)

	liveSource, err := st.GetOrCreateSource("beeper", liveAccount)
	require.NoError(err)
	historySource, err := st.GetOrCreateSource("beeper", historyAccount)
	require.NoError(err)
	merge, err := st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{
		FromSourceID: historySource.ID, IntoSourceID: liveSource.ID,
	})
	require.NoError(err)
	assert.Equal(int64(1), merge.DuplicatesHidden)
	assert.Equal(int64(1), merge.AttachmentsCopied)

	var liveMessageID, liveAttachmentID, preservedAttachmentID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT id FROM messages WHERE source_id = ? AND source_message_id = ?`),
		liveSource.ID, "message-1").Scan(&liveMessageID))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT id FROM attachments WHERE message_id = ? AND source_attachment_id = ?`),
		liveMessageID, wire.AttachmentID(liveMediaRef)).Scan(&liveAttachmentID))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT a.id FROM attachments a
			JOIN source_merge_preserved_attachments spa ON spa.attachment_id = a.id
			WHERE a.message_id = ?`), liveMessageID).Scan(&preservedAttachmentID))
	var preservedSourceAttachmentID, preservedRoleBefore, preservedRoleSourceBefore string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT source_attachment_id, attachment_role, role_source
			FROM attachments WHERE id = ?`), preservedAttachmentID).
		Scan(&preservedSourceAttachmentID, &preservedRoleBefore, &preservedRoleSourceBefore))
	assert.Equal(wire.AttachmentID(historyMediaRef), preservedSourceAttachmentID)
	assert.Equal("standalone", preservedRoleBefore)
	assert.Equal("importer_semantics", preservedRoleSourceBefore)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`
		UPDATE attachments SET attachment_role = 'unknown', role_source = 'unknown'
		WHERE id = ?`), liveAttachmentID)
	require.NoError(err)

	sum, err := imp.RepairSource(t.Context(), liveSource.ID, nil)
	require.NoError(err)
	assert.Positive(sum.MessagesScanned)
	assert.Positive(sum.AttachmentsTagged)
	assert.Zero(sum.Errors)

	var preservedRole, preservedRoleSource string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT attachment_role, role_source FROM attachments WHERE id = ?`),
		preservedAttachmentID).Scan(&preservedRole, &preservedRoleSource))
	assert.Equal("standalone", preservedRole)
	assert.Equal("importer_semantics", preservedRoleSource)

	var liveRole string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT attachment_role FROM attachments WHERE message_id = ? AND source_attachment_id = ?`),
		liveMessageID, wire.AttachmentID(liveMediaRef)).Scan(&liveRole))
	assert.Equal("standalone", liveRole)
}

// TestRepairArchiveRewritesStaleDerivedRows covers repairing an archive
// written before HTML was converted and before shares were classified: the
// pass must reach both from the stored payload alone, without contacting
// Beeper Desktop.
func TestRepairArchiveRewritesStaleDerivedRows(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	ch := shareAndHTMLChat()
	f.AddChat(ch)
	f.SetAsset("mxc://x/share1", []byte("share-preview-bytes"))
	f.SetAsset("mxc://x/photo1", []byte("photo-bytes"))
	f.SetAsset("mxc://x/sticker1", []byte("sticker-bytes"))
	ch.Msgs[0].Attachments = []map[string]any{{
		"id": "mxc://x/sticker1", "type": wire.AttachmentTypeImage, "isSticker": true,
		"mimeType": "image/webp", "fileName": "sticker.webp", "fileSize": 13,
	}}
	voice := mediaTranscriptChat().Msgs[0].Attachments[0]
	ch.Msgs[0].Attachments = append(ch.Msgs[0].Attachments, voice)
	f.SetAsset("mxc://beeper.local/voice1", []byte("voice-bytes"))

	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", AttachmentsDir: t.TempDir()})
	require.NoError(err)
	var htmlMessageID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT id FROM messages WHERE source_message_id = 'html1'`).Scan(&htmlMessageID))
	require.NoError(st.UpsertAttachmentRecord(t.Context(), htmlMessageID, store.AttachmentWrite{
		Filename: "stale.ogg", MIMEType: "audio/ogg", StoragePath: "stale/path",
		ContentHash: strings.Repeat("a", 64), Size: 12, SourceAttachmentID: "beeper:stale",
		MediaType: "audio", State: attachmentpolicy.StateStored,
		Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceImporterSemantics,
	}))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE attachments SET attachment_metadata = ? WHERE source_attachment_id = ?`),
		`{"source_transcript":{"provider":"beeper","text":"stale"}}`, "beeper:stale")
	require.NoError(err)
	// Simulate rows written by an older build: raw HTML in the body and no
	// share classification on the attachments.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE message_bodies SET body_text = ?, body_html = NULL
		WHERE message_id = (SELECT id FROM messages WHERE source_message_id = 'html1')`),
		`<p>hello <a href="https://example.com" rel="noopener noreferrer">there</a></p>`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `
		UPDATE attachments
		SET attachment_metadata = NULL,
		    attachment_role = 'standalone',
		    role_source = 'importer_semantics'
		WHERE source_attachment_id <> 'beeper:stale'`)
	require.NoError(err)

	sum, err := imp.RepairSource(t.Context(), beeperSourceID(t, st), nil)
	require.NoError(err)
	assert.Zero(sum.Errors)
	assert.Zero(sum.Undecodable)
	assert.Equal(int64(1), sum.BodiesRewritten, "only the stale body needs rewriting")

	var body, snippet, html string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT b.body_text, COALESCE(m.snippet, ''), b.body_html
		FROM messages m JOIN message_bodies b ON b.message_id = m.id
		WHERE m.source_message_id = 'html1'`).Scan(&body, &snippet, &html))
	assert.Equal(`<p>hello <a href="https://example.com" rel="noopener noreferrer">there</a></p><br>🎤 transcript: source words`, html)
	assert.Equal("hello there (https://example.com)\n🎤 transcript: source words", body)
	assert.Equal(body, snippet)

	// The forwarded link keeps its share URL and is excluded from standalone
	// processing; the composed photo remains standalone.
	var shareMeta, shareRole, photoMeta, photoRole string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COALESCE(CAST(a.attachment_metadata AS TEXT), ''),
		a.attachment_role
		FROM attachments a JOIN messages m ON m.id = a.message_id
		WHERE m.source_message_id = 'share1'`).Scan(&shareMeta, &shareRole))
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COALESCE(CAST(a.attachment_metadata AS TEXT), ''),
		a.attachment_role
		FROM attachments a JOIN messages m ON m.id = a.message_id
		WHERE m.source_message_id = 'photo1'`).Scan(&photoMeta, &photoRole))
	assert.JSONEq(`{"shared_url":"https://www.instagram.com/p/ABC/"}`, shareMeta)
	assert.Equal("preview", shareRole)
	assert.Empty(photoMeta, "media the sender composed is not a share")
	assert.Equal("standalone", photoRole)
	var staleMeta, staleRole, staleRoleSource string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COALESCE(CAST(attachment_metadata AS TEXT), ''), attachment_role, role_source
		FROM attachments WHERE source_attachment_id = ?`), "beeper:stale").Scan(&staleMeta, &staleRole, &staleRoleSource))
	assert.Empty(staleMeta, "repair clears classifications for attachments removed from the archived payload")
	assert.Equal("unknown", staleRole)
	assert.Equal("unknown", staleRoleSource)
	var stickerRole, stickerSource string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT attachment_role, role_source
		FROM attachments WHERE source_attachment_id = ?`), "beeper:mxc://x/sticker1").Scan(&stickerRole, &stickerSource))
	assert.Equal("sticker", stickerRole)
	assert.Equal("provider_explicit", stickerSource)
	// Re-running must be a no-op: nothing left differing from the archive.
	again, err := imp.RepairSource(t.Context(), beeperSourceID(t, st), nil)
	require.NoError(err)
	assert.Zero(again.BodiesRewritten)
	assert.Zero(again.AttachmentsTagged)
	assert.Equal(sum.MessagesScanned, again.MessagesScanned)
}

func TestRepairArchiveRollsBackDerivedTextTogether(t *testing.T) {
	t.Parallel()
	testutil.SkipIfPostgres(t, "SQLite trigger injects a failure after the body write")
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	f.AddChat(shareAndHTMLChat())
	f.SetAsset("mxc://x/share1", []byte("share-preview-bytes"))
	f.SetAsset("mxc://x/photo1", []byte("photo-bytes"))

	imp, st, done := newTestImporter(t, f)
	defer done()
	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", AttachmentsDir: t.TempDir()})
	require.NoError(err)

	const stale = `<p>hello <a href="https://example.com">there</a></p>`
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE message_bodies SET body_text = ?
		WHERE message_id = (SELECT id FROM messages WHERE source_message_id = 'html1')`), stale)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_repair_snippet
		BEFORE UPDATE OF snippet ON messages
		WHEN OLD.source_message_id = 'html1'
		BEGIN SELECT RAISE(ABORT, 'injected snippet failure'); END`)
	require.NoError(err)

	sum, err := imp.RepairSource(t.Context(), beeperSourceID(t, st), nil)
	require.NoError(err)
	assert.Equal(int64(1), sum.Errors)

	var body string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT b.body_text FROM messages m
		JOIN message_bodies b ON b.message_id = m.id
		WHERE m.source_message_id = 'html1'`).Scan(&body))
	assert.Equal(stale, body, "a later derived-field failure must roll back the body write")

	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER fail_repair_snippet`)
	require.NoError(err)
	sum, err = imp.RepairSource(t.Context(), beeperSourceID(t, st), nil)
	require.NoError(err)
	assert.Equal(int64(1), sum.BodiesRewritten)
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT b.body_text FROM messages m
		JOIN message_bodies b ON b.message_id = m.id
		WHERE m.source_message_id = 'html1'`).Scan(&body))
	assert.Equal("hello there (https://example.com)", body)
}

func TestRepairSourceResumesFromLastSuccessfulRowAfterFailure(t *testing.T) {
	t.Parallel()
	testutil.SkipIfPostgres(t, "SQLite trigger injects a row-level repair failure")
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	f.AddChat(shareAndHTMLChat())
	imp, st, done := newTestImporter(t, f)
	defer done()
	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	sourceID := beeperSourceID(t, st)
	require.NoError(st.AddAccountIdentity(sourceID, "owner@example.test", "manual"))
	_, err = st.RemoveAccountIdentity(sourceID, "owner@example.test")
	require.NoError(err)

	rows, err := st.DB().QueryContext(t.Context(), st.Rebind(
		`SELECT id FROM messages WHERE source_id = ? ORDER BY id`), sourceID)
	require.NoError(err)
	defer func() { require.NoError(rows.Close()) }()
	var messageIDs []int64
	for rows.Next() {
		var id int64
		require.NoError(rows.Scan(&id))
		messageIDs = append(messageIDs, id)
	}
	require.NoError(rows.Err())
	require.NoError(rows.Close())
	require.Len(messageIDs, 3)
	failID := messageIDs[1]
	_, err = st.DB().ExecContext(t.Context(), fmt.Sprintf(`CREATE TRIGGER fail_middle_repair
		BEFORE UPDATE OF snippet ON messages
		WHEN OLD.id = %d
		BEGIN SELECT RAISE(ABORT, 'injected row failure'); END`, failID))
	require.NoError(err)

	sum, err := imp.RepairSource(t.Context(), sourceID, nil)
	require.NoError(err, "a row failure is reported in the summary so the sync can continue")
	assert.Equal(int64(2), sum.MessagesScanned, "repair stops at the first failed row")
	assert.Equal(int64(1), sum.Errors)
	source, err := st.GetSourceByID(sourceID)
	require.NoError(err)
	assert.JSONEq(fmt.Sprintf(`{"repair_version":"%s","repair_after_id":%d,"no_default_identity":true}`,
		rederiveVersion, messageIDs[0]), source.SyncConfig.String,
		"checkpoint stays on the last row whose repair committed")

	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER fail_middle_repair`)
	require.NoError(err)
	sum, err = imp.RepairSource(t.Context(), sourceID, nil)
	require.NoError(err)
	assert.Equal(int64(2), sum.MessagesScanned, "the successful prefix is not rescanned")
	assert.Zero(sum.Errors)
	source, err = st.GetSourceByID(sourceID)
	require.NoError(err)
	assert.JSONEq(`{"no_default_identity":true}`, source.SyncConfig.String,
		"completed repair clears only its checkpoint and preserves the ownership opt-out")
}

func TestRepairArchiveRefreshesSnippetAndFTSWhenBodyIsCurrent(t *testing.T) {
	t.Parallel()
	testutil.SkipIfPostgres(t, "directly corrupts the SQLite FTS5 table")
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	f.AddChat(shareAndHTMLChat())
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	require.True(st.FTS5Available(), "FTS5 must be available for the repair regression")

	var messageID int64
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT id FROM messages WHERE source_message_id = 'html1'`).Scan(&messageID))
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET snippet = 'stale snippet' WHERE id = ?`, messageID)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM messages_fts WHERE rowid = ?`, messageID)
	require.NoError(err)

	sum, err := imp.RepairSource(t.Context(), beeperSourceID(t, st), nil)
	require.NoError(err)
	assert.Zero(sum.Errors)
	assert.Zero(sum.BodiesRewritten, "the body was already current")

	var body, snippet string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT b.body_text, COALESCE(m.snippet, '')
		FROM messages m JOIN message_bodies b ON b.message_id = m.id
		WHERE m.id = ?`, messageID).Scan(&body, &snippet))
	assert.Equal("hello there (https://example.com)", body)
	assert.Equal("hello there (https://example.com)", snippet, "repair must refresh a stale snippet independently of body drift")

	var ftsHits int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM messages_fts WHERE rowid = ? AND messages_fts MATCH 'hello'`, messageID).Scan(&ftsHits))
	assert.Equal(1, ftsHits, "repair must restore a missing FTS row independently of body drift")
}

func TestSyncReportsIncompleteRepair(t *testing.T) {
	t.Parallel()
	testutil.SkipIfPostgres(t, "SQLite trigger injects a row-level metadata failure")
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	f.AddChat(shareAndHTMLChat())
	f.SetAsset("mxc://x/share1", []byte("share-preview-bytes"))
	f.SetAsset("mxc://x/photo1", []byte("photo-bytes"))

	imp, st, done := newTestImporter(t, f)
	defer done()
	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", AttachmentsDir: t.TempDir()})
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM applied_migrations WHERE name LIKE 'rederive:%'`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE attachments SET attachment_metadata = NULL`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_repair_metadata
		BEFORE UPDATE OF attachment_metadata ON attachments
		BEGIN SELECT RAISE(ABORT, 'injected metadata failure'); END`)
	require.NoError(err)

	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.Equal(int64(1), sum.Errors, "row-level repair failures must reach the sync summary")
}

// TestRepairArchiveLeavesStoredMediaAlone covers the pass rewriting only
// derived columns: a repair must never disturb downloaded blobs.
func TestRepairArchiveLeavesStoredMediaAlone(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	f.AddChat(shareAndHTMLChat())
	f.SetAsset("mxc://x/share1", []byte("share-preview-bytes"))
	f.SetAsset("mxc://x/photo1", []byte("photo-bytes"))

	imp, st, done := newTestImporter(t, f)
	defer done()
	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", AttachmentsDir: t.TempDir()})
	require.NoError(err)

	before := storedBlobs(t, st)
	require.NotEmpty(before)

	_, err = imp.RepairSource(t.Context(), beeperSourceID(t, st), nil)
	require.NoError(err)

	assert.Equal(before, storedBlobs(t, st), "repair must not touch stored blobs")
}

// storedBlobs maps each attachment to the blob it points at, so a test can
// assert that a pass left stored media untouched.
func storedBlobs(t *testing.T, st *store.Store) map[string]string {
	t.Helper()
	require := require.New(t)
	rows, err := st.DB().QueryContext(
		t.Context(),
		`SELECT source_attachment_id, COALESCE(content_hash, '') || '|' || storage_path FROM attachments`)
	require.NoError(err)
	defer func() { _ = rows.Close() }()
	out := map[string]string{}
	for rows.Next() {
		var k, v string
		require.NoError(rows.Scan(&k, &v))
		out[k] = v
	}
	require.NoError(rows.Err())
	return out
}

// shareAndHTMLChat builds a chat holding one HTML message, one forwarded link
// preview, and one photo the sender composed.
func shareAndHTMLChat() *beepertest.Chat {
	// Older than the reconcile window so head re-walks terminate immediately.
	base := time.Now().Add(-60 * 24 * time.Hour).UTC().Truncate(time.Second)
	return &beepertest.Chat{
		ID: "!repair:beeper.local", AccountID: "signal", Network: "Signal",
		Title: "Repair", Type: "single", LastActivity: base.Add(2 * time.Minute),
		Participants: []map[string]any{{"id": "@me:beeper.local", "isSelf": true}},
		Msgs: []beepertest.Message{
			{
				ID: "html1", SortKey: 1, Timestamp: base,
				Text:     `<p>hello <a href="https://example.com" rel="noopener noreferrer">there</a></p>`,
				SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
			},
			{
				ID: "share1", SortKey: 2, Timestamp: base.Add(time.Minute), Type: typeImage,
				Text:     `<a href="https://www.instagram.com/p/ABC/" rel="noopener noreferrer">https://www.instagram.com/p/ABC/</a>`,
				SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
				Attachments: []map[string]any{{"id": "mxc://x/share1", "type": wire.AttachmentTypeImage, "mimeType": "image/jpeg"}},
			},
			{
				ID: "photo1", SortKey: 3, Timestamp: base.Add(2 * time.Minute), Type: typeImage,
				SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
				Attachments: []map[string]any{{"id": "mxc://x/photo1", "type": wire.AttachmentTypeImage, "mimeType": "image/jpeg"}},
			},
		},
	}
}

// TestSyncHealsRowsFromAnOlderBuild covers an upgraded archive converging on
// its own: the next sync re-derives rows written before the derivation changed,
// without the user knowing a repair exists. The ledger then keeps later syncs
// from repeating the work.
func TestSyncHealsRowsFromAnOlderBuild(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	f.AddChat(shareAndHTMLChat())
	f.SetAsset("mxc://x/share1", []byte("share-preview-bytes"))
	f.SetAsset("mxc://x/photo1", []byte("photo-bytes"))

	imp, st, done := newTestImporter(t, f)
	defer done()
	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", AttachmentsDir: t.TempDir()})
	require.NoError(err)

	// Put the archive back into the state an older build would have left, and
	// clear the ledger so the source looks un-repaired.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE message_bodies SET body_text = ?
		WHERE message_id = (SELECT id FROM messages WHERE source_message_id = 'html1')`),
		`<p>hello <a href="https://example.com" rel="noopener noreferrer">there</a></p>`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM applied_migrations WHERE name LIKE 'rederive:%'`)
	require.NoError(err)

	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.Equal(int64(1), sum.BodiesRepaired, "the sync must heal the stale row")

	var body string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT b.body_text FROM messages m
		JOIN message_bodies b ON b.message_id = m.id
		WHERE m.source_message_id = 'html1'`).Scan(&body))
	assert.Equal("hello there (https://example.com)", body)

	// The ledger now records the pass, so the next sync must not redo it.
	next, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.Zero(next.BodiesRepaired, "a healed archive must not re-derive on every sync")
}

func TestSyncRunsCurrentRepairAfterV2WasApplied(t *testing.T) {
	t.Parallel()
	testutil.SkipIfPostgres(t, "directly corrupts the SQLite FTS5 table")
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	ch := shareAndHTMLChat()
	ch.Msgs[0].Text = `<mx-reply><blockquote>quoted parent text</blockquote></mx-reply><p>fresh reply</p>`
	f.AddChat(ch)
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	require.True(st.FTS5Available(), "FTS5 must be available for the upgrade regression")

	var messageID int64
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT id FROM messages WHERE source_message_id = 'html1'`).Scan(&messageID))
	const oldDerived = "quoted parent text\n\nfresh reply"
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE message_bodies SET body_text = ? WHERE message_id = ?`), oldDerived, messageID)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET snippet = ? WHERE id = ?`), oldDerived, messageID)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM messages_fts WHERE rowid = ?`, messageID)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM applied_migrations WHERE name LIKE 'rederive:beeper:signal:%'`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO applied_migrations (name) VALUES ('rederive:beeper:signal:v2')`)
	require.NoError(err)

	_, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)

	var body, snippet string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT b.body_text, COALESCE(m.snippet, '')
		FROM messages m JOIN message_bodies b ON b.message_id = m.id
		WHERE m.id = ?`, messageID).Scan(&body, &snippet))
	assert.Equal("fresh reply", body, "the current repair version must run after v2")
	assert.Equal("fresh reply", snippet)
	var ftsHits int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM messages_fts WHERE rowid = ? AND messages_fts MATCH 'fresh'`, messageID).Scan(&ftsHits))
	assert.Equal(1, ftsHits, "the current repair version must restore FTS after v2")
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM messages_fts WHERE rowid = ? AND messages_fts MATCH 'quoted'`, messageID).Scan(&ftsHits))
	assert.Zero(ftsHits, "the parent fallback must not remain searchable as reply text")
}

// TestSyncRepairsTypedTagsAfterV8 covers an archive that v8 already repaired:
// the next sync must restore the words v8 dropped from typed text, and keep
// what v8 stored for HTML that leaves out optional end tags. A link preview
// stays one even when its text could be typed or HTML.
func TestSyncRepairsTypedTagsAfterV8(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	const (
		typed = "put it inside a <div> and a <span>, not a <p> tag"
		share = `<p><a href="https://www.instagram.com/p/ABC/">https://www.instagram.com/p/ABC/</a>`
	)
	f := beepertest.New(t)
	ch := shareAndHTMLChat()
	ch.Msgs[0].Text = typed
	ch.Msgs[1].Text = share
	bare := ch.Msgs[1]
	bare.ID, bare.SortKey, bare.Timestamp = "bare1", 4, ch.LastActivity.Add(time.Minute)
	bare.Text = "<p>https://example.org/post"
	bare.Attachments = []map[string]any{{"id": "mxc://x/bare1", "type": wire.AttachmentTypeImage, "mimeType": "image/jpeg"}}
	ch.Msgs = append(ch.Msgs, bare)
	ch.LastActivity = bare.Timestamp
	f.AddChat(ch)
	f.SetAsset("mxc://x/share1", []byte("share-preview-bytes"))
	f.SetAsset("mxc://x/photo1", []byte("photo-bytes"))
	f.SetAsset("mxc://x/bare1", []byte("bare-preview-bytes"))
	imp, st, done := newTestImporter(t, f)
	defer done()

	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", AttachmentsDir: t.TempDir()})
	require.NoError(err)

	stored := func(sourceMessageID string) (body, snippet, html string) {
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT b.body_text, COALESCE(m.snippet, ''), COALESCE(b.body_html, '')
			FROM messages m JOIN message_bodies b ON b.message_id = m.id
			WHERE m.source_message_id = ?`), sourceMessageID).Scan(&body, &snippet, &html))
		return body, snippet, html
	}
	assertPreview := func(sourceMessageID, wantMetadata string) {
		var metadata, role string
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT COALESCE(CAST(a.attachment_metadata AS TEXT), '{}'), a.attachment_role
			FROM attachments a JOIN messages m ON m.id = a.message_id
			WHERE m.source_message_id = ?`), sourceMessageID).Scan(&metadata, &role))
		assert.JSONEq(wantMetadata, metadata, sourceMessageID)
		assert.Equal("preview", role, sourceMessageID)
	}
	assertShare := func() {
		body, _, html := stored("share1")
		assert.Equal("https://www.instagram.com/p/ABC/", body)
		assert.Equal(share, html)
		assertPreview("share1", `{"shared_url":"https://www.instagram.com/p/ABC/"}`)
	}
	assertShare()

	// Put back the rows and the ledger entry that v8 wrote.
	const v8Body = "put it inside a\nand a , not a\n\ntag"
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE message_bodies SET body_text = ?, body_html = ?
		WHERE message_id = (SELECT id FROM messages WHERE source_message_id = 'html1')`), v8Body, typed)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET snippet = ?
		WHERE source_message_id = 'html1'`), v8Body)
	require.NoError(err)
	const bareMetadata = `{"shared_url":"https://example.org/post"}`
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE attachments
		SET attachment_metadata = ?, attachment_role = 'preview', role_source = 'importer_semantics'
		WHERE source_attachment_id = ?`), bareMetadata, wire.AttachmentID("mxc://x/bare1"))
	require.NoError(err)
	assertPreview("bare1", bareMetadata)
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM applied_migrations WHERE name LIKE 'rederive:beeper:signal:%'`)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `INSERT INTO applied_migrations (name) VALUES ('rederive:beeper:signal:v8')`)
	require.NoError(err)

	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.Zero(sum.Errors)
	assert.Equal(int64(1), sum.BodiesRepaired, "only the typed text was stale")
	body, snippet, html := stored("html1")
	assert.Equal(typed, body)
	assert.Equal(typed, snippet)
	assert.Empty(html, "typed text has no HTML copy")
	assertShare()
	assertPreview("bare1", bareMetadata)

	sum, err = imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.Zero(sum.BodiesRepaired, "the repair runs once")
}

// beeperSourceID returns the archive's single Beeper source row.
func beeperSourceID(t *testing.T, st *store.Store) int64 {
	t.Helper()
	var id int64
	require.NoError(t, st.DB().QueryRowContext(
		t.Context(),
		`SELECT id FROM sources WHERE source_type = 'beeper'`).Scan(&id))
	return id
}

func seedArchivedBeeperMessages(t *testing.T, st *store.Store, sourceID, conversationID int64, count int) {
	t.Helper()
	tx, err := st.DB().BeginTx(t.Context(), nil)
	require.NoError(t, err)
	defer func() { _ = tx.Rollback() }()
	timestamp := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for i := range count {
		providerID := fmt.Sprintf("archived-%d", i)
		var id int64
		require.NoError(t, tx.QueryRowContext(t.Context(), st.Rebind(`
			INSERT INTO messages (conversation_id, source_id, source_message_id, message_type)
			VALUES (?, ?, ?, 'beeper') RETURNING id`), conversationID, sourceID, providerID).Scan(&id))
		raw, err := json.Marshal(wire.Message{ID: providerID, Text: "current body", SenderName: "Example Sender", Timestamp: timestamp})
		require.NoError(t, err)
		_, err = tx.ExecContext(t.Context(), st.Rebind(`
			INSERT INTO message_raw (message_id, raw_data, raw_format, compression)
			VALUES (?, ?, ?, 'none')`), id, raw, rawArchiveFormat)
		require.NoError(t, err)
	}
	require.NoError(t, tx.Commit())
}

func TestRepairSourceResumesAfterCanceledBatch(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("beeper", "signal")
	require.NoError(err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "!repair:beeper.local", "Repair")
	require.NoError(err)
	seedArchivedBeeperMessages(t, st, source.ID, conversationID, repairBatchSize+1)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO message_bodies (message_id, body_text)
		SELECT id, 'stale' FROM messages WHERE source_id = ?`), source.ID)
	require.NoError(err)
	imp := NewImporter(st, nil)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	sum, err := imp.RepairSource(ctx, source.ID, func(string) { cancel() })
	require.ErrorIs(err, context.Canceled)
	assert.EqualValues(repairBatchSize, sum.BodiesRewritten)
	sum, err = imp.RepairSource(t.Context(), source.ID, nil)
	require.NoError(err)
	assert.EqualValues(1, sum.MessagesScanned, "resume starts after the committed batch")
	assert.EqualValues(1, sum.BodiesRewritten, "the final row gets repaired")
}

// A cancel that lands mid-batch must still save the checkpoint for the rows
// the batch already repaired. If the deferred save ran on the cancelled
// context, its write would fail, repair_after_id would stay unset, and the
// next pass would repeat those rows.
// serial: changes slog.Default and SQL logging.
func TestRepairSourceSavesCheckpointWhenCancelledMidBatch(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	f := beepertest.New(t)
	f.AddChat(budgetTestChat("!repaircancel:beeper.local", 3, time.Now().Add(-72*time.Hour)))
	imp, st, done := newTestImporter(t, f)
	defer done()
	_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `UPDATE message_bodies SET body_text = 'stale'`)
	require.NoError(err)
	sourceID := beeperSourceID(t, st)
	var firstID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT MIN(id) FROM messages WHERE source_id = ?`), sourceID).Scan(&firstID))

	// Each row's derived-text write is one transaction, so the second begin
	// is the second row's write, after the first row has finished.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	handler := installCancelOnLog(t, cancel, 2, logMessage("sql tx begin"))
	sum, err := imp.RepairSource(ctx, sourceID, nil)
	require.True(handler.canceled, "the cancel must land inside the batch")
	require.ErrorIs(err, context.Canceled)
	assert.EqualValues(2, sum.MessagesScanned, "the cancel stops the second row")
	assert.EqualValues(1, sum.BodiesRewritten, "only the first row is repaired")

	source, err := st.GetSourceByIDContext(t.Context(), sourceID)
	require.NoError(err)
	require.True(source.SyncConfig.Valid, "the stopped repair must save a checkpoint")
	var saved struct {
		AfterID int64 `json:"repair_after_id"`
	}
	require.NoError(json.Unmarshal([]byte(source.SyncConfig.String), &saved))
	assert.Equal(firstID, saved.AfterID, "the checkpoint must cover the repaired row")
}

func TestFailedReplyRetryAndRepair(t *testing.T) {
	f := beepertest.New(t)
	ch := e2eChat()
	ch.Msgs = ch.Msgs[:2]
	m := &ch.Msgs[1]
	m.IsSender, m.SenderID = true, "@me:beeper.local"
	f.AddChat(ch)
	imp, st, done := newTestImporter(t, f)
	defer done()
	check := func(want bool) {
		var sent bool
		require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT is_sent FROM messages WHERE source_message_id='m1'").Scan(&sent))
		assert.Equal(t, want, sent)
	}
	syncStatus := func(status string) {
		m.SendStatus = status
		_, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal", Full: true})
		require.NoError(t, err)
		check(status == "SUCCESS")
	}
	syncStatus("SUCCESS")
	syncStatus("FAIL_PERMANENT")
	syncStatus("")
	syncStatus("FAIL_RETRIABLE")
	_, err := st.DB().ExecContext(t.Context(), "UPDATE messages SET is_sent=TRUE")
	require.NoError(t, err)
	_, err = imp.RepairSource(t.Context(), beeperSourceID(t, st), nil)
	require.NoError(t, err)
	check(false)
	syncStatus("SUCCESS")
}
