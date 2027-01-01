package cachebuild

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
)

func TestSpecialFolderNamesBuildAndQuery(t *testing.T) {
	for _, folder := range []string{
		"O'Brien archive",
		"archive [2024]",
		"archive=2024",
		"=2024",
		"O'Brien [2024] a=1",
		"mail? alice",
	} {
		t.Run(folder, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), folder)
			dbPath := filepath.Join(root, "msgvault.db")
			analyticsDir := filepath.Join(root, "analytics")

			st, err := store.OpenForTest(t.Context(), dbPath)
			require.NoError(t, err)
			t.Cleanup(func() { _ = st.Close() })
			require.NoError(t, st.InitSchema())

			src, err := st.GetOrCreateSource("gmail", "owner@example.com")
			require.NoError(t, err)
			conv, err := st.EnsureConversation(t.Context(), src.ID, "conv-1", "Hello")
			require.NoError(t, err)
			sender, err := st.EnsureParticipant("alice@example.com", "Alice", "example.com")
			require.NoError(t, err)
			msg := &store.Message{
				SourceID:        src.ID,
				ConversationID:  conv,
				SourceMessageID: "msg-1",
				MessageType:     store.MessageTypeEmail,
				Subject:         sql.NullString{String: "Hello", Valid: true},
				Snippet:         sql.NullString{String: "Hi there", Valid: true},
				SentAt:          sql.NullTime{Time: time.Date(2024, 6, 15, 12, 0, 0, 0, time.UTC), Valid: true},
				SizeEstimate:    100,
			}
			_, err = st.PersistMessage(&store.MessagePersistData{
				Message: msg,
				Recipients: []store.RecipientSet{
					{Type: "from", ParticipantIDs: []int64{sender}, EmailAddresses: []string{"alice@example.com"}},
				},
			})
			require.NoError(t, err)

			res, err := Build(t.Context(), dbPath, analyticsDir, true)
			require.NoError(t, err, "Build failed for %q", folder)
			require.False(t, res.Skipped)

			eng, err := query.NewDuckDBEngine(t.Context(), analyticsDir, dbPath, st.DB())
			require.NoError(t, err, "NewDuckDBEngine failed for %q", folder)
			t.Cleanup(func() { _ = eng.Close() })

			senders, err := eng.Aggregate(t.Context(), query.ViewSenders, query.AggregateOptions{Limit: 10})
			require.NoError(t, err, "Aggregate ViewSenders failed for %q", folder)
			assert.NotEmpty(t, senders)

			domains, err := eng.Aggregate(t.Context(), query.ViewDomains, query.AggregateOptions{Limit: 10})
			require.NoError(t, err, "Aggregate ViewDomains failed for %q", folder)
			assert.NotEmpty(t, domains)
		})
	}
}
