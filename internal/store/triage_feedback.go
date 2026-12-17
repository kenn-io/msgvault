package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
	"unicode"

	"go.kenn.io/msgvault/internal/textimport"
	"go.kenn.io/msgvault/internal/vcard"
)

const (
	TriageSweepThreshold = 10
	TriageSweepWindow    = 15 * time.Minute
)

var (
	ErrInvalidTriageFeedback       = errors.New("invalid triage feedback")
	errInvalidTriageCategory       = fmt.Errorf("%w: shared category must be 1–256 bytes without control characters", ErrInvalidTriageFeedback)
	errUnknownTriageConversation   = fmt.Errorf("%w: unknown conversation", ErrInvalidTriageFeedback)
	errInvalidTriageReconfirmation = fmt.Errorf("%w: expected a rolled-back exclusion", ErrInvalidTriageFeedback)
	ErrTriageExclusionNotFound     = errors.New("active triage exclusion not found")
)

type TriageFilter struct {
	IdentifierType    string `json:"identifier_type,omitempty"`
	Identifier        string `json:"identifier,omitempty"`
	Category          string `json:"category,omitempty"`
	IncludeRolledBack bool   `json:"-"`
}

type TriageFeedbackInput struct {
	IdentifierType string `json:"identifier_type,omitempty"`
	Identifier     string `json:"identifier,omitempty"`
	Category       string `json:"category,omitempty"`
	Source         string `json:"source" enum:"human,agent,rule"`
	ConversationID *int64 `json:"conversation_id,omitempty"`
	Batch          bool   `json:"batch,omitempty"`
	Instructed     bool   `json:"instructed,omitempty"`
	ReconfirmID    *int64 `json:"reconfirm_id,omitempty"`
}

type TriageFeedback struct {
	ID             int64      `json:"id"`
	IdentifierType string     `json:"identifier_type"`
	Identifier     string     `json:"identifier"`
	PersonUID      string     `json:"person_uid,omitempty"`
	Category       string     `json:"category"`
	Source         string     `json:"source"`
	ConversationID *int64     `json:"conversation_id,omitempty"`
	Batch          bool       `json:"batch"`
	Instructed     bool       `json:"instructed"`
	State          string     `json:"state,omitempty"`
	Outcome        string     `json:"outcome"`
	CreatedAt      time.Time  `json:"created_at"`
	RolledBackAt   *time.Time `json:"rolled_back_at,omitempty"`
	RolledBackBy   *int64     `json:"rolled_back_by,omitempty"`
	ReconfirmsID   *int64     `json:"reconfirms_id,omitempty"`
	RolledBackIDs  []int64    `json:"rolled_back_ids,omitempty"`
}

type TriageExclusions struct {
	Exclusions []TriageFeedback `json:"exclusions"`
}

func triageCategory(raw string) (string, error) {
	name := strings.ToLower(strings.TrimSpace(raw))
	if name == "" || len(name) > 256 || strings.ContainsFunc(name, unicode.IsControl) {
		return "", errInvalidTriageCategory
	}
	return name, nil
}

func triageAddress(kind ContactAddressKind, raw string) (string, error) {
	if kind == ContactAddressPhone {
		return textimport.NormalizeInternationalPhone(raw)
	}
	value := deliveryMailbox(strings.TrimSpace(raw))
	if value == "" {
		return "", errors.New("must be one exact mailbox")
	}
	return value, nil
}

// Archive identifier types include case-sensitive, user-defined relay names.
// Never turn an unknown type or a name-derived import key into a fallback.
func triageIdentifier(ctx context.Context, tx *loggedTx, kind, raw string) (ContactAddressKind, string, error) {
	invalid := fmt.Errorf("%w: exact identifier type and value required", ErrInvalidTriageFeedback)
	raw = strings.TrimSpace(raw)
	if kind == "" || len(kind) > 128 || strings.ContainsFunc(kind, unicode.IsControl) || !deliveryStringValid(raw) {
		return "", "", invalid
	}
	switch kind {
	case string(ContactAddressDisplayName), "whatsapp_txt", "linkedin_export_name":
		return "", "", invalid
	case "message_import":
		if strings.HasPrefix(raw, "name:") || strings.HasPrefix(raw, "name-sha256:") {
			return "", "", invalid
		}
	case "imazing_csv":
		if strings.HasPrefix(raw, "synthetic:") {
			return "", "", invalid
		}
	case "whatsapp", "signal", "imessage":
		if phone, err := textimport.NormalizeInternationalPhone(raw); err == nil {
			return ContactAddressPhone, phone, nil
		}
	case "email", PhoneIdentifierType:
		value, err := triageAddress(ContactAddressKind(kind), raw)
		if err != nil {
			return "", "", fmt.Errorf("%w: %s %s", ErrInvalidTriageFeedback, kind, err.Error())
		}
		// fbmessenger imports store and derives these mailboxes from display names.
		const facebookDomain = "facebook.messenger"
		const instagramDomain = "instagram.messages"
		if kind == "email" && (strings.HasSuffix(value, "@"+facebookDomain) || strings.HasSuffix(value, "@"+instagramDomain)) {
			return "", "", invalid
		}
		return ContactAddressKind(kind), value, nil
	case "github":
		login := strings.TrimPrefix(raw, "@")
		// GitHub imports share the ghost placeholder across deleted authors.
		if login == "" || strings.EqualFold(login, "ghost") || strings.HasPrefix(login, "@") ||
			strings.ContainsFunc(login, func(r rune) bool { return r > unicode.MaxASCII || unicode.IsSpace(r) }) {
			return "", "", invalid
		}
		return ContactAddressProviderIdentity, strings.ToLower(login), nil
	}

	svc, err := getCommunicationServiceBySlugTx(ctx, tx, kind)
	if errors.Is(err, ErrServiceNotFound) {
		var known bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM participant_identifiers WHERE identifier_type=?)`, kind).Scan(&known); err != nil {
			return "", "", err
		}
		if !known {
			return "", "", fmt.Errorf("%w: unknown archive identifier type", ErrInvalidTriageFeedback)
		}
		return ContactAddressProviderIdentity, raw, nil
	}
	if err != nil {
		return "", "", err
	}
	// A workspace prefix alone does not identify a user.
	if svc.ScopePolicy == ScopePolicyRequired {
		if classified, ok := classifyParticipantIdentifier(kind, raw); ok && classified.ScopeValue != nil && !strings.HasSuffix(raw, ":") {
			return ContactAddressProviderIdentity, raw, nil
		}
		return "", "", fmt.Errorf("%w: a scoped username requires a complete provider identifier", ErrInvalidTriageFeedback)
	}
	// Only Reddit imports logins directly. Elsewhere @names and peer IDs differ.
	if kind == "reddit" {
		raw = textimport.RedditHandle(strings.TrimPrefix(raw, "@"))
	} else if !strings.HasPrefix(raw, "@") || svc.Normalization != NormalizationStripAtLower {
		return ContactAddressProviderIdentity, raw, nil
	}
	value, err := NormalizeServiceValue(svc, ContactAddressUsername, raw)
	if err != nil || value == "" || strings.ContainsFunc(value, unicode.IsSpace) || strings.HasPrefix(value, "@") {
		return "", "", invalid
	}
	return ContactAddressUsername, value, nil
}

func (s *Store) triageSubject(ctx context.Context, tx *loggedTx, kind, raw string) (TriageFeedback, []string, error) {
	kind = strings.TrimSpace(kind)
	// The iMessage importer records mailboxes as generic email evidence.
	if kind == "imessage" && strings.Contains(raw, "@") {
		kind = string(ContactAddressEmail)
	}
	addressKind, value, err := triageIdentifier(ctx, tx, kind, raw)
	if err != nil {
		return TriageFeedback{}, nil, err
	}
	f := TriageFeedback{IdentifierType: kind, Identifier: value}
	var id int64
	if addressKind == ContactAddressProviderIdentity {
		err := tx.QueryRowContext(ctx, `SELECT person_id FROM person_participants
			WHERE participant_id = (SELECT i.participant_id FROM participant_identifiers i
				WHERE i.identifier_type=? AND i.identifier_value=? AND `+s.fullParticipantIdentifierWhere("i")+`)`, kind, value).Scan(&id)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return f, nil, err
		}
	} else {
		if addressKind == ContactAddressUsername && kind != "reddit" {
			f.Identifier = "@" + value
		}
		id, err = s.triageContactOwner(ctx, tx, addressKind, kind, value)
		if err != nil {
			return f, nil, err
		}
	}
	keys := []string{"handle:" + addressIdentityKey(kind, "", "", f.Identifier)}
	if id == 0 {
		return f, keys, nil
	}
	uid, personKeys, err := triagePersonKeys(ctx, tx, id)
	if err != nil {
		return f, nil, err
	}
	f.PersonUID = uid
	return f, append(keys, personKeys...), nil
}

// Keep this predicate in sync with the partial indexes for service-formatted contacts.
const serviceFormattedTriageContact = `((address_kind = 'email' AND normalization = 'none')
        OR (address_kind = 'phone' AND normalization NOT IN ('phone_e164','by_address_kind')))`

func (s *Store) triageContactOwnerQuery(kind ContactAddressKind, service, value string) (string, []any) {
	const current = `address_kind=? AND active_until IS NULL AND superseded_at IS NULL AND `
	contact := current + `normalized_value=?`
	args := []any{kind, value}
	serviceSpecific := kind == ContactAddressUsername || service != string(kind)
	if serviceSpecific {
		contact += ` AND service_id=(SELECT id FROM communication_services WHERE slug=?)
			AND scope_kind IS NULL AND scope_value IS NULL`
		args = append(args, service)
	}
	const saved = `SELECT person_id, TRUE, original_value, uri FROM person_contact_points WHERE `
	const observation = `SELECT o.participant_id, o.original_value FROM participant_contact_observations o WHERE `
	eligible := ` AND ` + FullObservationWhere("o")
	curatedSQL := saved + contact
	observed := observation + contact + eligible
	if !serviceSpecific {
		// Generic lookups also cover Matrix email case and formatted Telegram phones.
		formatted := current + serviceFormattedTriageContact + ` AND normalized_value<>?`
		curatedSQL += ` UNION ALL ` + saved + formatted
		observed += ` UNION ALL ` + observation + formatted + eligible
		args = append(args, kind, value)
	}
	args = append(args, args...)
	if !serviceSpecific {
		primary := `LOWER(p.email_address)=? AND ` + FullParticipantValueWhere("p.id", "'email'", "p.email_address")
		identifier := `i.identifier_type IN ('email','apple_id','imessage','synctech_sms') AND LOWER(i.identifier_value)=?`
		if kind == ContactAddressPhone {
			primary = `p.phone_number=? AND ` + FullParticipantValueWhere("p.id", "'phone'", "p.phone_number")
			identifier = `i.identifier_type IN ('phone',` + nativePhoneIdentifierTypes + `) AND i.identifier_value=?`
		}
		observed += ` UNION ALL SELECT p.id, NULL FROM participants p WHERE ` + primary + `
			UNION ALL SELECT i.participant_id, NULL FROM participant_identifiers i
			WHERE ` + identifier + ` AND i.scope_kind IS NULL AND i.scope_value IS NULL AND ` + s.fullParticipantIdentifierWhere("i")
		args = append(args, value, value)
	} else if kind == ContactAddressPhone || service == "reddit" {
		observed += ` UNION ALL SELECT i.participant_id, NULL FROM participant_identifiers i
			WHERE i.identifier_type=? AND i.identifier_value=? AND ` + s.fullParticipantIdentifierWhere("i")
		args = append(args, service, value)
	}
	return curatedSQL + `
		UNION ALL SELECT pp.person_id, FALSE, matches.original_value, NULL FROM (` + observed + `) matches
		LEFT JOIN person_participants pp ON pp.participant_id=matches.participant_id`, args
}

// Resolve only direct bindings of eligible matches. A curated contact can
// account for an unbound observation, but never overrides a conflicting owner.
func (s *Store) triageContactOwner(ctx context.Context, tx *loggedTx, kind ContactAddressKind, service, value string) (int64, error) {
	query, args := s.triageContactOwnerQuery(kind, service, value)
	rows, err := tx.QueryContext(ctx, query, args...)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	var owner int64
	var curated, unbound bool
	for rows.Next() {
		var person sql.NullInt64
		var saved bool
		var stored, uri sql.NullString
		if err := rows.Scan(&person, &saved, &stored, &uri); err != nil {
			return 0, err
		}
		// CardDAV keeps extensions in the URI even when original_value is the bare number.
		if kind == ContactAddressPhone && uri.Valid && len(vcard.TelephoneParameters(uri.String)) != 0 {
			continue
		}
		if stored.Valid && stored.String != value {
			if kind == ContactAddressPhone {
				address, ok := cardDAVParticipantAddressValue(kind, stored.String)
				if !ok || address.value != value {
					continue
				}
			}
			if kind == ContactAddressEmail {
				canonical, err := triageAddress(kind, stored.String)
				if err != nil || canonical != value {
					continue
				}
			}
		}
		curated = curated || saved
		if !person.Valid {
			unbound = true
		} else if owner != 0 && owner != person.Int64 {
			return 0, nil
		} else {
			owner = person.Int64
		}
	}
	if unbound && !curated {
		owner = 0
	}
	return owner, rows.Err()
}

func triagePersonKeys(ctx context.Context, tx *loggedTx, id int64) (string, []string, error) {
	uids, err := listPersonUIDsTx(ctx, tx, id)
	if err != nil {
		return "", nil, err
	}
	canonical := uids[0]
	for i := range uids {
		uids[i] = "person:" + uids[i]
	}
	return canonical, uids, nil
}

// A reconfirmation restores the original subject, even if the handle has
// changed hands. A merged profile may have independent decisions on other UIDs.
func triageReconfirmation(ctx context.Context, tx *loggedTx, in TriageFeedbackInput) (TriageFeedback, []string, error) {
	f := TriageFeedback{ReconfirmsID: in.ReconfirmID}
	if in.Batch || (in.Source != "human" && !in.Instructed) || in.Identifier != "" ||
		in.IdentifierType != "" || in.Category != "" || in.ConversationID != nil {
		return f, nil, fmt.Errorf("%w: reconfirmation requires only a rolled-back ID and human instruction", ErrInvalidTriageFeedback)
	}
	var key string
	err := tx.QueryRowContext(ctx, `SELECT identifier_type, identifier_value, category,
		conversation_id, COALESCE(person_uid,''), subject_key
		FROM triage_feedback WHERE id=? AND outcome IN ('rolled_back','sweep') AND NOT batch`, *in.ReconfirmID).
		Scan(&f.IdentifierType, &f.Identifier, &f.Category, &f.ConversationID, &f.PersonUID, &key)
	if errors.Is(err, sql.ErrNoRows) {
		return f, nil, errInvalidTriageReconfirmation
	}
	if err != nil || f.PersonUID == "" {
		return f, []string{key}, err
	}
	var person PersonMessagingRoutesPage
	err = resolveMessagingPersonTx(ctx, tx, f.PersonUID, &person)
	if errors.Is(err, ErrPersonUIDGone) || errors.Is(err, ErrPersonNotFound) {
		return f, nil, fmt.Errorf("%w: original person no longer exists", errInvalidTriageReconfirmation)
	}
	return f, []string{key}, err
}

func (s *Store) RecordTriageFeedbackContext(ctx context.Context, in TriageFeedbackInput) (*TriageFeedback, error) {
	return s.recordTriageFeedback(ctx, in, time.Now)
}

func (s *Store) recordTriageFeedback(ctx context.Context, in TriageFeedbackInput, now func() time.Time) (*TriageFeedback, error) {
	if in.Source != "human" && in.Source != "agent" && in.Source != "rule" || in.Instructed && in.Source != "agent" {
		return nil, fmt.Errorf("%w: expected human, agent or rule source; only agents can be instructed", ErrInvalidTriageFeedback)
	}
	var f TriageFeedback
	err := s.withTxContext(ctx, func(tx *loggedTx) error {
		// Serialize the sweep decision with other corrections and person merges.
		if err := s.lockIdentityMutationTxContext(ctx, tx); err != nil {
			return err
		}
		var keys []string
		var err error
		if in.ReconfirmID != nil {
			f, keys, err = triageReconfirmation(ctx, tx, in)
			if err != nil {
				return err
			}
		} else {
			f, keys, err = s.triageSubject(ctx, tx, in.IdentifierType, in.Identifier)
			if err != nil {
				return err
			}
			if f.PersonUID != "" {
				keys = keys[1:]
			}
			f.Category, err = triageCategory(in.Category)
			if err != nil {
				return err
			}
			f.ConversationID = in.ConversationID
			if in.ConversationID != nil {
				var exists bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conversations WHERE id=?)`, *in.ConversationID).Scan(&exists); err != nil {
					return err
				}
				if !exists {
					return errUnknownTriageConversation
				}
			}
		}
		f.CreatedAt = now().UTC().Truncate(time.Microsecond)
		f.Source, f.Batch, f.Instructed = in.Source, in.Batch, in.Instructed
		f.Outcome, err = triageOutcome(ctx, tx, f, keys)
		if err != nil {
			return err
		}
		err = tx.QueryRowContext(ctx, `INSERT INTO triage_feedback
			(person_uid, identifier_type, identifier_value, subject_key, category, source,
			 conversation_id, batch, instructed, outcome, created_at, reconfirms_id)
			VALUES (?,?,?,?,?,?,?,?,?,?,?,?) RETURNING id`,
			nullIfEmpty(f.PersonUID), f.IdentifierType, f.Identifier, keys[0], f.Category, f.Source,
			f.ConversationID, f.Batch, f.Instructed, f.Outcome, f.CreatedAt, f.ReconfirmsID).Scan(&f.ID)
		if err != nil || f.Outcome != "sweep" {
			return err
		}
		// Roll back deleted profiles too, but only report IDs the owner can still list.
		rows, err := tx.QueryContext(ctx, `UPDATE triage_feedback SET outcome='rolled_back',rolled_back_by=?
			WHERE outcome='excluded' AND removed_at IS NULL AND `+triageWindow+` RETURNING id, `+triagePersonVisible,
			f.ID, f.Category, f.CreatedAt.Add(-TriageSweepWindow), f.CreatedAt)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id int64
			var visible bool
			if err := rows.Scan(&id, &visible); err != nil {
				return err
			}
			if visible {
				f.RolledBackIDs = append(f.RolledBackIDs, id)
			}
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return &f, nil
}

// Explicit reconfirmations are outside both the count and the rollback.
const triageWindow = `category=? AND created_at>? AND created_at<=? AND reconfirms_id IS NULL`

const triagePersonVisible = `NOT EXISTS (SELECT 1 FROM person_uid_aliases
	WHERE retired_uid=triage_feedback.person_uid AND surviving_person_id IS NULL)`

func triageOutcome(ctx context.Context, tx *loggedTx, f TriageFeedback, keys []string) (string, error) {
	if f.Source == "rule" {
		return "rule", nil
	}
	if f.Source == "agent" && !f.Instructed {
		return "unconfirmed", nil
	}
	if f.ReconfirmsID == nil {
		// Count deliberate removals, including repeats, batches and corrections
		// whose exclusions were later removed. Only the preceding nine matter.
		var count int
		err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM (
			SELECT 1 FROM triage_feedback WHERE `+triageWindow+`
			AND (source='human' OR instructed) LIMIT ?) removals`,
			f.Category, f.CreatedAt.Add(-TriageSweepWindow), f.CreatedAt, TriageSweepThreshold-1).Scan(&count)
		if err != nil {
			return "", err
		}
		if count+1 >= TriageSweepThreshold {
			return "sweep", nil
		}
		if f.Batch {
			return "batch", nil
		}
	}
	clause, args := messageExportInClause("subject_key", keys)
	active := `outcome='excluded' AND removed_at IS NULL AND ` + clause + ` AND category=?`
	args = append(args, f.Category)
	duplicate := active
	if f.ReconfirmsID != nil {
		duplicate += ` AND reconfirms_id IS NOT NULL`
	}
	var exists bool
	err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM triage_feedback WHERE `+duplicate+`)`, args...).Scan(&exists)
	if err != nil {
		return "", err
	}
	if exists {
		return "existing", nil
	}
	if f.ReconfirmsID != nil {
		// Replace ordinary adds in the same transaction as the protected
		// exclusion. Their original events still count toward the sweep.
		if _, err := tx.ExecContext(ctx, `UPDATE triage_feedback SET removed_at=? WHERE `+active,
			append([]any{f.CreatedAt}, args...)...); err != nil {
			return "", err
		}
	}
	return "excluded", nil
}

// TriageExclusionsContext returns active exclusions for triage. Owner inspection
// can also request the history of exclusions rolled back by a sweep.
func (s *Store) TriageExclusionsContext(ctx context.Context, filter TriageFilter) (*TriageExclusions, error) {
	result := &TriageExclusions{Exclusions: []TriageFeedback{}}
	err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error {
		query := `SELECT id, identifier_type, identifier_value, COALESCE(person_uid,''), category,
			source, conversation_id, batch, instructed, outcome, created_at,
			(SELECT s.created_at FROM triage_feedback s WHERE s.id = triage_feedback.rolled_back_by),
			rolled_back_by, reconfirms_id
			FROM triage_feedback WHERE removed_at IS NULL AND ` + triagePersonVisible + ` AND `
		if filter.IncludeRolledBack {
			query += `outcome IN ('excluded','rolled_back','sweep')`
		} else {
			query += `outcome='excluded'`
		}
		var args []any
		if filter.Category != "" {
			category, err := triageCategory(filter.Category)
			if err != nil {
				return err
			}
			query += ` AND category=?`
			args = append(args, category)
		}
		if filter.IdentifierType != "" || filter.Identifier != "" {
			_, keys, err := s.triageSubject(ctx, tx, filter.IdentifierType, filter.Identifier)
			if err != nil {
				return err
			}
			clause, values := messageExportInClause("subject_key", keys)
			query += " AND " + clause
			args = append(args, values...)
		}
		rows, err := tx.QueryContext(ctx, query+" ORDER BY id DESC", args...)
		if err != nil {
			return err
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var f TriageFeedback
			if err := rows.Scan(&f.ID, &f.IdentifierType, &f.Identifier, &f.PersonUID, &f.Category,
				&f.Source, &f.ConversationID, &f.Batch, &f.Instructed, &f.Outcome, &f.CreatedAt,
				&f.RolledBackAt, &f.RolledBackBy, &f.ReconfirmsID); err != nil {
				return err
			}
			f.State = "active"
			if f.Outcome == "sweep" {
				// The triggering correction was suppressed by its own sweep.
				f.RolledBackAt, f.RolledBackBy = &f.CreatedAt, &f.ID
			}
			if f.RolledBackAt != nil {
				f.State = "rolled_back"
			}
			result.Exclusions = append(result.Exclusions, f)
		}
		return rows.Err()
	})
	if err != nil {
		return nil, err
	}
	return result, nil
}

func (s *Store) RemoveTriageExclusionContext(ctx context.Context, id int64) error {
	result, err := s.db.ExecContext(ctx, `UPDATE triage_feedback SET removed_at=? WHERE id=? AND outcome='excluded' AND removed_at IS NULL`, time.Now().UTC(), id)
	if err != nil {
		return err
	}
	n, err := result.RowsAffected()
	if err == nil && n == 0 {
		return ErrTriageExclusionNotFound
	}
	return err
}
