package vcard

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnsavedCardDetails(t *testing.T) {
	t.Run("lists unmapped user details in stable plain-language order", func(t *testing.T) {
		raw := []byte("BEGIN:VCARD\r\n" +
			"VERSION:4.0\r\n" +
			"UID:urn:uuid:ann-1\r\n" +
			"PRODID:-//Example//Phone//EN\r\n" +
			"REV:20260101T000000Z\r\n" +
			"LAST-MODIFIED:20260102T000000Z\r\n" +
			"CLIENTPIDMAP:1;urn:uuid:phone-1\r\n" +
			"KIND:individual\r\n" +
			"FN:Ann Example\r\n" +
			"EMAIL:ann@example.test\r\n" +
			"NOTE:Met in Austin\r\n" +
			"PHOTO;MEDIATYPE=image/jpeg:https://photos.example.test/ann.jpg\r\n" +
			"ADR;TYPE=home:;;123 Main St;Austin;TX;78701;US\r\n" +
			"BDAY:19850412\r\n" +
			"ORG:Acme Corp\r\n" +
			"TITLE:Staff Engineer\r\n" +
			"URL:https://ann.example.test\r\n" +
			"X-CUSTOM-TAG:vip\r\n" +
			"END:VCARD\r\n")
		envelope, err := ParseResourceEnvelope(raw)
		require.NoError(t, err)
		for _, occ := range envelope.PropertyTree {
			if occ.Property.Name == "FN" || occ.Property.Name == "EMAIL" {
				envelope.NativeMappings = append(envelope.NativeMappings, NativeMapping{
					Identity: occ.Identity,
					Table:    "persons",
					RowID:    1,
					Field:    "display_name",
					Kind:     HandlingNative,
				})
			}
		}

		assert.Equal(t, []string{
			"birthday",
			"address",
			"photo",
			"note",
			"company",
			"job title",
			"website",
			"custom field",
		}, UnsavedCardDetails(envelope))
	})

	t.Run("ignores mapped profile fields, server metadata, and empty placeholders", func(t *testing.T) {
		raw := []byte("BEGIN:VCARD\r\n" +
			"VERSION:3.0\r\n" +
			"UID:urn:uuid:ann-2\r\n" +
			"PRODID:-//Example//Server//EN\r\n" +
			"REV:20260101T000000Z\r\n" +
			"N:;;;;\r\n" +
			"ADR:;;;;;;\r\n" +
			"ORG:;\r\n" +
			"NOTE:   \r\n" +
			"CATEGORIES:,,\r\n" +
			"KIND:individual\r\n" +
			"X-ADDRESSBOOKSERVER-KIND:person\r\n" +
			"FN:Ann Example\r\n" +
			"BDAY:19850412\r\n" +
			"END:VCARD\r\n")
		envelope, err := ParseResourceEnvelope(raw)
		require.NoError(t, err)
		for _, occ := range envelope.PropertyTree {
			if occ.Property.Name == "FN" || occ.Property.Name == "BDAY" {
				envelope.NativeMappings = append(envelope.NativeMappings, NativeMapping{
					Identity: occ.Identity,
					Table:    "person_dates",
					RowID:    2,
					Field:    "date",
					Kind:     HandlingNative,
				})
			}
		}

		assert.Empty(t, UnsavedCardDetails(envelope))
	})

	t.Run("counts ADR whose content lives only in LABEL parameter", func(t *testing.T) {
		raw := []byte("BEGIN:VCARD\r\n" +
			"VERSION:4.0\r\n" +
			"UID:urn:uuid:ann-3\r\n" +
			"FN:Ann Example\r\n" +
			"ADR;LABEL=\"123 Main St\":;;;;;;\r\n" +
			"END:VCARD\r\n")
		envelope, err := ParseResourceEnvelope(raw)
		require.NoError(t, err)
		for _, occ := range envelope.PropertyTree {
			if occ.Property.Name == "FN" {
				envelope.NativeMappings = append(envelope.NativeMappings, NativeMapping{
					Identity: occ.Identity,
					Table:    "persons",
					RowID:    1,
					Field:    "display_name",
					Kind:     HandlingNative,
				})
			}
		}

		assert.Equal(t, []string{"address"}, UnsavedCardDetails(envelope))
	})
}
