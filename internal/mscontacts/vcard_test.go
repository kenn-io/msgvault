package mscontacts

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"go.kenn.io/msgvault/internal/vcard"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestEmailPreferenceAndOutlookPins(t *testing.T) {
	body := "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Ann\r\nEMAIL;PREF=2:desk@example.test\r\nEMAIL;PREF=3:team@example.test\r\nEMAIL;PREF=4:old@example.test\r\nEMAIL;PREF=1:main@example.test\r\nEND:VCARD\r\n"
	mapped, _, err := decodeVCard([]byte(body))
	require.NoError(t, err)
	placePhones(&mapped, nil)
	placeEmails(&mapped, nil)
	assert.Equal(t, []emailAddress{{Address: "main@example.test"}, {Address: "desk@example.test"}, {Address: "team@example.test"}}, mapped.EmailAddresses)
	mapped.Properties = mapped.saved([]byte(body))
	sent, err := mapped.sent()
	require.NoError(t, err)
	assert.Equal(t, mapped.EmailAddresses, sent.EmailAddresses)
	mapped.EmailAddresses[0].Address = "new@example.test"
	reconstructed, err := mapped.body("ann")
	require.NoError(t, err)
	assert.Contains(t, string(reconstructed), "old@example.test")
	assert.NotContains(t, string(reconstructed), "main@example.test")
	for range 2 {
		next, _, err := decodeVCard(reconstructed)
		require.NoError(t, err)
		placePhones(&next, &mapped)
		placeEmails(&next, &mapped)
		assert.Contains(t, next.EmailAddresses, emailAddress{Address: "new@example.test"})
		next.Properties = next.saved(reconstructed)
		mapped = next
	}
}

func TestEmailOccurrenceAfterOutlookDelete(t *testing.T) {
	body := "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Ann\r\nEMAIL;TYPE=home;PREF=4:a@example.test\r\nEMAIL:b@example.test\r\nEMAIL:c@example.test\r\nEMAIL;TYPE=work;PREF=1:a@example.test\r\nEND:VCARD\r\n"
	for _, legacy := range []bool{true, false} {
		t.Run(fmt.Sprint(legacy), func(t *testing.T) {
			c, _, err := decodeVCard([]byte(body))
			require.NoError(t, err)
			placeEmails(&c, nil)
			if legacy {
				c.EmailAddresses = []emailAddress{{Address: "a@example.test"}, {Address: "b@example.test"}, {Address: "c@example.test"}}
				c.emailSlots = nil
			}
			c.Properties = c.saved([]byte(body))
			c.EmailAddresses = slices.DeleteFunc(c.EmailAddresses, func(e emailAddress) bool { return e.Address == "a@example.test" })
			out, err := c.body("ann")
			require.NoError(t, err)
			if legacy {
				assert.Contains(t, string(out), "EMAIL;TYPE=work;PREF=1:a@example.test")
				assert.NotContains(t, string(out), "EMAIL;TYPE=home;PREF=4:a@example.test")
			} else {
				assert.Contains(t, string(out), "EMAIL;TYPE=home;PREF=4:a@example.test")
				assert.NotContains(t, string(out), "EMAIL;TYPE=work;PREF=1:a@example.test")
			}
		})
	}
}

func TestEmailOrderAfterOutlookReorder(t *testing.T) {
	body := "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Ann\r\nEMAIL;PREF=2:desk@example.test\r\nEMAIL;PREF=3:team@example.test\r\nEMAIL;PREF=4:old@example.test\r\nEMAIL;PREF=1:main@example.test\r\nEND:VCARD\r\n"
	c, _, err := decodeVCard([]byte(body))
	require.NoError(t, err)
	placeEmails(&c, nil)
	c.Properties = c.saved([]byte(body))
	c.EmailAddresses[0], c.EmailAddresses[1] = c.EmailAddresses[1], c.EmailAddresses[0]
	next, _, err := decodeVCard([]byte(strings.Replace(body, "FN:Ann", "FN:Anne", 1)))
	require.NoError(t, err)
	placeEmails(&next, &c)
	assert.Equal(t, c.EmailAddresses, next.EmailAddresses)
	doc, err := vcard.Decode(strings.NewReader(body))
	require.NoError(t, err)
	assert.True(t, c.mapsTo(doc.Cards[0].Properties))
}

func TestVCard30EmailPreferenceIgnored(t *testing.T) {
	body := "BEGIN:VCARD\r\nVERSION:3.0\r\nFN:Ann\r\nEMAIL:a@example.test\r\nEMAIL:b@example.test\r\nEMAIL:c@example.test\r\nEMAIL;PREF=1:d@example.test\r\nEND:VCARD\r\n"
	c, _, err := decodeVCard([]byte(body))
	require.NoError(t, err)
	placeEmails(&c, nil)
	assert.Equal(t, []emailAddress{{Address: "a@example.test"}, {Address: "b@example.test"}, {Address: "c@example.test"}}, c.EmailAddresses)
}
