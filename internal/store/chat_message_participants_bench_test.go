package store

import (
	"database/sql"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// newChatProvenanceBenchStore seeds a mail archive whose owner sent every
// fifth message and received the rest, beside a Slack source with one message
// for every hundred mails. The owner's participant row carries a name and
// address that no message envelope repeats, so only the provenance check can
// admit them.
func newChatProvenanceBenchStore(b *testing.B, mails int) *Store {
	b.Helper()
	st := openBenchStore(b)
	mail, err := st.GetOrCreateSource("gmail", "owner@example.com")
	require.NoError(b, err)
	slack, err := st.GetOrCreateSource("slack", "T01:UOWNER")
	require.NoError(b, err)
	thread, err := st.EnsureConversationWithType(mail.ID, "thread", "email_thread", "")
	require.NoError(b, err)
	channel, err := st.EnsureConversationWithType(slack.ID, "channel", "channel", "")
	require.NoError(b, err)
	owner, err := st.EnsureParticipant("owner@example.com", "Renamed Owner", "example.com")
	require.NoError(b, err)
	sender, err := st.EnsureParticipant("sender@example.com", "Sender", "example.com")
	require.NoError(b, err)
	member, err := st.EnsureParticipant("member@example.com", "Member", "example.com")
	require.NoError(b, err)
	const seq = `WITH RECURSIVE seq(n) AS (SELECT 1 UNION ALL SELECT n + 1 FROM seq WHERE n < ?) `
	execBenchSeed(b, st, seq+`INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, sender_id, sent_at, size_estimate)
		SELECT ?, ?, 'mail-' || n, 'email', CASE WHEN n % 5 = 0 THEN `+bigintParam+` ELSE `+bigintParam+` END, '2025-01-01 00:00:00', 1 FROM seq`,
		mails, mail.ID, thread, owner, sender)
	execBenchSeed(b, st, seq+`INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, sender_id, sent_at, size_estimate)
		SELECT ?, ?, 'chat-' || n, 'slack', ?, '2024-01-01 00:00:00', 1 FROM seq`,
		mails/100, slack.ID, channel, member)
	execBenchSeed(b, st, `INSERT INTO message_recipients (message_id, participant_id, recipient_type)
		SELECT id, CASE WHEN sender_id = `+bigintParam+` THEN `+bigintParam+` ELSE `+bigintParam+` END, 'to'
		FROM messages WHERE source_id = ?`, owner, sender, owner, mail.ID)
	analyzeBenchSeed(b, st)
	return st
}

// BenchmarkListMessagesBesideChatSource reads the first message page of a mail
// archive that also holds one small chat source.
func BenchmarkListMessagesBesideChatSource(b *testing.B) {
	for _, mails := range []int{10000, 100000} {
		b.Run(fmt.Sprintf("mails=%d", mails), func(b *testing.B) {
			st := newChatProvenanceBenchStore(b, mails)
			b.ReportAllocs()
			for b.Loop() {
				messages, _, err := st.ListMessagesContext(b.Context(), 0, 50, nil)
				require.NoError(b, err)
				require.Len(b, messages, 50)
				require.NotEmpty(b, messages[0].From)
			}
		})
	}
}

// BenchmarkPersistMessagesBySourceType imports 2,000 new messages in groups of
// 50, each with a sender and four recipients.
func BenchmarkPersistMessagesBySourceType(b *testing.B) {
	const messages, group = 2000, 50
	for _, sourceType := range []string{"gmail", "slack"} {
		b.Run(sourceType, func(b *testing.B) {
			st := openBenchStore(b)
			source, err := st.GetOrCreateSource(sourceType, "bench@example.com")
			require.NoError(b, err)
			conversation, err := st.EnsureConversationWithType(source.ID, "bench", "channel", "")
			require.NoError(b, err)
			var people [200]int64
			for i := range people {
				people[i], err = st.EnsureParticipant(fmt.Sprintf("person%d@example.com", i), "Person", "example.com")
				require.NoError(b, err)
			}
			base := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
			next := 0
			b.ReportAllocs()
			for b.Loop() {
				for range messages / group {
					batch := make([]*MessagePersistData, group)
					for i := range batch {
						sender := people[next%len(people)]
						batch[i] = &MessagePersistData{
							Message: &Message{
								SourceID: source.ID, ConversationID: conversation, MessageType: sourceType,
								SourceMessageID: fmt.Sprintf("m%d", next),
								SenderID:        sql.NullInt64{Int64: sender, Valid: true},
								SentAt:          sql.NullTime{Time: base.Add(time.Duration(next) * time.Second), Valid: true},
							},
							BodyText:       sql.NullString{String: "A short benchmark message.", Valid: true},
							PreserveLabels: true,
							Recipients: []RecipientSet{
								{Type: "from", ParticipantIDs: []int64{sender}, DisplayNames: []string{"Person"}},
								{Type: "to", ParticipantIDs: []int64{
									people[(next+1)%len(people)], people[(next+2)%len(people)],
									people[(next+3)%len(people)], people[(next+4)%len(people)],
								}, DisplayNames: []string{"Person", "Person", "Person", "Person"}},
							},
						}
						next++
					}
					_, err := st.PersistMessagesContext(b.Context(), batch)
					require.NoError(b, err)
				}
			}
			b.ReportMetric(float64(b.Elapsed().Microseconds())/float64(b.N*messages), "µs/message")
		})
	}
}
