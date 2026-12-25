package conversationtest

import (
	"database/sql"
	"fmt"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
)

func seedBenchmarkRoom(b *testing.B, settings conversationpolicy.Settings, historyMessages int) (*store.Store, int64, int64, time.Time) {
	b.Helper()
	s, err := store.OpenForTest(b.Context(), filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { _ = s.Close() })
	if err := s.InitSchemaContext(b.Context()); err != nil {
		b.Fatal(err)
	}
	now := time.Date(2026, 12, 1, 12, 0, 0, 0, time.UTC)
	if _, err := s.ConfigureConversationPolicy(b.Context(), settings, now); err != nil {
		b.Fatal(err)
	}
	src, err := s.GetOrCreateSource("slack", "T0BENCH:UOWNER")
	if err != nil {
		b.Fatal(err)
	}
	room, err := s.EnsureConversationWithType(src.ID, "C_LARGE", "channel", "Large")
	if err != nil {
		b.Fatal(err)
	}
	ownerP, err := s.EnsureParticipantByIdentifierContext(b.Context(), "slack", "T0BENCH:UOWNER", "Owner")
	if err != nil {
		b.Fatal(err)
	}
	peerP, err := s.EnsureParticipant("peer@example.test", "Peer", "example.test")
	if err != nil {
		b.Fatal(err)
	}
	tx, err := s.DB().BeginTx(b.Context(), nil)
	if err != nil {
		b.Fatal(err)
	}
	stmt, err := tx.PrepareContext(b.Context(), s.Rebind(`INSERT INTO messages (source_id, source_message_id, conversation_id, sender_id, message_type, sent_at, source_is_from_me) VALUES (?, ?, ?, ?, 'slack', ?, ?)`))
	if err != nil {
		_ = tx.Rollback()
		b.Fatal(err)
	}
	defer func() { _ = stmt.Close() }()
	base := now.Add(-365 * 24 * time.Hour)
	for i := range historyMessages {
		sender := peerP
		fromMe := false
		if i%50 == 0 {
			sender = ownerP
			fromMe = true
		}
		if _, err := stmt.ExecContext(b.Context(), src.ID, fmt.Sprintf("hist-%d", i), room, sender, base.Add(time.Duration(i)*time.Second), fromMe); err != nil {
			_ = tx.Rollback()
			b.Fatal(err)
		}
	}
	if err := stmt.Close(); err != nil {
		_ = tx.Rollback()
		b.Fatal(err)
	}
	if err := tx.Commit(); err != nil {
		b.Fatal(err)
	}
	if _, err := s.RefreshConversationPolicy(b.Context(), []int64{room}, now); err != nil {
		b.Fatal(err)
	}
	// The owner's participant was created after the policy was configured.
	// Apply that identity change now so no timed refresh reconfigures the
	// archive.
	if _, err := s.RefreshConversationPolicyIfNeeded(b.Context(), []int64{room}, now); err != nil {
		b.Fatal(err)
	}
	return s, src.ID, room, now
}

// benchmarkActiveRoomRefresh appends one own message per iteration and
// refreshes the room. With full set it rescans the whole room each time;
// otherwise it follows the incremental hint the append leaves, as syncs do.
func benchmarkActiveRoomRefresh(b *testing.B, settings conversationpolicy.Settings, full bool) {
	b.Helper()
	s, srcID, room, now := seedBenchmarkRoom(b, settings, 5000)
	refresh := s.RefreshConversationPolicyIfNeeded
	if full {
		refresh = s.RefreshConversationPolicy
	}
	b.ReportAllocs()
	b.ResetTimer()
	for i := range b.N {
		msgAt := now.Add(time.Duration(i+1) * time.Second)
		if _, err := s.UpsertMessage(&store.Message{
			SourceID:        srcID,
			ConversationID:  room,
			SourceMessageID: fmt.Sprintf("live-%d", i),
			MessageType:     "slack",
			SentAt:          sql.NullTime{Time: msgAt, Valid: true},
			IsFromMe:        true,
		}); err != nil {
			b.Fatal(err)
		}
		if _, err := refresh(b.Context(), []int64{room}, msgAt); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRefreshConversationPolicyIncrementalActiveRoom(b *testing.B) {
	benchmarkActiveRoomRefresh(b, conversationpolicy.RecommendedSettings(), false)
}

func BenchmarkRefreshConversationPolicyDefaultLimit(b *testing.B) {
	benchmarkActiveRoomRefresh(b, conversationpolicy.DefaultSettings(), false)
}

func BenchmarkRefreshConversationPolicyFullRescanActiveRoom(b *testing.B) {
	benchmarkActiveRoomRefresh(b, conversationpolicy.RecommendedSettings(), true)
}

func BenchmarkConversationPolicyUnrelatedDirtyContacts(b *testing.B) {
	ctx := b.Context()
	s, sourceID, _, _ := seedBenchmarkRoom(b, conversationpolicy.DefaultSettings(), 0)
	_, err := s.DB().ExecContext(ctx, `
		WITH RECURSIVE contacts(n) AS (SELECT 1 UNION ALL SELECT n+1 FROM contacts WHERE n < 256)
		INSERT INTO persons(vcard_uid, display_name) SELECT 'contact-' || n, 'Contact ' || n FROM contacts;
		INSERT INTO person_contact_state(person_id, dirty_at) SELECT id, CURRENT_TIMESTAMP FROM persons`)
	require.NoError(b, err)
	require.NoError(b, s.RefreshDirectoryProjectionContext(ctx))
	require.NoError(b, s.SetConversationPolicyOverride(ctx, sourceID, "C_LARGE", conversationpolicy.Full))
	tier := conversationpolicy.Cold
	for b.Loop() {
		require.NoError(b, s.SetConversationPolicyOverride(ctx, sourceID, "C_LARGE", tier))
		if tier == conversationpolicy.Cold {
			tier = conversationpolicy.Full
		} else {
			tier = conversationpolicy.Cold
		}
	}
}
