package signalandroid

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/signalfixture"
)

const patCard = `[{"name":{"givenName":"Pat","familyName":"Example","prefix":"","suffix":"","middleName":"","nickname":""},` +
	`"organization":null,"phoneNumbers":[{"number":"+15555550110","type":"MOBILE","label":null}],"emails":[],"postalAddresses":[],"avatar":null}]`

func TestImportContactCardText(t *testing.T) {
	for _, tc := range []struct {
		name, body, contacts, want string
	}{
		{"name and phone", "", patCard, "Contact card: Pat Example\nPhone: +15555550110"},
		{
			"name and email", "",
			`[{"name":{"givenName":"Pat"},"phoneNumbers":[],"emails":[{"email":"pat@example.com","type":"HOME"}]}]`,
			"Contact card: Pat\nEmail: pat@example.com",
		},
		{
			"every field", "",
			`[{"name":{"prefix":"Dr.","givenName":"Pat","middleName":"Q.","familyName":"Example","suffix":"Jr."},"organization":"Example Plumbing",` +
				`"phoneNumbers":[{"number":"+15555550110"},{"number":"555-0111"}],"emails":[{"email":"pat@example.com"},{"email":"work@example.com"}]}]`,
			"Contact card: Dr. Pat Q. Example Jr.\nOrganization: Example Plumbing\n" +
				"Phone: +15555550110\nPhone: 555-0111\nEmail: pat@example.com\nEmail: work@example.com",
		},
		{"text and card", "Call this plumber", patCard, "Call this plumber\n\nContact card: Pat Example\nPhone: +15555550110"},
		{
			"two cards", "",
			`[{"name":{"givenName":"Pat"},"phoneNumbers":[{"number":"+15555550110"}]},{"name":{"givenName":"Sam"},"phoneNumbers":[{"number":"+15555550112"}]}]`,
			"Contact card: Pat\nPhone: +15555550110\n\nContact card: Sam\nPhone: +15555550112",
		},
		{"older display name", "", `[{"name":{"displayName":"Pat E.","givenName":"Pat"}}]`, "Contact card: Pat E."},
		{"nickname only", "", `[{"name":{"nickname":"Patty"}}]`, "Contact card: Patty"},
		{"organization only", "", `[{"name":{},"organization":"Example Plumbing","phoneNumbers":[{"number":"+15555550110"}]}]`, "Contact card: Example Plumbing\nPhone: +15555550110"},
		{"phone only", "", `[{"name":null,"phoneNumbers":[{"number":"+15555550110"}]}]`, "Contact card\nPhone: +15555550110"},
		{"malformed card", "Still here", `[{"name":`, "Still here"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			st, dir := testutil.NewTestStore(t), t.TempDir()
			signalfixture.Write(t, dir, signalfixture.Current, 0)
			changeFixture(t, dir, `ALTER TABLE message ADD COLUMN shared_contacts TEXT`,
				`UPDATE message SET body = NULLIF('`+tc.body+`', ''), shared_contacts = '`+tc.contacts+`' WHERE _id = 100`)
			summary := runImport(t, st, dir, t.TempDir())
			require.Zero(summary.Errors)
			got := importedMessages(t, st)["signal:aci:"+signalfixture.AliceACI+":peer:"+ms(signalfixture.TAlice1)]
			assert.Equal(tc.want, got.body)
		})
	}
}

// PostgreSQL text cannot hold the NUL that a JSON \u0000 escape decodes to.
func TestImportContactCardReplacesNUL(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, dir := testutil.NewTestStore(t), t.TempDir()
	contacts := `[{"name":{"givenName":"Pat\u0000Example"},"phoneNumbers":[{"number":"+1555\u00005550110"}]}]`
	signalfixture.Write(t, dir, signalfixture.Current, 0)
	changeFixture(t, dir, `ALTER TABLE message ADD COLUMN shared_contacts TEXT`,
		`UPDATE message SET body = NULL, shared_contacts = '`+contacts+`' WHERE _id = 100`)
	summary := runImport(t, st, dir, t.TempDir())
	require.Zero(summary.Errors)

	var id int64
	var body, snippet string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT m.id, b.body_text, m.snippet
		FROM messages m JOIN message_bodies b ON b.message_id = m.id
		WHERE m.source_message_id = ?`),
		"signal:aci:"+signalfixture.AliceACI+":peer:"+ms(signalfixture.TAlice1)).Scan(&id, &body, &snippet))
	want := "Contact card: Pat\uFFFDExample\nPhone: +1555\uFFFD5550110"
	assert.Equal(want, body)
	assert.Equal(want, snippet)

	raw, err := st.GetMessageRawContext(t.Context(), id)
	require.NoError(err)
	var archived struct {
		SharedContacts string `json:"shared_contacts"`
	}
	require.NoError(json.Unmarshal(raw, &archived))
	assert.Equal(contacts, archived.SharedContacts, "the raw record keeps Signal's own card data")
}

// An archive made before contact cards were read holds an empty message;
// importing the backup again fills it in without adding another message.
func TestRerunAddsContactCardToArchivedMessage(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st, dir, storage := testutil.NewTestStore(t), t.TempDir(), t.TempDir()
	signalfixture.Write(t, dir, signalfixture.Current, 0)
	changeFixture(t, dir, `UPDATE message SET body = NULL WHERE _id = 200`, `UPDATE attachment SET caption = NULL WHERE _id = 500`)
	runImport(t, st, dir, storage)
	id := "signal:group:" + signalfixture.GroupB64 + ":" + signalfixture.BobACI + ":" + ms(signalfixture.TGroup)
	before := importedMessages(t, st)
	require.Contains(before, id)
	require.Empty(before[id].body)

	changeFixture(t, dir, `ALTER TABLE message ADD COLUMN shared_contacts TEXT`,
		`UPDATE message SET shared_contacts = '[{"name":{"givenName":"Pat"},"phoneNumbers":[{"number":"+15555550110"}],`+
			`"avatar":{"attachmentId":{"rowId":500},"isProfile":false}}]' WHERE _id = 200`)
	for range 2 {
		summary := runImport(t, st, dir, storage)
		assert.Zero(summary.MessagesAdded)
		after := importedMessages(t, st)
		assert.Len(after, len(before))
		assert.Equal("Contact card: Pat\nPhone: +15555550110", after[id].body)

		var messageID int64
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT message_id FROM attachments`).Scan(&messageID))
		refs, err := st.MessageMIMEAttachmentsContext(t.Context(), messageID)
		require.NoError(err)
		require.Len(refs, 1)
		assert.Equal(store.AttachmentRoleAvatar, refs[0].Role)
	}
}
