package personenrichment

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/mail"
	"reflect"
	"regexp"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/textimport"
	"golang.org/x/text/unicode/norm"
)

type RequestInput struct {
	PersonID          int64
	PersonRevision    int64
	Names             []IdentityCandidate
	Emails            []IdentityCandidate
	Phones            []IdentityCandidate
	CurrentCompanies  []IdentityCandidate
	PublicProfileURLs []IdentityCandidate
	// PersonUIDs holds msgvault's permanent ID for this person and every ID that
	// a merge or split retired. They are checked for an opt-out and never disclosed.
	PersonUIDs []string
	Catalog    personfacts.Catalog
	Trigger    Trigger
}

type IdentityCandidate struct {
	StableID   int64
	Value      string
	Primary    bool
	ActiveFrom time.Time
}

type TriggerKind string

const (
	TriggerTracked  TriggerKind = "tracked"
	TriggerIdentity TriggerKind = "identity"
	TriggerExpiry   TriggerKind = "claim_expiry"
	TriggerRefresh  TriggerKind = "refresh"
	TriggerManual   TriggerKind = "manual"
)

type Trigger struct {
	Kind       TriggerKind
	Generation string
}

type RequestHashes struct {
	PayloadHash string
	RequestHash string
}

var errMissingIdentity = errors.New("request has no eligible identity")

func BuildRequest(input RequestInput, profile ProviderProfile) (Request, RequestHashes, error) {
	if input.PersonID <= 0 {
		return Request{}, RequestHashes{}, errors.New("person ID must be positive")
	}
	targets, err := requestTargets(input.Catalog, profile)
	if err != nil {
		return Request{}, RequestHashes{}, err
	}
	identity, err := requestIdentity(input, profile.AllowedIdentifiers)
	if errors.Is(err, errMissingIdentity) {
		return unsentRequest(input, profile, err)
	}
	if err != nil {
		return Request{}, RequestHashes{}, err
	}
	if profile.Kind == ProviderExa {
		identity.PublicProfileURLs = slices.DeleteFunc(identity.PublicProfileURLs, func(value string) bool {
			_, err := safeExaPublicURL(value)
			return err != nil
		})
	}
	if profile.Kind == ProviderExa && len(identity.PublicProfileURLs) > 0 &&
		(identity.Name == "") != (identity.CurrentCompany == "") {
		identity.Name = ""
		identity.CurrentCompany = ""
	}
	if err := validateRequestIdentityForProfile(identity, profile); err != nil {
		return unsentRequest(input, profile, fmt.Errorf("%w: %w", errMissingIdentity, err))
	}
	payloadHash, err := PayloadHash(profile.Fingerprint, identity, profile.Targets)
	if err != nil {
		return Request{}, RequestHashes{}, err
	}
	requestHash, err := RequestHash(input.PersonID, payloadHash, input.Trigger)
	if err != nil {
		return Request{}, RequestHashes{}, err
	}
	return Request{RequestHash: requestHash, Identity: identity, Targets: targets}, RequestHashes{
		PayloadHash: payloadHash, RequestHash: requestHash,
	}, nil
}

func unsentRequest(input RequestInput, profile ProviderProfile, reason error) (Request, RequestHashes, error) {
	payload, err := hashPayload(profile.Fingerprint, Identity{}, profile.Targets)
	if err != nil {
		return Request{}, RequestHashes{}, err
	}
	request, err := RequestHash(input.PersonID, payload, input.Trigger)
	if err != nil {
		return Request{}, RequestHashes{}, err
	}
	return Request{}, RequestHashes{PayloadHash: payload, RequestHash: request}, reason
}

func validateRequestIdentityForProfile(identity Identity, profile ProviderProfile) error {
	switch profile.Kind {
	case ProviderExa:
		hasPublicProfile := len(identity.PublicProfileURLs) > 0
		switch profile.Mode {
		case "people":
			if !hasPublicProfile && (identity.Name == "" || identity.CurrentCompany == "") {
				return errors.New("exa people mode requires a public profile URL or name and current company")
			}
		case "deep", "deep-reasoning":
			if !hasPublicProfile {
				return fmt.Errorf("exa %s mode requires a public profile URL", profile.Mode)
			}
		}
	case ProviderSixtyfour:
		hasName := identity.Name != ""
		hasCompany := identity.CurrentCompany != ""
		if !hasName || !hasCompany {
			return errors.New("sixtyfour requires name and current company for verified response binding")
		}
	}
	return nil
}

func requestIdentity(input RequestInput, allowed []IdentifierClass) (Identity, error) {
	identity := Identity{}
	allowedSet := make(map[IdentifierClass]struct{}, len(allowed))
	for _, class := range allowed {
		switch class {
		case IdentifierName, IdentifierEmail, IdentifierPhone,
			IdentifierCurrentCompany, IdentifierPublicProfileURL:
			allowedSet[class] = struct{}{}
		default:
			return Identity{}, fmt.Errorf("unsupported allowed identifier class %q", class)
		}
	}
	if _, ok := allowedSet[IdentifierName]; ok {
		_, allowEmail := allowedSet[IdentifierEmail]
		_, allowPhone := allowedSet[IdentifierPhone]
		identity.Name = selectNameCandidate(input.Names, allowEmail, allowPhone)
	}
	if _, ok := allowedSet[IdentifierEmail]; ok {
		identity.Email = selectIdentityCandidate(IdentifierEmail, input.Emails)
	}
	if _, ok := allowedSet[IdentifierPhone]; ok {
		identity.Phone = selectIdentityCandidate(IdentifierPhone, input.Phones)
	}
	if _, ok := allowedSet[IdentifierCurrentCompany]; ok {
		identity.CurrentCompany = selectIdentityCandidate(IdentifierCurrentCompany, input.CurrentCompanies)
	}
	if _, ok := allowedSet[IdentifierPublicProfileURL]; ok {
		identity.PublicProfileURLs = selectPublicProfileURLs(input.PublicProfileURLs)
	}
	if !hasIdentity(identity) {
		return Identity{}, errMissingIdentity
	}
	return identity, nil
}

func selectNameCandidate(candidates []IdentityCandidate, allowEmail, allowPhone bool) string {
	if allowEmail && allowPhone {
		return selectIdentityCandidate(IdentifierName, candidates)
	}
	filtered := make([]IdentityCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		if !allowEmail && nameContainsEmail(candidate.Value) {
			continue
		}
		if !allowPhone && nameContainsPhone(candidate.Value) {
			continue
		}
		filtered = append(filtered, candidate)
	}
	return selectIdentityCandidate(IdentifierName, filtered)
}

func nameContainsEmail(raw string) bool {
	return len(ExtractEmbeddedEmails(raw)) > 0
}

func nameContainsPhone(raw string) bool {
	return len(ExtractEmbeddedPhones(raw)) > 0
}

// ExtractEmbeddedEmails finds email addresses contained in a display name
// after NFKC normalization so full-width punctuation (such as '＠') and
// trailing sentence punctuation are caught consistently with egress formatting,
// while preserving apostrophes valid inside RFC 5322 local-parts.
func ExtractEmbeddedEmails(raw string) []string {
	normalized := strings.TrimSpace(norm.NFKC.String(raw))
	if normalized == "" || !strings.Contains(normalized, "@") {
		return nil
	}
	seen := make(map[string]struct{})
	var found []string
	add := func(addr string) {
		addr = strings.ToLower(strings.TrimSpace(addr))
		if addr == "" {
			return
		}
		if _, dup := seen[addr]; dup {
			return
		}
		seen[addr] = struct{}{}
		found = append(found, addr)
	}
	if addr, err := mail.ParseAddress(normalized); err == nil && strings.Contains(addr.Address, "@") {
		add(addr.Address)
	}
	for token := range strings.FieldsFuncSeq(normalized, func(r rune) bool {
		return unicode.IsSpace(r) || strings.ContainsRune(`<>()[]{},;:"`, r)
	}) {
		token = strings.Trim(token, ".,;:!?'")
		if len(token) >= len("mailto:") && strings.EqualFold(token[:len("mailto:")], "mailto:") {
			token = strings.Trim(token[len("mailto:"):], ".,;:!?'")
		}
		if looksLikeEmailToken(token) {
			add(token)
		}
	}
	return found
}

func looksLikeEmailToken(token string) bool {
	local, domain, ok := strings.Cut(token, "@")
	if !ok || local == "" || domain == "" || strings.Contains(domain, "@") {
		return false
	}
	dot := strings.IndexByte(domain, '.')
	return dot > 0 && dot < len(domain)-1 && !strings.HasSuffix(domain, ".")
}

var spacedDashPattern = regexp.MustCompile(`\s+-\s+`)

func isPhoneDashRune(r rune) bool {
	return r == '-' || r == '\u2212' || unicode.Is(unicode.Dash, r)
}

func foldPhoneDashes(s string) string {
	return strings.Map(func(r rune) rune {
		if isPhoneDashRune(r) {
			return '-'
		}
		return r
	}, s)
}

func looksLikeISODate(value string) bool {
	if len(value) != len(time.DateOnly) || value[4] != '-' || value[7] != '-' {
		return false
	}
	parsed, err := time.Parse(time.DateOnly, value)
	return err == nil && parsed.Year() >= 1900 && parsed.Year() <= 2100
}

// ExtractEmbeddedPhones finds phone numbers contained in a display name after
// NFKC normalization and Unicode dash folding without misclassifying ISO dates.
func ExtractEmbeddedPhones(raw string) []string {
	nfkc := strings.TrimSpace(norm.NFKC.String(raw))
	if nfkc == "" {
		return nil
	}

	seen := make(map[string]struct{})
	var found []string
	add := func(candidate string) bool {
		trimmed := strings.TrimSpace(candidate)
		if looksLikeISODate(trimmed) {
			return false
		}
		phone, err := textimport.NormalizePhone(trimmed)
		if err != nil {
			return false
		}
		if _, dup := seen[phone]; !dup {
			seen[phone] = struct{}{}
			found = append(found, phone)
		}
		return true
	}

	whole := foldPhoneDashes(nfkc)
	for _, prefix := range []string{"tel:", "sms:"} {
		if len(whole) >= len(prefix) && strings.EqualFold(whole[:len(prefix)], prefix) {
			add(whole[len(prefix):])
		}
	}
	add(whole)

	for i := 0; i < len(nfkc); {
		r, size := utf8.DecodeRuneInString(nfkc[i:])
		if !isPhoneSpanRune(r) {
			i += size
			continue
		}
		start := i
		for i < len(nfkc) {
			next, nextSize := utf8.DecodeRuneInString(nfkc[i:])
			if !isPhoneSpanRune(next) {
				break
			}
			// A '+' after whitespace starts a new international number
			// (e.g. "2026-05-01 +44 20 ..."), so close the previous span first.
			if next == '+' && i > start {
				if prev, _ := utf8.DecodeLastRuneInString(nfkc[start:i]); unicode.IsSpace(prev) {
					break
				}
			}
			i += nextSize
		}
		rawEnd := trimTrailingClockHour(nfkc, start, i)
		rawSpan := nfkc[start:rawEnd]
		trimmedRaw := trimPhoneSpan(rawSpan)
		if trimmedRaw == "" {
			continue
		}
		spanStart := start + strings.Index(rawSpan, trimmedRaw)
		spanEnd := spanStart + len(trimmedRaw)
		if spanStart > 0 {
			if prev, _ := utf8.DecodeLastRuneInString(nfkc[:spanStart]); unicode.IsLetter(prev) {
				continue
			}
		}
		if spanEnd < len(nfkc) {
			if next, _ := utf8.DecodeRuneInString(nfkc[spanEnd:]); unicode.IsLetter(next) {
				continue
			}
		}

		trimmed := foldPhoneDashes(trimmedRaw)
		if looksLikeISODate(trimmed) {
			continue
		}
		segments := spacedDashPattern.Split(trimmed, -1)
		hasSpacedDate := false
		if len(segments) > 1 {
			for _, seg := range segments {
				if looksLikeISODate(trimPhoneSpan(seg)) {
					hasSpacedDate = true
					break
				}
			}
		}
		if !hasSpacedDate && add(trimmed) {
			continue
		}

		// When a multi-number span uses en-dash, em-dash, or horizontal bar as
		// a separator (e.g. "2025550100–202-555-0101" or
		// "+44 20 7946 0958–+44 20 7946 0959"), split on those dashes first.
		if strings.ContainsAny(trimmedRaw, "\u2013\u2014\u2015") {
			var dashPhones []string
			allMatched := true
			for part := range strings.FieldsFuncSeq(trimmedRaw, func(r rune) bool {
				return r == '\u2013' || r == '\u2014' || r == '\u2015'
			}) {
				p := trimPhoneSpan(foldPhoneDashes(part))
				if p == "" || looksLikeISODate(p) {
					continue
				}
				if _, err := textimport.NormalizePhone(p); err == nil {
					dashPhones = append(dashPhones, p)
					continue
				}
				allMatched = false
				break
			}
			if allMatched {
				for _, p := range dashPhones {
					add(p)
				}
				continue
			}
		}

		for _, segment := range segments {
			extractPhonesFromSegment(trimPhoneSpan(segment), add)
		}
	}
	return found
}

func extractPhonesFromSegment(seg string, add func(string) bool) {
	if seg == "" || looksLikeISODate(seg) || add(seg) {
		return
	}
	// Group contiguous non-ISO-date whitespace fields so inputs like
	// "+44 20 7946 0958 2026-05-01" resolve "+44 20 7946 0958" intact.
	var run []string
	flush := func() {
		if len(run) == 0 {
			return
		}
		joined := trimPhoneSpan(strings.Join(run, " "))
		run = run[:0]
		if joined == "" || looksLikeISODate(joined) || add(joined) {
			return
		}
		for field := range strings.FieldsSeq(joined) {
			f := trimPhoneSpan(field)
			if f == "" || looksLikeISODate(f) || add(f) {
				continue
			}
			extractChainedDashPhones(f, add)
		}
	}
	for field := range strings.FieldsSeq(seg) {
		if looksLikeISODate(trimPhoneSpan(field)) {
			flush()
			continue
		}
		run = append(run, field)
	}
	flush()
}

func extractChainedDashPhones(field string, add func(string) bool) {
	parts := strings.Split(field, "-")
	if len(parts) < 2 || len(parts) > 16 {
		return
	}
	for idx := 0; idx < len(parts); {
		if idx+3 <= len(parts) && looksLikeISODate(parts[idx]+"-"+parts[idx+1]+"-"+parts[idx+2]) {
			idx += 3
			continue
		}
		if single := trimPhoneSpan(parts[idx]); single != "" && add(single) {
			idx++
			continue
		}
		widths := []int{3, 2}
		if strings.HasPrefix(parts[idx], "+") || len(parts[idx]) <= 2 {
			widths = []int{4, 3, 2}
		}
		matched := false
		for _, width := range widths {
			if idx+width > len(parts) {
				continue
			}
			if candidate := trimPhoneSpan(strings.Join(parts[idx:idx+width], "-")); candidate != "" && add(candidate) {
				idx += width
				matched = true
				break
			}
		}
		if !matched {
			idx++
		}
	}
}

func trimPhoneSpan(span string) string {
	return strings.TrimFunc(span, func(r rune) bool {
		return unicode.IsSpace(r) || isPhoneDashRune(r) || r == '.' || r == '(' || r == ')'
	})
}

func isPhoneSpanRune(r rune) bool {
	return (r >= '0' && r <= '9') || r == '+' || isPhoneDashRune(r) || r == '.' ||
		r == '(' || r == ')' || unicode.IsSpace(r)
}

// trimTrailingClockHour backs up past a trailing 1-2 digit clock hour (0..23)
// immediately before ":MM" (00..59) when preceded by whitespace or a dash so
// "202-555-0100 — 12:30" and "2026-05-01 12:30" drop "12", while colon-labeled
// phones such as "202-555-0100: mobile" or "+44 20 7946 0958: work" stay intact.
func trimTrailingClockHour(s string, start, end int) int {
	if end+2 >= len(s) || s[end] != ':' {
		return end
	}
	m1, m2 := s[end+1], s[end+2]
	if m1 < '0' || m1 > '5' || m2 < '0' || m2 > '9' {
		return end
	}
	if end+3 < len(s) && s[end+3] >= '0' && s[end+3] <= '9' {
		return end
	}
	hourStart := end
	for hourStart > start && s[hourStart-1] >= '0' && s[hourStart-1] <= '9' {
		hourStart--
	}
	hourLen := end - hourStart
	if hourLen < 1 || hourLen > 2 {
		return end
	}
	if hourLen == 2 && (s[hourStart] > '2' || (s[hourStart] == '2' && s[hourStart+1] > '3')) {
		return end
	}
	if hourStart > start {
		prev, _ := utf8.DecodeLastRuneInString(s[start:hourStart])
		if !unicode.IsSpace(prev) && !isPhoneDashRune(prev) && prev != '(' {
			return end
		}
	}
	return hourStart
}

type eligibleCandidate struct {
	IdentityCandidate

	normalized string
}

func selectIdentityCandidate(class IdentifierClass, candidates []IdentityCandidate) string {
	eligible := make([]eligibleCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		if candidate.StableID <= 0 {
			continue
		}
		normalized, err := NormalizeIdentifier(class, candidate.Value)
		if err != nil {
			continue
		}
		eligible = append(eligible, eligibleCandidate{IdentityCandidate: candidate, normalized: normalized.Value})
	}
	if len(eligible) == 0 {
		return ""
	}
	sort.Slice(eligible, func(i, j int) bool {
		if eligible[i].Primary != eligible[j].Primary {
			return eligible[i].Primary
		}
		if !eligible[i].ActiveFrom.Equal(eligible[j].ActiveFrom) {
			return eligible[i].ActiveFrom.After(eligible[j].ActiveFrom)
		}
		if eligible[i].StableID != eligible[j].StableID {
			return eligible[i].StableID < eligible[j].StableID
		}
		return eligible[i].normalized < eligible[j].normalized
	})
	return eligible[0].normalized
}

func selectPublicProfileURLs(candidates []IdentityCandidate) []string {
	unique := make(map[string]struct{}, len(candidates))
	for _, candidate := range candidates {
		if candidate.StableID <= 0 {
			continue
		}
		normalized, err := NormalizeIdentifier(IdentifierPublicProfileURL, candidate.Value)
		if err != nil {
			continue
		}
		unique[normalized.Value] = struct{}{}
	}
	if len(unique) == 0 {
		return nil
	}
	urls := make([]string, 0, len(unique))
	for value := range unique {
		urls = append(urls, value)
	}
	slices.Sort(urls)
	return urls
}

// MatchesTarget permits changes to descriptions only for the fixed Exa people schema.
func (p ProviderProfile) MatchesTarget(consented, current personfacts.TargetDescriptor) bool {
	if p.Kind == ProviderExa && p.Mode == "people" && consented.Description != current.Description {
		current.Description = consented.Description
		revision, err := personfacts.DescriptorRevision(current)
		if err != nil {
			return false
		}
		current.Revision = revision
	}
	return reflect.DeepEqual(canonicalTarget(consented), canonicalTarget(current))
}

func requestTargets(catalog personfacts.Catalog, profile ProviderProfile) ([]personfacts.TargetDescriptor, error) {
	current := make(map[string]personfacts.TargetDescriptor, len(catalog.Targets))
	for _, target := range catalog.Targets {
		key := targetIdentity(target)
		if _, duplicate := current[key]; duplicate {
			return nil, fmt.Errorf("catalog contains duplicate target descriptor %q", target.Key)
		}
		current[key] = canonicalTarget(target)
	}
	if len(profile.Targets) == 0 {
		return nil, errors.New("provider profile has no target descriptors")
	}
	targets := make([]personfacts.TargetDescriptor, 0, len(profile.Targets))
	seen := make(map[string]struct{}, len(profile.Targets))
	for _, requested := range profile.Targets {
		requested = canonicalTarget(requested)
		key := targetIdentity(requested)
		if _, duplicate := seen[key]; duplicate {
			return nil, fmt.Errorf("provider profile contains duplicate target descriptor %q", requested.Key)
		}
		seen[key] = struct{}{}
		if requested.Sensitive && !profile.AllowSensitiveTargets {
			return nil, fmt.Errorf("target %q is sensitive but sensitive targets are not allowed", requested.Key)
		}
		catalogTarget, ok := current[key]
		if !ok || !profile.MatchesTarget(requested, catalogTarget) {
			return nil, fmt.Errorf("target %q descriptor does not match the current catalog", requested.Key)
		}
		targets = append(targets, catalogTarget)
	}
	sortTargets(targets)
	return targets, nil
}

func targetIdentity(target personfacts.TargetDescriptor) string {
	return string(target.Kind) + "\x00" + target.Key
}

func sortTargets(targets []personfacts.TargetDescriptor) {
	sort.Slice(targets, func(i, j int) bool {
		if targets[i].Kind != targets[j].Kind {
			return targets[i].Kind < targets[j].Kind
		}
		return targets[i].Key < targets[j].Key
	})
}

func PayloadHash(
	profileFingerprint string,
	identity Identity,
	targets []personfacts.TargetDescriptor,
) (string, error) {
	if strings.TrimSpace(profileFingerprint) == "" {
		return "", errors.New("profile fingerprint must be non-empty")
	}
	canonicalIdentity, err := canonicalHashIdentity(identity)
	if err != nil {
		return "", err
	}
	return hashPayload(profileFingerprint, canonicalIdentity, targets)
}

func hashPayload(profileFingerprint string, canonicalIdentity Identity, targets []personfacts.TargetDescriptor) (string, error) {
	canonicalTargets := cloneTargets(targets)
	sortTargets(canonicalTargets)
	encoded, err := json.Marshal(struct {
		ProfileFingerprint string                         `json:"profile_fingerprint"`
		Identity           Identity                       `json:"identity"`
		Targets            []personfacts.TargetDescriptor `json:"targets"`
	}{
		ProfileFingerprint: profileFingerprint,
		Identity:           canonicalIdentity, Targets: canonicalTargets,
	}, json.Deterministic(true))
	if err != nil {
		return "", fmt.Errorf("encode enrichment payload hash input: %w", err)
	}
	return sha256Hex(encoded), nil
}

func canonicalHashIdentity(identity Identity) (Identity, error) {
	canonical := Identity{}
	fields := []struct {
		class IdentifierClass
		value string
		set   func(string)
	}{
		{IdentifierName, identity.Name, func(value string) { canonical.Name = value }},
		{IdentifierEmail, identity.Email, func(value string) { canonical.Email = value }},
		{IdentifierPhone, identity.Phone, func(value string) { canonical.Phone = value }},
		{IdentifierCurrentCompany, identity.CurrentCompany, func(value string) { canonical.CurrentCompany = value }},
	}
	for _, field := range fields {
		if field.value == "" {
			continue
		}
		normalized, err := NormalizeIdentifier(field.class, field.value)
		if err != nil {
			return Identity{}, err
		}
		field.set(normalized.Value)
	}
	urls := make([]IdentityCandidate, 0, len(identity.PublicProfileURLs))
	for i, value := range identity.PublicProfileURLs {
		urls = append(urls, IdentityCandidate{StableID: int64(i + 1), Value: value})
	}
	canonical.PublicProfileURLs = selectPublicProfileURLs(urls)
	if !hasIdentity(canonical) {
		return Identity{}, errors.New("payload has no eligible identity")
	}
	return canonical, nil
}

func hasIdentity(identity Identity) bool {
	return identity.Name != "" || identity.Email != "" || identity.Phone != "" ||
		identity.CurrentCompany != "" || len(identity.PublicProfileURLs) > 0
}

func RequestHash(personID int64, payloadHash string, trigger Trigger) (string, error) {
	if personID <= 0 {
		return "", errors.New("person ID must be positive")
	}
	if !isSHA256Hex(payloadHash) {
		return "", errors.New("payload hash must be 64 lowercase hexadecimal characters")
	}
	if !validTriggerKind(trigger.Kind) {
		return "", fmt.Errorf("invalid trigger kind %q", trigger.Kind)
	}
	if strings.TrimSpace(trigger.Generation) == "" {
		return "", errors.New("trigger generation must be non-empty")
	}
	encoded, err := json.Marshal(struct {
		PersonID    int64       `json:"person_id"`
		PayloadHash string      `json:"payload_hash"`
		Trigger     TriggerKind `json:"trigger_kind"`
		Generation  string      `json:"trigger_generation"`
	}{PersonID: personID, PayloadHash: payloadHash, Trigger: trigger.Kind, Generation: trigger.Generation}, json.Deterministic(true))
	if err != nil {
		return "", fmt.Errorf("encode enrichment request hash input: %w", err)
	}
	return sha256Hex(encoded), nil
}

func validTriggerKind(kind TriggerKind) bool {
	switch kind {
	case TriggerTracked, TriggerIdentity, TriggerExpiry, TriggerRefresh, TriggerManual:
		return true
	default:
		return false
	}
}

func isSHA256Hex(value string) bool {
	if len(value) != sha256.Size*2 {
		return false
	}
	decoded, err := hex.DecodeString(value)
	return err == nil && hex.EncodeToString(decoded) == value
}

func sha256Hex(value []byte) string {
	digest := sha256.Sum256(value)
	return hex.EncodeToString(digest[:])
}

func AssessIdentity(request Request, result Result, verified []ProviderPersonID) IdentityAssessment {
	verifiedIDs := make(map[string]struct{}, len(verified))
	for _, candidate := range verified {
		value := strings.TrimSpace(candidate.ID)
		if value != "" {
			verifiedIDs[value] = struct{}{}
		}
	}
	for _, returned := range result.ProviderPersonIDs {
		value := strings.TrimSpace(returned.ID)
		if _, ok := verifiedIDs[value]; value != "" && ok {
			return IdentityAssessment{Accepted: true, Score: 1000, Reason: "verified_provider_person_id"}
		}
	}

	strong := make(map[IdentifierClass]struct{})
	nameMatch := false
	companyMatch := false
	for _, match := range result.IdentityMatches {
		switch match.Class {
		case IdentifierEmail:
			if exactNormalizedIdentifierMatch(match.Class, request.Identity.Email, match.Value) {
				strong[match.Class] = struct{}{}
			}
		case IdentifierPhone:
			if exactNormalizedIdentifierMatch(match.Class, request.Identity.Phone, match.Value) {
				strong[match.Class] = struct{}{}
			}
		case IdentifierPublicProfileURL:
			for _, requestURL := range request.Identity.PublicProfileURLs {
				if exactNormalizedIdentifierMatch(match.Class, requestURL, match.Value) {
					strong[match.Class] = struct{}{}
					break
				}
			}
		case IdentifierName:
			nameMatch = nameMatch || exactNormalizedIdentifierMatch(match.Class, request.Identity.Name, match.Value)
		case IdentifierCurrentCompany:
			companyMatch = companyMatch || exactNormalizedIdentifierMatch(match.Class, request.Identity.CurrentCompany, match.Value)
		}
	}
	if len(strong) > 0 {
		classes := make([]IdentifierClass, 0, len(strong))
		for class := range strong {
			classes = append(classes, class)
		}
		slices.Sort(classes)
		return IdentityAssessment{
			Accepted: true, Score: 1000, Reason: "strong_identifier_match", MatchedClasses: classes,
		}
	}
	if nameMatch && companyMatch && result.IdentityConfidence >= 900 && result.IdentityConfidence <= 1000 {
		return IdentityAssessment{
			Accepted: true, Score: 900, Reason: "name_company_match",
			MatchedClasses: []IdentifierClass{IdentifierName, IdentifierCurrentCompany},
		}
	}
	return IdentityAssessment{Reason: "identity_not_verified"}
}

func exactNormalizedIdentifierMatch(class IdentifierClass, requestValue, returnedValue string) bool {
	if requestValue == "" || returnedValue == "" {
		return false
	}
	want, err := NormalizeIdentifier(class, requestValue)
	if err != nil {
		return false
	}
	got, err := NormalizeIdentifier(class, returnedValue)
	return err == nil && want.Value == got.Value
}
