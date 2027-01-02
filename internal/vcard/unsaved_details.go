package vcard

import (
	"cmp"
	"slices"
	"strings"
)

const unsavedPropTEL = "TEL"

var unsavedDetailPriority = map[string]int{
	"birthday":        1,
	"address":         2,
	"photo":           3,
	"note":            4,
	"company":         5,
	"job title":       6,
	"role":            7,
	"anniversary":     8,
	"nickname":        9,
	"structured name": 10,
	"website":         11,
	"social profile":  12,
	"chat handle":     13,
	"categories":      14,
	"related contact": 15,
	"email label":     16,
	"phone label":     17,
	"custom label":    98,
	"custom field":    99,
}

// SavedCardDetails describes profile values already stored for a person so
// contact-point labels already kept in the profile and legacy unmapped FN
// values matching the person's display name are not reported as unsaved.
type SavedCardDetails struct {
	ContactPointTypes map[int64][]string
	DisplayName       string
}

// UnsavedCardDetails returns the plain-language names of non-empty details on a
// synced vCard envelope that are not mapped to msgvault person profile records
// and would be lost if the card is deleted on unpublish.
func UnsavedCardDetails(envelope ResourceEnvelope) []string {
	return UnsavedCardDetailsWithSaved(envelope, SavedCardDetails{})
}

// UnsavedCardDetailsWithSaved is like UnsavedCardDetails, using saved profile
// details so values already stored in the person profile are not reported as
// unsaved.
func UnsavedCardDetailsWithSaved(envelope ResourceEnvelope, saved SavedCardDetails) []string {
	seen := make(map[string]struct{})
	var details []string
	add := func(label string) {
		if label == "" {
			return
		}
		if _, dup := seen[label]; dup {
			return
		}
		seen[label] = struct{}{}
		details = append(details, label)
	}

	savedDisplayName := strings.TrimSpace(saved.DisplayName)
	residue := ResidueWithMappings(envelope.PropertyTree, envelope.NativeMappings)
	for _, occurrence := range residue {
		if savedDisplayName != "" && isSavedPlainFullName(envelope.RenderMetadata.StoredVersion, occurrence.Property, savedDisplayName) {
			continue
		}
		if label, ok := unsavedCardDetail(occurrence.Property); ok {
			add(label)
		}
	}

	mappedRowByIdentity := make(map[string]int64, len(envelope.NativeMappings))
	for _, mapping := range envelope.NativeMappings {
		if mapping.Table == "person_contact_points" {
			mappedRowByIdentity[mapping.Identity.Key()] = mapping.RowID
		}
	}
	for _, occurrence := range envelope.PropertyTree {
		name := strings.ToUpper(strings.TrimSpace(occurrence.Property.Name))
		if name != "EMAIL" && name != unsavedPropTEL {
			continue
		}
		rowID, mapped := mappedRowByIdentity[occurrence.Identity.Key()]
		if !mapped {
			continue
		}
		if hasUnsavedTypeLabel(occurrence.Property, saved.ContactPointTypes[rowID]) {
			add(contactLabelName(name))
		}
	}

	return sortUnsavedCardDetails(details)
}

func isSavedPlainFullName(version Version, property Property, savedDisplayName string) bool {
	if !strings.EqualFold(strings.TrimSpace(property.Name), "FN") || property.Group != "" || len(property.Parameters) > 0 {
		return false
	}
	value, err := FullNameValue(version, property)
	if err != nil {
		return false
	}
	return strings.TrimSpace(value) == savedDisplayName
}

// UnsavedRawCardDetails returns plain-language names of details on a raw vCard
// body (without NativeMappings) that msgvault's core person fields (FN and
// EMAIL/TEL values) do not keep.
func UnsavedRawCardDetails(body []byte) []string {
	return UnsavedRawCardDetailsWithSaved(body, nil)
}

// UnsavedRawCardDetailsWithSaved is like UnsavedRawCardDetails, consulting
// saved TYPE tokens keyed by "EMAIL\x00<lowercased-value>" or
// "TEL\x00<lowercased-value>".
func UnsavedRawCardDetailsWithSaved(body []byte, savedLabelsByValue map[string][]string) []string {
	if len(body) == 0 {
		return nil
	}
	envelope, err := ParseResourceEnvelope(body)
	if err != nil {
		return nil
	}
	seen := make(map[string]struct{})
	var details []string
	add := func(label string) {
		if label == "" {
			return
		}
		if _, dup := seen[label]; dup {
			return
		}
		seen[label] = struct{}{}
		details = append(details, label)
	}
	for _, occurrence := range envelope.PropertyTree {
		name := strings.ToUpper(strings.TrimSpace(occurrence.Property.Name))
		switch name {
		case "FN":
			continue
		case "EMAIL", unsavedPropTEL:
			if !hasUnsavedPropertyContent(name, occurrence.Property) {
				continue
			}
			key := rawContactLabelKey(envelope.RenderMetadata.StoredVersion, name, occurrence.Property)
			if hasUnsavedTypeLabel(occurrence.Property, savedLabelsByValue[key]) {
				add(contactLabelName(name))
			}
		default:
			if label, ok := unsavedCardDetail(occurrence.Property); ok {
				add(label)
			}
		}
	}
	return sortUnsavedCardDetails(details)
}

func sortUnsavedCardDetails(details []string) []string {
	if len(details) == 0 {
		return nil
	}
	slices.SortFunc(details, func(a, b string) int {
		pa, aHas := unsavedDetailPriority[a]
		if !aHas {
			pa = 50
		}
		pb, bHas := unsavedDetailPriority[b]
		if !bHas {
			pb = 50
		}
		if c := cmp.Compare(pa, pb); c != 0 {
			return c
		}
		return cmp.Compare(a, b)
	})
	return details
}

func rawContactLabelKey(version Version, name string, property Property) string {
	decoded, err := DecodeLegacyRawValue(property)
	if err == nil {
		property.RawValue = decoded
	}
	value, uri, err := ContactPointValue(version, property)
	if err != nil {
		value = property.RawValue
	} else if uri != "" {
		value = strings.TrimPrefix(uri, "tel:")
	}
	return name + "\x00" + strings.ToLower(strings.TrimSpace(value))
}

func contactLabelName(name string) string {
	if name == unsavedPropTEL {
		return "phone label"
	}
	return "email label"
}

func unsavedTypeLabels(property Property) []string {
	var tokens []string
	for _, param := range property.ParametersNamed("TYPE") {
		for _, value := range param.Values {
			raw := cmp.Or(value.Decoded, value.Raw)
			for part := range strings.SplitSeq(raw, ",") {
				token := strings.ToLower(strings.TrimSpace(part))
				if token == "" || token == "internet" || token == "voice" || token == "pref" {
					continue
				}
				if !slices.Contains(tokens, token) {
					tokens = append(tokens, token)
				}
			}
		}
	}
	return tokens
}

func hasUnsavedTypeLabel(property Property, saved []string) bool {
	tokens := unsavedTypeLabels(property)
	if len(tokens) == 0 {
		return false
	}
	if len(saved) == 0 {
		return true
	}
	savedSet := make(map[string]struct{}, len(saved))
	for _, token := range saved {
		normalized := strings.ToLower(strings.TrimSpace(token))
		if normalized != "" {
			savedSet[normalized] = struct{}{}
		}
	}
	for _, token := range tokens {
		if _, ok := savedSet[token]; !ok {
			return true
		}
	}
	return false
}

func unsavedCardDetail(property Property) (string, bool) {
	name := strings.ToUpper(strings.TrimSpace(property.Name))
	if name == "" || IsCardDAVServerOwned(name) || isRuntimeProperty(name) || name == "CLIENTPIDMAP" || name == "X-ABUID" {
		return "", false
	}
	if name == "KIND" {
		value := strings.TrimSpace(property.RawValue)
		if value == "" || strings.EqualFold(value, "individual") {
			return "", false
		}
		return "contact kind", true
	}
	if name == "X-ADDRESSBOOKSERVER-KIND" {
		value := strings.TrimSpace(property.RawValue)
		if value == "" || strings.EqualFold(value, "individual") || strings.EqualFold(value, "person") {
			return "", false
		}
		return "contact kind", true
	}
	if !hasUnsavedPropertyContent(name, property) {
		return "", false
	}
	return unsavedCardDetailLabel(name), true
}

func hasUnsavedPropertyContent(name string, property Property) bool {
	switch name {
	case "N", "ORG", "GENDER":
		return strings.TrimSpace(strings.ReplaceAll(property.RawValue, ";", "")) != ""
	case "ADR":
		if strings.TrimSpace(strings.ReplaceAll(property.RawValue, ";", "")) != "" {
			return true
		}
		for _, param := range property.Parameters {
			if !strings.EqualFold(param.Name, "LABEL") {
				continue
			}
			for _, v := range param.Values {
				if strings.TrimSpace(cmp.Or(v.Decoded, v.Raw)) != "" {
					return true
				}
			}
		}
		return false
	case "CATEGORIES", "NICKNAME":
		return strings.TrimSpace(strings.ReplaceAll(property.RawValue, ",", "")) != ""
	default:
		return strings.TrimSpace(property.RawValue) != ""
	}
}

func unsavedCardDetailLabel(name string) string {
	switch name {
	case "BDAY":
		return "birthday"
	case "ADR":
		return "address"
	case "PHOTO":
		return "photo"
	case "NOTE":
		return "note"
	case "ORG":
		return "company"
	case "TITLE":
		return "job title"
	case "ROLE":
		return "role"
	case "ANNIVERSARY":
		return "anniversary"
	case "NICKNAME":
		return "nickname"
	case "N":
		return "structured name"
	case "FN":
		return "name"
	case "EMAIL":
		return "email"
	case unsavedPropTEL:
		return "phone number"
	case "URL":
		return "website"
	case "IMPP":
		return "chat handle"
	case "SOCIALPROFILE", "X-SOCIALPROFILE":
		return "social profile"
	case "CATEGORIES":
		return "categories"
	case "RELATED", "X-ABRELATEDNAMES":
		return "related contact"
	case "LOGO":
		return "logo"
	case "SOUND":
		return "sound"
	case "KEY":
		return "public key"
	case "GENDER":
		return "gender"
	case "GRAMGENDER":
		return "grammatical gender"
	case "PRONOUNS":
		return "pronouns"
	case "LANG", "LANGUAGE":
		return "language"
	case "TZ":
		return "time zone"
	case "GEO":
		return "location"
	case "BIRTHPLACE":
		return "birthplace"
	case "DEATHDATE":
		return "death date"
	case "DEATHPLACE":
		return "deathplace"
	case "EXPERTISE":
		return "expertise"
	case "HOBBY":
		return "hobby"
	case "INTEREST":
		return "interest"
	case "FBURL", "CALURI", "CALADRURI":
		return "calendar link"
	case "CONTACT-URI":
		return "contact link"
	case "ORG-DIRECTORY":
		return "organization directory"
	case "X-ABDATE":
		return "date"
	case "X-PHONETIC-FIRST-NAME", "X-PHONETIC-LAST-NAME", "X-PHONETIC-MIDDLE-NAME", "X-PHONETIC-ORG":
		return "phonetic name"
	case "X-MAIDENNAME":
		return "maiden name"
	case "X-ABLABEL":
		return "custom label"
	default:
		return "custom field"
	}
}
