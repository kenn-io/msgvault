package importer

import (
	"log/slog"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportICSStripsHTMLAndAttachesSavedContacts(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := testutil.NewTestStore(t)
	ctx := t.Context()

	// Save a contact before importing the .ics file.
	person, err := st.CreateStandalonePersonContext(ctx, store.PersonCreateInput{Name: "Dana Kim"})
	require.NoError(err)
	_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
		AddressKind:   store.ContactAddressEmail,
		OriginalValue: "ann@example.org",
		Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(err)

	icsPath := filepath.Join(t.TempDir(), "calendar.ics")
	icsContent := "BEGIN:VCALENDAR\r\n" +
		"BEGIN:VEVENT\r\n" +
		"UID:ev-1@example.org\r\n" +
		"DTSTART:20270501T100000Z\r\n" +
		"DTEND:20270501T110000Z\r\n" +
		"ORGANIZER;CN=Dana Kim:mailto:ann@example.org\r\n" +
		"SUMMARY:Pelican kickoff\r\n" +
		"DESCRIPTION:<p>Agenda: <a href=\"https://x.example/doc\">pelican plan</a><br>Q&amp;A</p>\r\n" +
		"END:VEVENT\r\n" +
		"BEGIN:VEVENT\r\n" +
		"UID:ev-2@example.org\r\n" +
		"DTSTART:20270502T100000Z\r\n" +
		"DTEND:20270502T110000Z\r\n" +
		"SUMMARY:Follow-up\r\n" +
		"END:VEVENT\r\n" +
		"END:VCALENDAR\r\n"
	require.NoError(os.WriteFile(icsPath, []byte(icsContent), 0o600))

	summary, err := ImportICS(ctx, slog.New(slog.DiscardHandler), st, icsPath, "local-cal")
	require.NoError(err)
	assert.Equal(2, summary.Changed)

	// HTML description is rendered to plain text with link URL preserved.
	var msgID int64
	var body string
	require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`
		SELECT m.id, mb.body_text
		FROM messages m
		JOIN message_bodies mb ON mb.message_id = m.id
		WHERE m.subject = ?`), "Pelican kickoff").Scan(&msgID, &body))
	assert.Contains(body, "Agenda: pelican plan")
	assert.Contains(body, "Q&A")
	assert.Contains(body, "https://x.example/doc")
	assert.NotContains(body, "<p>")
	assert.NotContains(body, "<a ")

	// Saved contact Dana Kim is immediately linked to the organizer participant.
	var senderID int64
	require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`
		SELECT sender_id FROM messages WHERE id = ?`), msgID).Scan(&senderID))
	linked, err := st.PersonForParticipantsContext(ctx, []int64{senderID})
	require.NoError(err)
	require.NotNil(linked)
	assert.Equal(person.ID, linked.ID)
}
