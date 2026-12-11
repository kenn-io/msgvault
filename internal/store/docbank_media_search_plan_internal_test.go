//go:build cgo

package store

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
)

func TestDocumentSearchPersonScopeUsesMessageAndDeliveryPK(t *testing.T) {
	dbtest.SkipIfPostgres(t, "SQLite query plan")
	s, err := OpenForTest(t.Context(), filepath.Join(t.TempDir(), "plan.db"))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, s.Close()) })
	require.NoError(t, s.InitSchema())

	ctx := t.Context()
	src, err := s.GetOrCreateSource("gmail", "plan@example.com")
	require.NoError(t, err)
	conv, err := s.EnsureConversationWithType(src.ID, "plan-conv", "email_thread", "Plan")
	require.NoError(t, err)
	person, err := s.EnsureParticipant("plan@example.com", "Plan", "example.com")
	require.NoError(t, err)
	other, err := s.EnsureParticipant("other@example.com", "Other", "example.com")
	require.NoError(t, err)
	for i := 1; i <= 50; i++ {
		sender := other
		if i <= 3 {
			sender = person
		}
		mid, err := s.UpsertMessage(&Message{
			SourceID: src.ID, ConversationID: conv, SourceMessageID: fmt.Sprintf("m-%d", i),
			MessageType: "email", SenderID: sql.NullInt64{Int64: sender, Valid: true},
		})
		require.NoError(t, err)
		hash := fmt.Sprintf("%064x", i)
		require.NoError(t, s.UpsertAttachmentRecord(ctx, mid, AttachmentWrite{
			ContentHash: hash, Filename: fmt.Sprintf("doc-%d.pdf", i), StoragePath: hash[:2] + "/" + hash, State: "stored",
		}))
		require.NoError(t, s.RecordDocbankAttachment(ctx, "attachments", DocbankAttachmentDelivery{
			ContentHash: hash, MIMEType: "application/pdf",
		}, DocbankAttachmentRef{NodeID: int64(i), VersionID: fmt.Sprintf("00000000-0000-4000-8000-%012x", i)}, ""))
	}
	_, err = s.db.ExecContext(ctx, `ANALYZE`)
	require.NoError(t, err)

	scope := &personscope.Scope{
		ParticipantIDs: []int64{person},
		Directions:     []personscope.Direction{personscope.FromPerson},
	}
	query, args := s.documentSearchVersionsQuery("attachments", scope)
	joined := dbtest.ExplainQueryPlan(t, s.db.DB, s.Rebind(query), args...)
	assert.Contains(t, joined, "MATERIALIZE scoped_messages", "person-scoped search must filter messages first:\n%s", joined)
	assert.Contains(t, joined, "SEARCH a USING INDEX idx_attachments_message", "person-scoped search must join attachments by message_id:\n%s", joined)
	assert.Contains(t, joined, "SEARCH d USING INDEX", "person-scoped search must look up deliveries by index:\n%s", joined)
	assert.NotContains(t, joined, "SCAN d", "person-scoped search must not scan all deliveries:\n%s", joined)
}
