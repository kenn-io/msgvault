package store

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store/dbcore"
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

// serviceIdentifierTypeSQL is the identifier type under which the import of a source
// stores the addresses of its contacts. source is an alias of sources.
func serviceIdentifierTypeSQL(source string) string {
	return `CASE ` + source + `.source_type
		WHEN 'apple_messages' THEN 'imessage'
		WHEN 'signal_export' THEN 'signal'
		ELSE ` + source + `.source_type END`
}

// foreignContact holds the shared name, email address and phone number of a
// participant that no source in the caller's scope supports. A value that is fine
// to show is empty.
type foreignContact struct{ name, email, phone string }

// foreignContactsContext finds, among participants, those whose shared name, email
// address or phone number can only have come from outside the caller's source scope. One row
// describes a participant in all sources, so another account can fill it in.
//
// A participant that is only known from sources in scope is never reported. This
// keeps the names of chats that do not store a name with each message.
func (s *Store) foreignContactsContext(ctx context.Context, db chunkQuerier, participants []int64) (map[int64]foreignContact, error) {
	found := make(map[int64]foreignContact)
	scope := sourcescope.IDs(ctx)
	if scope == nil || len(participants) == 0 {
		return found, nil
	}
	in := func(ids []int64) (string, []any) {
		if len(ids) == 0 {
			return "1=0", nil
		}
		return dbcore.InClause("id", ids)
	}
	granted, args := in(scope)
	// A caller may only read mail from certain senders of a source. Then only that
	// mail counts, and nothing else that the source knows.
	whole := scope
	if sourcescope.IncomingRestricted(ctx) {
		whole = sourcescope.UnrestrictedIncomingSourceIDs(ctx)
	}
	wholeSources, wholeArgs := in(whole)
	args = append(args, wholeArgs...)
	inScope := func(alias string) string { return alias + ".source_id IN (SELECT id FROM whole)" }
	// messageInScope adds its arguments, so the parts of the query are built in
	// the order in which they appear in it.
	messageInScope := func() string {
		senders, senderArgs := sourcescope.IncomingPredicate(ctx, "m.id", "m.source_id", s.dialect.UnicodeLowerExpression)
		args = append(args, senderArgs...)
		return "(m.source_id IN (SELECT id FROM granted) AND " + senders + ")"
	}
	nameKnown := `(EXISTS (SELECT 1 FROM message_recipients mr JOIN messages m ON m.id = mr.message_id
			WHERE mr.participant_id = p.id AND TRIM(mr.display_name) = TRIM(p.display_name) AND ` + messageInScope() + `)
		OR EXISTS (SELECT 1 FROM participant_contact_observations o
			WHERE o.participant_id = p.id AND o.address_kind = 'display_name' AND ` + inScope("o") + `
			  AND TRIM(p.display_name) IN (o.normalized_value, TRIM(o.original_value))))`
	// A source knows an address if it recorded the address itself, or if the
	// contact takes part in it and has the address as an identifier of that service.
	// Identifiers do not say which account of a service they came from, so they
	// prove nothing if the contact also takes part in an account of the same
	// service that is not granted. For the same reason they prove nothing for a
	// caller who may only read certain senders of the source.
	addressKnown := func(kind ContactAddressKind, column string, normalize func(string) string) string {
		return `EXISTS (SELECT 1 FROM participant_contact_observations o
			WHERE o.participant_id = p.id AND o.address_kind = '` + string(kind) + `' AND ` + inScope("o") + `
			  AND ` + normalize("o.normalized_value") + ` = ` + normalize(column) + `)
		OR EXISTS (SELECT 1 FROM sources src WHERE src.id IN (SELECT id FROM whole)
			AND EXISTS (SELECT 1 FROM participant_identifiers pi WHERE pi.participant_id = p.id
				AND pi.identifier_type = ` + serviceIdentifierTypeSQL("src") + `
				AND ` + normalize("pi.identifier_value") + ` = ` + normalize(column) + `)
			AND NOT EXISTS (SELECT 1 FROM sources other WHERE other.id NOT IN (SELECT id FROM whole)
				AND ` + serviceIdentifierTypeSQL("other") + ` = ` + serviceIdentifierTypeSQL("src") + `
				AND (EXISTS (SELECT 1 FROM messages m WHERE m.sender_id = p.id AND m.source_id = other.id)
					OR EXISTS (SELECT 1 FROM conversation_participants cp JOIN conversations c ON c.id = cp.conversation_id
						WHERE cp.participant_id = p.id AND c.source_id = other.id)))
			AND (EXISTS (SELECT 1 FROM messages m WHERE m.sender_id = p.id AND m.source_id = src.id)
				OR EXISTS (SELECT 1 FROM conversation_participants cp JOIN conversations c ON c.id = cp.conversation_id
					WHERE cp.participant_id = p.id AND c.source_id = src.id)))`
	}
	phoneKnown := addressKnown(ContactAddressPhone, "p.phone_number", StrippedPhoneSQL)
	lower := func(value string) string { return "LOWER(TRIM(" + value + "))" }
	// Messages record the email address of their participants. Mail and calendar
	// events know people by that address even where it was not recorded.
	const byEmail = `COALESCE(m.message_type, '') IN ('', 'email', 'calendar_event')`
	emailKnown := `(EXISTS (SELECT 1 FROM message_recipients mr JOIN messages m ON m.id = mr.message_id
			WHERE mr.participant_id = p.id AND ` + messageInScope() + `
			  AND (` + lower("mr.email_address") + ` = ` + lower("p.email_address") + `
				OR COALESCE(mr.email_address, '') = '' AND ` + byEmail + `))
		OR EXISTS (SELECT 1 FROM messages m WHERE m.sender_id = p.id AND ` + messageInScope() + ` AND ` + byEmail + `
			  AND NOT EXISTS (SELECT 1 FROM message_recipients mr WHERE mr.message_id = m.id AND mr.participant_id = p.id))
		OR ` + addressKnown(ContactAddressEmail, "p.email_address", lower) + `)`
	elsewhere := `(EXISTS (SELECT 1 FROM messages m WHERE m.sender_id = p.id AND NOT ` + messageInScope() + `)
		OR EXISTS (SELECT 1 FROM message_recipients mr JOIN messages m ON m.id = mr.message_id
			WHERE mr.participant_id = p.id AND NOT ` + messageInScope() + `)
		OR EXISTS (SELECT 1 FROM conversation_participants cp JOIN conversations c ON c.id = cp.conversation_id
			WHERE cp.participant_id = p.id AND NOT ` + inScope("c") + `)
		OR EXISTS (SELECT 1 FROM participant_contact_observations o
			WHERE o.participant_id = p.id AND o.source_id IS NOT NULL AND NOT ` + inScope("o") + `))`
	query := `WITH granted AS (SELECT id FROM sources WHERE ` + granted + `),
		whole AS (SELECT id FROM sources WHERE ` + wholeSources + `)
		SELECT p.id, COALESCE(p.display_name, ''), COALESCE(p.phone_number, ''), COALESCE(p.email_address, ''),
		COALESCE(p.display_name, '') = '' OR ` + nameKnown + `, COALESCE(p.phone_number, '') = '' OR ` + phoneKnown + `,
		COALESCE(p.email_address, '') = '' OR ` + emailKnown + `
		FROM participants p WHERE ` + elsewhere + ` AND p.id IN (%s)`
	err := queryInChunksContext(ctx, db, participants, args, query, func(rows *sqltrace.Rows) error {
		var id int64
		var contact foreignContact
		var nameOK, phoneOK, emailOK bool
		if err := rows.Scan(&id, &contact.name, &contact.phone, &contact.email, &nameOK, &phoneOK, &emailOK); err != nil {
			return err
		}
		if nameOK {
			contact.name = ""
		}
		if phoneOK {
			contact.phone = ""
		}
		if emailOK {
			contact.email = ""
		}
		if contact != (foreignContact{}) {
			found[id] = contact
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("check contact details against source scope: %w", err)
	}
	return found, nil
}

// shownContact is a contact as a message shows it.
type shownContact struct{ name, address string }

func contactKey(name, address string) shownContact {
	return shownContact{strings.TrimSpace(name), strings.ToLower(strings.TrimSpace(address))}
}

// ForeignContactValues are the shared contact details that must not be shown with
// a message. Two participants of a message can have the same name, so it also
// has the contacts whose own name may be shown. Name and address belong together
// there, because participants can share an address as well.
type ForeignContactValues struct {
	names map[string]bool
	// addresses has the address to show instead, or an empty string.
	addresses map[string]string
	allowed   map[shownContact]bool
}

// Clean removes a name and an address that the caller's sources do not support.
// It replaces the address with the one that the message has for the contact, if
// there is exactly one.
// address is the one shown with the name, or empty.
func (v ForeignContactValues) Clean(name, address string) (cleanName, cleanAddress string) {
	key := contactKey(name, address)
	if _, foreign := v.addresses[strings.ToLower(key.name)]; foreign || v.names[key.name] && !v.allowed[key] {
		name = ""
	}
	if instead, foreign := v.addresses[key.address]; foreign {
		address = instead
	}
	return name, address
}

// CleanLabel is Clean for a label that is a name, an address, or
// "Name <address>".
func (v ForeignContactValues) CleanLabel(label string) string {
	i := strings.LastIndex(label, " <")
	if i < 0 || !strings.HasSuffix(label, ">") {
		if _, foreign := v.addresses[contactKey("", label).address]; foreign {
			_, label = v.Clean("", label)
			return label
		}
		label, _ = v.Clean(label, "")
		return label
	}
	name, address := label[:i], label[i+2:len(label)-1]
	// The name of a contact without an address can look like this as well.
	if v.allowed[contactKey(label, "")] {
		return label
	}
	if whole, _ := v.Clean(label, ""); whole == "" && !v.allowed[contactKey(name, address)] {
		return ""
	}
	name, address = v.Clean(name, address)
	switch {
	case strings.TrimSpace(name) == "":
		return address
	case address == "":
		return name
	default:
		return name + " <" + address + ">"
	}
}

// ForeignContactValuesContext returns, for each message, the contact details of
// its participants that the caller's source scope does not support. Messages
// without any are left out. Without a scope it returns nothing.
func (s *Store) ForeignContactValuesContext(ctx context.Context, messageIDs []int64) (map[int64]ForeignContactValues, error) {
	values := make(map[int64]ForeignContactValues)
	if !sourcescope.Restricted(ctx) || len(messageIDs) == 0 {
		return values, nil
	}
	// The contacts of each participant on each message, by the shared name.
	contacts := make(map[int64]map[int64][]shownContact)
	// A name or an address on the message itself can always be shown.
	recorded := make(map[int64][]shownContact)
	recordedAddresses := make(map[int64]map[int64][]string)
	for _, query := range []string{
		`SELECT m.sender_id, m.id, COALESCE(p.display_name, ''), COALESCE(p.email_address, ''), COALESCE(p.phone_number, ''), '', ''
			FROM messages m JOIN participants p ON p.id = m.sender_id WHERE m.id IN (%s)`,
		`SELECT mr.participant_id, mr.message_id, COALESCE(p.display_name, ''), COALESCE(p.email_address, ''), COALESCE(p.phone_number, ''), COALESCE(mr.email_address, ''), COALESCE(mr.display_name, '')
			FROM message_recipients mr JOIN participants p ON p.id = mr.participant_id WHERE mr.message_id IN (%s)`,
	} {
		if err := queryInChunksContext(ctx, s.db, messageIDs, nil, query, func(rows *sqltrace.Rows) error {
			var participant, message int64
			var name, recordedName string
			var addresses [3]string
			if err := rows.Scan(&participant, &message, &name, &addresses[0], &addresses[1], &addresses[2], &recordedName); err != nil {
				return err
			}
			if contacts[participant] == nil {
				contacts[participant] = make(map[int64][]shownContact)
			}
			name, recordedName = strings.TrimSpace(name), strings.TrimSpace(recordedName)
			if address := strings.TrimSpace(addresses[2]); address != "" {
				if recordedAddresses[message] == nil {
					recordedAddresses[message] = make(map[int64][]string)
				}
				recordedAddresses[message][participant] = append(recordedAddresses[message][participant], address)
			}
			for _, address := range addresses {
				address = strings.ToLower(strings.TrimSpace(address))
				if address == "" && addresses != [3]string{} {
					continue
				}
				contacts[participant][message] = append(contacts[participant][message], shownContact{name, address})
				if recordedName != "" {
					recorded[message] = append(recorded[message], shownContact{recordedName, address})
				}
			}
			return nil
		}); err != nil {
			return nil, fmt.Errorf("list message participants: %w", err)
		}
	}
	foreign, err := s.foreignContactsContext(ctx, s.db, slices.Sorted(maps.Keys(contacts)))
	if err != nil {
		return nil, err
	}
	for id, contact := range foreign {
		for message := range contacts[id] {
			value, ok := values[message]
			if !ok {
				value = ForeignContactValues{names: map[string]bool{}, addresses: map[string]string{}, allowed: map[shownContact]bool{}}
				values[message] = value
			}
			if name := strings.TrimSpace(contact.name); name != "" {
				value.names[name] = true
			}
			if email := contactKey("", contact.email).address; email != "" {
				value.addresses[email] = ""
				// With two addresses it is unknown which one belongs to which role.
				own := recordedAddresses[message][id]
				if len(own) > 0 && !slices.ContainsFunc(own, func(address string) bool { return !strings.EqualFold(address, own[0]) }) {
					value.addresses[email] = own[0]
				}
			}
			if phone := contactKey("", contact.phone).address; phone != "" {
				value.addresses[phone] = ""
			}
		}
	}
	for message, value := range values {
		for _, addresses := range recordedAddresses[message] {
			for _, address := range addresses {
				delete(value.addresses, contactKey("", address).address)
			}
		}
		for _, contact := range recorded[message] {
			value.allowed[contact] = true
		}
	}
	for id, messages := range contacts {
		if foreign[id].name != "" {
			continue
		}
		for message, shown := range messages {
			if value, ok := values[message]; ok {
				for _, contact := range shown {
					value.allowed[contact] = true
				}
			}
		}
	}
	return values, nil
}
