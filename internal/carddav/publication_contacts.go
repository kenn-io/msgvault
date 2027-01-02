package carddav

import (
	"fmt"
	"strings"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vcard"
)

// Record the participant behind each added occurrence so an unrelated remote
// edit cannot import it as a declared contact. Subsequent publications preserve
// the original occurrences without reading new addresses from the archive.
func appendParticipantContacts(envelope vcard.ResourceEnvelope, contacts []store.CardDAVParticipantContact) (vcard.ResourceEnvelope, error) {
	edits := make([]vcard.PropertyEdit, 0, len(contacts))
	for _, contact := range contacts {
		point := store.PersonContactPoint{AddressKind: contact.Kind, OriginalValue: contact.Value, NormalizedValue: contact.Value}
		projection, ok := point.VCardProjection()
		if !ok {
			return vcard.ResourceEnvelope{}, fmt.Errorf("cannot project participant %d contact", contact.ParticipantID)
		}
		edits = append(edits, vcard.PropertyEdit{Property: vcard.Property{Name: projection.Property, RawValue: projection.Value}})
	}
	merged, err := envelope.MergeProperties(edits)
	if err != nil {
		return vcard.ResourceEnvelope{}, err
	}
	// New edits receive consecutive ordinals, regardless of tree position.
	for _, occurrence := range merged.PropertyTree {
		i := occurrence.Identity.Ordinal - envelope.NextOccurrenceOrdinal
		if i < 0 {
			continue
		}
		if i >= len(contacts) {
			return vcard.ResourceEnvelope{}, fmt.Errorf("unexpected participant contact ordinal %d", occurrence.Identity.Ordinal)
		}
		contact := contacts[i]
		field := "email_address"
		if contact.Kind == store.ContactAddressPhone {
			field = "phone_number"
		}
		merged.NativeMappings = append(merged.NativeMappings, vcard.NativeMapping{
			Identity:  occurrence.Identity,
			SourceRef: envelope.SourceRef, Table: "participants", RowID: contact.ParticipantID,
			Field: field, Kind: vcard.HandlingNative,
		})
	}
	merged.Residue = vcard.ResidueWithMappings(merged.PropertyTree, merged.NativeMappings)
	return merged, nil
}

// A matching saved contact takes over from the initial observation, including
// any type or preference the user supplied. Leave unrelated card residue alone.
func redundantParticipantContacts(envelope vcard.ResourceEnvelope, points []store.PersonContactPoint) []vcard.PropertyEdit {
	observed := make(map[string]store.ContactAddressKind)
	for _, mapping := range envelope.NativeMappings {
		if mapping.Table == "participants" {
			kind := store.ContactAddressEmail
			if mapping.Field == "phone_number" {
				kind = store.ContactAddressPhone
			}
			observed[mapping.Identity.Key()] = kind
		}
	}
	if len(observed) == 0 {
		return nil
	}
	savedEmails := make(map[string]bool)
	savedPhoneSequences := make(map[string]bool)
	savedPlainPhones := make(map[string]bool)
	for _, point := range points {
		switch point.AddressKind {
		case store.ContactAddressEmail:
			if normalized, ok := point.NormalizedVCardAddress(); ok {
				savedEmails[normalized] = true
			}
		case store.ContactAddressPhone:
			projection, ok := point.VCardProjection()
			if !ok {
				continue
			}
			prop := vcard.Property{Name: projection.Property, RawValue: projection.Value}
			if projection.ValueType != nil && *projection.ValueType != "" {
				if param, err := vcard.NewParameter("VALUE", *projection.ValueType); err == nil {
					prop.Parameters = []vcard.Parameter{param}
				}
			}
			if seq, plainE164, ok := phoneDialingKeys(vcard.Version40, prop); ok {
				savedPhoneSequences[seq] = true
				if plainE164 != "" {
					savedPlainPhones[plainE164] = true
				}
			}
		default:
			continue
		}
	}
	var edits []vcard.PropertyEdit
	for _, occurrence := range envelope.PropertyTree {
		kind, ok := observed[occurrence.Identity.Key()]
		if !ok {
			continue
		}
		var matched bool
		switch kind {
		case store.ContactAddressEmail:
			value, _, err := vcard.ContactPointValue(envelope.RenderMetadata.StoredVersion, occurrence.Property)
			if err != nil {
				continue
			}
			matched = savedEmails[value]
			if !matched {
				if normalized, normErr := store.NormalizeServiceValue(nil, kind, value); normErr == nil {
					matched = savedEmails[normalized]
				}
			}
		case store.ContactAddressPhone:
			seq, plainE164, ok := phoneDialingKeys(envelope.RenderMetadata.StoredVersion, occurrence.Property)
			if !ok {
				continue
			}
			matched = savedPhoneSequences[seq]
			if !matched && plainE164 != "" {
				matched = savedPlainPhones[plainE164]
			}
		default:
			continue
		}
		if matched {
			edits = append(edits, vcard.PropertyEdit{Identity: occurrence.Identity, Delete: true})
		}
	}
	return edits
}

// phoneDialingKeys extracts the full cosmetic-normalized dialing sequence
// (preserving pauses, waits, DTMF symbols, and ordered tel: URI parameters)
// and, only when no dialing waits/parameters/non-digit symbols are present,
// its normalized E.164 key.
func phoneDialingKeys(version vcard.Version, prop vcard.Property) (dialingSeq, plainE164 string, ok bool) {
	value, uri, err := vcard.ContactPointValue(version, prop)
	if err != nil {
		return "", "", false
	}
	if vcard.IsURIValue(value) {
		return "uri:" + value + "\x00" + uri, "", true
	}
	base := vcard.CanonicalCosmeticPhone(value)
	if base == "" {
		return "", "", false
	}
	params := vcard.OrderedTelephoneParameters(uri)
	dialingSeq = base
	if len(params) > 0 {
		dialingSeq += ";" + strings.Join(params, ";")
	}
	if len(params) == 0 && isPlainPhoneDigits(base) {
		if normalized, normErr := store.NormalizeServiceValue(nil, store.ContactAddressPhone, value); normErr == nil {
			plainE164 = normalized
		}
	}
	return dialingSeq, plainE164, true
}

func isPlainPhoneDigits(normalized string) bool {
	if normalized == "" {
		return false
	}
	start := 0
	if normalized[0] == '+' {
		start = 1
	}
	if start >= len(normalized) {
		return false
	}
	for i := start; i < len(normalized); i++ {
		if normalized[i] < '0' || normalized[i] > '9' {
			return false
		}
	}
	return true
}
