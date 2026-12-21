package mscontacts

import (
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"testing"
)

func TestEmailPreferenceAndOutlookPins(t *testing.T) {
	body := "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Ann\r\nEMAIL;PREF=2:desk@example.test\r\nEMAIL;PREF=3:team@example.test\r\nEMAIL;PREF=4:old@example.test\r\nEMAIL;PREF=1:main@example.test\r\nEND:VCARD\r\n"
	mapped, _, err := mapVCard([]byte(body))
	require.NoError(t, err)
	placePhones(&mapped, nil)
	placeEmails(&mapped, nil)
	assert.Equal(t, []emailAddress{{Address: "desk@example.test"}, {Address: "team@example.test"}, {Address: "main@example.test"}}, mapped.EmailAddresses)
	mapped.Properties = mapped.saved([]byte(body))
	sent, err := mapped.sent()
	require.NoError(t, err)
	assert.Equal(t, mapped.EmailAddresses, sent.EmailAddresses)
	mapped.EmailAddresses[2].Address = "new@example.test"
	reconstructed, err := mapped.body("ann")
	require.NoError(t, err)
	assert.Contains(t, string(reconstructed), "old@example.test")
	assert.NotContains(t, string(reconstructed), "main@example.test")
	for range 2 {
		next, _, err := mapVCard(reconstructed)
		require.NoError(t, err)
		placePhones(&next, &mapped)
		placeEmails(&next, &mapped)
		assert.Contains(t, next.EmailAddresses, emailAddress{Address: "new@example.test"})
		next.Properties = next.saved(reconstructed)
		mapped = next
	}
}
