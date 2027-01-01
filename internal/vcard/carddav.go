package vcard

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"slices"
	"strings"
)

// IsCardDAVServerOwned reports whether the server controls this property.
func IsCardDAVServerOwned(name string) bool {
	switch strings.ToUpper(name) {
	case "PRODID", "REV", "SOURCE", "CREATED", "LAST-MODIFIED":
		return true
	}
	return false
}

// CardDAVSemanticHash preserves the persisted CardDAV comparison format.
func (envelope ResourceEnvelope) CardDAVSemanticHash() (string, error) {
	properties := make([]SemanticProperty, 0, len(envelope.PropertyTree))
	for _, occurrence := range envelope.PropertyTree {
		property := occurrence.Property
		if IsCardDAVServerOwned(property.Name) {
			continue
		}
		properties = append(properties, NormalizeSemanticProperty(envelope.RenderMetadata.StoredVersion, property))
	}
	slices.SortFunc(properties, CompareSemanticProperties)
	encoded, err := json.Marshal(properties, json.Deterministic(true), json.FormatNilSliceAsNull(true), json.FormatNilMapAsNull(true), jsontext.EscapeForHTML(true), jsontext.EscapeForJS(true))
	if err != nil {
		return "", fmt.Errorf("encode semantic vCard: %w", err)
	}
	digest := sha256.Sum256(encoded)
	return hex.EncodeToString(digest[:]), nil
}

// ChatHandleOrdinals identifies properties generated from participant observations.
func (envelope ResourceEnvelope) ChatHandleOrdinals() map[int]bool {
	generated := make(map[int]bool)
	for _, mapping := range envelope.NativeMappings {
		if mapping.Table == "participant_contact_observations" {
			generated[mapping.Identity.Ordinal] = true
		}
	}
	return generated
}

// MatchesCardDAVChatRewrite compares a fresh server response with the exact
// outgoing hash after restoring only uniquely identifiable generated profiles.
// The original response and its stored hash keep the provider's spelling.
func (envelope ResourceEnvelope) MatchesCardDAVChatRewrite(body []byte, outgoingHash string) bool {
	generated := envelope.ChatHandleOrdinals()
	if len(generated) == 0 {
		return false
	}
	canonical, err := ParseResourceEnvelope(body)
	if err != nil {
		return false
	}
	for _, occurrence := range envelope.PropertyTree {
		if !generated[occurrence.Identity.Ordinal] {
			continue
		}
		property := occurrence.Property
		index := uniqueChatProfile(canonical, property)
		if index < 0 || uniqueChatProfile(envelope, property) < 0 {
			return false
		}
		canonical.PropertyTree[index].Property = property
	}
	hash, err := canonical.CardDAVSemanticHash()
	return err == nil && hash == outgoingHash
}

// MatchesCardDAVWriteConfirmation reports whether a freshly stored server card
// confirms the outgoing envelope after allowing only lossless server
// canonicalizations: generated chat-profile rewrites, case-only EMAIL folding,
// lossless TEL formatting normalization (preserving digits and parameters),
// and a server-synthesized structured N consistent with the outgoing FN when
// the outgoing card carried no N.
func (envelope ResourceEnvelope) MatchesCardDAVWriteConfirmation(body []byte, outgoingHash string) bool {
	canonical, err := ParseResourceEnvelope(body)
	if err != nil {
		return false
	}
	generated := envelope.ChatHandleOrdinals()
	for _, occurrence := range envelope.PropertyTree {
		property := occurrence.Property
		if generated[occurrence.Identity.Ordinal] {
			index := uniqueChatProfile(canonical, property)
			if index < 0 || uniqueChatProfile(envelope, property) < 0 {
				return false
			}
			canonical.PropertyTree[index].Property = property
			continue
		}
		if strings.EqualFold(property.Name, "EMAIL") || strings.EqualFold(property.Name, "TEL") {
			index := uniqueCanonicalContact(
				canonical, envelope.RenderMetadata.StoredVersion, property,
			)
			if index >= 0 && uniqueCanonicalContact(
				envelope, envelope.RenderMetadata.StoredVersion, property,
			) >= 0 {
				canonical.PropertyTree[index].Property = property
			}
		}
	}
	outgoingFN := ownFullName(envelope.PropertyTree)
	if !envelopeHasStructuredName(envelope) {
		if synthIdx := uniqueSynthesizedStructuredName(canonical, outgoingFN); synthIdx >= 0 {
			canonical.PropertyTree = slices.Delete(canonical.PropertyTree, synthIdx, synthIdx+1)
		}
	} else if genIdx := generatedStructuredNameIndex(envelope); genIdx >= 0 {
		if synthIdx := uniqueSynthesizedStructuredName(canonical, outgoingFN); synthIdx >= 0 {
			canonical.PropertyTree[synthIdx].Property = envelope.PropertyTree[genIdx].Property
		}
	}
	hash, err := canonical.CardDAVSemanticHash()
	return err == nil && hash == outgoingHash
}

func generatedStructuredNameIndex(envelope ResourceEnvelope) int {
	for i, occurrence := range envelope.PropertyTree {
		if occurrence.GeneratedName && isStructuredName(occurrence.Property) {
			return i
		}
	}
	return -1
}

func envelopeHasStructuredName(envelope ResourceEnvelope) bool {
	for _, occurrence := range envelope.PropertyTree {
		if isStructuredName(occurrence.Property) {
			return true
		}
	}
	return false
}

// uniqueSynthesizedStructuredName returns the index of a single structured N
// property on canonical whose non-empty components are consistent with fn, or
// -1 if canonical has zero or multiple N lines or the N does not match fn.
func uniqueSynthesizedStructuredName(canonical ResourceEnvelope, fn string) int {
	fn = strings.TrimSpace(fn)
	if fn == "" {
		return -1
	}
	index := -1
	for i, occurrence := range canonical.PropertyTree {
		if !isStructuredName(occurrence.Property) {
			continue
		}
		if index >= 0 {
			return -1
		}
		if !StructuredNameMatchesFullName(canonical.RenderMetadata.StoredVersion, occurrence.Property, fn) {
			return -1
		}
		index = i
	}
	return index
}

// StructuredNameMatchesFullName reports whether a structured N property is
// consistent with the given full name text: equal to givenNameOnly(fn), or its
// joined/individual non-empty components match fn case-insensitively across at
// most the five standard vCard N components.
func StructuredNameMatchesFullName(version Version, property Property, fn string) bool {
	fn = strings.TrimSpace(fn)
	if fn == "" {
		return false
	}
	raw, err := DecodeLegacyRawValue(property)
	if err != nil {
		return false
	}
	parts, err := SplitStructuredText(raw)
	if err != nil || len(parts) > 5 {
		return false
	}
	if assembled := strings.TrimSpace(structuredNameText(parts)); assembled != "" && strings.EqualFold(assembled, fn) {
		return true
	}
	if strings.EqualFold(strings.TrimSpace(property.RawValue), strings.TrimSpace(givenNameOnly(fn))) {
		return true
	}
	// Check that every non-empty component word appears in FN and vice versa,
	// so servers splitting "Ann Diaz" into "Diaz;Ann;;;" or "Ann;Diaz;;;" match
	// while a different name ("Ann Smith" vs "Diaz;Ann;;;") or empty N does not.
	fnTokens := normalizedNameTokens(fn)
	if len(fnTokens) == 0 {
		return false
	}
	nTokens := make([]string, 0, len(parts))
	for _, part := range parts {
		nTokens = append(nTokens, normalizedNameTokens(part)...)
	}
	if len(nTokens) == 0 {
		return false
	}
	slices.Sort(fnTokens)
	slices.Sort(nTokens)
	return slices.Equal(fnTokens, nTokens)
}

func normalizedNameTokens(value string) []string {
	fields := strings.Fields(strings.ToLower(strings.TrimSpace(value)))
	tokens := make([]string, 0, len(fields))
	for _, field := range fields {
		trimmed := strings.Trim(field, ",;.")
		if trimmed != "" {
			tokens = append(tokens, trimmed)
		}
	}
	return tokens
}

func uniqueCanonicalContact(envelope ResourceEnvelope, wantVersion Version, want Property) int {
	index := -1
	for i, occurrence := range envelope.PropertyTree {
		if sameCanonicalContact(
			envelope.RenderMetadata.StoredVersion, occurrence.Property,
			wantVersion, want,
		) {
			if index >= 0 {
				return -1
			}
			index = i
		}
	}
	return index
}

// CanonicalCosmeticPhone removes only purely visual formatting separators
// (spaces, tabs, non-breaking spaces, hyphens, parentheses, and dots) while
// preserving dialing pauses (',' and ';'), DTMF symbols ('*' and '#'), leading
// '+', and without inventing a country code.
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

const propTEL = "TEL"

func sameCanonicalContact(leftVersion Version, left Property, rightVersion Version, right Property) bool {
	if !strings.EqualFold(left.Name, right.Name) {
		return false
	}
	leftSem := NormalizeSemanticProperty(leftVersion, left)
	rightSem := NormalizeSemanticProperty(rightVersion, right)
	if leftSem.Group != rightSem.Group {
		return false
	}
	if slices.CompareFunc(leftSem.Parameters, rightSem.Parameters, func(a, b SemanticParameter) int {
		if c := strings.Compare(a.Name, b.Name); c != 0 {
			return c
		}
		return slices.Compare(a.Values, b.Values)
	}) != 0 {
		return false
	}
	switch strings.ToUpper(left.Name) {
	case "EMAIL":
		if leftSem.ValueType != rightSem.ValueType {
			return false
		}
		lv, _, lerr := ContactPointValue(leftVersion, left)
		rv, _, rerr := ContactPointValue(rightVersion, right)
		return lerr == nil && rerr == nil && lv != "" && strings.EqualFold(lv, rv)
	case propTEL:
		isTelValueType := func(vt string) bool {
			return vt == "" || vt == "text" || vt == valueTypeURI
		}
		if leftSem.ValueType != rightSem.ValueType && (!isTelValueType(leftSem.ValueType) || !isTelValueType(rightSem.ValueType)) {
			return false
		}
		lv, luri, lerr := ContactPointValue(leftVersion, left)
		rv, ruri, rerr := ContactPointValue(rightVersion, right)
		if lerr != nil || rerr != nil {
			return false
		}
		if IsURIValue(lv) || IsURIValue(rv) {
			return leftSem.ValueType == rightSem.ValueType && lv == rv && luri == ruri
		}
		lNorm := CanonicalCosmeticPhone(lv)
		rNorm := CanonicalCosmeticPhone(rv)
		if lNorm == "" || lNorm != rNorm {
			return false
		}
		lParams := OrderedTelephoneParameters(luri)
		rParams := OrderedTelephoneParameters(ruri)
		return slices.Equal(lParams, rParams)
	default:
		return false
	}
}
