package store

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// openBenchStore opens an empty archive on PostgreSQL when MSGVAULT_TEST_DB names one, otherwise on SQLite.
func openBenchStore(b *testing.B) *Store {
	b.Helper()
	var st *Store
	if testDB := os.Getenv("MSGVAULT_TEST_DB"); IsPostgresURL(testDB) {
		st = newUninitializedPGStoreInternal(b, testDB)
	} else {
		var err error
		st, err = OpenForTest(b.Context(), filepath.Join(b.TempDir(), "bench.db"))
		require.NoError(b, err)
		b.Cleanup(func() { require.NoError(b, st.Close()) })
	}
	require.NoError(b, st.InitSchema())
	return st
}

// newUnrelatedRowsBenchStore opens an empty archive and seeds messages into one conversation.
func newUnrelatedRowsBenchStore(b *testing.B, messages int) (*Store, *Source, int64) {
	b.Helper()
	st := openBenchStore(b)
	source, err := st.GetOrCreateSource("imap", "bench@example.com")
	require.NoError(b, err)
	conversation, err := st.EnsureConversationWithType(source.ID, "bench", "email_thread", "")
	require.NoError(b, err)
	execBenchSeed(b, st, `WITH RECURSIVE ids(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM ids WHERE n < ?)
		INSERT INTO messages (source_id, conversation_id, source_message_id, message_type)
		SELECT ?, ?, 'seed-' || n, 'email' FROM ids`, messages, source.ID, conversation)
	return st, source, conversation
}

// execBenchSeed runs one bulk statement without PostgreSQL's pool-wide statement timeout.
func execBenchSeed(b *testing.B, st *Store, statement string, args ...any) {
	b.Helper()
	require.NoError(b, st.runMaintenance(b.Context(), func(ctx context.Context, tx *loggedTx) error {
		_, err := tx.ExecContext(ctx, statement, args...)
		return err
	}))
}

// analyzeBenchSeed supplies the statistics that autovacuum normally maintains.
// SQLite stays without statistics, as in an archive that has never been analyzed.
func analyzeBenchSeed(b *testing.B, st *Store) {
	b.Helper()
	if st.IsPostgreSQL() {
		execBenchSeed(b, st, `ANALYZE`)
	}
}

// BenchmarkDeleteMessagesUnrelatedMemberships deletes 200 messages while unrelated IMAP memberships grow.
func BenchmarkDeleteMessagesUnrelatedMemberships(b *testing.B) {
	const batchSize = 200
	for _, memberships := range []int{10000, 200000} {
		b.Run(fmt.Sprintf("memberships=%d", memberships), func(b *testing.B) {
			st, source, conversation := newUnrelatedRowsBenchStore(b, memberships)
			const addMemberships = `INSERT INTO imap_message_memberships (source_id, mailbox, uidvalidity, uid, message_id)
				SELECT source_id, 'INBOX', 1, id, id FROM messages`
			execBenchSeed(b, st, addMemberships)
			analyzeBenchSeed(b, st)
			iteration := 0
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				iteration++
				batch := fmt.Sprintf("batch-%d", iteration)
				execBenchSeed(b, st, `WITH RECURSIVE ids(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM ids WHERE n < ?)
					INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, deleted_at, delete_batch_id)
					SELECT ?, ?, ? || '-' || n, 'email', CURRENT_TIMESTAMP, ? FROM ids`, batchSize, source.ID, conversation, batch, batch)
				execBenchSeed(b, st, addMemberships+` WHERE delete_batch_id = ?`, batch)
				b.StartTimer()
				deleted, err := st.DeleteDedupedBatchContext(b.Context(), batch)
				b.StopTimer()
				require.NoError(b, err)
				require.EqualValues(b, batchSize, deleted)
				b.StartTimer()
			}
		})
	}
}

// BenchmarkPersonLoopConversationsUnrelatedMail finds the 20 conversations of one person while other people's mail grows.
func BenchmarkPersonLoopConversationsUnrelatedMail(b *testing.B) {
	const own, senders = 20, 1000
	for _, unrelated := range []int{10000, 100000} {
		b.Run(fmt.Sprintf("unrelated=%d", unrelated), func(b *testing.B) {
			st := openBenchStore(b)
			source, err := st.GetOrCreateSource("imap", "bench@example.com")
			require.NoError(b, err)
			owner, err := st.EnsureParticipant("person@example.com", "Person", "example.com")
			require.NoError(b, err)
			person, _, err := st.CreatePersonFromParticipant(owner)
			require.NoError(b, err)
			execBenchSeed(b, st, `WITH RECURSIVE ids(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM ids WHERE n < ?)
				INSERT INTO participants (email_address, domain) SELECT 'other' || n || '@example.com', 'example.com' FROM ids`, senders)
			execBenchSeed(b, st, `WITH RECURSIVE ids(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM ids WHERE n < ?)
				INSERT INTO conversations (source_id, source_conversation_id, conversation_type)
				SELECT ?, 'thread-' || n, 'email_thread' FROM ids`, unrelated+own, source.ID)
			execBenchSeed(b, st, `INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, sender_id, sent_at)
				SELECT source_id, id, source_conversation_id, 'email', (SELECT MIN(id) FROM participants WHERE id > `+bigintParam+`) + id % `+bigintParam+`, '2026-01-01 00:00:00'
				FROM conversations`, owner, senders)
			execBenchSeed(b, st, `UPDATE messages SET sender_id = ? WHERE id < (SELECT MIN(id) FROM messages) + `+bigintParam, owner, own)
			execBenchSeed(b, st, `INSERT INTO message_recipients (message_id, participant_id, recipient_type)
				SELECT id, sender_id, 'from' FROM messages`)
			analyzeBenchSeed(b, st)
			b.ReportAllocs()
			for b.Loop() {
				heads, err := st.loopConversationHeads(b.Context(), LoopQuery{PersonID: person.ID, EvidenceVersion: 1})
				require.NoError(b, err)
				require.Len(b, heads, own)
			}
		})
	}
}

// BenchmarkMergeParticipantsUnrelatedReactions merges a participant with 200 reactions while other people's reactions grow.
func BenchmarkMergeParticipantsUnrelatedReactions(b *testing.B) {
	const people, moved = 1000, 200
	for _, reactions := range []int{10000, 200000} {
		b.Run(fmt.Sprintf("reactions=%d", reactions), func(b *testing.B) {
			st, _, _ := newUnrelatedRowsBenchStore(b, reactions)
			execBenchSeed(b, st, `WITH RECURSIVE ids(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM ids WHERE n < ?)
				INSERT INTO participants (email_address) SELECT 'person-' || n || '@example.com' FROM ids`, people)
			execBenchSeed(b, st, `INSERT INTO reactions (message_id, participant_id, reaction_type, reaction_value)
				SELECT id, (SELECT MAX(id) FROM participants) - id % ?, 'emoji', 'x' FROM messages`, people)
			analyzeBenchSeed(b, st)
			iteration := 0
			b.ReportAllocs()
			for b.Loop() {
				b.StopTimer()
				iteration++
				var ids [2]int64
				for i, side := range []string{"loser", "winner"} {
					require.NoError(b, st.db.QueryRowContext(b.Context(), `INSERT INTO participants (email_address) VALUES (?) RETURNING id`,
						fmt.Sprintf("%s-%d@example.com", side, iteration)).Scan(&ids[i]))
				}
				loser, winner := ids[0], ids[1]
				execBenchSeed(b, st, `INSERT INTO reactions (message_id, participant_id, reaction_type, reaction_value)
					SELECT id, ?, 'emoji', 'x' FROM messages ORDER BY id LIMIT ?`, loser, moved)
				b.StartTimer()
				err := st.MergeParticipants(loser, winner)
				b.StopTimer()
				require.NoError(b, err)
				result, err := st.db.ExecContext(b.Context(), `DELETE FROM reactions WHERE participant_id = ?`, winner)
				require.NoError(b, err)
				count, err := result.RowsAffected()
				require.NoError(b, err)
				require.EqualValues(b, moved, count)
				b.StartTimer()
			}
		})
	}
}

// BenchmarkVisualCleanupPageUnrelatedPublications checks the last page of 250 publications while the pages before it grow.
// A token scan can stop early for publications near the start of the table, so the first page would hide its cost.
func BenchmarkVisualCleanupPageUnrelatedPublications(b *testing.B) {
	hash := strings.Repeat("a", 64)
	for _, publications := range []int{1000, 10000} {
		b.Run(fmt.Sprintf("publications=%d", publications), func(b *testing.B) {
			st, _, _ := newUnrelatedRowsBenchStore(b, publications)
			generation, err := st.EnsureVisualGeneration(b.Context(), VisualGenerationSpec{
				Fingerprint: "bench", Model: "voyage-multimodal-3.5", Dimension: 1024,
			})
			require.NoError(b, err)
			execBenchSeed(b, st, `INSERT INTO attachments (message_id, filename, mime_type, storage_path, content_hash, size, attachment_role, role_source, source_part_key)
				SELECT id, 'image.png', 'image/png', ?, ?, 10, 'standalone', 'importer_semantics', 'part:1' FROM messages`, hash[:2]+"/"+hash, hash)
			execBenchSeed(b, st, `INSERT INTO visual_publications (generation_id, message_id, blob_hash, media_input_key, attachment_role, role_source, current_vector_token, published_revision, state)
				SELECT ?, id, ?, 'original', 'standalone', 'importer_semantics', 'token-' || id, 'revision', 'current' FROM messages`, generation.ID, hash)
			analyzeBenchSeed(b, st)
			owner := VisualOwner{BlobHash: hash, MediaInputKey: "original"}
			require.NoError(b, st.db.QueryRowContext(b.Context(), `SELECT MAX(message_id) FROM visual_publications`).Scan(&owner.MessageID))
			last := VisualPolicyCleanupCursor{GenerationID: generation.ID, Owner: owner}
			before := last
			before.Owner.MessageID -= 250
			b.ReportAllocs()
			for b.Loop() {
				page, err := st.RevokeIneligibleVisualTokens(b.Context(), nil, before)
				require.NoError(b, err)
				require.Empty(b, page.Tokens)
				require.Equal(b, last, page.After)
			}
		})
	}
}

// BenchmarkListDeferredAttachmentRepairs runs the lookup every Gmail sync starts with while the account and its recorded repairs grow.
func BenchmarkListDeferredAttachmentRepairs(b *testing.B) {
	for _, messages := range []int{100000, 400000} {
		b.Run(fmt.Sprintf("messages=%d", messages), func(b *testing.B) {
			st, source, _ := newUnrelatedRowsBenchStore(b, messages)
			run, err := st.StartSyncContext(b.Context(), source.ID, "full")
			require.NoError(b, err)
			recorded := 0
			for _, repairs := range []int{0, 300, 20000} {
				execBenchSeed(b, st, `INSERT INTO sync_run_items (sync_run_id, source_message_id, phase, status, error_kind, error_message)
					SELECT CAST(? AS BIGINT), source_message_id, 'attachment_repair', 'skipped', 'attachment_inconclusive', 'MIME decoder v1'
					FROM messages ORDER BY id LIMIT ? OFFSET ?`, run, repairs-recorded, recorded)
				recorded = repairs
				analyzeBenchSeed(b, st)
				b.Run(fmt.Sprintf("repairs=%d", repairs), func(b *testing.B) {
					b.ReportAllocs()
					for b.Loop() {
						found, err := st.ListDeferredAttachmentRepairsContext(b.Context(), source.ID)
						require.NoError(b, err)
						require.Len(b, found, repairs)
					}
				})
			}
		})
	}
}
