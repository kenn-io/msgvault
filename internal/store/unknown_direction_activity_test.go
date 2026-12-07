package store_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/activity"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
	"go.kenn.io/msgvault/internal/whatsapp"
)

// A WhatsApp TXT export cannot say who sent each message. Confirming one
// sender's generated identifier as you makes that sender's messages yours, but
// chat membership alone must not turn everyone else's messages into incoming
// contact. Known directions keep their meaning.
func TestUnknownDirectionStaysObservedAfterOwnerConfirmation(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store
	require.NoError(st.AddAccountIdentity(f.Source.ID, storetest.OwnerAddress, "manual"))
	incoming := f.PersistEmail(storetest.EmailSpec{Thread: "known", From: "alex@example.test", To: []string{storetest.OwnerAddress}, Subject: "Budget", Body: "Can you send the budget?", SentAt: time.Date(2026, 6, 12, 9, 0, 0, 0, time.UTC)})

	path := filepath.Join(t.TempDir(), "chat.txt")
	require.NoError(os.WriteFile(path, []byte(
		"13/6/26, 10:00 - Sam: Who is bringing the seedlings?\n"+
			"13/6/26, 10:01 - Mira: I can bring them.\n"+
			"13/6/26, 10:02 - Riley: I'll bring the trays.\n"), 0o600))
	input, err := whatsapp.LoadText(t.Context(), path, whatsapp.TextOptions{Phone: "+12025550123", ChatID: "garden", ChatType: "group", DateOrder: "dmy", Timezone: "UTC"})
	require.NoError(err)
	summary, err := whatsapp.NewImporter(st, nil).ImportText(t.Context(), input)
	require.NoError(err)
	require.Equal(3, summary.Added)

	messageBySnippet := func(snippet string) (id int64, identifier string) {
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT m.id, pi.identifier_value
			FROM messages m
			JOIN participant_identifiers pi ON pi.participant_id = m.sender_id AND pi.identifier_type = 'whatsapp_txt'
			WHERE m.snippet = ?`), snippet).Scan(&id, &identifier))
		return id, identifier
	}
	samID, samIdentifier := messageBySnippet("Who is bringing the seedlings?")
	miraID, _ := messageBySnippet("I can bring them.")
	rileyID, _ := messageBySnippet("I'll bring the trays.")
	// identity add: confirm Sam's generated identifier as the owner.
	require.NoError(st.AddAccountIdentity(summary.SourceID, samIdentifier, "manual"))

	projector, err := activity.NewProjector(st, activity.Options{Timezone: "UTC", BatchSize: 500})
	require.NoError(err)
	_, err = projector.RunOnce(t.Context())
	require.NoError(err)

	direction := func(id int64) string {
		var value string
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT direction FROM activity_events WHERE message_id = ?`), id).Scan(&value))
		return value
	}
	assert.Equal(string(store.DirectionOutbound), direction(samID), "a sender confirmed as you is outbound")
	assert.Equal(string(store.DirectionObserved), direction(miraID), "membership must not make another sender's message incoming")
	assert.Equal(string(store.DirectionObserved), direction(rileyID))
	assert.Equal(string(store.DirectionInbound), direction(incoming), "known incoming mail is unchanged")

	// The change feed's incoming-only filter reads the same unknown direction.
	page, err := st.ListChangedMessages(t.Context(), store.ChangedMessagesCursor{}, 100)
	require.NoError(err)
	unknown := map[int64]bool{}
	for _, m := range page.Messages {
		unknown[m.ID] = m.DirectionUnknown
	}
	assert.False(unknown[samID], "confirmed ownership resolves Sam's direction")
	assert.True(unknown[miraID])
	assert.True(unknown[rileyID])
	assert.False(unknown[incoming])
}
