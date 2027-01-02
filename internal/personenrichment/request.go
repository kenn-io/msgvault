package personenrichment

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/mail"
	"reflect"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/personfacts"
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
		identity.Name = selectNameCandidate(input.Names, allowEmail)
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

func selectNameCandidate(candidates []IdentityCandidate, allowEmail bool) string {
	filtered := make([]IdentityCandidate, 0, len(candidates))
	for _, candidate := range candidates {
		emails, uncertain := scanEmbeddedEmails(candidate.Value)
		if uncertain || (!allowEmail && len(emails) > 0) {
			continue
		}
		if displayNameHasPhoneDigits(candidate.Value) {
			continue
		}
		filtered = append(filtered, candidate)
	}
	return selectIdentityCandidate(IdentifierName, filtered)
}

const maxDisplayNameDigits = 6

// displayNameHasPhoneDigits reports whether raw contains 7 or more decimal
// digits after NFKC normalization. Display names carrying 7+ digits are never
// sent to external providers so phone-like strings cannot bypass phone
// disclosure controls or opt-out checks regardless of formatting.
func displayNameHasPhoneDigits(raw string) bool {
	digits := 0
	for _, r := range norm.NFKC.String(raw) {
		if unicode.IsDigit(r) {
			digits++
			if digits > maxDisplayNameDigits {
				return true
			}
		}
	}
	return false
}

// ExtractEmbeddedEmails finds email addresses contained in a display name
// after NFKC normalization while keeping valid RFC 5322 local-parts whole
// (for example, sales/ops@example.test or o'connor@example.test).
func ExtractEmbeddedEmails(raw string) []string {
	emails, _ := scanEmbeddedEmails(raw)
	return emails
}

// scanEmbeddedEmails extracts embedded email addresses and reports uncertain=true
// whenever raw carries an @-bearing token that cannot be read as a single
// unambiguous email address (such as joined addresses like a@x.test/b@x.test or
// a@x.test&b@x.test, non-domain suffixes, quoted local-parts, or local-parts
// containing separator characters like '/', '&', '|', or '\'). Callers must
// omit or reject uncertain display names rather than sending them to providers.
func scanEmbeddedEmails(raw string) ([]string, bool) {
	normalized := strings.TrimSpace(norm.NFKC.String(raw))
	if normalized == "" || !strings.Contains(normalized, "@") {
		return nil, false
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
	uncertain := false
	for rawToken := range strings.FieldsFuncSeq(normalized, isEmailStructuralDelimiter) {
		if !strings.Contains(rawToken, "@") {
			continue
		}
		token := strings.Trim(rawToken, ".,;:!?'")
		if len(token) >= len("mailto:") && strings.EqualFold(token[:len("mailto:")], "mailto:") {
			token = strings.Trim(token[len("mailto:"):], ".,;:!?'")
		}
		if !strings.Contains(token, "@") {
			continue
		}
		if local, domain, ok := splitValidEmailToken(token); ok {
			add(local + "@" + domain)
			if strings.ContainsAny(local, "/&|\\") {
				uncertain = true
			}
			continue
		}
		if tokenMayContainEmail(token) {
			uncertain = true
			extractJoinedEmailTokens(token, add)
		}
	}
	return found, uncertain
}

func isEmailStructuralDelimiter(r rune) bool {
	return unicode.IsSpace(r) || strings.ContainsRune("<>()[]{},;:\"\u2013\u2014", r)
}

func splitValidEmailToken(token string) (string, string, bool) {
	local, domain, ok := strings.Cut(token, "@")
	if !ok || strings.Contains(domain, "@") {
		return "", "", false
	}
	if !isValidEmailLocalPart(local) || !isValidEmailDomain(domain) {
		return "", "", false
	}
	return local, domain, true
}

func isValidEmailLocalPart(local string) bool {
	if local == "" || strings.HasPrefix(local, ".") || strings.HasSuffix(local, ".") || strings.Contains(local, "..") {
		return false
	}
	for _, r := range local {
		if !isEmailLocalRune(r) {
			return false
		}
	}
	return true
}

func isEmailLocalRune(r rune) bool {
	if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
		return true
	}
	if strings.ContainsRune(".!#$%&'*+-/=?^_`{|}~", r) {
		return true
	}
	return r >= 0x80 && unicode.IsGraphic(r) && !isEmailStructuralDelimiter(r)
}

func isValidEmailDomain(domain string) bool {
	if domain == "" || !strings.ContainsRune(domain, '.') {
		return false
	}
	labels := strings.Split(domain, ".")
	if len(labels) < 2 {
		return false
	}
	for _, label := range labels {
		if label == "" || strings.HasPrefix(label, "-") || strings.HasSuffix(label, "-") {
			return false
		}
		for _, r := range label {
			if !isEmailDomainLabelRune(r) {
				return false
			}
		}
	}
	return true
}

func isEmailDomainLabelRune(r rune) bool {
	if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') || r == '-' {
		return true
	}
	return r >= 0x80 && (unicode.IsLetter(r) || unicode.IsDigit(r))
}

func tokenMayContainEmail(token string) bool {
	if strings.Count(token, "@") > 1 {
		return true
	}
	_, after, ok := strings.Cut(token, "@")
	return ok && strings.ContainsRune(after, '.')
}

// extractJoinedEmailTokens recovers individual addresses from an invalid
// @-bearing token (such as a@example.test/b@example.test or
// a@example.test&b@example.test) by ending each domain at the first non-domain
// rune, keeping valid local-parts before each '@' intact.
func extractJoinedEmailTokens(token string, add func(string)) {
	start := 0
	for start < len(token) {
		relAt := strings.IndexByte(token[start:], '@')
		if relAt < 0 {
			return
		}
		at := start + relAt
		local := strings.Trim(token[start:at], ".,;:!?'")
		domainStart := at + 1
		domainEnd := domainStart
		for domainEnd < len(token) {
			r, size := utf8.DecodeRuneInString(token[domainEnd:])
			if r == '.' || isEmailDomainLabelRune(r) {
				domainEnd += size
				continue
			}
			break
		}
		// Only emit when the domain did not run directly into another '@'
		// (e.g., a@example.test-b@example.test has an ambiguous '-' boundary).
		stoppedAtAt := domainEnd < len(token) && token[domainEnd] == '@'
		if !stoppedAtAt {
			domain := strings.TrimRight(token[domainStart:domainEnd], ".")
			if isValidEmailLocalPart(local) && isValidEmailDomain(domain) {
				add(local + "@" + domain)
			}
		}
		if domainEnd >= len(token) {
			return
		}
		// Advance past the non-domain separator (or past '@' if stuck at '@').
		next := domainEnd
		for next < len(token) {
			r, size := utf8.DecodeRuneInString(token[next:])
			if r == '@' {
				start = next + 1
				break
			}
			if !isEmailDomainLabelRune(r) && r != '.' {
				next += size
				start = next
				continue
			}
			start = next
			break
		}
		if next >= len(token) {
			return
		}
	}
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
