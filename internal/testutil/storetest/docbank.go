package storetest

import (
	"fmt"
	"go.kenn.io/msgvault/internal/docbankmedia"
	"go.kenn.io/msgvault/internal/store"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// DocumentAttachment describes a mirrored attachment for a search fixture.
type DocumentAttachment struct {
	MIMEType  string
	VersionID string
}

// SeedDocumentAttachments inserts mirrored attachments in one transaction.
func (f *Fixture) SeedDocumentAttachments(messageID int64, documents []DocumentAttachment) {
	f.T.Helper()
	tx, err := f.Store.DB().BeginTx(f.T.Context(), nil)
	require.NoError(f.T, err)
	defer func() { _ = tx.Rollback() }()
	for i, document := range documents {
		hash := fmt.Sprintf("%064x", 0xabcdef+i)
		_, err := tx.ExecContext(f.T.Context(), f.Store.Rebind(`INSERT INTO attachments(message_id,filename,content_hash,storage_path,attachment_state) VALUES (?,'file',?,?,'stored')`), messageID, strings.ToUpper(hash), hash[:2]+"/"+hash)
		require.NoError(f.T, err)
		_, err = tx.ExecContext(f.T.Context(), f.Store.Rebind(`INSERT INTO docbank_attachment_deliveries(destination_key,content_hash,upload_name,mime_type,state,node_id,version_id,endpoint,folder) VALUES ('attachments',?,'file',?,'delivered',7,?,'','')`), hash, document.MIMEType, document.VersionID)
		require.NoError(f.T, err)
	}
	require.NoError(f.T, tx.Commit())
}

// MirroredPDF records one delivered PDF and returns the matching Docbank hit.
func MirroredPDF(t *testing.T, st *store.Store, destination string, messageIDs ...int64) *docbankmedia.SearchReport {
	t.Helper()
	hash := strings.Repeat("a", 64)
	for _, mid := range messageIDs {
		require.NoError(t, st.UpsertAttachmentRecord(t.Context(), mid, store.AttachmentWrite{ContentHash: hash, Filename: "report.pdf", StoragePath: "aa/" + hash, State: "stored"}))
	}
	require.NoError(t, st.RecordDocbankAttachment(t.Context(), destination, store.DocbankAttachmentDelivery{ContentHash: hash, MIMEType: "application/pdf"}, store.DocbankAttachmentRef{NodeID: 7, VersionID: "00000000-0000-4000-8000-000000000001"}, ""))
	return &docbankmedia.SearchReport{RequestedMode: "lexical", ActualMode: "lexical", Coverage: docbankmedia.SearchCoverage{State: "unknown"}, Results: []docbankmedia.SearchHit{{VaultUID: "00000000-0000-4000-8000-000000000010", NodeID: 7, ContentVersionID: "00000000-0000-4000-8000-000000000001", Rank: 1, Excerpt: "quartz in the PDF", Evidence: []docbankmedia.SearchEvidence{{Kind: "rendition_segment", BuildID: "build", SegmentID: "segment"}}}}}
}
