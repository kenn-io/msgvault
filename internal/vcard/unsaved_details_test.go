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

	t.Run("ignores Apple X-ABUID bookkeeping and transport TYPE boilerplate", func(t *testing.T) {
		raw := []byte("BEGIN:VCARD\r\n" +
			"VERSION:3.0\r\n" +
			"UID:urn:uuid:ann-apple\r\n" +
			"X-ABUID:12345678-1234-1234-1234-1234567890AB:ABPerson\r\n" +
			"FN:Ann Example\r\n" +
			"EMAIL;TYPE=INTERNET;TYPE=pref:ann@example.test\r\n" +
			"TEL;TYPE=VOICE;TYPE=pref:+15550100\r\n" +
			"END:VCARD\r\n")
		envelope, err := ParseResourceEnvelope(raw)
		require.NoError(t, err)
		for _, occ := range envelope.PropertyTree {
			switch occ.Property.Name {
			case "FN":
				envelope.NativeMappings = append(envelope.NativeMappings, NativeMapping{
					Identity: occ.Identity, Table: "person_names", RowID: 1, Field: "formatted", Kind: HandlingNative,
				})
			case "EMAIL":
				envelope.NativeMappings = append(envelope.NativeMappings, NativeMapping{
					Identity: occ.Identity, Table: "person_contact_points", RowID: 10, Field: "original_value", Kind: HandlingNative,
				})
			case "TEL":
				envelope.NativeMappings = append(envelope.NativeMappings, NativeMapping{
					Identity: occ.Identity, Table: "person_contact_points", RowID: 11, Field: "original_value", Kind: HandlingNative,
				})
			}
		}

		assert.Empty(t, UnsavedCardDetails(envelope))
		assert.Empty(t, UnsavedRawCardDetails(raw))
	})

	t.Run("flags unsaved HOME and WORK labels on mapped EMAIL and TEL unless saved", func(t *testing.T) {
		raw := []byte("BEGIN:VCARD\r\n" +
			"VERSION:4.0\r\n" +
			"UID:urn:uuid:ann-labels\r\n" +
			"FN:Ann Example\r\n" +
			"EMAIL;TYPE=HOME,INTERNET:ann@example.test\r\n" +
			"TEL;TYPE=WORK;TYPE=VOICE:+15550100\r\n" +
			"END:VCARD\r\n")
		envelope, err := ParseResourceEnvelope(raw)
		require.NoError(t, err)
		for _, occ := range envelope.PropertyTree {
			switch occ.Property.Name {
			case "FN":
				envelope.NativeMappings = append(envelope.NativeMappings, NativeMapping{
					Identity: occ.Identity, Table: "person_names", RowID: 1, Field: "formatted", Kind: HandlingNative,
				})
			case "EMAIL":
				envelope.NativeMappings = append(envelope.NativeMappings, NativeMapping{
					Identity: occ.Identity, Table: "person_contact_points", RowID: 10, Field: "original_value", Kind: HandlingNative,
				})
			case "TEL":
				envelope.NativeMappings = append(envelope.NativeMappings, NativeMapping{
					Identity: occ.Identity, Table: "person_contact_points", RowID: 11, Field: "original_value", Kind: HandlingNative,
				})
			}
		}

		assert.Equal(t, []string{"email label", "phone label"}, UnsavedCardDetails(envelope))
		assert.Equal(t, []string{"phone label"}, UnsavedCardDetailsWithSaved(envelope, SavedCardDetails{
			ContactPointTypes: map[int64][]string{10: {"home"}},
		}))
		assert.Empty(t, UnsavedCardDetailsWithSaved(envelope, SavedCardDetails{
			ContactPointTypes: map[int64][]string{
				10: {"HOME"},
				11: {"work"},
			},
		}))
		assert.Equal(t, []string{"email label", "phone label"}, UnsavedRawCardDetails(raw))
	})

	t.Run("ignores legacy unmapped plain FN matching display name while warning on different or parameterized FN", func(t *testing.T) {
		plain := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:urn:uuid:ann-legacy\r\nFN:Ann Example\r\nEND:VCARD\r\n")
		envelope, err := ParseResourceEnvelope(plain)
		require.NoError(t, err)
		assert.Empty(t, UnsavedCardDetailsWithSaved(envelope, SavedCardDetails{DisplayName: "Ann Example"}))
		assert.Equal(t, []string{"name"}, UnsavedCardDetailsWithSaved(envelope, SavedCardDetails{DisplayName: "Other Name"}))

		parameterized := []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:urn:uuid:ann-legacy-param\r\nFN;LANGUAGE=fr:Ann Example\r\nEND:VCARD\r\n")
		paramEnvelope, err := ParseResourceEnvelope(parameterized)
		require.NoError(t, err)
		assert.Equal(t, []string{"name"}, UnsavedCardDetailsWithSaved(paramEnvelope, SavedCardDetails{DisplayName: "Ann Example"}))
	})
}
