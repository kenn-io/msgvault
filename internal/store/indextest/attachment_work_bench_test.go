//go:build cgo

package indextest

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/filenamediscovery"
	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/docbank"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func BenchmarkAttachmentProcessingBacklog(b *testing.B) {
	st, _, _ := seedDocumentSearchBenchStore(b, 1000)
	repo := docbank.New(st)
	ctx := b.Context()
	for i := 1; i <= 50; i++ {
		hash := fmt.Sprintf("%064x", i)
		row := docbank.DocbankAttachmentProcessing{ContentHash: hash, Fingerprint: "fp", Outcome: "extracted", JobID: hash}
		var due time.Time
		if i <= 25 {
			row.Outcome = "requested"
			due = time.Now().Add(-time.Minute)
		}
		require.NoError(b, repo.RecordDocbankAttachmentProcessing(ctx, "attachments", row, due))
	}
	for b.Loop() {
		files, err := repo.DocbankAttachmentsToProcess(ctx, "attachments", "fp", 20)
		require.NoError(b, err)
		require.Len(b, files, 20)
	}
}

func BenchmarkFilenameDiscoveryFullBatch(b *testing.B) {
	st, _, _ := seedDocumentSearchBenchStore(b, 500)
	ctx := b.Context()
	storetest.FilenameReady(b, st)
	for b.Loop() {
		b.StopTimer()
		_, err := st.DB().ExecContext(ctx, `UPDATE attachments SET filename=CASE filename WHEN 'report.pdf' THEN 'updated.pdf' ELSE 'report.pdf' END`)
		require.NoError(b, err)
		b.StartTimer()
		batch, err := st.FilenameDiscoveryBatchContext(ctx)
		require.NoError(b, err)
		require.Equal(b, 500, batch.Processed)
	}
}

func BenchmarkFilenameCandidatesDense(b *testing.B) {
	st, _, _ := seedDocumentSearchBenchStore(b, 601)
	ctx := b.Context()
	_, err := st.DB().ExecContext(ctx, `UPDATE attachments SET filename='report.pdf'`)
	require.NoError(b, err)
	storetest.FilenameReady(b, st)
	q, err := filenamediscovery.ParseQuery("report.pdf")
	require.NoError(b, err)
	for b.Loop() {
		set, err := st.FilenameCandidatesContext(ctx, q, store.FilenameSuggestionScope{})
		require.NoError(b, err)
		require.Len(b, set.IDs, 500)
		require.Equal(b, 2048, set.PostingRows)
	}
}

func BenchmarkFilenamePersonProvenance(b *testing.B) {
	st, _, _ := seedDocumentSearchBenchStore(b, 64)
	ctx := b.Context()
	_, err := st.DB().ExecContext(ctx, `INSERT INTO participants(email_address)
 SELECT 'member' || id || '@example.test' FROM messages;
 INSERT INTO message_recipients(message_id,participant_id,recipient_type,email_address)
 SELECT m.id,p.id,'to',p.email_address FROM messages m CROSS JOIN participants p WHERE p.email_address LIKE 'member%@example.test'`)
	require.NoError(b, err)
	var ids, members []int64
	rows, err := st.DB().QueryContext(ctx, `SELECT id FROM participants WHERE email_address LIKE 'member%@example.test' ORDER BY id`)
	require.NoError(b, err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var member int64
		require.NoError(b, rows.Scan(&member))
		members = append(members, member)
		ids = append(ids, int64(len(members)))
	}
	require.NoError(b, rows.Err())
	require.Len(b, members, 64)
	scope := store.FilenameSuggestionScope{Person: &personscope.Scope{ParticipantIDs: members, Directions: []personscope.Direction{personscope.ToPerson}}}
	for b.Loop() {
		results, err := st.FilenameSuggestionRowsContext(ctx, ids, scope)
		require.NoError(b, err)
		require.Len(b, results, 64)
	}
}
