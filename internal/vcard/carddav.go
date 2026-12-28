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
