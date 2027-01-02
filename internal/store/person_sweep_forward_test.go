package store_test

import (
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/store"
)

func TestPersonSweepLeavesOutForwardedWords(t *testing.T) {
	f := newPersonSweepJournalFixture(t, true, false)
	const forward = "---------- Forwarded message ----------\nI moved to Berlin and started at Acme"
	for _, tc := range []struct{ name, source, body, want string }{
		{"slack comment", "slack", "please look\n" + forward, "please look"},
		{"discord comment", "discord", "please look\n" + forward, "please look"},
		{"teams comment", "teams", "please look\n" + forward, "please look"},
		{"discord without comment", "discord", forward, ""},
		{"teams without comment", "teams", forward, ""},
		{"separator inside a sentence", "slack", "it says ---------- Forwarded message ---------- on top",
			"it says ---------- Forwarded message ---------- on top"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			source, err := f.store.GetOrCreateSource(tc.source, "forwards")
			require.NoError(t, err)
			conversation, err := f.store.EnsureConversationWithType(source.ID, "forwards", "", "Synthetic thread")
			require.NoError(t, err)
			id, err := f.store.PersistMessageContext(t.Context(), &store.MessagePersistData{
				Message: &store.Message{
					SourceID: source.ID, ConversationID: conversation,
					SourceMessageID: tc.name, MessageType: tc.source,
					SenderID: sql.NullInt64{Int64: f.aliceID, Valid: true},
					SentAt:   sql.NullTime{Time: time.Now().UTC(), Valid: true},
					Snippet:  sql.NullString{String: tc.body, Valid: true},
				},
				BodyText:       sql.NullString{String: tc.body, Valid: true},
				PreserveLabels: true,
			})
			require.NoError(t, err)

			items, err := f.store.HydratePersonSweepMessages(t.Context(), f.alicePersonID, []int64{id}, 0)
			if tc.want == "" {
				require.ErrorIs(t, err, peoplesweep.ErrPersonSweepMessageUnavailable)
				return
			}
			require.NoError(t, err)
			require.Len(t, items, 1)
			assert.Equal(t, tc.want, items[0].Excerpt)
			assert.Equal(t, personfacts.DirectSelf, items[0].Directness)
		})
	}
}
