// Package vcard parses and renders vCard documents and projects them into the
// legacy contact shape used by message importers.
package vcard

import (
	"errors"
	"fmt"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/textimport"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/encoding/ianaindex"
)

// Contact is a single parsed vCard entry.
type Contact struct {
	FullName string
	Phones   []string // normalized to E.164
	Emails   []string // lowercased
}

// ParseFileOptions controls optional vCard projection behavior.
// NormalizePhone receives the decoded phone candidate after tel URI and
// phone-context assembly. A nil callback uses the package normalizer.
type ParseFileOptions struct {
	NormalizePhone func(string) string
}

// ParseFile reads a vCard file and projects its contact identity fields.
func ParseFile(path string) ([]Contact, error) {
	return ParseFileWithOptions(path, ParseFileOptions{})
}

// ParseFileWithOptions reads a vCard file and projects its contact identity
// fields with optional phone normalization.
func ParseFileWithOptions(path string, options ParseFileOptions) ([]Contact, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("open vCard %q: %w", path, err)
	}
	defer func() { _ = file.Close() }()

	document, err := Decode(file)
	if err != nil {
		return nil, fmt.Errorf("decode vCard %q: %w", path, err)
	}

	normalize := options.NormalizePhone
	if normalize == nil {
		normalize = normalizePhone
	}

	contacts := make([]Contact, 0, len(document.Cards))
	for _, card := range document.Cards {
		var contact Contact
		fullNameRank := unrankedPreference
		for _, property := range card.Properties {
			switch {
			case strings.EqualFold(property.Name, "FN"):
				name, decodeErr := decodeLegacyText(property)
				if decodeErr != nil {
					return nil, fmt.Errorf("decode FN in %q: %w", path, decodeErr)
				}
				name = strings.TrimSpace(name)
				if rank := preferenceRank(property); name != "" && rank <= fullNameRank {
					contact.FullName = name
					fullNameRank = rank
				}
			case strings.EqualFold(property.Name, "TEL"):
				phone, decodeErr := decodeLegacyText(property)
				if decodeErr != nil {
					return nil, fmt.Errorf("decode TEL in %q: %w", path, decodeErr)
				}
				if normalized := normalizeLegacyPhone(strings.TrimSpace(phone), normalize); normalized != "" {
					contact.Phones = append(contact.Phones, normalized)
				}
			case strings.EqualFold(property.Name, "EMAIL"):
				email, decodeErr := decodeLegacyText(property)
				if decodeErr != nil {
					return nil, fmt.Errorf("decode EMAIL in %q: %w", path, decodeErr)
				}
				email = strings.ToLower(strings.TrimSpace(email))
				if email != "" && strings.Contains(email, "@") {
					contact.Emails = append(contact.Emails, email)
				}
			}
		}
		if contact.FullName == "" {
			contact.FullName = card.structuredName()
		}
		if contact.FullName != "" || len(contact.Phones) > 0 || len(contact.Emails) > 0 {
			contacts = append(contacts, contact)
		}
	}
	return contacts, nil
}

// unrankedPreference ranks a property without a valid PREF below every
// ranked one.
const unrankedPreference = 101

// preferenceRank returns the property's PREF value (1 is most preferred) or
// unrankedPreference when PREF is absent or outside 1..100.
func preferenceRank(property Property) int {
	for _, parameter := range property.ParametersNamed("PREF") {
		for _, value := range parameter.Values {
			if rank, err := strconv.Atoi(strings.TrimSpace(value.Decoded)); err == nil && rank >= 1 && rank < unrankedPreference {
				return rank
			}
		}
	}
	return unrankedPreference
}

func decodeLegacyText(property Property) (string, error) {
	raw, err := DecodeLegacyRawValue(property)
	if err != nil {
		return "", err
	}
	return UnescapeText(raw)
}

// DecodeLegacyRawValue performs the legacy transfer and character-set
// decoding while preserving vCard syntax escapes and structured delimiters.
// Callers that need a TEXT value can apply UnescapeText afterwards; canonical
// v4 rendering must keep those delimiters in values such as N and ADR.
func DecodeLegacyRawValue(property Property) (string, error) {
	raw, quotedPrintable, err := decodeLegacyTransfer(property)
	if err != nil {
		return "", err
	}
	if quotedPrintable {
		raw = escapeDecodedLineBreaks(raw)
	}
	return raw, nil
}

// FullNameValue returns the text of an FN property, undoing legacy transfer and
// character-set encoding. FN is always text, so a VALUE parameter does not
// exempt it from the text checks. An undecodable name keeps its undecoded text,
// so a malformed card still shows a name and cannot fail the sync that carries
// it.
func FullNameValue(version Version, property Property) (string, error) {
	if raw, err := decodeLegacyRawText(version, property); err == nil {
		if value, err := UnescapeText(raw); err == nil {
			return value, nil
		}
	}
	raw := strings.ToValidUTF8(property.RawValue, "\uFFFD")
	if version == Version21 {
		raw = escapeLegacyBackslashes(raw)
	}
	return UnescapeText(raw)
}

// decodeLegacyRawText undoes a value's legacy encoding and returns it with the
// text escapes vCard 3 and 4 expect. vCard 2.1 knows no backslash escapes
// beyond "\;", so its literal backslashes are escaped before the decoded line
// breaks are.
func decodeLegacyRawText(version Version, property Property) (string, error) {
	raw, quotedPrintable, err := decodeLegacyTransfer(property)
	if err != nil {
		return "", err
	}
	if version == Version21 {
		raw = escapeLegacyBackslashes(raw)
	}
	if quotedPrintable {
		raw = escapeDecodedLineBreaks(raw)
	}
	return raw, nil
}

// decodeLegacyTransfer undoes the quoted-printable transfer encoding and the
// declared charset of a legacy value and reports whether it was
// quoted-printable. Line breaks are left as decoded: a quoted-printable body
// in a multibyte charset (UTF-16) carries CR and LF bytes inside its code
// units, and rewriting them before the charset decode corrupts it, so callers
// escape them only once the value is UTF-8.
func decodeLegacyTransfer(property Property) (string, bool, error) {
	raw := property.RawValue
	quotedPrintable := propertyIsQuotedPrintable(property)
	if quotedPrintable {
		decoded, err := DecodeQuotedPrintable(raw)
		if err != nil {
			return "", false, err
		}
		raw = decoded
	}
	charset := propertyCharset(property)
	if charset != "" && !strings.EqualFold(charset, "UTF-8") && !strings.EqualFold(charset, "UTF8") {
		encoding, err := ianaindex.MIME.Encoding(charset)
		if err != nil {
			return "", false, fmt.Errorf("resolve charset %q: %w", charset, err)
		}
		if encoding == nil {
			return "", false, fmt.Errorf("charset %q is not supported", charset)
		}
		decoded, err := encoding.NewDecoder().String(raw)
		if err != nil {
			return "", false, fmt.Errorf("decode charset %q: %w", charset, err)
		}
		raw = decoded
	}
	if !utf8.ValidString(raw) {
		if charset != "" {
			return "", false, errors.New("decoded text is not valid UTF-8")
		}
		// vCard 2.1 leaves the charset of undeclared text to the producer, and
		// ISO-8859-1 is what those producers wrote in practice. Every byte
		// sequence decodes under it, so undeclared non-UTF-8 text is read as
		// Latin-1 rather than refused, and the card stays canonicalizable.
		decoded, err := charmap.ISO8859_1.NewDecoder().String(raw)
		if err != nil {
			return "", false, fmt.Errorf("decode undeclared legacy text as ISO-8859-1: %w", err)
		}
		raw = decoded
	}
	return raw, quotedPrintable, nil
}

// escapeDecodedLineBreaks turns the literal line breaks a quoted-printable
// value may carry (=0D=0A in vCard 2.1 NOTE and ADR values) into the vCard
// text escape, which is the only form a content line can hold them in. Only
// line breaks are touched: structured delimiters and existing escapes pass
// through untouched.
func escapeDecodedLineBreaks(value string) string {
	if !strings.ContainsAny(value, "\r\n") {
		return value
	}
	replacer := strings.NewReplacer("\r\n", "\\n", "\r", "\\n", "\n", "\\n")
	return replacer.Replace(value)
}

func propertyCharset(property Property) string {
	for _, parameter := range property.ParametersNamed("CHARSET") {
		if len(parameter.Values) > 0 {
			return strings.TrimSpace(parameter.Values[0].Decoded)
		}
	}
	return ""
}

func propertyIsQuotedPrintable(property Property) bool {
	for _, parameter := range property.Parameters {
		for _, value := range parameter.Values {
			if !strings.EqualFold(value.Decoded, "QUOTED-PRINTABLE") {
				continue
			}
			if strings.EqualFold(parameter.Name, "ENCODING") ||
				parameter.Bare {
				return true
			}
		}
	}
	return false
}

// normalizePhone normalizes a vCard phone number through the same path used by
// message imports, keeping the lookup keys symmetric across sources.
func normalizePhone(raw string) string {
	normalized, err := textimport.NormalizePhone(raw)
	if err != nil {
		return ""
	}
	return normalized
}

func normalizeLegacyPhone(raw string, normalize func(string) string) string {
	subscriber, _ := decodeTelephoneEndpoint(raw)
	return normalize(subscriber)
}

func decodeTelephoneEndpoint(raw string) (string, []string) {
	if len(raw) < len("tel:") || !strings.EqualFold(raw[:len("tel:")], "tel:") {
		return raw, nil
	}
	parts := strings.Split(raw[len("tel:"):], ";")
	subscriber, err := url.PathUnescape(parts[0])
	if err != nil {
		return "", nil
	}
	var parameters []string
	for _, part := range parts[1:] {
		name, value, found := strings.Cut(part, "=")
		decoded, err := url.PathUnescape(value)
		if err != nil {
			if found && strings.EqualFold(name, "phone-context") && !strings.HasPrefix(subscriber, "+") {
				return "", nil
			}
			decoded = value
		}
		name = strings.ToLower(name)
		if found && name == "phone-context" && strings.HasPrefix(decoded, "+") {
			if !strings.HasPrefix(subscriber, "+") {
				subscriber = decoded + subscriber
			}
			continue
		}
		if found && name == "phone-context" {
			if !strings.HasPrefix(subscriber, "+") {
				return "", nil
			}
			decoded = strings.ToLower(decoded)
		}
		if found {
			name += "=" + decoded
		}
		parameters = append(parameters, name)
	}
	slices.Sort(parameters)
	return subscriber, parameters
}

// TelephoneParameters returns endpoint parameters after numeric phone-context assembly.
func TelephoneParameters(raw string) []string {
	_, parameters := decodeTelephoneEndpoint(strings.TrimSpace(raw))
	return parameters
}

// TelephoneNumber extracts the subscriber and phone context without URI parameters.
func TelephoneNumber(raw string) string {
	return normalizeLegacyPhone(strings.TrimSpace(raw), func(value string) string { return value })
}

// TelephoneDialValue extracts the subscriber and numeric phone context along
// with any bare semicolon dialing-pause segments (parts without '='), while
// omitting RFC 3966 key=value parameters such as ext.
func TelephoneDialValue(raw string) string {
	raw = strings.TrimSpace(raw)
	if len(raw) < len("tel:") || !strings.EqualFold(raw[:len("tel:")], "tel:") {
		return raw
	}
	parts := strings.Split(raw[len("tel:"):], ";")
	subscriber, err := url.PathUnescape(parts[0])
	if err != nil {
		return ""
	}
	var pauses strings.Builder
	for _, part := range parts[1:] {
		name, value, found := strings.Cut(part, "=")
		if !found {
			decoded, err := url.PathUnescape(part)
			if err != nil {
				decoded = part
			}
			pauses.WriteByte(';')
			pauses.WriteString(decoded)
			continue
		}
		decoded, err := url.PathUnescape(value)
		if err != nil {
			if strings.EqualFold(name, "phone-context") && !strings.HasPrefix(subscriber, "+") {
				return ""
			}
			decoded = value
		}
		if strings.EqualFold(name, "phone-context") {
			if strings.HasPrefix(decoded, "+") {
				if !strings.HasPrefix(subscriber, "+") {
					subscriber = decoded + subscriber
				}
			} else if !strings.HasPrefix(subscriber, "+") {
				return ""
			}
		}
	}
	return subscriber + pauses.String()
}

// CanonicalCosmeticPhone removes only purely visual formatting separators
// (spaces, tabs, non-breaking spaces, hyphens, parentheses, and dots) while
// preserving dialing pauses (',' and ';'), DTMF symbols ('*' and '#'), and
// leading '+', without inventing a country code.
func CanonicalCosmeticPhone(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	var b strings.Builder
	b.Grow(len(trimmed))
	for _, r := range trimmed {
		switch r {
		case ' ', '\t', '\u00a0', '-', '(', ')', '.':
			continue
		default:
			if r >= 'A' && r <= 'Z' {
				r += 'a' - 'A'
			}
			b.WriteRune(r)
		}
	}
	return b.String()
}

func (c Card) structuredName() string {
	for _, property := range c.PropertiesNamed("N") {
		if name := structuredNameText(fallbackComponents(property)); name != "" {
			return name
		}
	}
	return ""
}

// Skip unreadable fallback fields so the rest of the card can still be imported.
func fallbackComponents(property Property) []string {
	raw, err := DecodeLegacyRawValue(property)
	if err != nil {
		return nil
	}
	parts, err := SplitStructuredText(raw)
	if err != nil {
		return nil
	}
	return parts
}

// FallbackFullName prefers a structured name to the organization without its units.
func (e ResourceEnvelope) FallbackFullName() string {
	var card Card
	for _, occurrence := range e.PropertyTree {
		card.Properties = append(card.Properties, occurrence.Property)
	}
	if name := card.structuredName(); name != "" {
		return name
	}
	for _, property := range card.PropertiesNamed("ORG") {
		if parts := fallbackComponents(property); len(parts) > 0 {
			if name := strings.TrimSpace(parts[0]); name != "" {
				return name
			}
		}
	}
	return ""
}

// AmbiguousContactKeys returns the keys that named cards list under
// different names, ignoring case.
func AmbiguousContactKeys(contacts []Contact, keys func(Contact) []string) map[string]bool {
	names := make(map[string]string)
	ambiguous := make(map[string]bool)
	for _, contact := range contacts {
		if contact.FullName == "" {
			continue
		}
		for _, key := range keys(contact) {
			name, seen := names[key]
			if !seen {
				names[key] = contact.FullName
			} else if !strings.EqualFold(name, contact.FullName) {
				ambiguous[key] = true
			}
		}
	}
	return ambiguous
}
