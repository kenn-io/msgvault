package vcard

import (
	"cmp"
	"slices"
	"strings"
)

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
	"custom label":    98,
	"custom field":    99,
}

// UnsavedCardDetails returns the plain-language names of non-empty details on a
// synced vCard envelope that are not mapped to msgvault person profile records
// and would be lost if the card is deleted on unpublish.
func UnsavedCardDetails(envelope ResourceEnvelope) []string {
	residue := ResidueWithMappings(envelope.PropertyTree, envelope.NativeMappings)
	if len(residue) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(residue))
	details := make([]string, 0, len(residue))
	for _, occurrence := range residue {
		label, ok := unsavedCardDetail(occurrence.Property)
		if !ok {
			continue
		}
		if _, dup := seen[label]; dup {
			continue
		}
		seen[label] = struct{}{}
		details = append(details, label)
	}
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

func unsavedCardDetail(property Property) (string, bool) {
	name := strings.ToUpper(strings.TrimSpace(property.Name))
	if name == "" || IsCardDAVServerOwned(name) || isRuntimeProperty(name) || name == "CLIENTPIDMAP" {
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
	case "TEL":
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
