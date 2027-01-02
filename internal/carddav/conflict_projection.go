package carddav

import (
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/kit/textcut"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/vcard"
)

const (
	maxPublicCardDAVValueBytes  = 256
	maxPublicContactValues      = 8
	maxPublicConflictFieldDiffs = 16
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

type ConflictFieldDiff struct {
	Property string   `json:"property"`
	Local    []string `json:"local"`
	Remote   []string `json:"remote"`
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
	Differences        []ConflictFieldDiff
	AllowedResolutions []ResolutionChoice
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

// projectConflictDifferences lists non-server-owned vCard properties whose
// semantic representations differ between local and remote bodies, so callers
// can see differences beyond FN/EMAIL/TEL (such as N, ORG, BDAY, NOTE, or
// formatting/parameter differences).
func projectConflictDifferences(localBody []byte, localTombstone bool, remoteBody []byte, remoteTombstone bool) []ConflictFieldDiff {
	if localTombstone || remoteTombstone || len(localBody) == 0 || len(remoteBody) == 0 {
		return nil
	}
	localProps := semanticPropertiesByName(localBody)
	remoteProps := semanticPropertiesByName(remoteBody)
	if localProps == nil || remoteProps == nil {
		return nil
	}
	names := make([]string, 0, len(localProps)+len(remoteProps))
	seen := make(map[string]struct{}, len(localProps)+len(remoteProps))
	for name := range localProps {
		seen[name] = struct{}{}
		names = append(names, name)
	}
	for name := range remoteProps {
		if _, ok := seen[name]; !ok {
			seen[name] = struct{}{}
			names = append(names, name)
		}
	}
	slices.Sort(names)
	diffs := make([]ConflictFieldDiff, 0)
	for _, name := range names {
		left := localProps[name]
		right := remoteProps[name]
		if slices.EqualFunc(left.semantic, right.semantic, func(a, b vcard.SemanticProperty) bool {
			return vcard.CompareSemanticProperties(a, b) == 0
		}) {
			continue
		}
		if len(diffs) == maxPublicConflictFieldDiffs {
			break
		}
		localVals, remoteVals := conflictDiffDisplayValues(left.full, right.full, left.raw, right.raw, left.typed, right.typed)
		diffs = append(diffs, ConflictFieldDiff{
			Property: name,
			Local:    localVals,
			Remote:   remoteVals,
		})
	}
	return diffs
}

type propertyDiffBucket struct {
	semantic []vcard.SemanticProperty
	full     []string
	raw      []string
	typed    []string
}

func semanticPropertiesByName(body []byte) map[string]propertyDiffBucket {
	envelope, err := vcard.ParseResourceEnvelope(body)
	if err != nil {
		return nil
	}
	buckets := make(map[string]propertyDiffBucket)
	for _, occurrence := range envelope.PropertyTree {
		name := strings.ToUpper(occurrence.Property.Name)
		if name == "VERSION" || vcard.IsCardDAVServerOwned(name) {
			continue
		}
		sem := vcard.NormalizeSemanticProperty(envelope.RenderMetadata.StoredVersion, occurrence.Property)
		bucket := buckets[name]
		bucket.semantic = append(bucket.semantic, sem)
		explicitValueType := len(occurrence.Property.ParametersNamed("VALUE")) > 0
		formatted := formatConflictPropertyValue(sem, explicitValueType)
		typedFormatted := formatConflictPropertyValue(sem, true)
		bucket.full = append(bucket.full, normalizePublicCardDAVText(formatted))
		bucket.raw = append(bucket.raw, sanitizePublicWhitespaceText(formatted))
		bucket.typed = append(bucket.typed, normalizePublicCardDAVText(typedFormatted))
		buckets[name] = bucket
	}
	for name, bucket := range buckets {
		slices.SortFunc(bucket.semantic, vcard.CompareSemanticProperties)
		slices.Sort(bucket.full)
		slices.Sort(bucket.raw)
		slices.Sort(bucket.typed)
		buckets[name] = bucket
	}
	return buckets
}

// sanitizePublicWhitespaceText strips unsafe control characters while keeping
// exact spaces so whitespace-only conflict differences remain visible.
func sanitizePublicWhitespaceText(raw string) string {
	var b strings.Builder
	b.Grow(len(raw))
	for _, r := range raw {
		if r == '\t' || r == '\n' || r == '\r' || r == ' ' {
			b.WriteRune(r)
			continue
		}
		if unicode.IsControl(r) {
			continue
		}
		b.WriteRune(r)
	}
	return b.String()
}

// conflictDiffDisplayValues focuses on the entries that actually differ so
// changes after the 8th occurrence, past the 256-byte cap, or only in
// whitespace or implicit value type still produce distinct local and remote sides.
func conflictDiffDisplayValues(leftFull, rightFull, leftRaw, rightRaw, leftTyped, rightTyped []string) ([]string, []string) {
	onlyLeft, onlyRight := multisetDifference(leftFull, rightFull)
	if len(onlyLeft) == 0 && len(onlyRight) == 0 {
		// Normalized text matched identically, so check whitespace differences
		// first, then effective value-type differences (e.g. vCard 3 vs 4).
		rawLeft, rawRight := multisetDifference(leftRaw, rightRaw)
		if len(rawLeft) > 0 || len(rawRight) > 0 {
			quotedLeft := quoteDiffValues(rawLeft)
			quotedRight := quoteDiffValues(rawRight)
			leftCapped := capBoundedDiffValues(quotedLeft)
			rightCapped := capBoundedDiffValues(quotedRight)
			if slices.Equal(leftCapped, rightCapped) && !slices.Equal(quotedLeft, quotedRight) {
				return focusedExcerptPair(quotedLeft, quotedRight)
			}
			return leftCapped, rightCapped
		}
		typedLeft, typedRight := multisetDifference(leftTyped, rightTyped)
		if len(typedLeft) > 0 || len(typedRight) > 0 {
			leftCapped := capBoundedDiffValues(typedLeft)
			rightCapped := capBoundedDiffValues(typedRight)
			if slices.Equal(leftCapped, rightCapped) && !slices.Equal(typedLeft, typedRight) {
				return focusedExcerptPair(typedLeft, typedRight)
			}
			return leftCapped, rightCapped
		}
		onlyLeft, onlyRight = leftFull, rightFull
	}
	leftCapped := capBoundedDiffValues(onlyLeft)
	rightCapped := capBoundedDiffValues(onlyRight)
	if slices.Equal(leftCapped, rightCapped) && !slices.Equal(onlyLeft, onlyRight) {
		return focusedExcerptPair(onlyLeft, onlyRight)
	}
	return leftCapped, rightCapped
}

func quoteDiffValues(values []string) []string {
	out := make([]string, len(values))
	for i, v := range values {
		out[i] = strconv.Quote(v)
	}
	return out
}

func multisetDifference(left, right []string) ([]string, []string) {
	rightCounts := make(map[string]int, len(right))
	for _, v := range right {
		rightCounts[v]++
	}
	var onlyLeft []string
	for _, v := range left {
		if rightCounts[v] > 0 {
			rightCounts[v]--
			continue
		}
		onlyLeft = append(onlyLeft, v)
	}
	leftCounts := make(map[string]int, len(left))
	for _, v := range left {
		leftCounts[v]++
	}
	var onlyRight []string
	for _, v := range right {
		if leftCounts[v] > 0 {
			leftCounts[v]--
			continue
		}
		onlyRight = append(onlyRight, v)
	}
	return onlyLeft, onlyRight
}

func capBoundedDiffValues(values []string) []string {
	if len(values) == 0 {
		return []string{}
	}
	limit := min(len(values), maxPublicContactValues)
	out := make([]string, 0, limit)
	for _, value := range values[:limit] {
		capped, _ := capPublicCardDAVText(value)
		out = append(out, capped)
	}
	return out
}

func focusedExcerptPair(left, right []string) ([]string, []string) {
	limit := min(max(len(left), len(right)), maxPublicContactValues)
	outLeft := make([]string, 0, min(len(left), limit))
	outRight := make([]string, 0, min(len(right), limit))
	for i := range limit {
		switch {
		case i >= len(left):
			capped, _ := capPublicCardDAVText(right[i])
			outRight = append(outRight, capped)
		case i >= len(right):
			capped, _ := capPublicCardDAVText(left[i])
			outLeft = append(outLeft, capped)
		case left[i] == right[i]:
			capped, _ := capPublicCardDAVText(left[i])
			outLeft = append(outLeft, capped)
			outRight = append(outRight, capped)
		default:
			l, r := excerptAroundFirstDiff(left[i], right[i])
			outLeft = append(outLeft, l)
			outRight = append(outRight, r)
		}
	}
	return outLeft, outRight
}

func excerptAroundFirstDiff(left, right string) (string, string) {
	prefix := 0
	for prefix < len(left) && prefix < len(right) && left[prefix] == right[prefix] {
		prefix++
	}
	// Step back to a UTF-8 rune boundary and include a short leading context.
	start := max(0, prefix-16)
	for start > 0 && !utf8.RuneStart(left[start]) {
		start--
	}
	formatSide := func(s string) string {
		if start == 0 || start >= len(s) {
			capped, _ := capPublicCardDAVText(s)
			return capped
		}
		window, _ := capPublicCardDAVText("..." + s[start:])
		return window
	}
	return formatSide(left), formatSide(right)
}

func formatConflictPropertyValue(prop vcard.SemanticProperty, explicitValueType bool) string {
	parts := make([]string, 0, len(prop.Parameters)+2)
	if prop.Group != "" {
		parts = append(parts, "GROUP="+prop.Group)
	}
	if explicitValueType && prop.ValueType != "" {
		parts = append(parts, "VALUE="+prop.ValueType)
	}
	for _, p := range prop.Parameters {
		parts = append(parts, p.Name+"="+strings.Join(p.Values, ","))
	}
	if len(parts) == 0 {
		return prop.RawValue
	}
	return "[" + strings.Join(parts, ";") + "] " + prop.RawValue
}
