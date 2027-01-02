package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/vcard"
)

type PersonContactPoint struct {
	IdentityKey          string             `json:"identity_key"`
	Envelope             ValueEnvelope      `json:"envelope"`
	PersonID             int64              `json:"person_id"`
	AddressKind          ContactAddressKind `json:"address_kind"`
	ServiceSlug          *string            `json:"service_slug,omitzero" nullable:"false"`
	ServiceLabel         *string            `json:"service_label,omitzero" nullable:"false"`
	ScopeKind            *string            `json:"scope_kind,omitzero" nullable:"false"`
	ScopeValue           *string            `json:"scope_value,omitzero" nullable:"false"`
	OriginalValue        string             `json:"original_value"`
	NormalizedValue      string             `json:"normalized_value"`
	Normalization        string             `json:"normalization"`
	NormalizationVersion int                `json:"normalization_version"`
	URI                  *string            `json:"uri,omitzero" nullable:"false"`
}

// PersonContactPointVCardProjection contains the property and parameters
// rendered from a stored contact point. CardDAV inference review uses the
// same projection.
type PersonContactPointVCardProjection struct {
	Property    string  `json:"property"`
	Value       string  `json:"value"`
	ServiceType *string `json:"service_type"`
	ValueType   *string `json:"value_type"`
	XUser       *string `json:"-"`
}

// HasMismatchedURI reports whether a stored URI conflicts with OriginalValue.
// Such legacy rows must not retain stale CardDAV properties when their value
// cannot otherwise be projected.
func (p PersonContactPoint) HasMismatchedURI() bool {
	uri := strings.TrimSpace(derefString(p.URI))
	if uri == "" {
		return false
	}
	return !contactPointURIMatchesValue(p.AddressKind, p.OriginalValue, uri)
}

// VCardValue returns the unescaped export value, or empty when the contact
// cannot render. Projection and inference review must use the same rules.
func (p PersonContactPoint) VCardValue() string {
	if !p.AddressKind.Exportable() {
		return ""
	}
	value := strings.TrimSpace(p.OriginalValue)
	uri := strings.TrimSpace(derefString(p.URI))
	if uri != "" && p.AddressKind != ContactAddressPhone {
		if contactPointURIMatchesValue(p.AddressKind, value, uri) {
			value = uri
		}
	}
	switch p.AddressKind {
	case ContactAddressEmail, ContactAddressSocial, ContactAddressLanguage:
		return value
	case ContactAddressPhone:
		// Imported tel: text can contain spaces and carry an extension or
		// dialing pause. Ignore a stale URI that no longer matches the
		// contact point's phone number.
		if contactPointPhoneURIMatches(value, uri) {
			return uri
		}
		return strings.ReplaceAll(strings.ReplaceAll(value, `\,`, ","), `\;`, ";")
	case ContactAddressProviderIdentity, ContactAddressDisplayName:
		return ""
	case ContactAddressUsername, ContactAddressIMPP, ContactAddressURL,
		ContactAddressCalendar, ContactAddressContactURI, ContactAddressOrgDirectory:
		if !isAbsoluteContactURI(value) {
			return ""
		}
	}
	return value
}

func (p PersonContactPoint) VCardProjection() (PersonContactPointVCardProjection, bool) {
	value := p.VCardValue()
	if value == "" {
		return PersonContactPointVCardProjection{}, false
	}
	projection := PersonContactPointVCardProjection{Value: value}
	switch p.AddressKind {
	case ContactAddressEmail:
		projection.Property, projection.Value = "EMAIL", vcard.EscapeText(value)
	case ContactAddressPhone:
		projection.Property = "TEL"
		if len(value) >= 4 && strings.EqualFold(value[:4], "tel:") && vcard.IsURIValue(value) {
			projection.ValueType = new("uri")
		} else {
			if vcard.IsURIValue(value) {
				projection.ValueType = new("text")
			}
			projection.Value = vcard.EscapeText(value)
		}
	case ContactAddressUsername, ContactAddressIMPP:
		projection.Property = "IMPP"
	case ContactAddressURL:
		projection.Property = "URL"
	case ContactAddressSocial:
		projection.Property = "SOCIALPROFILE"
		projection.ServiceType = vcardProjectionParameterValue(p.ServiceSlug)
		if !isAbsoluteContactURI(value) {
			projection.Value = vcard.EscapeText(value)
			projection.ValueType = new("text")
		}
	case ContactAddressCalendar:
		projection.Property = "CALURI"
	case ContactAddressContactURI:
		projection.Property = "CONTACT-URI"
	case ContactAddressOrgDirectory:
		projection.Property = "ORG-DIRECTORY"
	case ContactAddressLanguage:
		projection.Property, projection.Value = "LANG", vcard.EscapeText(value)
	default:
		return PersonContactPointVCardProjection{}, false
	}
	return projection, true
}

// NormalizedVCardAddress returns the email or phone the card actually carries.
// A saved URI may override the original value used for profile lookups.
func (p PersonContactPoint) NormalizedVCardAddress() (string, bool) {
	if p.AddressKind != ContactAddressEmail && p.AddressKind != ContactAddressPhone {
		return "", false
	}
	projection, ok := p.VCardProjection()
	if !ok {
		return "", false
	}
	value, _, err := vcard.ContactPointValue(vcard.Version40, vcard.Property{
		Name: projection.Property, RawValue: projection.Value,
	})
	if err != nil {
		return "", false
	}
	normalized, err := NormalizeServiceValue(nil, p.AddressKind, value)
	return normalized, err == nil
}

type PersonContactPointInput struct {
	AddressKind   ContactAddressKind `json:"address_kind"`
	ServiceSlug   *string            `json:"service_slug,omitzero" nullable:"false"`
	ScopeKind     *string            `json:"scope_kind,omitzero" nullable:"false"`
	ScopeValue    *string            `json:"scope_value,omitzero" nullable:"false"`
	OriginalValue string             `json:"original_value"`
	URI           *string            `json:"uri,omitzero" nullable:"false"`
	Envelope      ValueEnvelopeInput `json:"envelope"`
}

var (
	ErrInvalidContactAddressKind     = errors.New("invalid contact address kind")
	ErrContactPointValueMissing      = errors.New("contact point requires a non-empty value")
	ErrContactPointURIMismatch       = errors.New("contact point uri does not match value")
	ErrProviderIdentityNotExportable = errors.New(
		"provider identity evidence cannot be exported as a contact point")
)

func contactPointPhoneURIMatches(originalValue, uri string) bool {
	uri = strings.TrimSpace(uri)
	val := strings.TrimSpace(originalValue)
	if len(uri) < 4 || !strings.EqualFold(uri[:4], "tel:") || val == "" || strings.ContainsAny(uri, "\r\n\x00") {
		return false
	}
	normVal := vcard.CanonicalCosmeticPhone(val)
	if normVal == "" {
		return false
	}
	if vcard.CanonicalCosmeticPhone(uri[4:]) == normVal {
		return true
	}
	normSub := vcard.CanonicalCosmeticPhone(vcard.TelephoneNumber(uri))
	return normSub != "" && normSub == normVal
}

func stripMailtoAddress(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if len(trimmed) >= len("mailto:") && strings.EqualFold(trimmed[:len("mailto:")], "mailto:") {
		return strings.TrimSpace(trimmed[len("mailto:"):])
	}
	return trimmed
}

func contactPointEmailURIMatches(originalValue, uri string) bool {
	uri = strings.TrimSpace(uri)
	val := strings.TrimSpace(originalValue)
	if val == "" {
		return false
	}
	if strings.EqualFold(val, uri) {
		return true
	}
	uriAddr := stripMailtoAddress(uri)
	valAddr := stripMailtoAddress(val)
	return uriAddr != "" && valAddr != "" && strings.EqualFold(uriAddr, valAddr)
}

func contactPointURIMatchesValue(kind ContactAddressKind, originalValue, uri string) bool {
	uri = strings.TrimSpace(uri)
	if uri == "" {
		return true
	}
	val := strings.TrimSpace(originalValue)
	switch kind {
	case ContactAddressPhone:
		if len(uri) >= 4 && strings.EqualFold(uri[:4], "tel:") {
			return contactPointPhoneURIMatches(val, uri)
		}
		normVal := vcard.CanonicalCosmeticPhone(val)
		normURI := vcard.CanonicalCosmeticPhone(uri)
		return normVal != "" && normVal == normURI
	case ContactAddressEmail:
		return contactPointEmailURIMatches(val, uri)
	case ContactAddressSocial:
		if !isAbsoluteContactURI(val) {
			return true
		}
		return canonicalURIForComparison(val) == canonicalURIForComparison(uri)
	case ContactAddressUsername:
		if isAbsoluteContactURI(val) {
			return canonicalURIForComparison(val) == canonicalURIForComparison(uri)
		}
		if scheme, rest, ok := strings.Cut(uri, ":"); ok && scheme != "" && !strings.HasPrefix(rest, "//") {
			return opaqueURITargetMatches(scheme, val, rest)
		}
		return true
	case ContactAddressIMPP:
		if isAbsoluteContactURI(val) {
			return canonicalURIForComparison(val) == canonicalURIForComparison(uri)
		}
		if scheme, rest, ok := strings.Cut(uri, ":"); ok && scheme != "" {
			if strings.HasPrefix(rest, "//") {
				return plainWebLinkMatchesURI(val, uri)
			}
			return opaqueURITargetMatches(scheme, val, rest)
		}
		return strings.EqualFold(val, uri)
	case ContactAddressURL, ContactAddressCalendar,
		ContactAddressContactURI, ContactAddressOrgDirectory:
		if isAbsoluteContactURI(val) {
			return canonicalURIForComparison(val) == canonicalURIForComparison(uri)
		}
		return plainWebLinkMatchesURI(val, uri)
	default:
		return true
	}
}

// isBareHostPortLink reports whether raw looks like a scheme-less host:port
// web address (for example "example.test:8443/profile" or "localhost:8080")
// that url.Parse would otherwise misread as a URI scheme.
func isBareHostPortLink(raw string) bool {
	if raw == "" || strings.Contains(raw, "://") || !strings.Contains(raw, ":") {
		return false
	}
	parsed, err := url.Parse("https://" + raw)
	if err != nil || parsed.User != nil {
		return false
	}
	host := parsed.Hostname()
	port := parsed.Port()
	if host == "" || port == "" {
		return false
	}
	portNum, err := strconv.Atoi(port)
	if err != nil || portNum < 1 || portNum > 65535 {
		return false
	}
	return strings.Contains(host, ".") || strings.EqualFold(host, "localhost")
}

func isAbsoluteContactURI(raw string) bool {
	return vcard.IsURIValue(raw) && !isBareHostPortLink(raw)
}

func normalizeHierarchicalURI(raw string) (scheme, hostAndRest string, ok bool) {
	raw = strings.TrimSpace(raw)
	s, rest, hasScheme := strings.Cut(raw, ":")
	if !hasScheme || s == "" || !strings.HasPrefix(rest, "//") {
		return "", "", false
	}
	authorityAndRest := strings.TrimPrefix(rest, "//")
	var authority, suffix string
	if idx := strings.IndexAny(authorityAndRest, "/?#"); idx >= 0 {
		authority = authorityAndRest[:idx]
		suffix = authorityAndRest[idx:]
	} else {
		authority = authorityAndRest
	}
	if authority == "" {
		return "", "", false
	}
	if userinfo, host, hasUser := strings.Cut(authority, "@"); hasUser {
		authority = userinfo + "@" + strings.ToLower(host)
	} else {
		authority = strings.ToLower(authority)
	}
	if suffix == "/" {
		suffix = ""
	} else if strings.HasPrefix(suffix, "/?") || strings.HasPrefix(suffix, "/#") {
		suffix = suffix[1:]
	}
	return strings.ToLower(s), authority + suffix, true
}

func plainWebLinkMatchesURI(originalValue, uri string) bool {
	val := strings.TrimSpace(originalValue)
	if val == "" {
		return false
	}
	_, targetHostAndRest, ok := normalizeHierarchicalURI(uri)
	if !ok {
		return false
	}
	_, valHostAndRest, ok := normalizeHierarchicalURI("https://" + val)
	return ok && valHostAndRest == targetHostAndRest
}

func opaqueURITargetMatches(scheme, originalValue, rest string) bool {
	if addr, _, hasQuery := strings.Cut(rest, "?"); hasQuery {
		rest = addr
	}
	if decoded, err := url.PathUnescape(rest); err == nil {
		rest = decoded
	}
	rest = strings.TrimSpace(rest)
	val := strings.TrimSpace(originalValue)
	if rest == "" || val == "" {
		return false
	}
	if strings.EqualFold(scheme, "xmpp") {
		restBare, restRes, restHasRes := strings.Cut(rest, "/")
		valBare, valRes, valHasRes := strings.Cut(val, "/")
		return restHasRes == valHasRes && strings.EqualFold(restBare, valBare) && restRes == valRes
	}
	return rest == val
}

func canonicalURIForComparison(raw string) string {
	raw = strings.TrimSpace(raw)
	if scheme, hostAndRest, ok := normalizeHierarchicalURI(raw); ok {
		return scheme + "://" + hostAndRest
	}
	if scheme, rest, ok := strings.Cut(raw, ":"); ok {
		return strings.ToLower(scheme) + ":" + rest
	}
	return raw
}

func (s *Store) AddPersonContactPointContext(
	ctx context.Context, personID int64, input PersonContactPointInput,
) (*PersonContactPoint, error) {
	var result *PersonContactPoint
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		if err := ensureProfilePersonTx(ctx, tx, personID); err != nil {
			return err
		}
		if err := s.reviewInferenceExportChangesTx(ctx, tx, personID, func() error {
			var err error
			result, err = s.addPersonContactPointTx(ctx, tx, personID, input)
			return err
		}); err != nil {
			return err
		}
		if err := s.bumpPersonRevisionsTx(ctx, tx, personID); err != nil {
			return err
		}
		return s.invalidatePersonEnrichmentIdentitiesAfterRevisionTx(ctx, tx, personID)
	})
	return result, err
}

func (s *Store) ListPersonContactPointsContext(
	ctx context.Context, personID int64, currentOnly bool,
) ([]PersonContactPoint, error) {
	var points []PersonContactPoint
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		var err error
		points, err = s.listPersonContactPointsTx(ctx, tx, personID, currentOnly)
		return err
	})
	return points, err
}

func (s *Store) SupersedePersonContactPointContext(
	ctx context.Context, personID, contactPointID int64, activeUntil *time.Time,
) error {
	return s.withTxContext(ctx, func(tx *loggedTx) error {
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		if err := s.reviewInferenceExportChangesTx(ctx, tx, personID, func() error {
			return s.supersedePersonContactPointTx(ctx, tx, personID, contactPointID, activeUntil)
		}); err != nil {
			return err
		}
		if err := s.releaseMatchedMembersTx(ctx, tx, personID); err != nil {
			return err
		}
		if err := s.bumpPersonRevisionsTx(ctx, tx, personID); err != nil {
			return err
		}
		return s.invalidatePersonEnrichmentIdentitiesAfterRevisionTx(ctx, tx, personID)
	})
}

func (s *Store) addPersonContactPointTx(
	ctx context.Context,
	tx *loggedTx,
	personID int64,
	input PersonContactPointInput,
) (*PersonContactPoint, error) {
	if !input.AddressKind.Exportable() {
		if input.AddressKind.Valid() {
			return nil, ErrProviderIdentityNotExportable
		}
		return nil, ErrInvalidContactAddressKind
	}
	if strings.TrimSpace(input.OriginalValue) == "" {
		return nil, ErrContactPointValueMissing
	}
	input.ScopeKind = trimmedOrNil(input.ScopeKind)
	input.ScopeValue = trimmedOrNil(input.ScopeValue)
	service, hasService, err := resolveCommunicationServiceTx(ctx, tx, input.ServiceSlug)
	if err != nil {
		return nil, err
	}
	if err := ValidateServiceScope(service, input.ScopeKind, input.ScopeValue); err != nil {
		return nil, err
	}
	normalized, err := NormalizeServiceValue(service, input.AddressKind, input.OriginalValue)
	if err != nil {
		return nil, err
	}
	if input.URI != nil && !contactPointURIMatchesValue(input.AddressKind, input.OriginalValue, *input.URI) {
		return nil, fmt.Errorf("%w (%s)", ErrContactPointURIMismatch, input.AddressKind)
	}
	normalization := fallbackContactNormalization(input.AddressKind)
	version := 1
	var serviceID any
	if hasService {
		serviceID, normalization, version = service.ID, service.Normalization, service.NormalizationVersion
	}
	env, err := resolveProfileEnvelopeTx(
		ctx, tx, "person_contact_points", "address_kind",
		personID, input.AddressKind, input.Envelope,
	)
	if err != nil {
		return nil, err
	}
	args := []any{
		personID, input.AddressKind, serviceID, stringValue(input.ScopeKind),
		stringValue(input.ScopeValue), input.OriginalValue, normalized,
		normalization, version, stringValue(input.URI),
	}
	args = append(args, profileEnvelopeArgs(env)...)
	var id int64
	if err := tx.QueryRowContext(ctx, `INSERT INTO person_contact_points (
		person_id, address_kind, service_id, scope_kind, scope_value,
		original_value, normalized_value, normalization,
		normalization_version, uri, `+profileEnvelopeWriteColumns+`,
		created_at, updated_at
	) VALUES (
		?, ?, ?, ?, ?, ?, ?, ?, ?, ?,
		?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?,
		`+s.dialect.Now()+`, `+s.dialect.Now()+`
	) RETURNING id`, args...).Scan(&id); err != nil {
		return nil, fmt.Errorf(
			"add person contact point property=%q prop_id=%v: %w",
			env.VCard.Property, env.VCard.PropID, err,
		)
	}
	return getPersonContactPointTx(ctx, tx, personID, id)
}

func (s *Store) listPersonContactPointsTx(
	ctx context.Context, tx *loggedTx, personID int64, currentOnly bool,
) ([]PersonContactPoint, error) {
	query := personContactPointSelect + ` WHERE p.person_id = ?`
	if currentOnly {
		query += ` AND p.active_until IS NULL AND p.superseded_at IS NULL`
	}
	query += ` ORDER BY p.address_kind,
		CASE WHEN p.pref IS NULL THEN 1 ELSE 0 END, p.pref, p.ordinal, p.id`
	return queryProfileRowsTx(ctx, tx, query, scanPersonContactPoint, personID)
}

func (s *Store) supersedePersonContactPointTx(
	ctx context.Context,
	tx *loggedTx,
	personID, contactPointID int64,
	activeUntil *time.Time,
) error {
	return s.supersedeProfileValueTx(
		ctx, tx, "person_contact_points", personID, contactPointID, activeUntil,
	)
}

func fallbackContactNormalization(kind ContactAddressKind) string {
	switch kind {
	case ContactAddressEmail:
		return NormalizationEmail
	case ContactAddressPhone:
		return NormalizationPhoneE164
	case ContactAddressLanguage:
		return NormalizationLower
	default:
		return NormalizationNone
	}
}

func (s *Store) resolveOptionalCommunicationServiceContext(
	ctx context.Context, slug *string,
) (*CommunicationService, bool, error) {
	if slug == nil || strings.TrimSpace(*slug) == "" {
		return nil, false, nil
	}
	service, err := s.ResolveCommunicationServiceContext(ctx, *slug)
	if err != nil {
		return nil, false, err
	}
	return service, true, nil
}

func resolveCommunicationServiceTx(
	ctx context.Context, tx *loggedTx, slug *string,
) (*CommunicationService, bool, error) {
	if slug == nil || strings.TrimSpace(*slug) == "" {
		return nil, false, nil
	}
	lookup := strings.ToLower(strings.TrimSpace(*slug))
	service, err := scanCommunicationService(tx.QueryRowContext(ctx, serviceSelect+`
		WHERE slug = ? OR id = (
			SELECT service_id FROM communication_service_aliases WHERE alias = ?
		)
		ORDER BY CASE WHEN slug = ? THEN 0 ELSE 1 END
		LIMIT 1`, lookup, lookup, lookup))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, ErrServiceNotFound
	}
	if err != nil {
		return nil, false, err
	}
	service.Aliases, err = loadServiceAliasesTx(ctx, tx, service.ID)
	return service, true, err
}

const personContactPointSelect = `SELECT
	p.id, p.person_id, p.address_kind, cs.slug, cs.display_label, p.scope_kind, p.scope_value,
	p.original_value, p.normalized_value, p.normalization,
	p.normalization_version, p.uri,
	p.pref, p.ordinal, p.type_label, p.type_tokens, p.vcard_property,
	p.vcard_group, p.vcard_prop_id, p.vcard_pid, p.vcard_altid, p.source,
	p.source_ref, p.source_resource_uid, p.confidence, p.active_from, p.active_until,
	p.created_at, p.updated_at, p.superseded_at
	FROM person_contact_points p
	LEFT JOIN communication_services cs ON cs.id = p.service_id`

func getPersonContactPointTx(
	ctx context.Context, tx *loggedTx, personID, id int64,
) (*PersonContactPoint, error) {
	point, err := scanPersonContactPoint(tx.QueryRowContext(ctx,
		personContactPointSelect+` WHERE p.person_id = ? AND p.id = ?`,
		personID, id,
	))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrProfileValueNotFound
	}
	if err != nil {
		return nil, fmt.Errorf("get person contact point: %w", err)
	}
	return point, nil
}

func scanPersonContactPoint(row scanner) (*PersonContactPoint, error) {
	var point PersonContactPoint
	var serviceSlug, serviceLabel, scopeKind, scopeValue, uri sql.NullString
	var env profileEnvelopeScanValues
	dest := []any{
		&point.Envelope.ID, &point.PersonID, &point.AddressKind, &serviceSlug, &serviceLabel,
		&scopeKind, &scopeValue, &point.OriginalValue, &point.NormalizedValue,
		&point.Normalization, &point.NormalizationVersion, &uri,
	}
	dest = append(dest, env.destinations()...)
	if err := row.Scan(dest...); err != nil {
		return nil, err
	}
	point.ServiceSlug = nullStringPtr(serviceSlug)
	point.ServiceLabel = nullStringPtr(serviceLabel)
	point.ScopeKind = nullStringPtr(scopeKind)
	point.ScopeValue = nullStringPtr(scopeValue)
	point.IdentityKey = contactPointIdentityKey(point.AddressKind, point.ServiceSlug, point.ScopeKind, point.ScopeValue, point.NormalizedValue)
	point.URI = nullStringPtr(uri)
	if err := env.apply(&point.Envelope); err != nil {
		return nil, err
	}
	return &point, nil
}

func contactPointIdentityKey(kind ContactAddressKind, service, scopeKind, scopeValue *string, normalized string) string {
	slug := string(kind)
	if service != nil && *service != "" {
		slug = *service
	}
	text := func(value *string) string {
		if value == nil {
			return ""
		}
		return *value
	}
	return addressIdentityKey(slug, text(scopeKind), text(scopeValue), normalized)
}
