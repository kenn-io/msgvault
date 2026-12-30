//go:build cgo

package indextest

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/personscope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/docbank"
)

func seedDocumentSearchBenchStore(b *testing.B, count int) (*store.Store, int64, []string) {
	b.Helper()
	st, err := store.Open(filepath.Join(b.TempDir(), "bench.db"))
	require.NoError(b, err)
	b.Cleanup(func() { require.NoError(b, st.Close()) })
	require.NoError(b, st.InitSchema())

	ctx := b.Context()
	src, err := st.GetOrCreateSource("gmail", "bench@example.com")
	require.NoError(b, err)
	convID, err := st.EnsureConversationWithType(src.ID, "bench-conv", "email_thread", "Bench")
	require.NoError(b, err)
	smallPerson, err := st.EnsureParticipant("small@example.com", "Small", "example.com")
	require.NoError(b, err)
	otherPerson, err := st.EnsureParticipant("other@example.com", "Other", "example.com")
	require.NoError(b, err)

	_, err = st.DB().ExecContext(ctx, fmt.Sprintf(`
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d)
		INSERT INTO messages (id, source_id, source_message_id, conversation_id, subject, snippet, sent_at, sender_id, size_estimate, message_type)
		SELECT i, %d, 'msg-' || i, %d, 'Subj ' || i, 'Snip', datetime(1700000000 + i, 'unixepoch'),
		       CASE WHEN i <= 20 THEN %d ELSE %d END, 1024, 'email'
		FROM n`, count, src.ID, convID, smallPerson, otherPerson))
	require.NoError(b, err)

	_, err = st.DB().ExecContext(ctx, fmt.Sprintf(`
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d)
		INSERT INTO attachments (message_id, filename, mime_type, size, content_hash, storage_path, attachment_state)
		SELECT i, 'doc-' || i || '.pdf', 'application/pdf', 4096,
		       printf('%%064x', i),
		       substr(printf('%%064x', i), 1, 2) || '/' || printf('%%064x', i),
		       'stored'
		FROM n`, count))
	require.NoError(b, err)

	_, err = st.DB().ExecContext(ctx, fmt.Sprintf(`
		WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < %d)
		INSERT INTO docbank_attachment_deliveries (
			destination_key, content_hash, upload_name, mime_type, state, node_id, version_id, endpoint, folder
		)
		SELECT 'attachments', printf('%%064x', i), 'doc-' || i || '.pdf', 'application/pdf', 'delivered',
		       i, printf('00000000-0000-4000-8000-%%012x', i), 'http://127.0.0.1:8080', '/msgvault'
		FROM n`, count))
	require.NoError(b, err)

	_, err = st.DB().ExecContext(ctx, `ANALYZE`)
	require.NoError(b, err)

	sample := make([]string, 0, min(count, 100))
	for i := 1; i <= min(count, 100); i++ {
		sample = append(sample, fmt.Sprintf("00000000-0000-4000-8000-%012x", i))
	}
	return st, smallPerson, sample
}

func BenchmarkDocumentSearch(b *testing.B) {
	for _, count := range []int{5000, 25000, 100000} {
		b.Run(fmt.Sprintf("attachments=%d", count), func(b *testing.B) {
			st, smallPerson, sample := seedDocumentSearchBenchStore(b, count)
			repo := docbank.New(st)
			scope := &personscope.Scope{
				ParticipantIDs: []int64{smallPerson},
				Directions:     []personscope.Direction{personscope.FromPerson},
			}
			b.Run("HasVisible", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					has, err := repo.HasVisibleDocumentSearchVersion(b.Context(), "attachments")
					require.NoError(b, err)
					require.True(b, has)
				}
			})
			b.Run("Versions_Unscoped", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					ids, err := repo.DocumentSearchVersions(b.Context(), "attachments", nil)
					require.NoError(b, err)
					require.Len(b, ids, count)
				}
			})
			b.Run("Versions_SmallPerson", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					ids, err := repo.DocumentSearchVersions(b.Context(), "attachments", scope)
					require.NoError(b, err)
					require.Len(b, ids, 20)
				}
			})
			b.Run("Occurrences_20Hits", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					occ, err := repo.DocumentSearchOccurrences(b.Context(), "attachments", nil, sample[:20], 20)
					require.NoError(b, err)
					require.Len(b, occ, 20)
				}
			})
			b.Run("Occurrences_100Hits", func(b *testing.B) {
				b.ReportAllocs()
				for b.Loop() {
					occ, err := repo.DocumentSearchOccurrences(b.Context(), "attachments", nil, sample, 20)
					require.NoError(b, err)
					require.Len(b, occ, 100)
				}
			})
		})
	}
}
