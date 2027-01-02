package vcard

import (
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strings"
	"unicode/utf8"
)

var ErrResourceOwnershipMismatch = errors.New("vCard resource ownership cannot be matched unambiguously")

// semanticKeys returns the semantic identity of each property in the envelope.
// A legacy value may hold bytes in a declared charset, which JSON text cannot
// carry, so such a value is keyed by its base64 form.
func semanticKeys(envelope ResourceEnvelope) ([]string, error) {
	keys := make([]string, len(envelope.PropertyTree))
	for i, occurrence := range envelope.PropertyTree {
		property := NormalizeSemanticProperty(envelope.RenderMetadata.StoredVersion, occurrence.Property)
		prefix := ""
		if !utf8.ValidString(property.RawValue) {
			prefix = "base64:"
			property.RawValue = base64.StdEncoding.EncodeToString([]byte(property.RawValue))
		}
		encoded, err := json.Marshal(property, json.Deterministic(true))
		if err != nil {
			return nil, fmt.Errorf("encode vCard property %s: %w", occurrence.Property.Name, err)
		}
		keys[i] = prefix + string(encoded)
	}
	return keys, nil
}

// RebindResourceOwnership matches equal properties one-to-one onto fresh
// canonical bytes. Unknown and changed properties remain residue. requireAll is
// used for confirmation of an outgoing artifact; an inbound refresh may drop
// ownership whose original value is no longer present or distinguishable.
func RebindResourceOwnership(prepared, canonical ResourceEnvelope, requireAll bool) (ResourceEnvelope, error) {
	return RebindResourceOwnershipWithOptions(prepared, canonical, requireAll, requireAll)
}

func RebindResourceOwnershipWithOptions(prepared, canonical ResourceEnvelope, requireAll, matchCanonicalContacts bool) (ResourceEnvelope, error) {
	preparedKeys, err := semanticKeys(prepared)
	if err != nil {
		return ResourceEnvelope{}, err
	}
	canonicalKeys, err := semanticKeys(canonical)
	if err != nil {
		return ResourceEnvelope{}, err
	}
	canonical = cloneResourceEnvelope(canonical)
	preparedByIdentity := make(map[string]PropertyOccurrence)
	preparedKeyByIdentity := make(map[string]string)
	preparedPosition := make(map[string]int)
	preparedCount := make(map[string]int)
	canonicalBySemantic := make(map[string][]int)
	for index, occurrence := range prepared.PropertyTree {
		k := preparedKeys[index]
		preparedByIdentity[occurrence.Identity.Key()] = occurrence
		preparedKeyByIdentity[occurrence.Identity.Key()] = k
		preparedPosition[occurrence.Identity.Key()] = preparedCount[k]
		preparedCount[k]++
	}
	for index, k := range canonicalKeys {
		canonicalBySemantic[k] = append(canonicalBySemantic[k], index)
	}
	for preparedIndex, occurrence := range prepared.PropertyTree {
		if !occurrence.GeneratedFullName {
			continue
		}
		k := preparedKeys[preparedIndex]
		matches := canonicalBySemantic[k]
		if len(matches) != preparedCount[k] {
			if requireAll {
				return ResourceEnvelope{}, ErrResourceOwnershipMismatch
			}
			continue
		}
		index := matches[preparedPosition[occurrence.Identity.Key()]]
		canonical.PropertyTree[index].GeneratedFullName = true
	}
	// A derived N stays ours only while the card still has it next to the FN it
	// came from. After any other edit to the name it belongs to the provider.
	ownFN := ownFullName(canonical.PropertyTree)
	preparedOwnFN := ownFullName(prepared.PropertyTree)
	fn := cardFullName(canonical.PropertyTree)
	preparedFN := cardFullName(prepared.PropertyTree)
	if derived := slices.IndexFunc(prepared.PropertyTree, func(occurrence PropertyOccurrence) bool { return occurrence.GeneratedName }); derived >= 0 {
		name := prepared.PropertyTree[derived]
		current := (strings.EqualFold(preparedOwnFN, ownFN) && name.Property.RawValue == givenNameOnly(ownFN)) ||
			(fn != "" && strings.EqualFold(preparedFN, fn) &&
				(name.Property.RawValue == givenNameOnly(fn) ||
					StructuredNameMatchesFullName(canonical.RenderMetadata.StoredVersion, name.Property, fn)))
		matched := false
		for index, k := range canonicalKeys {
			if current && k == preparedKeys[derived] {
				canonical.PropertyTree[index].GeneratedName = true
				matched = true
			} else {
				canonical.PropertyTree[index].GeneratedName = false
			}
		}
		if !matched && matchCanonicalContacts && fn != "" {
			if matchIdx := uniqueSynthesizedStructuredName(canonical, fn); matchIdx >= 0 {
				canonical.PropertyTree[matchIdx].GeneratedName = true
			}
		}
	} else if matchCanonicalContacts && !envelopeHasStructuredName(prepared) && fn != "" {
		// On write confirmation (for example vCard 4.0 where no N was sent),
		// claim a unique server-synthesized N matching FN so later local
		// renames replace or remove it instead of leaving stale components.
		if matchIdx := uniqueSynthesizedStructuredName(canonical, fn); matchIdx >= 0 {
			canonical.PropertyTree[matchIdx].GeneratedName = true
		}
	}
	canonical.NativeMappings = nil
	for _, mapping := range prepared.NativeMappings {
		occurrence, ok := preparedByIdentity[mapping.Identity.Key()]
		if !ok {
			return ResourceEnvelope{}, ErrResourceOwnershipMismatch
		}
		k := preparedKeyByIdentity[mapping.Identity.Key()]
		matches := canonicalBySemantic[k]
		if len(matches) == 0 && mapping.Table == "participant_contact_observations" {
			// Providers can add a group or spell out a default URI type. Only
			// rebind a unique generated profile, never a lookalike in residue.
			if index := uniqueChatProfile(canonical, occurrence.Property); index >= 0 && uniqueChatProfile(prepared, occurrence.Property) >= 0 {
				matches = []int{index}
			}
		}
		if matchCanonicalContacts && len(matches) == 0 && (strings.EqualFold(occurrence.Property.Name, "EMAIL") || strings.EqualFold(occurrence.Property.Name, propTEL)) {
			// On write confirmation and collision fencing, servers may lowercase
			// EMAIL or cosmetically reformat TEL without losing pauses, digits,
			// or URI parameters. Rebind only when unambiguous; inbound pulls keep
			// exact matching so remote edits import.
			if index := uniqueCanonicalContact(canonical, prepared.RenderMetadata.StoredVersion, occurrence.Property); index >= 0 &&
				uniqueCanonicalContact(prepared, prepared.RenderMetadata.StoredVersion, occurrence.Property) >= 0 {
				matches = []int{index}
			}
		}
		if len(matches) != preparedCount[k] {
			if requireAll {
				return ResourceEnvelope{}, ErrResourceOwnershipMismatch
			}
			continue
		}
		// The semantic key includes wire identity (group, PID, PROP-ID, ALTID).
		// Equal duplicates retain their occurrence order, independently of the
		// order in which native mappings are stored.
		index := matches[preparedPosition[mapping.Identity.Key()]]
		mapping.Identity = canonical.PropertyTree[index].Identity
		canonical.NativeMappings = append(canonical.NativeMappings, mapping)
	}
	canonical.Residue = ResidueWithMappings(canonical.PropertyTree, canonical.NativeMappings)
	if _, err := MarshalResourceMetadata(canonical); err != nil {
		return ResourceEnvelope{}, err
	}
	return canonical, nil
}

// SameChatProfile tolerates provider spelling changes only when comparing
// generated profiles. Persisted semantic hashes retain their original rules.
func SameChatProfile(a, b Property) bool {
	if a.Name != b.Name || (a.Name != "SOCIALPROFILE" && a.Name != "X-SOCIALPROFILE") {
		return false
	}
	left, right := chatProfileIdentity(a), chatProfileIdentity(b)
	// Providers may add or strip parameters. Compare values only for shared names,
	// but always compare the service, since one username can exist on several.
	left.Parameters = sharedChatParameters(left.Parameters, right.Parameters)
	right.Parameters = sharedChatParameters(right.Parameters, left.Parameters)
	return CompareSemanticProperties(left, right) == 0
}

func sharedChatParameters(params, other []SemanticParameter) []SemanticParameter {
	return slices.DeleteFunc(params, func(p SemanticParameter) bool {
		return p.Name != "SERVICE-TYPE" && p.Name != "TYPE" && !slices.ContainsFunc(other, func(q SemanticParameter) bool { return p.Name == q.Name })
	})
}

func chatProfileIdentity(property Property) SemanticProperty {
	p := NormalizeSemanticProperty(Version40, property)
	p.Group = ""
	// A preferred profile still identifies the same account.
	for i := range p.Parameters {
		param := &p.Parameters[i]
		if param.Name == "TYPE" {
			param.Values = slices.DeleteFunc(param.Values, func(value string) bool { return value == "pref" })
		}
	}
	p.Parameters = slices.DeleteFunc(p.Parameters, func(param SemanticParameter) bool {
		return param.Name == "PREF" || param.Name == "TYPE" && len(param.Values) == 0
	})
	if p.ValueType == "" {
		p.ValueType = valueTypeURI
		p.RawValue = canonicalURI(p.RawValue)
	}
	if p.Name == "SOCIALPROFILE" {
		for _, param := range p.Parameters {
			if param.Name == "SERVICE-TYPE" {
				for i, value := range param.Values {
					param.Values[i] = strings.ToLower(value)
				}
			}
		}
	}
	return p
}

func uniqueChatProfile(envelope ResourceEnvelope, want Property) int {
	index := -1
	for i, occurrence := range envelope.PropertyTree {
		if SameChatProfile(occurrence.Property, want) {
			if index >= 0 {
				return -1
			}
			index = i
		}
	}
	return index
}
