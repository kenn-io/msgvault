package carddav

import (
	"fmt"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vcard"
)

// Record the participant behind each added occurrence so an unrelated remote
// edit cannot import it as a declared contact. Subsequent publications preserve
// the original occurrences without reading new addresses from the archive.
func appendParticipantContacts(envelope vcard.ResourceEnvelope, contacts []store.CardDAVParticipantContact) (vcard.ResourceEnvelope, error) {
	type address struct {
		kind  store.ContactAddressKind
		value string
	}
	existing := make(map[address]bool)
	for _, occurrence := range envelope.PropertyTree {
		var kind store.ContactAddressKind
		switch occurrence.Property.Name {
		case "EMAIL":
			kind = store.ContactAddressEmail
		case "TEL":
			kind = store.ContactAddressPhone
		default:
			continue
		}
		if value, _, err := vcard.ContactPointValue(vcard.Version40, occurrence.Property); err == nil && value != "" {
			existingPoint := store.PersonContactPoint{AddressKind: kind, OriginalValue: value, NormalizedValue: value}
			if normalized, ok := existingPoint.NormalizedVCardAddress(); ok {
				existing[address{kind, normalized}] = true
			} else {
				existing[address{kind, value}] = true
			}
		}
	}
	missing := make([]store.CardDAVParticipantContact, 0, len(contacts))
	for _, contact := range contacts {
		point := store.PersonContactPoint{AddressKind: contact.Kind, OriginalValue: contact.Value, NormalizedValue: contact.Value}
		if normalized, ok := point.NormalizedVCardAddress(); ok && existing[address{contact.Kind, normalized}] {
			continue
		}
		missing = append(missing, contact)
	}
	if len(missing) == 0 {
		return envelope, nil
	}
	contacts = missing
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
	type address struct {
		kind  store.ContactAddressKind
		value string
	}
	saved := make(map[address]bool)
	for _, point := range points {
		if normalized, ok := point.NormalizedVCardAddress(); ok {
			saved[address{point.AddressKind, normalized}] = true
		}
	}
	var edits []vcard.PropertyEdit
	for _, occurrence := range envelope.PropertyTree {
		kind, ok := observed[occurrence.Identity.Key()]
		if !ok {
			continue
		}
		value, _, err := vcard.ContactPointValue(vcard.Version40, occurrence.Property)
		if err == nil && saved[address{kind, value}] {
			edits = append(edits, vcard.PropertyEdit{Identity: occurrence.Identity, Delete: true})
		}
	}
	return edits
}
