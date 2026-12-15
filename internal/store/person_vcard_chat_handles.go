package store

import (
	"context"
	"fmt"
	"net/url"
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
	NormalizedValue string `json:"normalized_value"`
	ObservationID   int64  `json:"observation_id"`
	Service         string `json:"service"`
	Value           string `json:"value"`
}

func (h PersonVCardChatHandle) IdentityKey() string {
	return addressIdentityKey(h.Service, "", "", h.NormalizedValue)
}

// VCardProjection returns the wire value and service parameter shared by
// publication and validation of a frozen create retry.
func (h PersonVCardChatHandle) VCardProjection(version vcard.Version) (PersonContactPointVCardProjection, string) {
	if version == vcard.Version30 {
		return PersonContactPointVCardProjection{
			Property: "X-SOCIALPROFILE", Value: vcard.EscapeText(h.Value), ServiceType: &h.Service,
		}, "type"
	}
	projection, _ := (PersonContactPoint{
		AddressKind: ContactAddressSocial, ServiceSlug: &h.Service, OriginalValue: h.Value,
	}).VCardProjection()
	return projection, "SERVICE-TYPE"
}

func loadPersonVCardChatHandlesTx(ctx context.Context, tx *loggedTx, personID, bookID int64, href string) ([]PersonVCardChatHandle, error) {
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
	rows, err := tx.QueryContext(ctx, `
		SELECT o.id, o.address_kind, s.slug, o.original_value, o.normalized_value
		FROM person_participants p
		JOIN participant_contact_observations o ON o.participant_id = p.participant_id
		LEFT JOIN participant_identifiers i ON o.service_id IS NULL AND o.address_kind = 'username'
		  AND i.participant_id = o.participant_id AND i.identifier_type = 'beeper'
		  AND i.identifier_value = o.provider_user_id AND i.scope_kind IS NULL AND i.scope_value IS NULL
		JOIN communication_services s ON s.id = COALESCE(o.service_id, i.service_id)
		WHERE p.person_id = ? AND o.active_until IS NULL AND o.superseded_at IS NULL
		  AND o.address_kind IN ('username','url') AND o.scope_kind IS NULL AND o.scope_value IS NULL
		  AND `+FullObservationWhere("o")+` ORDER BY o.id`, personID)
	if err != nil {
		return nil, fmt.Errorf("load public chat handles: %w", err)
	}
	defer func() { _ = rows.Close() }()
	seen := make(map[string]bool)
	var handles []PersonVCardChatHandle
	for rows.Next() {
		var handle PersonVCardChatHandle
		var kind ContactAddressKind
		if err := rows.Scan(&handle.ObservationID, &kind, &handle.Service, &handle.Value, &handle.NormalizedValue); err != nil {
			return nil, err
		}
		key := handle.IdentityKey()
		if seen[key] || !publicChatHandle(kind, handle.Value) {
			continue
		}
		seen[key] = true
		handles = append(handles, handle)
	}
	return handles, rows.Err()
}

func publicChatHandle(kind ContactAddressKind, value string) bool {
	if value == "" || strings.IndexFunc(value, unicode.IsSpace) >= 0 || strings.IndexFunc(value, unicode.IsControl) >= 0 {
		return false
	}
	if kind == ContactAddressURL {
		u, err := url.Parse(value)
		return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" && u.User == nil
	}
	if strings.Contains(value, ":") || strings.HasPrefix(value, "!") {
		return false
	}
	_, err := uuid.Parse(strings.TrimPrefix(value, "@"))
	return err != nil
}

// A retry sends frozen bytes. Only the observations behind generated lines
// must still qualify. A later edit to another field cannot revoke approval.
// The same Beeper anchor can be reclassified without changing its row ID.
func validateCardDAVRetryHandles(metadata []byte, handles []PersonVCardChatHandle) error {
	if len(metadata) == 0 {
		return nil // Legacy intents predate generated handles.
	}
	envelope, err := vcard.UnmarshalResourceMetadata(metadata)
	if err != nil {
		return err
	}
	current := make(map[int64]PersonVCardChatHandle, len(handles))
	for _, handle := range handles {
		current[handle.ObservationID] = handle
	}
	owners := make(map[int]PersonVCardChatHandle)
	for _, mapping := range envelope.NativeMappings {
		if mapping.Table == "participant_contact_observations" {
			handle, ok := current[mapping.RowID]
			if !ok {
				return ErrCardDAVReviewStale
			}
			owners[mapping.Identity.Ordinal] = handle
		}
	}
	for _, occurrence := range envelope.PropertyTree {
		handle, ok := owners[occurrence.Identity.Ordinal]
		if !ok {
			continue
		}
		projection, serviceParam := handle.VCardProjection(envelope.RenderMetadata.StoredVersion)
		service := occurrence.Property.ParametersNamed(serviceParam)
		if occurrence.Property.Name != projection.Property || occurrence.Property.RawValue != projection.Value ||
			len(service) != 1 || len(service[0].Values) != 1 || !strings.EqualFold(service[0].Values[0].Decoded, handle.Service) {
			return ErrCardDAVReviewStale
		}
	}
	return nil
}
