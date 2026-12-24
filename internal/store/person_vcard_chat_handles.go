package store

import (
	"context"
	"encoding/json/v2"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"unicode"

	"github.com/google/uuid"
	"go.kenn.io/msgvault/internal/vcard"
)

const chatHandlesEnabledSQL = `EXISTS (SELECT 1 FROM carddav_address_books
		WHERE is_write_target = TRUE AND chat_handles = TRUE)`

// PersonVCardChatHandle keeps only the value to render and its local owner.
// Neither provider keys nor room provenance belong on a published card.
type PersonVCardChatHandle struct {
	NormalizedValue string `json:"-"`
	ObservationID   int64  `json:"-"`
	Service         string `json:"service"`
	Value           string `json:"value"`
}

func (h PersonVCardChatHandle) identityKey() string {
	return addressIdentityKey(h.Service, "", "", h.NormalizedValue)
}

// VCardProjection returns the wire value and service parameter shared by
// publication and validation of a frozen create retry.
func (h PersonVCardChatHandle) VCardProjection(version vcard.Version) (PersonContactPointVCardProjection, string) {
	if version == vcard.Version30 {
		projection := PersonContactPointVCardProjection{
			Property: "X-SOCIALPROFILE", Value: h.Value, ServiceType: &h.Service,
		}
		if !vcard.IsURIValue(h.Value) {
			projection.XUser = &h.Value
			projection.Value = "x-apple:" + url.QueryEscape(h.Value)
		}
		return projection, "type"
	}
	projection, _ := (PersonContactPoint{
		AddressKind: ContactAddressSocial, ServiceSlug: &h.Service, OriginalValue: h.Value,
	}).VCardProjection()
	return projection, "SERVICE-TYPE"
}

// CROSS JOIN keeps SQLite from scanning observations across the archive.
func personVCardChatHandlesSQL(postgres bool) string {
	_, match := beeperIdentifierOriginSQL("i", "o", "src", "origin", postgres)
	return `
		SELECT o.id, o.address_kind, s.slug, o.original_value, o.normalized_value, o.normalization
		FROM person_participants p
		CROSS JOIN participant_contact_observations o
		LEFT JOIN participant_identifiers i ON o.service_id IS NULL AND o.address_kind = 'username'
		  AND i.participant_id = o.participant_id AND i.identifier_type = 'beeper'
		  AND i.scope_kind IS NULL AND i.scope_value IS NULL
		  AND EXISTS (SELECT 1 FROM sources src, sources origin
		              WHERE src.id = o.source_id AND ` + match + `)
		JOIN communication_services s ON s.id = COALESCE(o.service_id, i.service_id)
		WHERE p.person_id = ? AND o.participant_id = p.participant_id
		  AND o.active_until IS NULL AND o.superseded_at IS NULL
		  AND o.address_kind IN ('username','url') AND o.scope_kind IS NULL AND o.scope_value IS NULL
		  AND ` + FullObservationWhere("o") + ` ORDER BY o.id`
}

func (s *Store) loadPersonVCardChatHandlesTx(
	ctx context.Context, tx *loggedTx, personID, bookID int64, href string, points []PersonContactPoint,
) ([]PersonVCardChatHandle, error) {
	var enabled bool
	if err := tx.QueryRowContext(ctx, `SELECT is_write_target AND chat_handles
		AND (? = '' OR EXISTS (
			SELECT 1 FROM carddav_publications
			WHERE person_id = ? AND address_book_id = b.id AND href = ? AND desired = TRUE
		))
		FROM carddav_address_books b WHERE b.id = ?`, href, personID, href, bookID).Scan(&enabled); err != nil {
		return nil, fmt.Errorf("read CardDAV chat handle consent: %w", err)
	}
	if !enabled {
		return nil, nil
	}
	// Beeper can retain a username without a service when the service
	// normalizes phone numbers. Only an exact, classified anchor on the
	// same participant can supply the label. Provider keys stay opaque.
	rows, err := tx.QueryContext(ctx, personVCardChatHandlesSQL(s.IsPostgreSQL()), personID)
	if err != nil {
		return nil, fmt.Errorf("load public chat handles: %w", err)
	}
	defer func() { _ = rows.Close() }()
	seen := make(map[string]bool)
	var handles []PersonVCardChatHandle
	for rows.Next() {
		var handle PersonVCardChatHandle
		var kind ContactAddressKind
		var normalization string
		if err := rows.Scan(&handle.ObservationID, &kind, &handle.Service, &handle.Value, &handle.NormalizedValue, &normalization); err != nil {
			return nil, err
		}
		// Phone-first services can reduce different usernames to identical digits.
		if kind == ContactAddressUsername && normalization == NormalizationPhoneE164 {
			handle.NormalizedValue = strings.ToLower(handle.Value)
		}
		key := handle.identityKey()
		if seen[key] || !publicChatHandle(kind, handle.Value) {
			continue
		}
		seen[key] = true
		handles = append(handles, handle)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	// Suppress only curated values that render on this card. Do this before
	// fingerprinting so a hidden handle cannot turn a remote edit into a conflict.
	var version vcard.Version
	for _, point := range points {
		// The card carries a saved link instead of the original value.
		published := point.VCardValue()
		normalized, err := NormalizeServiceValue(&CommunicationService{Normalization: point.Normalization}, point.AddressKind, published)
		if point.Normalization == NormalizationPhoneE164 && point.AddressKind == ContactAddressSocial {
			normalized = strings.ToLower(published)
		} else if err != nil {
			continue
		}
		key := contactPointIdentityKey(point.AddressKind, point.ServiceSlug, point.ScopeKind, point.ScopeValue, normalized)
		if !seen[key] {
			continue
		}
		projection, ok := point.VCardProjection()
		if !ok {
			continue
		}
		if vcard.IsV4OnlyProperty(projection.Property) {
			if version == "" {
				version, err = chatHandleVersionTx(ctx, tx, personID, bookID, href)
				if err != nil {
					return nil, err
				}
			}
			if version == vcard.Version30 {
				continue
			}
		}
		delete(seen, key)
	}
	if len(seen) == len(handles) {
		return handles, nil
	}
	if len(seen) == 0 {
		return nil, nil
	}
	return slices.DeleteFunc(handles, func(h PersonVCardChatHandle) bool { return !seen[h.identityKey()] }), nil
}

func chatHandleVersionTx(ctx context.Context, tx *loggedTx, personID, bookID int64, href string) (vcard.Version, error) {
	var versions []byte
	var stored vcard.Version
	err := tx.QueryRowContext(ctx, `SELECT supported_vcard_versions, COALESCE((
		SELECT e.resource_metadata -> 'render' ->> 'stored_version'
		FROM carddav_resources r JOIN vcard_resource_envelopes e
		  ON e.source_ref = ? AND e.source_resource_uid = r.href
		WHERE r.address_book_id = b.id AND r.person_id = ? AND (? = '' OR r.href = ?)
		LIMIT 1), '') FROM carddav_address_books b WHERE b.id = ?`,
		fmt.Sprintf("carddav:%d", bookID), personID, href, href, bookID).Scan(&versions, &stored)
	if err != nil {
		return "", err
	}
	var book CardDAVAddressBook
	if err := json.Unmarshal(versions, &book.SupportedVCardVersions); err != nil {
		return "", err
	}
	return book.PublicationVersion(stored), nil
}

// PublicationVersion preserves an existing card's format. New cards use v4
// only when it is the sole advertised version.
func (book CardDAVAddressBook) PublicationVersion(stored vcard.Version) vcard.Version {
	if stored == vcard.Version30 || stored == vcard.Version40 {
		return stored
	}
	if len(book.SupportedVCardVersions) == 0 {
		return vcard.Version30
	}
	for _, version := range book.SupportedVCardVersions {
		if version != string(vcard.Version40) {
			return vcard.Version30
		}
	}
	return vcard.Version40
}

func publicChatHandle(kind ContactAddressKind, value string) bool {
	if strings.IndexFunc(value, unicode.IsSpace) >= 0 || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return false
	}
	if kind == ContactAddressURL {
		u, err := url.Parse(value)
		return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil
	}
	if strings.Contains(value, ":") || strings.HasPrefix(value, "!") {
		return false
	}
	name := strings.TrimPrefix(value, "@")
	if looksLikeEmail(name) || strings.Trim(name, "+-.()0123456789") == "" {
		return false
	}
	return len(name) != 36 || uuid.Validate(name) != nil
}

// Frozen lines still need public evidence for the same service and value.
// An older duplicate can replace the observation that first supplied a line.
func validateCardDAVRetryHandles(metadata []byte, handles []PersonVCardChatHandle) error {
	if len(metadata) == 0 {
		return nil // Legacy intents predate generated handles.
	}
	envelope, err := vcard.UnmarshalResourceMetadata(metadata)
	if err != nil {
		return err
	}
	generated := make(map[int]bool)
	for _, mapping := range envelope.NativeMappings {
		if mapping.Table == "participant_contact_observations" {
			generated[mapping.Identity.Ordinal] = true
		}
	}
	for _, occurrence := range envelope.PropertyTree {
		if !generated[occurrence.Identity.Ordinal] {
			continue
		}
		if !slices.ContainsFunc(handles, func(handle PersonVCardChatHandle) bool {
			return handle.matchesProperty(occurrence.Property, envelope.RenderMetadata.StoredVersion)
		}) {
			return ErrCardDAVReviewStale
		}
	}
	return nil
}

func (h PersonVCardChatHandle) matchesProperty(property vcard.Property, version vcard.Version) bool {
	projection, serviceParam := h.VCardProjection(version)
	if property.Name != projection.Property || property.RawValue != projection.Value {
		return false
	}
	user := property.ParametersNamed("X-USER")
	if projection.XUser != nil && (len(user) != 1 || len(user[0].Values) != 1 || user[0].Values[0].Decoded != *projection.XUser) {
		return false
	}
	service := property.ParametersNamed(serviceParam)
	return len(service) == 1 && len(service[0].Values) == 1 && strings.EqualFold(service[0].Values[0].Decoded, h.Service)
}
