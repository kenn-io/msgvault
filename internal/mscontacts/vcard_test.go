package mscontacts

import (
	"encoding/json/v2"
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
	raw := mapped.property(sentProperty)
	assert.True(t, strings.HasPrefix(raw, "v2\n"))
	var legacy contact
	assert.Error(t, json.Unmarshal([]byte(raw), &legacy))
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

func TestSentRecordFormats(t *testing.T) {
	body := "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Ann\r\nEMAIL:a@example.test\r\nEMAIL:b@example.test\r\nEMAIL:c@example.test\r\nEND:VCARD\r\n"
	c, _, err := decodeVCard([]byte(body))
	require.NoError(t, err)
	placeEmails(&c, nil)
	c.Properties = c.saved([]byte(body))
	raw := c.property(sentProperty)
	want, err := json.Marshal(c.fields())
	require.NoError(t, err)
	assert.Equal(t, string(want), raw)
	sent, err := c.sent()
	require.NoError(t, err)
	assert.Equal(t, c.EmailAddresses, sent.EmailAddresses)

	for _, raw := range []string{"v3\n{}", `{"version":2}`, "v2\n" + `{"version":3}`} {
		c.Properties = []singleValueExtendedProperty{{ID: sentProperty, Value: raw}}
		_, err := c.sent()
		assert.Error(t, err, raw)
	}
}

func TestSentRecordDuplicateAndPins(t *testing.T) {
	for _, c := range []contact{
		{emailSlots: []int{0, 2, 3}},
		{emailSlots: []int{0, 1}, pinnedEmails: []string{"a@example.test"}},
	} {
		c.Properties = c.saved(nil)
		assert.True(t, strings.HasPrefix(c.property(sentProperty), "v2\n"))
		sent, err := c.sent()
		require.NoError(t, err)
		assert.Equal(t, c.emailSlots, sent.emailSlots)
		assert.Equal(t, c.pinnedEmails, sent.pinnedEmails)
	}
}

func TestEmailOccurrenceAfterOutlookDelete(t *testing.T) {
	body := "BEGIN:VCARD\r\nVERSION:4.0\r\nFN:Ann\r\nEMAIL;TYPE=home;PREF=4:a@example.test\r\nEMAIL;PREF=2:b@example.test\r\nEMAIL;PREF=3:c@example.test\r\nEMAIL;TYPE=work;PREF=1:a@example.test\r\nEND:VCARD\r\n"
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
	next.Properties = next.saved([]byte(strings.Replace(body, "FN:Ann", "FN:Anne", 1)))
	again, _, err := decodeVCard([]byte(strings.Replace(body, "FN:Ann", "FN:Annie", 1)))
	require.NoError(t, err)
	placeEmails(&again, &next)
	assert.Equal(t, c.EmailAddresses, again.EmailAddresses)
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
