package mediafixture

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/docbankmedia"
	"go.kenn.io/msgvault/internal/mediadelivery"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/docbank"
	"go.kenn.io/msgvault/internal/store/docbank/ledger"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

type BeeperAudio struct {
	MessageID, AttachmentID int64
	SourceMessageID, Hash   string
	Raw                     []byte
}

func NewBeeperMedia(t *testing.T) *storetest.Fixture {
	t.Helper()
	f := storetest.New(t)
	_, err := f.Store.DB().ExecContext(t.Context(), f.Store.Rebind(
		`UPDATE sources SET source_type = 'beeper', identifier = ? WHERE id = ?`), "signal", f.Source.ID)
	require.NoError(t, err)
	// A Beeper importer classifies each room; an unclassified chat room stays
	// out of default search.
	_, err = f.Store.RefreshConversationPolicy(t.Context(), []int64{f.ConvID}, time.Now())
	require.NoError(t, err)
	return f
}

// AddBeeperAudio writes a voice note, its raw message and its attachment record.
func AddBeeperAudio(t *testing.T, st *store.Store, sourceID, conversationID int64, sourceMessageID, hash string) BeeperAudio {
	t.Helper()
	messageID, err := st.UpsertMessage(&store.Message{ConversationID: conversationID, SourceID: sourceID,
		SourceMessageID: sourceMessageID, MessageType: "beeper", SizeEstimate: 100})
	require.NoError(t, err)
	raw := []byte(fmt.Sprintf(`{"id":%q,"attachments":[{"id":"mxc://audio/%s"}]}`, sourceMessageID, sourceMessageID))
	require.NoError(t, st.UpsertMessageRawWithFormat(messageID, raw, "beeper_json"))
	require.NoError(t, st.UpsertAttachmentRecord(t.Context(), messageID, store.AttachmentWrite{
		Filename: "voice.wav", MIMEType: "audio/wav", StoragePath: hash[:2] + "/" + hash,
		ContentHash: hash, Size: 44, SourceAttachmentID: "beeper:mxc://audio/" + sourceMessageID,
		SourcePartKey: "beeper:mxc://audio/" + sourceMessageID, MediaType: "voice_note",
		State: attachmentpolicy.StateStored, Role: store.AttachmentRoleStandalone,
		RoleSource: store.AttachmentRoleSourceImporterSemantics,
	}))
	var attachmentID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT id FROM attachments WHERE message_id = ? AND content_hash = ?`), messageID, hash).Scan(&attachmentID))
	return BeeperAudio{MessageID: messageID, AttachmentID: attachmentID, SourceMessageID: sourceMessageID, Hash: hash, Raw: raw}
}

func (a BeeperAudio) Mapping(destination, revision, processingKey string) mediadelivery.Mapping {
	transcript := ""
	if processingKey != "" {
		transcript = strings.Repeat("b", 64)
	}
	return mediadelivery.Mapping{
		DestinationKey: destination, OccurrenceRef: "msgvault:" + a.SourceMessageID, Revision: revision,
		SourceType: "beeper", SourceIdentifier: "signal", SourceConversationID: "default-thread",
		SourceMessageID: a.SourceMessageID, SourceAttachmentID: "beeper:mxc://audio/" + a.SourceMessageID,
		SourcePartKey: "beeper:mxc://audio/" + a.SourceMessageID, MessageID: a.MessageID,
		AttachmentID: a.AttachmentID, SourceSHA256: a.Hash, ByteLength: 44,
		RawHash: DigestString(string(a.Raw)), TranscriptSHA256: transcript,
		OccurrenceJSON: `{"ref":"msgvault:` + a.SourceMessageID + `","revision":"` + revision + `"}`,
		Filename:       "voice.wav", MIMEType: "audio/wav", ProcessingKey: processingKey,
		ProcessingProvider: "beeper", ProcessingProfile: "supplied-transcript",
	}
}

func RetainOperation(mapping mediadelivery.Mapping) mediadelivery.Operation {
	return mediadelivery.Operation{Kind: mediadelivery.OperationRetain, DestinationKey: mapping.DestinationKey,
		OccurrenceRef: mapping.OccurrenceRef, Revision: mapping.Revision}
}

// RetainAudio records a mapping and applies an accepted retention receipt.
func RetainAudio(t *testing.T, st *store.Store, mapping mediadelivery.Mapping, occurrenceID string) {
	t.Helper()
	repo := docbank.New(st)
	require.NoError(t, repo.ReconcileBeeperMediaMapping(t.Context(), mapping))
	prepared, err := repo.PrepareBeeperMediaOperation(t.Context(), RetainOperation(mapping))
	require.NoError(t, err)
	applied, err := repo.FinishBeeperMediaOperation(t.Context(), prepared, mediadelivery.Result{
		VaultUID: "vault", DocbankSourceID: "source-" + mapping.SourceSHA256[:4], SourceVersionID: "version",
		ContentVersionID: "content", DocbankOccurrenceID: occurrenceID, CoverageState: "unprocessed",
	})
	require.NoError(t, err)
	require.True(t, applied)
}

func DigestString(content string) string {
	digest := sha256.Sum256([]byte(content))
	return hex.EncodeToString(digest[:])
}

// MirroredPDF records one delivered PDF and returns the matching Docbank hit.
func MirroredPDF(t *testing.T, st *store.Store, destination string, messageIDs ...int64) *docbankmedia.SearchReport {
	t.Helper()
	hash := strings.Repeat("a", 64)
	for _, mid := range messageIDs {
		require.NoError(t, st.UpsertAttachmentRecord(t.Context(), mid, store.AttachmentWrite{ContentHash: hash, Filename: "report.pdf", StoragePath: "aa/" + hash, State: "stored"}))
	}
	require.NoError(t, docbank.New(st).RecordDocbankAttachment(t.Context(), destination, docbank.DocbankAttachmentDelivery{ContentHash: hash, MIMEType: "application/pdf"}, ledger.DocbankAttachmentRef{NodeID: 7, VersionID: "00000000-0000-4000-8000-000000000001"}, ""))
	return &docbankmedia.SearchReport{RequestedMode: "lexical", ActualMode: "lexical", Coverage: docbankmedia.SearchCoverage{State: "unknown"}, Results: []docbankmedia.SearchHit{{VaultUID: "00000000-0000-4000-8000-000000000010", NodeID: 7, ContentVersionID: "00000000-0000-4000-8000-000000000001", Rank: 1, Excerpt: "quartz in the PDF", Evidence: []docbankmedia.SearchEvidence{{Kind: "rendition_segment", BuildID: "build", SegmentID: "segment"}}}}}
}
