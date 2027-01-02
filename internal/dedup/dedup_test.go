package dedup_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/dedup"
	"go.kenn.io/msgvault/internal/deletion"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/loops"
	msgmime "go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/email"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func addMessage(
	t *testing.T,
	st *store.Store,
	source *store.Source,
	srcMsgID, rfc822ID string,
	fromMe bool,
) int64 {
	t.Helper()
	convID, err := st.EnsureConversation(
		t.Context(),
		source.ID, "thread-"+srcMsgID, "Subject",
	)
	require.NoError(t, err, "EnsureConversation")
	id, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        source.ID,
		SourceMessageID: srcMsgID,
		RFC822MessageID: sql.NullString{
			String: rfc822ID, Valid: rfc822ID != "",
		},
		MessageType:  "email",
		IsFromMe:     fromMe,
		SizeEstimate: 1000,
	})
	require.NoError(t, err, "UpsertMessage")
	return id
}

func assertSoftDeleted(
	t *testing.T, st *store.Store, msgID int64, wantDeleted bool,
) {
	t.Helper()
	var deletedAt sql.NullTime
	err := st.DB().QueryRowContext(
		t.Context(),
		st.Rebind("SELECT deleted_at FROM messages WHERE id = ?"), msgID,
	).Scan(&deletedAt)
	require.NoError(t, err, "query deleted_at")
	if wantDeleted {
		assert.True(t, deletedAt.Valid, "message %d: deleted_at should be set", msgID)
	} else {
		assert.False(t, deletedAt.Valid, "message %d: deleted_at should be NULL", msgID)
	}
}

func linkLabel(
	t *testing.T,
	st *store.Store,
	sourceID, msgID int64,
	sourceLabelID, name, typ string,
) {
	t.Helper()
	lid, err := st.EnsureLabel(t.Context(), sourceID, sourceLabelID, name, typ)
	require.NoError(t, err, "EnsureLabel "+sourceLabelID)
	require.NoError(t,
		st.LinkMessageLabel(t.Context(), msgID, lid),
		"LinkMessageLabel "+sourceLabelID,
	)
}

func ingestRawMessage(
	t *testing.T,
	st *store.Store,
	source *store.Source,
	sourceMessageID string,
	raw []byte,
	fallbackDate time.Time,
) int64 {
	t.Helper()
	hash := sha256.Sum256(raw)
	err := importer.IngestRawMessage(
		t.Context(), st, source.ID, source.Identifier, "",
		nil, sourceMessageID, hex.EncodeToString(hash[:]), raw, fallbackDate,
		slog.New(slog.DiscardHandler),
		nil)
	require.NoError(t, err, "IngestRawMessage")

	var messageID int64
	err = st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT id FROM messages
			WHERE source_id = ? AND source_message_id = ?`),
		source.ID, sourceMessageID,
	).Scan(&messageID)
	require.NoError(t, err, "find ingested message")
	return messageID
}

func setArchivedAt(
	t *testing.T, st *store.Store, messageID int64, archivedAt time.Time,
) {
	t.Helper()
	_, err := st.DB().ExecContext(
		t.Context(),
		st.Rebind("UPDATE messages SET archived_at = ? WHERE id = ?"),
		archivedAt, messageID,
	)
	require.NoError(t, err, "set archived_at")
}

func setRFC822MessageID(
	t *testing.T, st *store.Store, messageID int64, rfc822MessageID string,
) {
	t.Helper()
	_, err := st.DB().ExecContext(
		t.Context(),
		st.Rebind("UPDATE messages SET rfc822_message_id = ? WHERE id = ?"),
		rfc822MessageID, messageID,
	)
	require.NoError(t, err, "set rfc822_message_id")
}

func TestEngine_ScanRejectsMalformedRFC822DiscoveryGroupWithoutRawMIME(t *testing.T) {
	for _, malformedID := range []string{
		"<>",
		"<<nested@example.test>>",
		"< spaced@example.test>",
	} {
		t.Run(malformedID, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f := storetest.New(t)
			firstID := addMessage(t, f.Store, f.Source, "first", malformedID, false)
			secondID := addMessage(t, f.Store, f.Source, "second", malformedID, false)
			engine := dedup.NewEngine(f.Store, dedup.Config{
				AccountSourceIDs: []int64{f.Source.ID},
				Account:          f.Source.Identifier,
			}, nil)

			report, err := engine.Scan(t.Context())
			require.NoError(err)
			assert.Empty(report.Groups)

			summary, err := engine.Execute(t.Context(), report, "malformed-group")
			require.NoError(err)
			assert.Zero(summary.GroupsMerged)
			assertSoftDeleted(t, f.Store, firstID, false)
			assertSoftDeleted(t, f.Store, secondID, false)
		})
	}
}

func TestEngine_ScanRejectsRecoveredMalformedRFC822Group(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	raw := []byte("Message-ID: <<recovered@example.test>>\r\n" +
		"Content-Type: multipart mixed; boundary=outer\r\n\r\n--outer--\r\n")
	parsed, parseErr := msgmime.ParseWithRecovery(raw, "fallback")
	require.Error(parseErr)
	require.Equal("<<recovered@example.test>>", parsed.MessageID)
	firstID := addMessage(t, f.Store, f.Source, "first", parsed.MessageID, false)
	secondID := addMessage(t, f.Store, f.Source, "second", parsed.MessageID, false)
	require.NoError(f.Store.UpsertMessageRaw(firstID, raw))
	require.NoError(f.Store.UpsertMessageRaw(secondID, raw))
	engine := dedup.NewEngine(f.Store, dedup.Config{
		AccountSourceIDs: []int64{f.Source.ID},
		Account:          f.Source.Identifier,
	}, nil)

	report, err := engine.Scan(t.Context())
	require.NoError(err)
	assert.Empty(report.Groups)
	assertSoftDeleted(t, f.Store, firstID, false)
	assertSoftDeleted(t, f.Store, secondID, false)
}

func TestEngine_ScanMergesEmbeddedNULMessageIDForms(t *testing.T) {
	testutil.SkipIfPostgres(t, "PostgreSQL TEXT rejects embedded NUL bytes")
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	groupID := "engine\x00nul@example.test"
	bareID := addMessage(t, f.Store, f.Source, "nul-bare", groupID, false)
	bracketedID := addMessage(t, f.Store, f.Source, "nul-bracketed", "<"+groupID+">", false)

	engine := dedup.NewEngine(f.Store, dedup.Config{
		AccountSourceIDs: []int64{f.Source.ID},
		Account:          f.Source.Identifier,
	}, nil)
	report, err := engine.Scan(t.Context())
	require.NoError(err)
	require.Len(report.Groups, 1)
	group := report.Groups[0]
	assert.Equal(groupID, group.Key)
	require.Len(group.Messages, 2)
	assert.ElementsMatch(
		[]int64{bareID, bracketedID},
		[]int64{group.Messages[0].ID, group.Messages[1].ID},
	)

	summary, err := engine.Execute(t.Context(), report, "embedded-nul-forms")
	require.NoError(err)
	assert.Equal(1, summary.GroupsMerged)

	var hidden int
	for _, messageID := range []int64{bareID, bracketedID} {
		var deletedAt sql.NullTime
		err := f.Store.DB().QueryRowContext(
			t.Context(),
			f.Store.Rebind("SELECT deleted_at FROM messages WHERE id = ?"), messageID,
		).Scan(&deletedAt)
		require.NoError(err)
		if deletedAt.Valid {
			hidden++
		}
	}
	assert.Equal(1, hidden)
}

func TestEngine_Scan_UnionsLabelsOnSurvivor(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store
	gmail := f.Source

	mbox, err := st.GetOrCreateSource("mbox", "test@example.com-mbox")
	require.NoError(err, "GetOrCreateSource mbox")

	idGmail := addMessage(t, st, gmail, "gmail-1", "rfc-union", false)
	idMbox := addMessage(t, st, mbox, "mbox-1", "rfc-union", false)

	linkLabel(t, st, gmail.ID, idGmail, "INBOX", "Inbox", "system")
	linkLabel(t, st, mbox.ID, idMbox, "Archive", "Archive", "user")
	linkLabel(t, st, mbox.ID, idMbox, "Work", "Work", "user")

	eng := dedup.NewEngine(st, dedup.Config{
		AccountSourceIDs: []int64{gmail.ID, mbox.ID},
		Account:          "test@example.com",
	}, nil)

	report, err := eng.Scan(t.Context())
	require.NoError(err, "Scan")
	require.Equal(1, report.DuplicateGroups, "groups")
	require.Equal(1, report.DuplicateMessages, "prune count")

	group := report.Groups[0]
	survivor := group.Messages[group.Survivor]
	assert.Equal(idGmail, survivor.ID, "survivor (gmail)")

	summary, err := eng.Execute(
		t.Context(), report, "batch-union",
	)
	require.NoError(err, "Execute")
	assert.Equal(1, summary.GroupsMerged, "groupsMerged")

	f.AssertLabelCount(idGmail, 3)
	assertSoftDeleted(t, st, idMbox, true)
}

func TestEngine_Scan_RejectsEmptyAccountSourceIDs(t *testing.T) {
	f := storetest.New(t)
	st := f.Store

	cases := []struct {
		name string
		ids  []int64
	}{
		{"nil", nil},
		{"empty slice", []int64{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			eng := dedup.NewEngine(st, dedup.Config{
				AccountSourceIDs: tc.ids,
			}, nil)
			_, err := eng.Scan(t.Context())
			require.Error(t, err, "expected error for empty AccountSourceIDs")
			assert.ErrorContains(t, err, "AccountSourceIDs must be non-empty")
		})
	}
}

func TestEngine_SurvivorFavorsSentCopy(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store
	gmail := f.Source

	idInbox := addMessage(t, st, gmail, "inbox-sent", "rfc-sent", false)
	idSent := addMessage(t, st, gmail, "sent-sent", "rfc-sent", true)
	_, err := st.DB().ExecContext(
		t.Context(),
		st.Rebind(`UPDATE messages
			SET size_estimate = ?, attachment_count = ? WHERE id = ?`),
		int64(10000), 3, idInbox,
	)
	require.NoError(err, "make received copy payload-richer")
	_, err = st.DB().ExecContext(
		t.Context(),
		st.Rebind(`UPDATE messages
			SET size_estimate = ?, attachment_count = ? WHERE id = ?`),
		int64(100), 0, idSent,
	)
	require.NoError(err, "make sent copy payload-poorer")

	linkLabel(t, st, gmail.ID, idInbox, "INBOX", "Inbox", "system")
	linkLabel(t, st, gmail.ID, idSent, "SENT", "Sent", "system")

	eng := dedup.NewEngine(st, dedup.Config{
		AccountSourceIDs: []int64{gmail.ID},
		Account:          "test@example.com",
	}, nil)

	report, err := eng.Scan(t.Context())
	require.NoError(err, "Scan")
	require.Equal(1, report.DuplicateGroups, "groups")

	group := report.Groups[0]
	survivor := group.Messages[group.Survivor]
	assert.Equal(idSent, survivor.ID, "survivor (sent copy)")
	assert.True(survivor.IsSentCopy(), "survivor should be a sent copy")
}

func TestEngine_DefaultConfig_NeverStagesRemote(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store
	gmail := f.Source

	_ = addMessage(t, st, gmail, "g-1", "rfc-default", false)
	_ = addMessage(t, st, gmail, "g-2", "rfc-default", false)

	deletionsDir := filepath.Join(t.TempDir(), "deletions")
	eng := dedup.NewEngine(st, dedup.Config{
		AccountSourceIDs: []int64{gmail.ID},
		Account:          "test@example.com",
		DeletionsDir:     deletionsDir,
	}, nil)

	report, err := eng.Scan(t.Context())
	require.NoError(err, "Scan")
	summary, err := eng.Execute(
		t.Context(), report, "batch-default",
	)
	require.NoError(err, "Execute")

	assert.Equal(1, summary.MessagesRemoved, "messagesRemoved")
	assert.Empty(summary.StagedManifests, "stagedManifests")

	mgr, err := deletion.NewManager(deletionsDir)
	require.NoError(err, "NewManager")
	pending, err := mgr.ListPending()
	require.NoError(err, "ListPending")
	assert.Empty(pending, "pending manifests")
}

func TestEngine_OptIn_StagesOnlyWithinSameSourceID(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store
	gmail := f.Source

	otherGmail, err := st.GetOrCreateSource("gmail", "other@example.com")
	require.NoError(err, "GetOrCreateSource otherGmail")
	mbox, err := st.GetOrCreateSource("mbox", "local.mbox")
	require.NoError(err, "GetOrCreateSource mbox")

	idWinner := addMessage(t, st, gmail, "g-1", "rfc-opt", false)
	idLoser := addMessage(t, st, gmail, "g-2", "rfc-opt", false)
	idOther := addMessage(t, st, otherGmail, "g-3", "rfc-opt", false)
	idMbox := addMessage(t, st, mbox, "m-1", "rfc-opt", false)
	raw := []byte("Message-ID: <rfc-opt>\r\nSubject: Same message\r\n\r\nBody")
	for _, id := range []int64{idWinner, idLoser, idOther, idMbox} {
		require.NoError(st.UpsertMessageRaw(id, raw), "store equivalent raw MIME")
	}

	deletionsDir := filepath.Join(t.TempDir(), "deletions")
	eng := dedup.NewEngine(st, dedup.Config{
		AccountSourceIDs:           []int64{gmail.ID, otherGmail.ID, mbox.ID},
		Account:                    "pile",
		DeleteDupsFromSourceServer: true,
		DeletionsDir:               deletionsDir,
	}, nil)

	report, err := eng.Scan(t.Context())
	require.NoError(err, "Scan")
	summary, err := eng.Execute(
		t.Context(), report, "batch-opt",
	)
	require.NoError(err, "Execute")

	assert.Equal(3, summary.MessagesRemoved, "messagesRemoved")
	assertSoftDeleted(t, st, idWinner, false)
	assertSoftDeleted(t, st, idLoser, true)
	assertSoftDeleted(t, st, idOther, true)
	assertSoftDeleted(t, st, idMbox, true)

	require.Len(summary.StagedManifests, 1, "stagedManifests")
	sm := summary.StagedManifests[0]
	assert.Equal("test@example.com", sm.Account, "staged account")
	assert.Equal(1, sm.MessageCount, "staged count")

	mgr, err := deletion.NewManager(deletionsDir)
	require.NoError(err, "NewManager")
	pending, err := mgr.ListPending()
	require.NoError(err, "ListPending")
	require.Len(pending, 1, "pending")
	assert.Equal([]string{"g-2"}, pending[0].GmailIDs, "manifest GmailIDs")
	assert.Equal(2, pending[0].Version)
	require.NotNil(pending[0].Source)
	assert.Equal(deletion.SourceReference{ID: gmail.ID, Type: "gmail", Identifier: "test@example.com"}, *pending[0].Source)

	retry := deletion.NewManifest("retry", []string{"g-3"})
	retry.ID = "batch-opt-retry"
	retry.Status = deletion.StatusFailed
	retry.Execution = &deletion.Execution{CompletedAt: &retry.CreatedAt, Failed: 1, FailedIDs: retry.GmailIDs}
	require.NoError(mgr.SaveManifest(retry))

	restored, stillExec, err := eng.Undo(t.Context(), "batch-opt")
	require.NoError(err, "Undo")
	assert.Equal(int64(3), restored, "restored")
	assert.Empty(stillExec, "stillExec")
	assert.True(mgr.ManifestCancelled(retry.ID))
	pending, err = mgr.ListPending()
	require.NoError(err, "ListPending after undo")
	assert.Empty(pending, "pending after undo")
}

func TestSourceMergeHistoryCannotStageLiveProviderCopyForRemoteDeletion(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store

	history, err := st.GetOrCreateSource("gmail", "history@example.test")
	require.NoError(err, "GetOrCreateSource history")
	live, err := st.GetOrCreateSource("gmail", "live@example.test")
	require.NoError(err, "GetOrCreateSource live")

	raw := []byte("From: Sender <sender@example.test>\r\n" +
		"To: Recipient <recipient@example.test>\r\n" +
		"Date: Tue, 14 Jan 2020 10:00:00 +0000\r\n" +
		"Message-ID: <merge-history@example.test>\r\n" +
		"Subject: Archived copy followed by live import\r\n\r\n" +
		"Synthetic message body.\r\n")
	archivedMessageID := ingestRawMessage(
		t, st, history, "history-provider-id", raw, time.Date(2020, 1, 14, 10, 0, 0, 0, time.UTC),
	)
	mergeResult, err := st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{
		FromSourceID: history.ID,
		IntoSourceID: live.ID,
	})
	require.NoError(err, "MergeSourcesContext")
	assert.Equal(int64(1), mergeResult.MessagesMoved, "messages moved")

	var archiveOnly int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM source_merge_archive_only_messages WHERE message_id = ?
	`), archivedMessageID).Scan(&archiveOnly), "check archive-only marker")
	require.Equal(1, archiveOnly, "merged history marker")

	liveMessageID := ingestRawMessage(
		t, st, live, "live-provider-id", raw, time.Date(2020, 1, 14, 10, 0, 0, 0, time.UTC),
	)
	rows, err := st.GetDuplicateGroupMessages("merge-history@example.test", live.ID)
	require.NoError(err, "GetDuplicateGroupMessages")
	require.Len(rows, 2, "single-group query rows")
	archiveOnlyByID := make(map[int64]bool, len(rows))
	for _, row := range rows {
		archiveOnlyByID[row.ID] = row.ArchiveOnly
	}
	assert.True(archiveOnlyByID[archivedMessageID], "single-group query archive marker")
	assert.False(archiveOnlyByID[liveMessageID], "single-group query live status")

	candidates, err := st.GetAllRawMIMECandidates(t.Context(), live.ID)
	require.NoError(err, "GetAllRawMIMECandidates")
	candidateArchiveOnlyByID := make(map[int64]bool, len(candidates))
	for _, candidate := range candidates {
		candidateArchiveOnlyByID[candidate.ID] = candidate.ArchiveOnly
	}
	assert.True(candidateArchiveOnlyByID[archivedMessageID], "content-hash query archive marker")
	assert.False(candidateArchiveOnlyByID[liveMessageID], "content-hash query live status")

	setArchivedAt(t, st, archivedMessageID, time.Date(2020, 1, 15, 0, 0, 0, 0, time.UTC))
	setArchivedAt(t, st, liveMessageID, time.Date(2026, 1, 15, 0, 0, 0, 0, time.UTC))

	eng := dedup.NewEngine(st, dedup.Config{
		AccountSourceIDs:           []int64{live.ID},
		Account:                    live.Identifier,
		DeleteDupsFromSourceServer: true,
		DeletionsDir:               filepath.Join(t.TempDir(), "deletions"),
	}, nil)
	report, err := eng.Scan(t.Context())
	require.NoError(err, "Scan")
	require.Len(report.Groups, 1, "duplicate groups")
	group := report.Groups[0]
	assert.Equal(liveMessageID, group.Messages[group.Survivor].ID, "live provider copy survives")

	targets, err := dedup.PlannedRemoteDeletionTargets(t.Context(), report)
	require.NoError(err, "PlannedRemoteDeletionTargets")
	assert.Empty(targets, "source merge history must never make the live provider copy deletable")

	// Even if a stale or externally constructed report chooses the archive-only
	// row as survivor, remote deletion planning must reject the live target.
	archiveIndex := -1
	for i, message := range group.Messages {
		if message.ID == archivedMessageID {
			archiveIndex = i
		}
	}
	require.NotEqual(-1, archiveIndex, "merged history row in duplicate group")
	assert.True(group.Messages[archiveIndex].ArchiveOnly, "merged history status reaches dedupe")
	assert.False(group.Messages[group.Survivor].ArchiveOnly, "live status reaches dedupe")
	archiveSurvivorGroup := group
	archiveSurvivorGroup.Messages = append([]dedup.DuplicateMessage(nil), group.Messages...)
	archiveSurvivorGroup.Survivor = archiveIndex
	archiveSurvivorReport := *report
	archiveSurvivorReport.Groups = []dedup.DuplicateGroup{archiveSurvivorGroup}
	targets, err = dedup.PlannedRemoteDeletionTargets(t.Context(), &archiveSurvivorReport)
	require.NoError(err, "PlannedRemoteDeletionTargets with archive-only survivor")
	assert.Empty(targets, "archive-only survivors cannot authorize provider deletion")
}

func TestEngine_OptIn_RejectsMissingSourceIdentifierBeforeMerge(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	st := f.Store
	source := f.Source

	winnerID := addMessage(t, st, source, "g-1", "rfc-missing-source", false)
	loserID := addMessage(t, st, source, "g-2", "rfc-missing-source", false)
	raw := []byte("Message-ID: <rfc-missing-source>\r\nSubject: Same message\r\n\r\nBody")
	require.NoError(st.UpsertMessageRaw(winnerID, raw), "store winner raw MIME")
	require.NoError(st.UpsertMessageRaw(loserID, raw), "store loser raw MIME")
	deletionsDir := filepath.Join(t.TempDir(), "deletions")
	eng := dedup.NewEngine(st, dedup.Config{
		AccountSourceIDs:           []int64{source.ID},
		Account:                    "Work",
		DeleteDupsFromSourceServer: true,
		DeletionsDir:               deletionsDir,
	}, nil)

	report, err := eng.Scan(t.Context())
	require.NoError(err, "Scan")
	require.Len(report.Groups, 1)
	group := &report.Groups[0]
	for i := range group.Messages {
		if i != group.Survivor {
			group.Messages[i].SourceIdentifier = ""
		}
	}

	_, err = eng.Execute(t.Context(), report, "batch-missing-source")
	require.ErrorContains(err, "has no source identifier")
	assertSoftDeleted(t, st, winnerID, false)
	assertSoftDeleted(t, st, loserID, false)

	mgr, err := deletion.NewManager(deletionsDir)
	require.NoError(err, "NewManager")
	pending, err := mgr.ListPending()
	require.NoError(err, "ListPending")
	assert.Empty(t, pending)
}

func TestEngine_ScopedToSingleSource_IgnoresCrossAccount(t *testing.T) {
	f := storetest.New(t)
	st := f.Store
	alice := f.Source

	bob, err := st.GetOrCreateSource("gmail", "bob@example.com")
	require.NoError(t, err, "GetOrCreateSource bob")

	addMessage(t, st, alice, "a-1", "rfc-cross", true)
	addMessage(t, st, bob, "b-1", "rfc-cross", false)

	eng := dedup.NewEngine(st, dedup.Config{
		AccountSourceIDs: []int64{alice.ID},
		Account:          "test@example.com",
	}, nil)
	report, err := eng.Scan(t.Context())
	require.NoError(t, err, "Scan")
	assert.Equal(t, 0, report.DuplicateGroups, "cross-account dedup happened")
}

func TestEngine_ContentHashFallbackFindsNormalizedDuplicates(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	st := f.Store
	gmail := f.Source

	mbox, err := st.GetOrCreateSource("mbox", "test@example.com-mbox")
	require.NoError(err, "GetOrCreateSource mbox")

	id1 := addMessage(t, st, gmail, "hash-1", "", false)
	id2 := addMessage(t, st, mbox, "hash-2", "", false)

	raw1 := []byte("Received: from mx1.google.com\r\nDelivered-To: one@example.com\r\nX-Gmail-Labels: INBOX\r\nFrom: sender@example.com\r\nSubject: Meeting tomorrow\r\nDate: Mon, 1 Jan 2024 12:00:00 +0000\r\n\r\nLet's meet tomorrow at 3pm.")
	raw2 := []byte("Received: from mx2.google.com\r\nDelivered-To: two@example.com\r\nX-Gmail-Labels: SENT\r\nAuthentication-Results: spf=pass\r\nFrom: sender@example.com\r\nSubject: Meeting tomorrow\r\nDate: Mon, 1 Jan 2024 12:00:00 +0000\r\n\r\nLet's meet tomorrow at 3pm.")
	require.NoError(st.UpsertMessageRaw(id1, raw1), "UpsertMessageRaw id1")
	require.NoError(st.UpsertMessageRaw(id2, raw2), "UpsertMessageRaw id2")

	eng := dedup.NewEngine(st, dedup.Config{
		AccountSourceIDs:    []int64{gmail.ID, mbox.ID},
		Account:             "test@example.com",
		ContentHashFallback: true,
	}, nil)

	report, err := eng.Scan(t.Context())
	require.NoError(err, "Scan")
	require.Equal(1, report.DuplicateGroups, "groups")
	require.Equal(1, report.ContentHashGroups, "contentHashGroups")
	require.Equal("normalized-hash", report.Groups[0].KeyType, "keyType")
}

func TestEngine_ContentHashMatchesMaildirAndMboxCopies(t *testing.T) {
	const message = "From: sender@example.com\nTo: test@example.com\nSubject: No Message-ID\nDate: Mon, 1 Jan 2024 12:00:00 +0000\n\nSee you at noon.\n"
	const separator = "From sender@example.com Mon Jan 1 12:00:00 2024\n"
	st := testutil.NewTestStore(t)
	dir := t.TempDir()
	maildir, mboxPath := filepath.Join(dir, "mail"), filepath.Join(dir, "mail.mbox")
	email.Maildir(t, maildir)
	require.NoError(t, os.WriteFile(filepath.Join(maildir, "new", "one"), []byte(message), 0o600))
	require.NoError(t, os.WriteFile(mboxPath, []byte(separator+message+"\n"+separator+"Subject: Other\n\nOther mail.\n\n"), 0o600))

	fromMaildir, err := importer.ImportMaildir(t.Context(), st, maildir, importer.MaildirImportOptions{Identifier: "test@example.com"})
	require.NoError(t, err)
	fromMbox, err := importer.ImportMbox(t.Context(), st, mboxPath, importer.MboxImportOptions{Identifier: "test@example.com"})
	require.NoError(t, err)
	require.EqualValues(t, 1, fromMaildir.MessagesAdded)
	require.EqualValues(t, 2, fromMbox.MessagesAdded)

	var mboxCopy int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT id FROM messages WHERE source_id = ? AND subject = 'No Message-ID'`), fromMbox.SourceID).Scan(&mboxCopy))
	raw, err := st.GetMessageRaw(mboxCopy)
	require.NoError(t, err)
	assert.Equal(t, message, string(raw), "the archived mbox copy is the original message")

	scan := func() *dedup.Report {
		t.Helper()
		report, err := dedup.NewEngine(st, dedup.Config{
			AccountSourceIDs:    []int64{fromMaildir.SourceID, fromMbox.SourceID},
			ContentHashFallback: true,
		}, nil).Scan(t.Context())
		require.NoError(t, err)
		return report
	}
	report := scan()
	assert.Equal(t, 1, report.ContentHashGroups)
	assert.Equal(t, 1, report.DuplicateMessages)

	// Earlier versions archived the blank line that ends the mbox entry.
	require.NoError(t, st.UpsertMessageRaw(mboxCopy, []byte(message+"\n")))
	report = scan()
	assert.Equal(t, 1, report.ContentHashGroups)
	assert.Equal(t, 1, report.DuplicateMessages)
}

func TestEngine_LineBreaksAtEndNeverStageRemoteDeletion(t *testing.T) {
	const messageID = "Message-ID: <same@example.com>\r\n"
	const attachment = "Content-Type: text/plain\r\nContent-Disposition: attachment; filename=record.txt\r\n\r\nRecord\r\n"
	const body = "Subject: Record\r\n\r\nRecord\r\n"
	for _, tc := range []struct {
		name, first, second string
		contentHash         bool
		groups, targets     int
	}{
		{"attachment", messageID + attachment, messageID + attachment + "\r\n", false, 1, 0},
		{"attachment with content hash", messageID + attachment, messageID + attachment + "\r\n", true, 1, 0},
		{"attachment without Message-ID", attachment, attachment + "\r\n", true, 0, 0},
		{"body", messageID + body, messageID + body + "\r\n", false, 1, 0},
		{"body without Message-ID", body, body + "\r\n", true, 1, 0},
		{"same bytes without Message-ID", body, body, true, 1, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := storetest.New(t)
			rfc822ID := ""
			if strings.HasPrefix(tc.first, messageID) {
				rfc822ID = "same@example.com"
			}
			for key, raw := range map[string]string{"first": tc.first, "second": tc.second} {
				require.NoError(t, f.Store.UpsertMessageRaw(addMessage(t, f.Store, f.Source, key, rfc822ID, false), []byte(raw)))
			}
			report, err := dedup.NewEngine(f.Store, dedup.Config{
				AccountSourceIDs:           []int64{f.Source.ID},
				ContentHashFallback:        tc.contentHash,
				DeleteDupsFromSourceServer: true,
			}, nil).Scan(t.Context())
			require.NoError(t, err)
			assert.Len(t, report.Groups, tc.groups, "groups")
			targets, err := dedup.PlannedRemoteDeletionTargets(t.Context(), report)
			require.NoError(t, err)
			assert.Len(t, targets, tc.targets, "remote deletion targets")
		})
	}
}

func TestEngine_ContentHashPrefersAttachmentCompleteCopy(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	st := f.Store
	source := f.Source

	partialID := addMessage(t, st, source, "hash-partial", "", false)
	fullID := addMessage(t, st, source, "hash-full", "", false)
	raw := []byte("From: sender@example.test\r\nSubject: Same content\r\n\r\nBody")
	require.NoError(st.UpsertMessageRaw(partialID, raw), "UpsertMessageRaw partial")
	require.NoError(st.UpsertMessageRaw(fullID, raw), "UpsertMessageRaw full")

	_, err := st.DB().ExecContext(
		t.Context(),
		st.Rebind(`UPDATE messages
			SET size_estimate = ?, attachment_count = ?, archived_at = ?
			WHERE id = ?`),
		int64(len(raw)), 0,
		time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC), partialID,
	)
	require.NoError(err, "set partial completeness")
	_, err = st.DB().ExecContext(
		t.Context(),
		st.Rebind(`UPDATE messages
			SET size_estimate = ?, attachment_count = ?, archived_at = ?
			WHERE id = ?`),
		int64(len(raw)+100), 1,
		time.Date(2026, 3, 2, 12, 0, 0, 0, time.UTC), fullID,
	)
	require.NoError(err, "set full completeness")

	eng := dedup.NewEngine(st, dedup.Config{
		AccountSourceIDs:    []int64{source.ID},
		Account:             source.Identifier,
		ContentHashFallback: true,
	}, nil)
	report, err := eng.Scan(t.Context())
	require.NoError(err, "Scan")
	require.Len(report.Groups, 1, "duplicate groups")
	require.Equal("normalized-hash", report.Groups[0].KeyType, "key type")

	group := report.Groups[0]
	survivor := group.Messages[group.Survivor]
	require.Equal(fullID, survivor.ID, "attachment-complete content-hash survivor")
}

func TestEngine_ContentHashFallbackDisabledByDefault(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	st := f.Store
	gmail := f.Source

	mbox, err := st.GetOrCreateSource("mbox", "test@example.com-mbox")
	require.NoError(err, "GetOrCreateSource mbox")

	id1 := addMessage(t, st, gmail, "hash-off-1", "", false)
	id2 := addMessage(t, st, mbox, "hash-off-2", "", false)
	raw := []byte("Subject: No Message-ID\r\n\r\nIdentical body")
	require.NoError(st.UpsertMessageRaw(id1, raw), "UpsertMessageRaw id1")
	require.NoError(st.UpsertMessageRaw(id2, raw), "UpsertMessageRaw id2")

	eng := dedup.NewEngine(st, dedup.Config{
		AccountSourceIDs: []int64{gmail.ID, mbox.ID},
		Account:          "test@example.com",
	}, nil)

	report, err := eng.Scan(t.Context())
	require.NoError(err, "Scan")
	require.Equal(0, report.DuplicateGroups, "groups")
}

// TestEngine_FormatMethodology_SingleMemberCollection asserts that a
// `--collection` invocation with only one resolved source does NOT
// describe itself as cross-account. Regression test for iter14
// claude Low: ScopeIsCollection alone gated the cross-account
// wording, even when len(AccountSourceIDs) == 1 made cross-account
// merging impossible.
func TestEngine_FormatMethodology_SingleMemberCollection(t *testing.T) {
	f := storetest.New(t)
	eng := dedup.NewEngine(f.Store, dedup.Config{
		Account:           "myCollection",
		AccountSourceIDs:  []int64{f.Source.ID},
		ScopeIsCollection: true,
	}, nil)
	out := eng.FormatMethodology()
	lower := strings.ToLower(out)
	assert.NotContains(t, lower, "cross-account dedup\n  is enabled",
		"single-member collection should not advertise cross-account dedup; got:\n%s", out)
	assert.NotContains(t, lower, "intentionally merges messages",
		"single-member collection should not describe intentional cross-account merging; got:\n%s", out)
	assert.Contains(t, lower, "never merges messages across different",
		"single-member collection should fall to the same-account guarantee; got:\n%s", out)
}

func TestEngine_NonEquivalentPayloadCannotSteerSurvivorOrRemoteDeletion(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store

	const messageID = "shared-message-id@example.test"
	legitimateID := addMessage(
		t, st, f.Source, "legitimate-source-id", messageID, false,
	)
	forgedID := addMessage(
		t, st, f.Source, "forged-source-id", messageID, false,
	)
	require.NoError(st.UpsertMessageRaw(
		legitimateID,
		[]byte("Message-ID: <shared-message-id@example.test>\r\n"+
			"From: sender@example.test\r\nSubject: Expected message\r\n\r\nExpected body"),
	), "store legitimate raw MIME")
	require.NoError(st.UpsertMessageRaw(
		forgedID,
		[]byte("Message-ID: <shared-message-id@example.test>\r\n"+
			"From: attacker@example.test\r\nSubject: Different message\r\n\r\nExpected body. Different body"),
	), "store forged raw MIME")

	_, err := st.DB().ExecContext(
		t.Context(),
		st.Rebind(`UPDATE messages
			SET size_estimate = ?, has_attachments = ?, attachment_count = ?
			WHERE id = ?`),
		int64(100), false, 0, legitimateID,
	)
	require.NoError(err, "set legitimate completeness")
	_, err = st.DB().ExecContext(
		t.Context(),
		st.Rebind(`UPDATE messages
			SET size_estimate = ?, has_attachments = ?, attachment_count = ?
			WHERE id = ?`),
		int64(10000), true, 3, forgedID,
	)
	require.NoError(err, "set forged completeness")

	deletionsDir := filepath.Join(t.TempDir(), "deletions")
	eng := dedup.NewEngine(st, dedup.Config{
		AccountSourceIDs:           []int64{f.Source.ID},
		Account:                    f.Source.Identifier,
		DeleteDupsFromSourceServer: true,
		DeletionsDir:               deletionsDir,
	}, nil)
	report, err := eng.Scan(t.Context())
	require.NoError(err, "Scan")
	require.Len(report.Groups, 1, "duplicate groups")

	group := report.Groups[0]
	survivor := group.Messages[group.Survivor]
	assert.Equal(legitimateID, survivor.ID,
		"non-equivalent completeness metadata must not steer survivor selection")

	summary, err := eng.Execute(t.Context(), report, "non-equivalent")
	require.NoError(err, "Execute")
	assert.Empty(summary.StagedManifests,
		"non-equivalent Message-ID matches must not stage remote deletion")
	assertSoftDeleted(t, st, legitimateID, false)
	assertSoftDeleted(t, st, forgedID, true)

	mgr, err := deletion.NewManager(deletionsDir)
	require.NoError(err, "NewManager")
	pending, err := mgr.ListPending()
	require.NoError(err, "ListPending")
	assert.Empty(pending, "pending remote deletions")
}

func TestEngine_MixedNormalizedHashesIgnorePayloadCompleteness(t *testing.T) {
	type copySpec struct {
		raw             []byte
		payloadBytes    int64
		attachmentCount int
		hasAttachments  bool
		labels          []string
	}

	const messageID = "mixed-normalized-hashes@example.test"
	equivalentRaw := []byte("Message-ID: <mixed-normalized-hashes@example.test>\r\n" +
		"Subject: Equivalent message\r\n\r\nEquivalent body")
	specs := map[string]copySpec{
		"payload-rich": {
			raw:             equivalentRaw,
			payloadBytes:    10000,
			attachmentCount: 3,
			hasAttachments:  true,
		},
		"label-rich": {
			raw:          equivalentRaw,
			payloadBytes: 100,
			labels:       []string{"label-one", "label-two"},
		},
		"different-content": {
			raw: []byte("Message-ID: <mixed-normalized-hashes@example.test>\r\n" +
				"Subject: Different message\r\n\r\nEquivalent body with a footer"),
			payloadBytes: 100,
			labels:       []string{"label-three"},
		},
	}
	orders := [][]string{
		{"payload-rich", "label-rich", "different-content"},
		{"label-rich", "different-content", "payload-rich"},
		{"different-content", "payload-rich", "label-rich"},
	}

	for _, order := range orders {
		t.Run(strings.Join(order, "_then_"), func(t *testing.T) {
			require := require.New(t)
			f := storetest.New(t)
			ids := make(map[string]int64, len(order))
			for _, name := range order {
				spec := specs[name]
				id := addMessage(t, f.Store, f.Source, name, messageID, false)
				ids[name] = id
				require.NoError(f.Store.UpsertMessageRaw(id, spec.raw), "store "+name+" raw MIME")
				_, err := f.Store.DB().ExecContext(
					t.Context(),
					f.Store.Rebind(`UPDATE messages
						SET size_estimate = ?, attachment_count = ?, has_attachments = ?
						WHERE id = ?`),
					spec.payloadBytes, spec.attachmentCount, spec.hasAttachments, id,
				)
				require.NoError(err, "set "+name+" metadata")
				for _, label := range spec.labels {
					linkLabel(t, f.Store, f.Source.ID, id, label, label, "user")
				}
			}

			eng := dedup.NewEngine(f.Store, dedup.Config{
				AccountSourceIDs: []int64{f.Source.ID},
				Account:          f.Source.Identifier,
			}, nil)
			report, err := eng.Scan(t.Context())
			require.NoError(err, "Scan")
			require.Len(report.Groups, 1, "duplicate groups")

			group := report.Groups[0]
			survivor := group.Messages[group.Survivor]
			require.Equal(ids["label-rich"], survivor.ID,
				"mixed content hashes must fall back to the group-wide label ordering")
		})
	}
}

func TestEngine_PartialFirstFullLaterKeepsAttachmentCompleteCopy(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	st := f.Store

	source, err := st.GetOrCreateSource("apple-mail", "mailbox@example.test")
	require.NoError(err, "GetOrCreateSource")

	const messageID = "<partial-full@example.test>"
	raw := email.NewMessage().
		From("sender@example.test").
		To("recipient@example.test").
		Header("Message-ID", messageID).
		Body("Complete body, attachment not cached.").
		WithAttachment(
			"report.txt", "text/plain", []byte("downloaded attachment"),
		).
		Bytes()

	partialID := ingestRawMessage(
		t, st, source, "partial-copy", raw,
		time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC),
	)
	fullID := ingestRawMessage(
		t, st, source, "full-copy", raw,
		time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC),
	)
	setRFC822MessageID(t, st, partialID, strings.Trim(messageID, "<>"))
	setRFC822MessageID(t, st, fullID, strings.Trim(messageID, "<>"))
	_, err = st.DB().ExecContext(
		t.Context(),
		st.Rebind("DELETE FROM attachments WHERE message_id = ?"), partialID,
	)
	require.NoError(err, "remove partial extracted attachment")
	_, err = st.DB().ExecContext(
		t.Context(),
		st.Rebind(`UPDATE messages
			SET has_attachments = FALSE, attachment_count = 0 WHERE id = ?`),
		partialID,
	)
	require.NoError(err, "mark attachment extraction incomplete")
	setArchivedAt(t, st, partialID, time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC))
	setArchivedAt(t, st, fullID, time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC))

	eng := dedup.NewEngine(st, dedup.Config{
		AccountSourceIDs: []int64{source.ID},
		Account:          source.Identifier,
	}, nil)
	report, err := eng.Scan(t.Context())
	require.NoError(err, "Scan")
	require.Len(report.Groups, 1, "duplicate groups")

	group := report.Groups[0]
	survivor := group.Messages[group.Survivor]
	require.Equal(fullID, survivor.ID, "attachment-complete survivor")

	_, err = eng.Execute(t.Context(), report, "partial-full")
	require.NoError(err, "Execute")
	assertSoftDeleted(t, st, partialID, true)
	assertSoftDeleted(t, st, fullID, false)
}

func TestEngine_CrossMailboxPartialFullKeepsAttachmentCompleteCopy(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store

	partialSource, err := st.GetOrCreateSource(
		"apple-mail", "mailbox-a@example.test",
	)
	require.NoError(err, "GetOrCreateSource partial")
	fullSource, err := st.GetOrCreateSource(
		"apple-mail", "mailbox-b@example.test",
	)
	require.NoError(err, "GetOrCreateSource full")

	const messageID = "<cross-mailbox-partial-full@example.test>"
	raw := email.NewMessage().
		Header("Message-ID", messageID).
		Body("Message body").
		WithAttachment(
			"archive.bin", "application/octet-stream", []byte("complete payload"),
		).
		Bytes()

	partialID := ingestRawMessage(
		t, st, partialSource, "mailbox-a-partial", raw,
		time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC),
	)
	fullID := ingestRawMessage(
		t, st, fullSource, "mailbox-b-full", raw,
		time.Date(2026, 2, 2, 12, 0, 0, 0, time.UTC),
	)
	setRFC822MessageID(t, st, partialID, strings.Trim(messageID, "<>"))
	setRFC822MessageID(t, st, fullID, strings.Trim(messageID, "<>"))
	_, err = st.DB().ExecContext(
		t.Context(),
		st.Rebind("DELETE FROM attachments WHERE message_id = ?"), partialID,
	)
	require.NoError(err, "remove partial extracted attachment")
	_, err = st.DB().ExecContext(
		t.Context(),
		st.Rebind(`UPDATE messages
			SET has_attachments = FALSE, attachment_count = 0 WHERE id = ?`),
		partialID,
	)
	require.NoError(err, "mark attachment extraction incomplete")
	setArchivedAt(t, st, partialID, time.Date(2026, 2, 1, 12, 0, 0, 0, time.UTC))
	setArchivedAt(t, st, fullID, time.Date(2026, 2, 2, 12, 0, 0, 0, time.UTC))

	eng := dedup.NewEngine(st, dedup.Config{
		AccountSourceIDs:  []int64{partialSource.ID, fullSource.ID},
		Account:           "Apple Mail",
		ScopeIsCollection: true,
	}, nil)
	report, err := eng.Scan(t.Context())
	require.NoError(err, "Scan")
	require.Len(report.Groups, 1, "duplicate groups")

	group := report.Groups[0]
	survivor := group.Messages[group.Survivor]
	require.Equal(fullID, survivor.ID, "attachment-complete cross-mailbox survivor")
	assert.Equal(fullSource.ID, survivor.SourceID, "survivor source")
}

func TestEngine_SourcePriorityOutranksPayloadCompleteness(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	st := f.Store
	gmail := f.Source
	appleMail, err := st.GetOrCreateSource(
		"apple-mail", "archive@example.test",
	)
	require.NoError(err, "GetOrCreateSource apple-mail")

	gmailID := addMessage(
		t, st, gmail, "gmail-copy", "source-priority-completeness", false,
	)
	appleMailID := addMessage(
		t, st, appleMail, "apple-mail-copy", "source-priority-completeness", false,
	)
	require.NoError(
		st.UpsertMessageRaw(gmailID, []byte(
			"Message-ID: <source-priority-completeness>\r\n"+
				"From: sender@example.test\r\n\r\nBody")),
		"UpsertMessageRaw gmail",
	)
	require.NoError(
		st.UpsertMessageRaw(
			appleMailID,
			[]byte("Message-ID: <source-priority-completeness>\r\n"+
				"From: sender@example.test\r\n\r\nBody with complete attachments"),
		),
		"UpsertMessageRaw apple-mail",
	)
	_, err = st.DB().ExecContext(
		t.Context(),
		st.Rebind(`UPDATE messages
			SET size_estimate = ?, attachment_count = ? WHERE id = ?`),
		int64(100), 0, gmailID,
	)
	require.NoError(err, "set gmail completeness")
	_, err = st.DB().ExecContext(
		t.Context(),
		st.Rebind(`UPDATE messages
			SET size_estimate = ?, attachment_count = ? WHERE id = ?`),
		int64(10000), 3, appleMailID,
	)
	require.NoError(err, "set apple-mail completeness")

	eng := dedup.NewEngine(st, dedup.Config{
		AccountSourceIDs:  []int64{gmail.ID, appleMail.ID},
		Account:           "collection",
		ScopeIsCollection: true,
	}, nil)
	report, err := eng.Scan(t.Context())
	require.NoError(err, "Scan")
	require.Len(report.Groups, 1, "duplicate groups")

	group := report.Groups[0]
	survivor := group.Messages[group.Survivor]
	require.Equal(gmailID, survivor.ID, "source-priority survivor")
	require.Equal(0, survivor.AttachmentCount, "higher-priority source can be less complete")
}

func TestEngine_SurvivorTiebreakerHasAttachments(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	st := f.Store

	idWithoutFlag := addMessage(
		t, st, f.Source, "without-attachment-flag", "rfc-attachment-flag", false,
	)
	idWithFlag := addMessage(
		t, st, f.Source, "with-attachment-flag", "rfc-attachment-flag", false,
	)
	raw := []byte("Message-ID: <rfc-attachment-flag>\r\nSubject: Same\r\n\r\nBody")
	require.NoError(st.UpsertMessageRaw(idWithoutFlag, raw), "store first raw MIME")
	require.NoError(st.UpsertMessageRaw(idWithFlag, raw), "store second raw MIME")

	_, err := st.DB().ExecContext(
		t.Context(),
		st.Rebind(`UPDATE messages
				SET size_estimate = ?, has_attachments = ?, attachment_count = ?
				WHERE id = ?`),
		int64(len(raw)), false, 0, idWithoutFlag,
	)
	require.NoError(err, "clear attachment flag")
	_, err = st.DB().ExecContext(
		t.Context(),
		st.Rebind(`UPDATE messages
				SET size_estimate = ?, has_attachments = ?, attachment_count = ?
				WHERE id = ?`),
		int64(len(raw)), true, 0, idWithFlag,
	)
	require.NoError(err, "set attachment flag")

	eng := dedup.NewEngine(st, dedup.Config{
		AccountSourceIDs: []int64{f.Source.ID},
		Account:          "test",
	}, nil)
	report, err := eng.Scan(t.Context())
	require.NoError(err, "Scan")
	require.Len(report.Groups, 1, "duplicate groups")
	survivor := report.Groups[0].Messages[report.Groups[0].Survivor]
	assert.Equal(t, idWithFlag, survivor.ID, "survivor (has attachments flag)")
}

func TestEngine_SurvivorTiebreakerLargerPayload(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	st := f.Store

	idSmaller := addMessage(t, st, f.Source, "smaller", "rfc-payload-tie", false)
	idLarger := addMessage(t, st, f.Source, "larger", "rfc-payload-tie", false)
	raw := []byte("Message-ID: <rfc-payload-tie>\r\nSubject: Same\r\n\r\nBody")
	require.NoError(st.UpsertMessageRaw(idSmaller, raw), "store smaller raw MIME")
	require.NoError(st.UpsertMessageRaw(idLarger, raw), "store larger raw MIME")
	_, err := st.DB().ExecContext(
		t.Context(),
		st.Rebind(`UPDATE messages
				SET size_estimate = ?, attachment_count = ? WHERE id = ?`),
		int64(1000), 1, idSmaller,
	)
	require.NoError(err, "set smaller payload completeness")
	_, err = st.DB().ExecContext(
		t.Context(),
		st.Rebind(`UPDATE messages
				SET size_estimate = ?, attachment_count = ? WHERE id = ?`),
		int64(2000), 1, idLarger,
	)
	require.NoError(err, "set larger payload completeness")

	eng := dedup.NewEngine(st, dedup.Config{
		AccountSourceIDs: []int64{f.Source.ID},
		Account:          "test",
	}, nil)
	report, err := eng.Scan(t.Context())
	require.NoError(err, "Scan")
	require.Equal(1, report.DuplicateGroups, "groups")
	survivor := report.Groups[0].Messages[report.Groups[0].Survivor]
	assert.Equal(t, idLarger, survivor.ID, "survivor (larger payload)")
}

func TestEngine_SurvivorTiebreakerRawMIME(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	st := f.Store

	idNoRaw := addMessage(t, st, f.Source, "no-raw", "rfc-raw-tie", false)
	idHasRaw := addMessage(t, st, f.Source, "has-raw", "rfc-raw-tie", false)
	require.NoError(st.UpsertMessageRaw(idHasRaw,
		[]byte("Message-ID: <rfc-raw-tie>\r\nSubject: test\r\n\r\nBody")),
		"UpsertMessageRaw",
	)

	eng := dedup.NewEngine(st, dedup.Config{
		AccountSourceIDs: []int64{f.Source.ID},
		Account:          "test",
	}, nil)
	report, err := eng.Scan(t.Context())
	require.NoError(err, "Scan")
	require.Equal(1, report.DuplicateGroups, "groups")
	survivor := report.Groups[0].Messages[report.Groups[0].Survivor]
	assert.Equal(t, idHasRaw, survivor.ID, "survivor (has raw)")
	_ = idNoRaw
}

func TestEngine_SurvivorTiebreakerMoreLabels(t *testing.T) {
	f := storetest.New(t)
	st := f.Store

	idFew := addMessage(t, st, f.Source, "few", "rfc-label-tie", false)
	idMany := addMessage(t, st, f.Source, "many", "rfc-label-tie", false)

	lid1, _ := st.EnsureLabel(t.Context(), f.Source.ID, "L1", "Label1", "user")
	lid2, _ := st.EnsureLabel(t.Context(), f.Source.ID, "L2", "Label2", "user")
	lid3, _ := st.EnsureLabel(t.Context(), f.Source.ID, "L3", "Label3", "user")
	_ = st.LinkMessageLabel(t.Context(), idFew, lid1)
	_ = st.LinkMessageLabel(t.Context(), idMany, lid1)
	_ = st.LinkMessageLabel(t.Context(), idMany, lid2)
	_ = st.LinkMessageLabel(t.Context(), idMany, lid3)

	eng := dedup.NewEngine(st, dedup.Config{
		AccountSourceIDs: []int64{f.Source.ID},
		Account:          "test",
	}, nil)
	report, err := eng.Scan(t.Context())
	require.NoError(t, err, "Scan")
	require.Equal(t, 1, report.DuplicateGroups, "groups")
	survivor := report.Groups[0].Messages[report.Groups[0].Survivor]
	assert.Equal(t, idMany, survivor.ID, "survivor (more labels)")
}

func TestEngine_HistoricalGmailThreadKeepsLabelTiebreaker(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	f := storetest.New(t)
	older := addMessage(t, f.Store, f.Source, "older", "same@example.test", false)
	newer := addMessage(t, f.Store, f.Source, "newer", "same@example.test", false)
	// Both copies have provider conversation IDs. Only the newer sync wrote
	// the redundant metadata marker introduced with metadata scoring.
	require.NoError(f.Store.SetMessageMetadata(newer,
		sql.NullString{String: `{"gmail_thread_id":"thread-newer"}`, Valid: true}))
	linkLabel(t, f.Store, f.Source.ID, newer, "one", "One", "user")
	for _, label := range []string{"one", "two", "three", "four", "five"} {
		linkLabel(t, f.Store, f.Source.ID, older, label, label, "user")
	}
	engine := dedup.NewEngine(f.Store, dedup.Config{AccountSourceIDs: []int64{f.Source.ID}}, nil)
	report, err := engine.Scan(t.Context())
	require.NoError(err)
	require.Len(report.Groups, 1)
	group := report.Groups[0]
	assert.Equal(t, older, group.Messages[group.Survivor].ID)
}

func TestEngine_SurvivorTiebreakerLowerID(t *testing.T) {
	f := storetest.New(t)
	st := f.Store

	idFirst := addMessage(t, st, f.Source, "first", "rfc-id-tie", false)
	_ = addMessage(t, st, f.Source, "second", "rfc-id-tie", false)

	eng := dedup.NewEngine(st, dedup.Config{
		AccountSourceIDs: []int64{f.Source.ID},
		Account:          "test",
	}, nil)
	report, err := eng.Scan(t.Context())
	require.NoError(t, err, "Scan")
	require.Equal(t, 1, report.DuplicateGroups, "groups")
	survivor := report.Groups[0].Messages[report.Groups[0].Survivor]
	assert.Equal(t, idFirst, survivor.ID, "survivor (lower ID)")
}

// addMessageWithFrom is like addMessage but also sets FromEmail via the
// message_recipients table so the dedup query can read it.
func addMessageWithFrom(
	t *testing.T,
	st *store.Store,
	source *store.Source,
	srcMsgID, rfc822ID, fromEmail string,
) int64 {
	t.Helper()
	require := require.New(t)
	convID, err := st.EnsureConversation(
		t.Context(),
		source.ID, "thread-"+srcMsgID, "Subject",
	)
	require.NoError(err, "EnsureConversation")
	id, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        source.ID,
		SourceMessageID: srcMsgID,
		RFC822MessageID: sql.NullString{
			String: rfc822ID, Valid: rfc822ID != "",
		},
		MessageType:  "email",
		IsFromMe:     false, // no is_from_me so MatchedIdentity is the deciding signal
		SizeEstimate: 1000,
	})
	require.NoError(err, "UpsertMessage")
	if fromEmail != "" {
		pid, pErr := st.EnsureParticipant(fromEmail, "", "")
		require.NoError(pErr, "EnsureParticipant")
		require.NoError(st.ReplaceMessageRecipients(id, "from", []int64{pid}, []string{""}),
			"ReplaceMessageRecipients",
		)
	}
	return id
}

// TestEngine_PerSourceIdentity verifies that identity matching is per-source:
// an address confirmed only for source A does not count as "me" in source B.
func TestEngine_PerSourceIdentity(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store
	sourceA := f.Source // already created by storetest.New

	sourceB, err := st.GetOrCreateSource("mbox", "bob@example.com-mbox")
	require.NoError(err, "GetOrCreateSource sourceB")

	const me = "me@personal.com"
	const rfc = "rfc-identity-perscource"

	// Add me@personal.com as confirmed identity only for source A.
	require.NoError(st.AddAccountIdentity(sourceA.ID, me, "test"),
		"AddAccountIdentity sourceA",
	)

	// Two messages with same RFC822 ID, both From: me@personal.com,
	// one in each source. Neither has HasSentLabel or IsFromMe.
	idA := addMessageWithFrom(t, st, sourceA, "a-identity", rfc, me)
	idB := addMessageWithFrom(t, st, sourceB, "b-identity", rfc, me)

	identities := map[int64]map[string]struct{}{
		sourceA.ID: {me: {}},
		// sourceB intentionally omitted
	}

	eng := dedup.NewEngine(st, dedup.Config{
		AccountSourceIDs:          []int64{sourceA.ID, sourceB.ID},
		Account:                   "test",
		IdentityAddressesBySource: identities,
	}, nil)

	report, err := eng.Scan(t.Context())
	require.NoError(err, "Scan")
	require.Equal(1, report.DuplicateGroups, "groups")

	group := report.Groups[0]
	// Find the message structs for each source.
	var msgA, msgB dedup.DuplicateMessage
	for _, m := range group.Messages {
		switch m.ID {
		case idA:
			msgA = m
		case idB:
			msgB = m
		}
	}

	assert.True(msgA.MatchedIdentity, "source A copy: MatchedIdentity")
	assert.False(msgB.MatchedIdentity, "source B copy: MatchedIdentity (identity not confirmed for source B)")

	// Survivor should be the source A copy because it is the sent copy.
	survivor := group.Messages[group.Survivor]
	assert.Equal(idA, survivor.ID,
		"survivor (%s), want source A, matched identity",
		survivor.SourceIdentifier)
}

func TestEngine_AliasOnlyAfterDiscoveryConfirmation(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store
	source := f.Source

	const alias = "masked-shop@example.test"
	const rfc822ID = "rfc-alias-confirmation"
	aliasMessageID := addMessageWithFrom(
		t,
		st,
		source,
		"alias-copy",
		rfc822ID,
		alias,
	)
	_ = addMessageWithFrom(
		t,
		st,
		source,
		"other-copy",
		rfc822ID,
		"other-sender@example.test",
	)

	plan := func(identityAddresses map[int64]map[string]struct{}) dedup.DuplicateMessage {
		t.Helper()
		engine := dedup.NewEngine(st, dedup.Config{
			AccountSourceIDs:          []int64{source.ID},
			Account:                   source.Identifier,
			IdentityAddressesBySource: identityAddresses,
		}, nil)
		report, err := engine.Scan(t.Context())
		require.NoError(err, "Scan")
		require.Len(report.Groups, 1, "duplicate groups")
		for _, message := range report.Groups[0].Messages {
			if message.ID == aliasMessageID {
				return message
			}
		}
		require.Fail("alias message missing from duplicate plan")
		return dedup.DuplicateMessage{}
	}

	before := plan(nil)
	assert.False(before.MatchedIdentity, "unconfirmed alias must not count as sender identity")
	require.NoError(st.AddAccountIdentity(source.ID, "MASKED-SHOP@EXAMPLE.TEST", "sent-folder"),
		"confirm discovered alias")
	confirmed, err := st.ListAccountIdentities(source.ID)
	require.NoError(err, "ListAccountIdentities")
	identityAddresses := map[int64]map[string]struct{}{source.ID: {}}
	for _, identity := range confirmed {
		identityAddresses[source.ID][store.NormalizeIdentifierForCompare(identity.Address)] = struct{}{}
	}

	after := plan(identityAddresses)
	assert.True(after.MatchedIdentity, "confirmed alias counts as sender identity")
}

func TestEngine_ScanPlansRFC822BackfillWithoutWriting(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	messageID := addMessage(t, f.Store, f.Source, "missing-rfc822", "", false)
	require.NoError(f.Store.UpsertMessageRaw(messageID,
		[]byte("Message-ID: <derived@example.test>\r\nSubject: Planned\r\n\r\nBody")))

	engine := dedup.NewEngine(f.Store, dedup.Config{
		AccountSourceIDs: []int64{f.Source.ID},
		Account:          f.Source.Identifier,
	}, nil)
	report, err := engine.Scan(t.Context())
	require.NoError(err)

	assert.Equal(int64(1), report.BackfillCandidates)
	assert.Equal(int64(0), report.BackfillFailed)
	assert.Equal(int64(1), report.RFC822IDsReady)
	assert.Equal(int64(1), report.PendingRFC822IDBackfill())
	assert.NotEmpty(report.BackfillPlanDigest)
	assert.Equal(0, report.DuplicateGroups)

	var storedID sql.NullString
	err = f.Store.DB().QueryRowContext(
		t.Context(),
		f.Store.Rebind("SELECT rfc822_message_id FROM messages WHERE id = ?"),
		messageID,
	).Scan(&storedID)
	require.NoError(err)
	assert.False(storedID.Valid, "Scan must not persist the planned derivation")
}

func TestEngine_ScanMalformedOnlyBackfillDoesNotExposePendingWork(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	messageID := addMessage(t, f.Store, f.Source, "malformed-rfc822", "", false)
	require.NoError(f.Store.UpsertMessageRaw(messageID,
		[]byte("Subject: Missing Message-ID\r\n\r\nBody")))

	engine := dedup.NewEngine(f.Store, dedup.Config{
		AccountSourceIDs: []int64{f.Source.ID},
		Account:          f.Source.Identifier,
	}, nil)
	report, err := engine.Scan(t.Context())
	require.NoError(err)

	assert.Equal(int64(1), report.BackfillCandidates)
	assert.Equal(int64(1), report.BackfillFailed)
	assert.Equal(int64(0), report.RFC822IDsReady)
	assert.Equal(int64(0), report.PendingRFC822IDBackfill())
	assert.Equal(0, report.DuplicateGroups)
}

func TestEngine_ScanRejectsLegacyNormalizedMalformedMessageID(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	const storedID = "legacy-normalized@example.test"
	validID := addMessage(t, f.Store, f.Source, "valid-header", storedID, false)
	legacyID := addMessage(t, f.Store, f.Source, "legacy-header", storedID, false)
	require.NoError(f.Store.UpsertMessageRaw(validID,
		[]byte("Message-ID: <"+storedID+">\r\n\r\nValid")))
	require.NoError(f.Store.UpsertMessageRaw(legacyID,
		[]byte("Message-ID: <<"+storedID+">>\r\n\r\nMalformed")))

	engine := dedup.NewEngine(f.Store, dedup.Config{
		AccountSourceIDs: []int64{f.Source.ID},
		Account:          f.Source.Identifier,
	}, nil)
	report, err := engine.Scan(t.Context())
	require.NoError(err)

	assert.Zero(report.DuplicateGroups)
	assert.Zero(report.DuplicateMessages)
}

func TestEngine_ScanRequiresAvailableRawMIMEToConfirmStoredMessageID(t *testing.T) {
	tests := []struct {
		name       string
		raw        []byte
		parseFails bool
		wantGroups int
	}{
		{
			name: "missing Message-ID header",
			raw:  []byte("Subject: no message ID\r\n\r\nBody"),
		},
		{
			name: "recovered Message-ID differs",
			raw: []byte("Message-ID: <different@example.test>\r\n" +
				"Content-Type: multipart mixed; boundary=outer\r\n\r\n--outer--\r\n"),
			parseFails: true,
		},
		{
			name: "recovered Message-ID matches",
			raw: []byte("Message-ID: <stored@example.test>\r\n" +
				"Content-Type: multipart mixed; boundary=outer\r\n\r\n--outer--\r\n"),
			parseFails: true,
			wantGroups: 1,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			f := storetest.New(t)
			const storedID = "stored@example.test"
			firstID := addMessage(t, f.Store, f.Source, "first", storedID, false)
			secondID := addMessage(t, f.Store, f.Source, "second", storedID, false)
			require.NoError(f.Store.UpsertMessageRaw(firstID,
				[]byte("Message-ID: <"+storedID+">\r\n\r\nValid")))
			require.NoError(f.Store.UpsertMessageRaw(secondID, tt.raw))
			_, parseErr := msgmime.Parse(tt.raw)
			if tt.parseFails {
				require.Error(parseErr)
			} else {
				require.NoError(parseErr)
			}

			engine := dedup.NewEngine(f.Store, dedup.Config{
				AccountSourceIDs: []int64{f.Source.ID},
				Account:          f.Source.Identifier,
			}, nil)
			report, err := engine.Scan(t.Context())
			require.NoError(err)

			assert.Len(report.Groups, tt.wantGroups)
		})
	}
}

func TestEngine_ExecuteBackfillsThenMergesWhenActionablePlanIsUnchanged(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	winnerID := addMessage(t, f.Store, f.Source, "winner", "stable@example.test", false)
	loserID := addMessage(t, f.Store, f.Source, "loser", "stable@example.test", false)
	derivedID := addMessage(t, f.Store, f.Source, "derived", "", false)
	require.NoError(f.Store.UpsertMessageRaw(derivedID,
		[]byte("Message-ID: <unrelated@example.test>\r\nSubject: Unrelated\r\n\r\nBody")))

	engine := dedup.NewEngine(f.Store, dedup.Config{
		AccountSourceIDs: []int64{f.Source.ID},
		Account:          f.Source.Identifier,
	}, nil)
	report, err := engine.Scan(t.Context())
	require.NoError(err)
	require.Equal(int64(1), report.PendingRFC822IDBackfill())
	require.Len(report.Groups, 1)

	summary, err := engine.Execute(t.Context(), report, "unchanged-plan")
	require.NoError(err)
	assert.Equal(int64(1), summary.RFC822IDsBackfilled)
	assert.Equal(1, summary.GroupsMerged)
	assertSoftDeleted(t, f.Store, winnerID, false)
	assertSoftDeleted(t, f.Store, loserID, true)

	var storedID sql.NullString
	err = f.Store.DB().QueryRowContext(
		t.Context(),
		f.Store.Rebind("SELECT rfc822_message_id FROM messages WHERE id = ?"),
		derivedID,
	).Scan(&storedID)
	require.NoError(err)
	assert.Equal(sql.NullString{String: "unrelated@example.test", Valid: true}, storedID)
}

func TestEngine_ExecuteStopsWhenRFC822BackfillPlanChanged(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	winnerID := addMessage(t, f.Store, f.Source, "winner-stale", "stable-stale@example.test", false)
	loserID := addMessage(t, f.Store, f.Source, "loser-stale", "stable-stale@example.test", false)
	derivedID := addMessage(t, f.Store, f.Source, "derived-stale", "", false)
	require.NoError(f.Store.UpsertMessageRaw(derivedID,
		[]byte("Message-ID: <derived-stale@example.test>\r\n\r\nBody")))

	engine := dedup.NewEngine(f.Store, dedup.Config{
		AccountSourceIDs: []int64{f.Source.ID},
		Account:          f.Source.Identifier,
	}, nil)
	report, err := engine.Scan(t.Context())
	require.NoError(err)
	require.Equal(int64(1), report.PendingRFC822IDBackfill())
	require.Len(report.Groups, 1)

	_, err = f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`UPDATE messages SET rfc822_message_id = ? WHERE id = ?`),
		"claimed@example.test", derivedID)
	require.NoError(err)

	summary, err := engine.Execute(t.Context(), report, "stale-backfill-plan")
	require.ErrorIs(err, store.ErrRFC822IDBackfillPlanChanged)
	assert.Zero(summary.GroupsMerged)
	assertSoftDeleted(t, f.Store, winnerID, false)
	assertSoftDeleted(t, f.Store, loserID, false)
}

func TestEngine_ExecuteAllowsGroupProvenanceChangeWhenDestructivePlanIsUnchanged(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	const stableRFC822ID = "z-stable@example.test"
	stableWinnerID := addMessage(t, f.Store, f.Source, "stable-winner", stableRFC822ID, false)
	stableLoserID := addMessage(t, f.Store, f.Source, "stable-loser", stableRFC822ID, false)
	const rfc822ID = "reclassified@example.test"
	raw := []byte("Message-ID: <" + rfc822ID + ">\r\nSubject: Same\r\n\r\nBody")
	winnerID := addMessage(t, f.Store, f.Source, "stored-id", rfc822ID, false)
	loserID := addMessage(t, f.Store, f.Source, "derivable-id", "", false)
	require.NoError(f.Store.UpsertMessageRaw(winnerID, raw))
	require.NoError(f.Store.UpsertMessageRaw(loserID, raw))

	engine := dedup.NewEngine(f.Store, dedup.Config{
		AccountSourceIDs:    []int64{f.Source.ID},
		Account:             f.Source.Identifier,
		ContentHashFallback: true,
	}, nil)
	report, err := engine.Scan(t.Context())
	require.NoError(err)
	require.Equal(int64(1), report.PendingRFC822IDBackfill())
	require.Len(report.Groups, 2)
	assert.Equal("message-id", report.Groups[0].KeyType)
	assert.Equal(stableRFC822ID, report.Groups[0].Key)
	initialGroup := report.Groups[1]
	assert.Equal("normalized-hash", initialGroup.KeyType)
	assert.Equal(winnerID, initialGroup.Messages[initialGroup.Survivor].ID)

	summary, err := engine.Execute(t.Context(), report, "reclassified-plan")
	require.NoError(err)
	assert.Equal(int64(1), summary.RFC822IDsBackfilled)
	assert.Equal(2, summary.GroupsMerged)
	assertSoftDeleted(t, f.Store, stableWinnerID, false)
	assertSoftDeleted(t, f.Store, stableLoserID, true)
	assertSoftDeleted(t, f.Store, winnerID, false)
	assertSoftDeleted(t, f.Store, loserID, true)
}

func TestEngine_ExecuteStopsBeforeMergeWhenBackfillRevealsDuplicate(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	const rfc822ID = "revealed@example.test"
	raw := []byte("Message-ID: <" + rfc822ID + ">\r\nSubject: Same\r\n\r\nBody")
	winnerID := addMessage(t, f.Store, f.Source, "persisted", "<"+rfc822ID+">", false)
	loserID := addMessage(t, f.Store, f.Source, "derivable", "", false)
	require.NoError(f.Store.UpsertMessageRaw(winnerID, raw))
	require.NoError(f.Store.UpsertMessageRaw(loserID, raw))

	deletionsDir := filepath.Join(t.TempDir(), "deletions")
	engine := dedup.NewEngine(f.Store, dedup.Config{
		AccountSourceIDs:           []int64{f.Source.ID},
		Account:                    f.Source.Identifier,
		DeleteDupsFromSourceServer: true,
		DeletionsDir:               deletionsDir,
	}, nil)
	report, err := engine.Scan(t.Context())
	require.NoError(err)
	require.Equal(int64(1), report.PendingRFC822IDBackfill())
	require.Empty(report.Groups)

	summary, err := engine.Execute(t.Context(), report, "changed-plan")
	require.Error(err)
	require.ErrorIs(err, dedup.ErrPlanChangedAfterRFC822Backfill)
	assert.Equal(int64(1), summary.RFC822IDsBackfilled)
	assert.Equal(0, summary.GroupsMerged)
	assertSoftDeleted(t, f.Store, winnerID, false)
	assertSoftDeleted(t, f.Store, loserID, false)

	var batched int
	err = f.Store.DB().QueryRowContext(
		t.Context(),
		"SELECT COUNT(*) FROM messages WHERE delete_batch_id IS NOT NULL",
	).Scan(&batched)
	require.NoError(err)
	assert.Equal(0, batched)

	mgr, err := deletion.NewManager(deletionsDir)
	require.NoError(err)
	pending, err := mgr.ListPending()
	require.NoError(err)
	assert.Empty(pending)

	refreshed, err := engine.Scan(t.Context())
	require.NoError(err)
	require.Len(refreshed.Groups, 1)
	group := refreshed.Groups[0]
	assert.Equal("message-id", group.KeyType)
	assert.Equal(rfc822ID, group.Key)
	assert.Equal(winnerID, group.Messages[group.Survivor].ID)
	var loserIDs []int64
	for i, message := range group.Messages {
		if i != group.Survivor {
			loserIDs = append(loserIDs, message.ID)
		}
	}
	assert.Equal([]int64{loserID}, loserIDs)
}

// scanStartCounter is a concurrency-safe slog.Handler that counts how many
// times the engine logged a scan start. Scan logs exactly one "dedup scan
// start" per invocation, so the count observes how many full scans ran
// without the test having to wrap the store.
type scanStartCounter struct {
	mu    sync.Mutex
	count int
}

func (h *scanStartCounter) Enabled(context.Context, slog.Level) bool { return true }

func (h *scanStartCounter) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "dedup scan start" {
		h.mu.Lock()
		h.count++
		h.mu.Unlock()
	}
	return nil
}

func (h *scanStartCounter) WithAttrs([]slog.Attr) slog.Handler { return h }

func (h *scanStartCounter) WithGroup(string) slog.Handler { return h }

func (h *scanStartCounter) scans() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.count
}

// TestEngine_ExecuteSkipsRescanWhenNoBackfillWasPlanned pins the fix for the
// review finding that Execute always ran a second full Scan after
// ApplyRFC822IDBackfill, even when the confirmed plan contained no RFC822
// Message-ID derivation items. Even when failed candidates were inspected,
// no items means the backfill commits nothing, so the confirmed report still
// describes the database and the rescan is pure overhead. The stale-plan
// safety check itself stays exercised, on the derivation path, by
// TestEngine_ExecuteBackfillsThenMergesWhenActionablePlanIsUnchanged and
// TestEngine_ExecuteStopsBeforeMergeWhenBackfillRevealsDuplicate.
func TestEngine_ExecuteSkipsRescanWhenNoBackfillWasPlanned(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	winnerID := addMessage(t, f.Store, f.Source, "winner", "skip-rescan@example.test", false)
	loserID := addMessage(t, f.Store, f.Source, "loser", "skip-rescan@example.test", false)
	malformedID := addMessage(t, f.Store, f.Source, "malformed-no-message-id", "", false)
	require.NoError(f.Store.UpsertMessageRaw(malformedID,
		[]byte("Subject: Missing Message-ID\r\n\r\nBody")))

	scans := &scanStartCounter{}
	engine := dedup.NewEngine(f.Store, dedup.Config{
		AccountSourceIDs: []int64{f.Source.ID},
		Account:          f.Source.Identifier,
	}, slog.New(scans))

	report, err := engine.Scan(t.Context())
	require.NoError(err, "Scan")
	require.Len(report.Groups, 1, "duplicate groups")
	require.Equal(int64(1), report.BackfillCandidates,
		"fixture must include a failed candidate but no applicable item")
	require.Equal(int64(1), report.BackfillFailed,
		"fixture must include a failed candidate but no applicable item")
	require.Equal(int64(0), report.PendingRFC822IDBackfill(),
		"fixture must plan no RFC822 derivation")

	require.Equal(1, scans.scans(), "the explicit Scan must be the only initial scan")
	summary, err := engine.Execute(t.Context(), report, "skip-rescan")
	require.NoError(err, "Execute")

	assert.Equal(1, scans.scans(),
		"Execute must not run a second full scan when no derivation was planned")
	assert.Equal(int64(0), summary.RFC822IDsBackfilled, "RFC822IDsBackfilled")
	assert.Equal(1, summary.GroupsMerged, "GroupsMerged")
	assertSoftDeleted(t, f.Store, winnerID, false)
	assertSoftDeleted(t, f.Store, loserID, true)
}

func TestEngine_FormatReportShowsBackfillCandidatesReadyAndFailures(t *testing.T) {
	assert := assert.New(t)
	f := storetest.New(t)
	engine := dedup.NewEngine(f.Store, dedup.Config{
		AccountSourceIDs: []int64{f.Source.ID},
	}, nil)

	report := &dedup.Report{
		RFC822IDsReady:     2,
		BackfillCandidates: 3,
		BackfillFailed:     1,
	}
	formatted := engine.FormatReport(report)
	assert.Contains(formatted,
		"3 messages with missing RFC822 Message-ID were inspected.")
	assert.Contains(formatted,
		"2 RFC822 Message-ID values are ready to be derived from stored MIME after confirmation.")
	assert.Contains(formatted,
		"1 message could not provide a usable Message-ID and will be skipped.")
	assert.NotContains(formatted, "Backfilled")

	malformedOnly := engine.FormatReport(&dedup.Report{
		BackfillCandidates: 1,
		BackfillFailed:     1,
	})
	assert.Contains(malformedOnly,
		"1 message with missing RFC822 Message-ID was inspected.")
	assert.Contains(malformedOnly,
		"1 message could not provide a usable Message-ID and will be skipped.")
	assert.NotContains(malformedOnly, "ready to be derived")
}

func TestEngine_PlanChangedErrorReportsCommittedDerivationAndNoBatch(t *testing.T) {
	require := require.New(t)
	f := storetest.New(t)
	const rfc822ID = "error-detail@example.test"
	raw := []byte("Message-ID: <" + rfc822ID + ">\r\nSubject: Same\r\n\r\nBody")
	persistedID := addMessage(t, f.Store, f.Source, "persisted-error", rfc822ID, false)
	derivedID := addMessage(t, f.Store, f.Source, "derived-error", "", false)
	require.NoError(f.Store.UpsertMessageRaw(persistedID, raw))
	require.NoError(f.Store.UpsertMessageRaw(derivedID, raw))

	engine := dedup.NewEngine(f.Store, dedup.Config{
		AccountSourceIDs:           []int64{f.Source.ID},
		Account:                    f.Source.Identifier,
		DeleteDupsFromSourceServer: true,
		DeletionsDir:               filepath.Join(t.TempDir(), "deletions"),
	}, nil)
	report, err := engine.Scan(t.Context())
	require.NoError(err)

	_, err = engine.Execute(t.Context(), report, "error-detail")
	require.Error(err)
	require.ErrorIs(err, dedup.ErrPlanChangedAfterRFC822Backfill)
	require.ErrorContains(err, "1 RFC822 Message-ID derivation was committed")
	require.ErrorContains(err,
		"no duplicate messages were hidden and no dedup batch was created; rerun deduplicate to review the updated plan")
}

// Metadata quality must choose the richer copy before labels in both passes.
func TestEngine_MetadataQualityBeforeLabels(t *testing.T) {
	t.Parallel()
	for _, contentHash := range []bool{false, true} {
		t.Run(fmt.Sprintf("content_hash_%t", contentHash), func(t *testing.T) {
			t.Parallel()
			require := require.New(t)
			f := storetest.New(t)
			older := addMessage(t, f.Store, f.Source, "older", "quality@example.test", false)
			richer := addMessage(t, f.Store, f.Source, "richer", "quality@example.test", false)
			// The older copy has only a fallback conversation key; the richer
			// copy preserves a provider thread and an archived reply header.
			_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE conversations
				SET source_conversation_id = 'older'
				WHERE id = (SELECT conversation_id FROM messages WHERE id = ?)`), older)
			require.NoError(err)
			linkLabel(t, f.Store, f.Source.ID, older, "extra", "Extra", "user")
			require.NoError(f.Store.RecordEmailHeadersContext(t.Context(), f.Source.ID, richer, "", "parent@example.test"))
			if contentHash {
				setRFC822MessageID(t, f.Store, older, "")
				setRFC822MessageID(t, f.Store, richer, "")
				raw := []byte("Subject: Quality\r\n\r\nIdentical body")
				require.NoError(f.Store.UpsertMessageRaw(older, raw))
				require.NoError(f.Store.UpsertMessageRaw(richer, raw))
			}
			engine := dedup.NewEngine(f.Store, dedup.Config{AccountSourceIDs: []int64{f.Source.ID}, ContentHashFallback: contentHash}, nil)
			report, err := engine.Scan(t.Context())
			require.NoError(err)
			require.Len(report.Groups, 1)
			group := report.Groups[0]
			assert.Equal(t, richer, group.Messages[group.Survivor].ID)
		})
	}
}

type threadCase struct {
	name                                            string
	outgoing, extraImport, missingRaw, larger, both bool
	notes                                           int
}

func TestEngine_KeepQuestionWithReply(t *testing.T) {
	for _, tc := range []threadCase{
		{name: "two confirmed imports and backup note", notes: 1, extraImport: true},
		{name: "backup question lacks raw MIME", notes: 1, both: true, missingRaw: true},
		{name: "I asked", outgoing: true},
		{name: "both confirmed different larger copies", both: true, larger: true},
	} {
		t.Run(tc.name, func(t *testing.T) { checkThread(t, tc) })
	}
}

func checkThread(t *testing.T, tc threadCase) {
	t.Helper()

	const me = "me@example.com"
	const oldAddress = "old-backup@example.com"
	const alex = "alex@example.com"

	st := storetest.New(t).Store
	source := func(address string) *store.Source {
		t.Helper()
		src, err := st.GetOrCreateSource("mbox", address)
		require.NoError(t, err)
		return src
	}
	old, cur := source(oldAddress), source(me)
	sources := []*store.Source{old, cur}
	ids := []int64{old.ID, cur.ID}
	if tc.extraImport {
		extra := source("extra@example.com")
		sources = append(sources, extra)
		ids = append(ids, extra.ID)
	}
	now := time.Date(2026, 1, 8, 12, 0, 0, 0, time.UTC)
	for _, src := range sources {
		msg := func(id, from, to, body string, hours int) int64 {
			t.Helper()
			raw := "From: " + from + "\r\nTo: " + to + "\r\nMessage-ID: <" + id + "@example.com>\r\nReferences: <root@example.com>\r\nSubject: Contract draft\r\n\r\n" + body + "\r\n"
			if (src == old && tc.larger && id == "question") || (src == cur && tc.both && id == "reply") {
				raw = "Received: from mail.example.com\r\n" + raw
			}
			return ingestRawMessage(t, st, src, id, []byte(raw), now.Add(-time.Duration(hours)*time.Hour))
		}
		if src == old {
			for i := range tc.notes {
				msg(fmt.Sprintf("note%d", i), oldAddress, alex, "Here is some background.", 100+i)
			}
		}
		from, to := alex, me
		if tc.outgoing {
			from, to = to, from
		}
		question := msg("question", from, to, "Can you send the contract?", 72)
		if src == old && tc.missingRaw {
			_, err := st.DB().ExecContext(t.Context(), st.Rebind("DELETE FROM message_raw WHERE message_id = ?"), question)
			require.NoError(t, err)
		}
		msg("reply", to, from, "I sent it this morning.", 48)
	}
	identities := map[int64]map[string]struct{}{}
	confirm := func(src *store.Source, address string) {
		t.Helper()
		require.NoError(t, st.AddAccountIdentity(src.ID, address, "test"))
		identities[src.ID] = map[string]struct{}{address: {}}
	}
	for _, src := range sources {
		if src != old {
			confirm(src, me)
		}
	}
	if tc.both {
		confirm(old, me)
	} else if tc.notes > 0 {
		confirm(old, oldAddress)
	}
	before, err := loops.List(t.Context(), st, loops.Options{}, now)
	require.NoError(t, err)
	assert.Empty(t, before.Loops)
	eng := dedup.NewEngine(st, dedup.Config{AccountSourceIDs: ids, ScopeIsCollection: true, IdentityAddressesBySource: identities}, nil)
	report, err := eng.Scan(t.Context())
	require.NoError(t, err)
	_, err = eng.Execute(t.Context(), report, "thread")
	require.NoError(t, err)
	after, err := loops.List(t.Context(), st, loops.Options{}, now)
	require.NoError(t, err)
	assert.Empty(t, after.Loops)
	var messages, conversations int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*), COUNT(DISTINCT conversation_id) FROM messages WHERE deleted_at IS NULL AND source_message_id IN ('question','reply')`).Scan(&messages, &conversations))
	assert.Equal(t, 2, messages)
	assert.Equal(t, 1, conversations)
}

func TestEngine_ContentHashIgnoresGoogleVoiceHTML(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)

	gvoiceSrc, err := f.Store.GetOrCreateSource("gvoice", "voice@example.test")
	require.NoError(err)
	convID, err := f.Store.EnsureConversation(t.Context(), gvoiceSrc.ID, "gvoice-thread", "Lunch")
	require.NoError(err)

	// Google Takeout stores a multi-message exchange in one HTML file; the
	// importer stores that same HTML payload for every message in the file.
	sharedHTML := []byte(`<html><body><div class="hChatLog">` +
		`<q>lunch tomorrow?</q><q>sure, where</q><q>the corner cafe</q><q>yes, noon</q>` +
		`</div></body></html>`)
	texts := []string{"lunch tomorrow?", "sure, where", "the corner cafe", "yes, noon"}
	for i, body := range texts {
		id, err := f.Store.UpsertMessage(&store.Message{
			ConversationID:  convID,
			SourceID:        gvoiceSrc.ID,
			SourceMessageID: fmt.Sprintf("gv-%d", i),
			MessageType:     "sms",
		})
		require.NoError(err)
		require.NoError(f.Store.UpsertMessageBody(id, sql.NullString{String: body, Valid: true}, sql.NullString{}))
		require.NoError(f.Store.UpsertMessageRawWithFormat(id, sharedHTML, "gvoice_html"))
	}

	gvoiceEngine := dedup.NewEngine(f.Store, dedup.Config{
		AccountSourceIDs:    []int64{gvoiceSrc.ID},
		ContentHashFallback: true,
	}, nil)
	report, err := gvoiceEngine.Scan(t.Context())
	require.NoError(err)
	assert.Equal(0, report.DuplicateGroups, "non-MIME Google Voice messages must not be grouped by content hash")
	assert.Equal(0, report.DuplicateMessages)

	// MIME emails without Message-IDs in an email source still deduplicate.
	rawMIME := []byte("From: alice@example.test\r\nSubject: Copy\r\n\r\nSame MIME body\r\n")
	m1 := addMessage(t, f.Store, f.Source, "mime-1", "", false)
	m2 := addMessage(t, f.Store, f.Source, "mime-2", "", false)
	require.NoError(f.Store.UpsertMessageRaw(m1, rawMIME))
	require.NoError(f.Store.UpsertMessageRaw(m2, rawMIME))

	mailEngine := dedup.NewEngine(f.Store, dedup.Config{
		AccountSourceIDs:    []int64{f.Source.ID},
		ContentHashFallback: true,
	}, nil)
	mailReport, err := mailEngine.Scan(t.Context())
	require.NoError(err)
	assert.Equal(1, mailReport.DuplicateGroups)
	assert.Equal(1, mailReport.ContentHashGroups)
	assert.Equal(1, mailReport.DuplicateMessages)
}

func TestEngine_MaildirDraftNeverBeatsSentAndReportMarksDraft(t *testing.T) {
	for _, tc := range []struct {
		name        string
		draftFolder string
		draftFile   string
		sentFile    string
		skipWindows bool
	}{
		{
			name:        "in Drafts folder",
			draftFolder: ".Drafts",
			draftFile:   "1700000001.M1",
			sentFile:    "1700000002.M2",
		},
		{
			name:        "with Maildir D flag in neutral folder",
			draftFolder: ".Archive",
			draftFile:   "1700000001.M1:2,DS",
			sentFile:    "1700000002.M2:2,S",
			skipWindows: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.skipWindows && runtime.GOOS == "windows" {
				t.Skip("Maildir flag filenames with ':' select NTFS alternate data streams on Windows")
			}
			require := require.New(t)
			assert := assert.New(t)
			f := storetest.New(t)

			root := t.TempDir()
			for _, box := range []string{tc.draftFolder, ".Sent"} {
				for _, sub := range []string{"cur", "new", "tmp"} {
					require.NoError(os.MkdirAll(filepath.Join(root, box, sub), 0o755))
				}
			}

			const headers = "From: me@example.test\r\n" +
				"To: ann@example.test\r\n" +
				"Subject: Offer\r\n" +
				"Date: Tue, 15 Jun 2026 10:00:00 +0000\r\n" +
				"Message-ID: <offer-1@example.test>\r\n\r\n"
			draftBody := "Offer for Ann.\r\n"
			sentBody := "Offer for Ann. The price is 500 euros.\r\n"
			require.NoError(os.WriteFile(filepath.Join(root, tc.draftFolder, "cur", tc.draftFile), []byte(headers+draftBody), 0o644))
			require.NoError(os.WriteFile(filepath.Join(root, ".Sent", "cur", tc.sentFile), []byte(headers+sentBody), 0o644))

			summary, err := importer.ImportMaildir(t.Context(), f.Store, root, importer.MaildirImportOptions{
				Identifier: "me@example.test",
			})
			require.NoError(err)
			require.Equal(int64(2), summary.MessagesAdded)

			src, err := f.Store.GetSourceByIdentifier(t.Context(), "me@example.test")
			require.NoError(err)
			require.NotNil(src)

			engine := dedup.NewEngine(f.Store, dedup.Config{
				AccountSourceIDs: []int64{src.ID},
				IdentityAddressesBySource: map[int64]map[string]struct{}{
					src.ID: {"me@example.test": {}},
				},
			}, nil)
			report, err := engine.Scan(t.Context())
			require.NoError(err)
			require.Len(report.Groups, 1)

			group := report.Groups[0]
			survivor := group.Messages[group.Survivor]
			assert.False(survivor.IsDraft, "survivor must not be the draft")
			assert.True(survivor.IsSentCopy(), "survivor must be the sent copy")

			var draftCount, sentCount int
			for _, m := range group.Messages {
				if m.IsDraft {
					draftCount++
					assert.False(m.IsSentCopy(), "draft must not be classified as sent")
				} else if m.IsSentCopy() {
					sentCount++
				}
			}
			assert.Equal(1, draftCount)
			assert.Equal(1, sentCount)

			formatted := engine.FormatReport(report)
			assert.Contains(formatted, "[draft] Offer")
			assert.Contains(formatted, "[sent] Offer")

			_, err = engine.Execute(t.Context(), report, "maildir-draft-test")
			require.NoError(err)

			var visibleBody string
			require.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(`
				SELECT mb.body_text
				FROM messages m
				JOIN message_bodies mb ON mb.message_id = m.id
				WHERE m.source_id = ? AND m.deleted_at IS NULL`), src.ID).Scan(&visibleBody))
			assert.Contains(visibleBody, "The price is 500 euros.")
		})
	}
}

func TestEngine_DraftNeverWinsOverNonDraftAcrossSignalsAndPasses(t *testing.T) {
	t.Run("non-draft without sent label beats draft from own address", func(t *testing.T) {
		for _, contentHash := range []bool{false, true} {
			t.Run(fmt.Sprintf("content_hash_%t", contentHash), func(t *testing.T) {
				require := require.New(t)
				assert := assert.New(t)
				f := storetest.New(t)

				raw := []byte("From: me@example.test\r\nSubject: Draft vs Copy\r\n\r\nSame body\r\n")
				rfc822ID := "draft-vs-copy@example.test"
				if contentHash {
					rfc822ID = ""
				} else {
					raw = []byte("Message-ID: <" + rfc822ID + ">\r\n" + string(raw))
				}
				// Draft is inserted first (lower ID) and gets extra labels so every
				// tie-breaker would pick it if draft status were ignored.
				draftID := addMessage(t, f.Store, f.Source, "draft-first", rfc822ID, true)
				linkLabel(t, f.Store, f.Source.ID, draftID, "DRAFT", "DRAFT", "system")
				linkLabel(t, f.Store, f.Source.ID, draftID, "Drafts", "Drafts", "user")
				linkLabel(t, f.Store, f.Source.ID, draftID, "Extra", "Extra", "user")
				require.NoError(f.Store.UpsertMessageRaw(draftID, raw))

				nonDraftID := addMessage(t, f.Store, f.Source, "received-second", rfc822ID, false)
				linkLabel(t, f.Store, f.Source.ID, nonDraftID, "Archive", "Archive", "user")
				require.NoError(f.Store.UpsertMessageRaw(nonDraftID, raw))

				engine := dedup.NewEngine(f.Store, dedup.Config{
					AccountSourceIDs:    []int64{f.Source.ID},
					ContentHashFallback: contentHash,
					IdentityAddressesBySource: map[int64]map[string]struct{}{
						f.Source.ID: {"me@example.test": {}},
					},
				}, nil)
				report, err := engine.Scan(t.Context())
				require.NoError(err)
				require.Len(report.Groups, 1)
				assert.Equal(nonDraftID, report.Groups[0].Messages[report.Groups[0].Survivor].ID)
			})
		}
	})

	t.Run("is_sent false loses to non-draft", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		f := storetest.New(t)

		draftID := addMessage(t, f.Store, f.Source, "unsent-first", "unsent-vs-sent@example.test", true)
		_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(`UPDATE messages SET is_sent = FALSE WHERE id = ?`), draftID)
		require.NoError(err)
		linkLabel(t, f.Store, f.Source.ID, draftID, "Extra1", "Extra1", "user")
		linkLabel(t, f.Store, f.Source.ID, draftID, "Extra2", "Extra2", "user")

		sentID := addMessage(t, f.Store, f.Source, "sent-second", "unsent-vs-sent@example.test", true)

		engine := dedup.NewEngine(f.Store, dedup.Config{
			AccountSourceIDs: []int64{f.Source.ID},
		}, nil)
		report, err := engine.Scan(t.Context())
		require.NoError(err)
		require.Len(report.Groups, 1)
		assert.Equal(sentID, report.Groups[0].Messages[report.Groups[0].Survivor].ID)
		assert.Contains(engine.FormatReport(report), "[draft]")
	})

	t.Run("sent survivor with retained draft label still beats fresh draft", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		f := storetest.New(t)

		freshDraftID := addMessage(t, f.Store, f.Source, "fresh-draft", "retained-draft@example.test", true)
		linkLabel(t, f.Store, f.Source.ID, freshDraftID, "Drafts", "Drafts", "user")
		linkLabel(t, f.Store, f.Source.ID, freshDraftID, "DRAFT", "DRAFT", "system")

		sentSurvivorID := addMessage(t, f.Store, f.Source, "sent-survivor", "retained-draft@example.test", true)
		linkLabel(t, f.Store, f.Source.ID, sentSurvivorID, "Sent", "Sent", "user")
		linkLabel(t, f.Store, f.Source.ID, sentSurvivorID, "Drafts", "Drafts", "user")

		engine := dedup.NewEngine(f.Store, dedup.Config{
			AccountSourceIDs: []int64{f.Source.ID},
		}, nil)
		report, err := engine.Scan(t.Context())
		require.NoError(err)
		require.Len(report.Groups, 1)
		assert.Equal(sentSurvivorID, report.Groups[0].Messages[report.Groups[0].Survivor].ID)
	})

	t.Run("sender-recognized sent survivor does not inherit draft labels across reruns", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		f := storetest.New(t)

		const mid = "sender-only-sent@example.test"
		pMe, err := f.Store.EnsureParticipant("me@example.test", "Me", "example.test")
		require.NoError(err)

		// Sent copy recognized only by From: address (no Sent label, is_from_me = false).
		sentID := addMessage(t, f.Store, f.Source, "sent-by-sender", mid, false)
		require.NoError(f.Store.ReplaceMessageRecipients(sentID, "from", []int64{pMe}, []string{"Me"}))

		draft1ID := addMessage(t, f.Store, f.Source, "draft-1", mid, false)
		require.NoError(f.Store.ReplaceMessageRecipients(draft1ID, "from", []int64{pMe}, []string{"Me"}))
		linkLabel(t, f.Store, f.Source.ID, draft1ID, "Drafts", "Drafts", "user")
		linkLabel(t, f.Store, f.Source.ID, draft1ID, "Work", "Work", "user")

		engine := dedup.NewEngine(f.Store, dedup.Config{
			AccountSourceIDs: []int64{f.Source.ID},
			IdentityAddressesBySource: map[int64]map[string]struct{}{
				f.Source.ID: {"me@example.test": {}},
			},
		}, nil)
		report1, err := engine.Scan(t.Context())
		require.NoError(err)
		require.Len(report1.Groups, 1)
		require.Equal(sentID, report1.Groups[0].Messages[report1.Groups[0].Survivor].ID)

		_, err = engine.Execute(t.Context(), report1, "merge-1")
		require.NoError(err)

		// Unrelated user label transferred; Drafts label did not poison survivor.
		rows, err := f.Store.DB().QueryContext(t.Context(), f.Store.Rebind(`
			SELECT l.name FROM message_labels ml
			JOIN labels l ON l.id = ml.label_id
			WHERE ml.message_id = ? ORDER BY l.name`), sentID)
		require.NoError(err)
		defer func() { _ = rows.Close() }()
		var survivorLabels []string
		for rows.Next() {
			var name string
			require.NoError(rows.Scan(&name))
			survivorLabels = append(survivorLabels, name)
		}
		require.NoError(rows.Err())
		assert.Equal([]string{"Work"}, survivorLabels)

		// Import another draft with more labels and scan again; sent survivor must still win.
		draft2ID := addMessage(t, f.Store, f.Source, "draft-2", mid, false)
		require.NoError(f.Store.ReplaceMessageRecipients(draft2ID, "from", []int64{pMe}, []string{"Me"}))
		linkLabel(t, f.Store, f.Source.ID, draft2ID, "Drafts", "Drafts", "user")
		linkLabel(t, f.Store, f.Source.ID, draft2ID, "FollowUp", "FollowUp", "user")
		linkLabel(t, f.Store, f.Source.ID, draft2ID, "Urgent", "Urgent", "user")

		report2, err := engine.Scan(t.Context())
		require.NoError(err)
		require.Len(report2.Groups, 1)
		survivor := report2.Groups[0].Messages[report2.Groups[0].Survivor]
		assert.Equal(sentID, survivor.ID)
		assert.False(survivor.IsDraft)
		assert.True(survivor.IsSentCopy())
	})

	t.Run("moved IMAP draft with saved drafts origin loses to sent copy", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		f := storetest.New(t)

		const mid = "moved-imap-draft@example.test"
		pMe, err := f.Store.EnsureParticipant("me@example.test", "Me", "example.test")
		require.NoError(err)

		// Draft moved out of Drafts: no Drafts label, no \Draft flag, not deleted,
		// but metadata retains imap_content_origin = "drafts". Give it lower ID and
		// more labels so it would win if drafts origin were ignored.
		movedDraftID := addMessage(t, f.Store, f.Source, "moved-draft", mid, false)
		require.NoError(f.Store.ReplaceMessageRecipients(movedDraftID, "from", []int64{pMe}, []string{"Me"}))
		require.NoError(f.Store.SetMessageMetadata(movedDraftID, sql.NullString{
			String: `{"imap_content_origin":"drafts"}`, Valid: true,
		}))
		linkLabel(t, f.Store, f.Source.ID, movedDraftID, "Archive", "Archive", "user")
		linkLabel(t, f.Store, f.Source.ID, movedDraftID, "Extra1", "Extra1", "user")
		linkLabel(t, f.Store, f.Source.ID, movedDraftID, "Extra2", "Extra2", "user")

		sentID := addMessage(t, f.Store, f.Source, "sent-copy", mid, false)
		require.NoError(f.Store.ReplaceMessageRecipients(sentID, "from", []int64{pMe}, []string{"Me"}))
		linkLabel(t, f.Store, f.Source.ID, sentID, "Sent", "Sent", "user")

		engine := dedup.NewEngine(f.Store, dedup.Config{
			AccountSourceIDs: []int64{f.Source.ID},
			IdentityAddressesBySource: map[int64]map[string]struct{}{
				f.Source.ID: {"me@example.test": {}},
			},
		}, nil)
		report, err := engine.Scan(t.Context())
		require.NoError(err)
		require.Len(report.Groups, 1)
		assert.Equal(sentID, report.Groups[0].Messages[report.Groups[0].Survivor].ID)
		for _, m := range report.Groups[0].Messages {
			if m.ID == movedDraftID {
				assert.True(m.IsDraft)
				assert.False(m.IsSentCopy())
			}
		}
	})

	t.Run("archived IMAP sent origin beats richer received copy in both passes", func(t *testing.T) {
		for _, contentHash := range []bool{false, true} {
			t.Run(fmt.Sprintf("content_hash_%t", contentHash), func(t *testing.T) {
				require := require.New(t)
				assert := assert.New(t)
				f := storetest.New(t)

				raw := []byte("From: alias@example.test\r\nTo: peer@example.test\r\nSubject: Archived Sent\r\n\r\nBody\r\n")
				mid := "archived-imap-sent@example.test"
				if contentHash {
					mid = ""
				} else {
					raw = []byte("Message-ID: <" + mid + ">\r\n" + string(raw))
				}

				// Received copy has lower ID and more labels, so it wins unless
				// saved Sent-folder history marks the archived copy as sent.
				receivedID := addMessage(t, f.Store, f.Source, "received-rich", mid, false)
				linkLabel(t, f.Store, f.Source.ID, receivedID, "INBOX", "INBOX", "user")
				linkLabel(t, f.Store, f.Source.ID, receivedID, "Starred", "Starred", "user")
				linkLabel(t, f.Store, f.Source.ID, receivedID, "Work", "Work", "user")
				require.NoError(f.Store.UpsertMessageRaw(receivedID, raw))

				archivedSentID := addMessage(t, f.Store, f.Source, "archived-sent", mid, false)
				require.NoError(f.Store.SetMessageMetadata(archivedSentID, sql.NullString{
					String: `{"imap_content_origin":"sent"}`, Valid: true,
				}))
				linkLabel(t, f.Store, f.Source.ID, archivedSentID, "Archive", "Archive", "user")
				require.NoError(f.Store.UpsertMessageRaw(archivedSentID, raw))

				engine := dedup.NewEngine(f.Store, dedup.Config{
					AccountSourceIDs:    []int64{f.Source.ID},
					ContentHashFallback: contentHash,
				}, nil)
				report, err := engine.Scan(t.Context())
				require.NoError(err)
				require.Len(report.Groups, 1)
				survivor := report.Groups[0].Messages[report.Groups[0].Survivor]
				assert.Equal(archivedSentID, survivor.ID)
				assert.True(survivor.IsSentCopy())
				assert.Contains(engine.FormatReport(report), "[sent]")
			})
		}
	})

	t.Run("nested sent folder with inherited draft label beats received copy", func(t *testing.T) {
		for _, folder := range []string{"Archive/Sent Items", "[Gmail]/Sent Mail", "INBOX/Sent Messages"} {
			t.Run(folder, func(t *testing.T) {
				require := require.New(t)
				assert := assert.New(t)
				f := storetest.New(t)

				const mid = "nested-sent@example.test"
				receivedID := addMessage(t, f.Store, f.Source, "received", mid, false)
				linkLabel(t, f.Store, f.Source.ID, receivedID, "INBOX", "INBOX", "user")
				linkLabel(t, f.Store, f.Source.ID, receivedID, "Extra1", "Extra1", "user")
				linkLabel(t, f.Store, f.Source.ID, receivedID, "Extra2", "Extra2", "user")

				sentID := addMessage(t, f.Store, f.Source, "nested-sent", mid, false)
				linkLabel(t, f.Store, f.Source.ID, sentID, folder, folder, "user")
				linkLabel(t, f.Store, f.Source.ID, sentID, "Drafts", "Drafts", "user")

				engine := dedup.NewEngine(f.Store, dedup.Config{
					AccountSourceIDs: []int64{f.Source.ID},
				}, nil)
				report, err := engine.Scan(t.Context())
				require.NoError(err)
				require.Len(report.Groups, 1)
				survivor := report.Groups[0].Messages[report.Groups[0].Survivor]
				assert.Equal(sentID, survivor.ID)
				assert.False(survivor.IsDraft)
				assert.True(survivor.IsSentCopy())
			})
		}
	})

	t.Run("content-hash pass does not let all-draft message-id survivor displace received orphan", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		f := storetest.New(t)

		const mid = "draft-group-mid@example.test"
		raw := []byte("Message-ID: <" + mid + ">\r\nFrom: alice@example.test\r\nTo: bob@example.test\r\nSubject: Shared MIME\r\n\r\nBody\r\n")

		draft1ID := addMessage(t, f.Store, f.Source, "draft-1", mid, false)
		linkLabel(t, f.Store, f.Source.ID, draft1ID, "Drafts", "Drafts", "user")
		require.NoError(f.Store.UpsertMessageRaw(draft1ID, raw))

		draft2ID := addMessage(t, f.Store, f.Source, "draft-2", mid, false)
		linkLabel(t, f.Store, f.Source.ID, draft2ID, "Drafts", "Drafts", "user")
		require.NoError(f.Store.UpsertMessageRaw(draft2ID, raw))

		receivedOrphanID := addMessage(t, f.Store, f.Source, "received-orphan", "", false)
		linkLabel(t, f.Store, f.Source.ID, receivedOrphanID, "INBOX", "INBOX", "user")
		require.NoError(f.Store.UpsertMessageRaw(receivedOrphanID, raw))

		engine := dedup.NewEngine(f.Store, dedup.Config{
			AccountSourceIDs:    []int64{f.Source.ID},
			ContentHashFallback: true,
		}, nil)
		report, err := engine.Scan(t.Context())
		require.NoError(err)
		require.Len(report.Groups, 1, "conflicting content-hash group must be skipped")
		assert.Equal("message-id", report.Groups[0].KeyType)
		for _, m := range report.Groups[0].Messages {
			assert.NotEqual(receivedOrphanID, m.ID)
		}

		// After backfill populates the missing Message-ID, rescanning joins all
		// three into one group with the received copy as survivor.
		_, err = engine.Execute(t.Context(), report, "draft-orphan-conflict")
		require.ErrorIs(err, dedup.ErrPlanChangedAfterRFC822Backfill)
		assertSoftDeleted(t, f.Store, receivedOrphanID, false)

		rescan, err := engine.Scan(t.Context())
		require.NoError(err)
		require.Len(rescan.Groups, 1)
		assert.Equal(receivedOrphanID, rescan.Groups[0].Messages[rescan.Groups[0].Survivor].ID)
	})
}
