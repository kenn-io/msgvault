package store

import (
	"context"
	"fmt"
	"net/url"
	"strings"
	"unicode"

	"github.com/google/uuid"
)

const chatHandlesEnabledSQL = `EXISTS (SELECT 1 FROM carddav_address_books
		WHERE is_write_target = TRUE AND chat_handles = TRUE)`

// PersonVCardChatHandle keeps only the value to render and its local owner.
// Neither provider keys nor room provenance belong on a published card.
type PersonVCardChatHandle struct {
	ObservationID int64  `json:"observation_id"`
	Service       string `json:"service"`
	Value         string `json:"value"`
}

func loadPersonVCardChatHandlesTx(ctx context.Context, tx *loggedTx, profile *PersonProfile) ([]PersonVCardChatHandle, error) {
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
		  AND `+FullObservationWhere("o")+` ORDER BY o.id`, profile.Person.ID)
	if err != nil {
		return nil, fmt.Errorf("load public chat handles: %w", err)
	}
	defer func() { _ = rows.Close() }()
	seen := make(map[string]bool)
	for _, point := range profile.ContactPoints {
		if _, ok := point.VCardProjection(); ok {
			seen[point.IdentityKey] = true
		}
	}
	handles := make([]PersonVCardChatHandle, 0)
	for rows.Next() {
		var handle PersonVCardChatHandle
		var kind ContactAddressKind
		var normalized string
		if err := rows.Scan(&handle.ObservationID, &kind, &handle.Service, &handle.Value, &normalized); err != nil {
			return nil, err
		}
		key := addressIdentityKey(handle.Service, "", "", normalized)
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
