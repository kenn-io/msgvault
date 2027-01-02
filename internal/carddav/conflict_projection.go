package carddav

import (
	"strings"
	"time"
	"unicode"

	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/vcard"
)

const (
	maxPublicCardDAVValueBytes = 256
	maxPublicContactValues     = 8
)

type ConflictSideState string

const (
	ConflictSidePresent     ConflictSideState = "present"
	ConflictSideDeleted     ConflictSideState = "deleted"
	ConflictSideUnavailable ConflictSideState = "unavailable"
)

type ContactSummary struct {
	State       ConflictSideState `json:"state"`
	DisplayName string            `json:"display_name,omitempty"`
	Emails      []string          `json:"emails"`
	Phones      []string          `json:"phones"`
	Truncated   bool              `json:"truncated,omitzero"`
}

type AddressBookIdentity struct {
	ID   int64
	Name string
}

type ConflictListItem struct {
	ID                 int64
	AddressBook        AddressBookIdentity
	Status             carddavrecord.ConflictStatus
	LocalState         ConflictSideState
	RemoteState        ConflictSideState
	AllowedResolutions []ResolutionChoice
	UpdatedAt          time.Time
}

type ConflictDetail struct {
	ID                 int64
	AddressBook        AddressBookIdentity
	ReviewRevision     int64
	Status             carddavrecord.ConflictStatus
	Resolution         carddavrecord.ConflictResolution
	Base               ContactSummary
	Local              ContactSummary
	Remote             ContactSummary
	AllowedResolutions []ResolutionChoice
	UnsavedCardDetails []string
	CreatedAt          time.Time
	UpdatedAt          time.Time
	ResolvedAt         *time.Time
}

func publicAddressBookIdentity(id int64, name string) AddressBookIdentity {
	name = normalizePublicCardDAVText(name)
	name, _ = capPublicCardDAVText(name)
	return AddressBookIdentity{ID: id, Name: name}
}

func emptyContactSummary(state ConflictSideState) ContactSummary {
	return ContactSummary{State: state, Emails: []string{}, Phones: []string{}}
}

func projectConflictContact(body []byte, tombstone bool) ContactSummary {
	if tombstone {
		return emptyContactSummary(ConflictSideDeleted)
	}
	envelope, err := vcard.ParseResourceEnvelope(body)
	if err != nil {
		return emptyContactSummary(ConflictSideUnavailable)
	}
	summary := emptyContactSummary(ConflictSidePresent)
	emails := make(map[string]struct{})
	phones := make(map[string]struct{})
	for _, occurrence := range envelope.PropertyTree {
		property := occurrence.Property
		name := strings.ToUpper(property.Name)
		if name != "FN" && name != "EMAIL" && name != "TEL" {
			continue
		}
		var value, uri string
		if name == "FN" {
			value, err = vcard.FullNameValue(envelope.RenderMetadata.StoredVersion, property)
		} else {
			// Show the addresses a pull reads, which skips undecodable ones.
			decoded, decodeErr := vcard.DecodeLegacyRawValue(property)
			if decodeErr != nil {
				continue
			}
			property.RawValue = decoded
			value, uri, decodeErr = vcard.ContactPointValue(envelope.RenderMetadata.StoredVersion, property)
			if decodeErr != nil {
				continue
			}
			if uri != "" {
				value = uri[len("tel:"):]
			}
		}
		if err != nil {
			return emptyContactSummary(ConflictSideUnavailable)
		}
		value = normalizePublicCardDAVText(value)
		if value == "" {
			continue
		}
		if name == "FN" && summary.DisplayName != "" {
			continue
		}
		dedupeKey := value
		clipped, truncated := capPublicCardDAVText(value)
		summary.Truncated = summary.Truncated || truncated
		switch name {
		case "FN":
			if summary.DisplayName == "" {
				summary.DisplayName = clipped
			}
		case "EMAIL":
			if _, exists := emails[dedupeKey]; exists {
				continue
			}
			if len(summary.Emails) == maxPublicContactValues {
				summary.Truncated = true
				continue
			}
			emails[dedupeKey] = struct{}{}
			summary.Emails = append(summary.Emails, clipped)
		case "TEL":
			if _, exists := phones[dedupeKey]; exists {
				continue
			}
			if len(summary.Phones) == maxPublicContactValues {
				summary.Truncated = true
				continue
			}
			phones[dedupeKey] = struct{}{}
			summary.Phones = append(summary.Phones, clipped)
		}
	}
	if summary.DisplayName == "" {
		name, truncated := capPublicCardDAVText(normalizePublicCardDAVText(envelope.FallbackFullName()))
		summary.DisplayName = name
		summary.Truncated = summary.Truncated || truncated
	}
	return summary
}

func normalizePublicCardDAVText(value string) string {
	var cleaned strings.Builder
	cleaned.Grow(len(value))
	for _, r := range strings.ToValidUTF8(value, "") {
		if unicode.IsSpace(r) {
			cleaned.WriteByte(' ')
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		cleaned.WriteRune(r)
	}
	return strings.Join(strings.Fields(cleaned.String()), " ")
}

func capPublicCardDAVText(value string) (string, bool) {
	prefix := textcut.PrefixBytes(value, maxPublicCardDAVValueBytes)
	return prefix, len(prefix) < len(value)
}
