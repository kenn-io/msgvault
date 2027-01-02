package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"strings"

	"go.kenn.io/msgvault/internal/textimport"
)

// ConversationParticipantIdentity contains already-fetched provider metadata.
// Directory/network lookup belongs to the caller, outside the policy fence.
type ConversationParticipantIdentity struct {
	IdentifierType     string
	IdentifierValue    string
	DisplayName        string
	RefreshDisplayName bool
	Email              string
	// UnverifiedEmail is an address that the provider does not vouch for. It is
	// recorded as an observation, but never selects or joins a contact.
	UnverifiedEmail string
	Phone           string
}

type ConversationParticipantResolution struct {
	ParticipantID int64
	// MergedParticipantID is the participant folded into ParticipantID, if any.
	MergedParticipantID int64
	ByPhone             bool
}

func normalizeConversationParticipantIdentity(in ConversationParticipantIdentity) (ConversationParticipantIdentity, error) {
	in.IdentifierType = strings.TrimSpace(in.IdentifierType)
	in.IdentifierValue = strings.TrimSpace(in.IdentifierValue)
	in.DisplayName = strings.TrimSpace(in.DisplayName)
	in.Email = strings.ToLower(strings.TrimSpace(in.Email))
	in.UnverifiedEmail = strings.ToLower(strings.TrimSpace(in.UnverifiedEmail))
	if in.IdentifierType == "" || in.IdentifierValue == "" {
		return ConversationParticipantIdentity{}, errors.New("identifier type and value are required")
	}
	return in, nil
}

func (s *Store) resolveConversationParticipantFastTx(
	ctx context.Context,
	tx *loggedTx,
	room int64,
	input ConversationParticipantIdentity,
) (ConversationParticipantResolution, bool, error) {
	var previous int64
	var previousEmail, previousPhone, previousDisplayName string
	err := tx.QueryRowContext(ctx,
		`SELECT p.id,COALESCE(p.email_address,''),COALESCE(p.phone_number,''),COALESCE(p.display_name,'') FROM participant_identifiers pi JOIN participants p ON p.id=pi.participant_id WHERE pi.identifier_type=? AND pi.identifier_value=?`,
		input.IdentifierType, input.IdentifierValue,
	).Scan(&previous, &previousEmail, &previousPhone, &previousDisplayName)
	if errors.Is(err, sql.ErrNoRows) {
		return ConversationParticipantResolution{}, false, nil
	}
	if err != nil {
		return ConversationParticipantResolution{}, false, err
	}
	byPhone, ok := conversationParticipantFastPathEligible(input, previousEmail, previousPhone, previousDisplayName)
	if !ok {
		return ConversationParticipantResolution{}, false, nil
	}
	observed, err := s.admittedConversationObservationsPresentTx(ctx, tx, room, previous, previousDisplayName, input)
	if err != nil || !observed {
		return ConversationParticipantResolution{}, false, err
	}
	return ConversationParticipantResolution{ParticipantID: previous, ByPhone: byPhone}, true, nil
}

// ResolveConversationParticipantsContext resolves a batch of already-admitted
// room participants in one shared policy transaction and falls back to
// ResolveConversationParticipantContext for any participant that still requires
// an identity or observation write.
func (s *Store) ResolveConversationParticipantsContext(
	ctx context.Context,
	room int64,
	inputs []ConversationParticipantIdentity,
) ([]ConversationParticipantResolution, error) {
	if len(inputs) == 0 {
		return nil, nil
	}
	normalized := make([]ConversationParticipantIdentity, len(inputs))
	for i, in := range inputs {
		var err error
		normalized[i], err = normalizeConversationParticipantIdentity(in)
		if err != nil {
			return nil, err
		}
	}
	results := make([]ConversationParticipantResolution, len(normalized))
	resolved := make([]bool, len(normalized))

	if writableSnapshot(ctx, s.db.DB) == nil {
		err := s.withConversationPolicySharedTx(ctx, nil, func(tx *loggedTx) error {
			if err := s.CheckConversationPolicyPublicationTx(ctx, tx.callerTransaction(), nil); err != nil {
				return err
			}
			var full bool
			if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conversations c WHERE c.id=? AND `+FullConversationWhere("c")+`)`, room).Scan(&full); err != nil {
				return err
			}
			if !full {
				return ErrConversationPolicyStale
			}
			for i, input := range normalized {
				res, ok, err := s.resolveConversationParticipantFastTx(ctx, tx, room, input)
				if err != nil {
					return err
				}
				if ok {
					results[i], resolved[i] = res, true
				}
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
	}

	for i, input := range normalized {
		if resolved[i] {
			continue
		}
		res, err := s.ResolveConversationParticipantContext(ctx, room, input)
		if err != nil {
			// Return partial results so callers still observe committed merges
			// from earlier inputs before retrying individually.
			return results, err
		}
		results[i] = res
		resolved[i] = true
		if res.MergedParticipantID != 0 {
			for j := range results {
				if resolved[j] && results[j].ParticipantID == res.MergedParticipantID {
					results[j].ParticipantID = res.ParticipantID
				}
			}
		}
	}
	return results, nil
}

// ResolveConversationParticipantContext admits all automatic rich identity
// writes against their actual originating room in one caller transaction.
// ErrConversationPolicyStale means the importer should retain text using a bare
// archival identifier. No partial rich row, merge or mapping survives an error.
func (s *Store) ResolveConversationParticipantContext(ctx context.Context, room int64, input ConversationParticipantIdentity) (ConversationParticipantResolution, error) {
	input, err := normalizeConversationParticipantIdentity(input)
	if err != nil {
		return ConversationParticipantResolution{}, err
	}
	if writableSnapshot(ctx, s.db.DB) == nil {
		var probeFull bool
		if err := s.db.QueryRowContext(ctx, s.Rebind(`SELECT EXISTS(SELECT 1 FROM conversations c WHERE c.id=? AND `+FullConversationWhere("c")+`)`), room).Scan(&probeFull); err != nil {
			return ConversationParticipantResolution{}, err
		}
		tryShared := !probeFull
		if probeFull {
			var probeEmail, probePhone, probeDisplayName string
			probeErr := s.db.QueryRowContext(ctx, s.Rebind(`SELECT COALESCE(p.email_address,''),COALESCE(p.phone_number,''),COALESCE(p.display_name,'') FROM participant_identifiers pi JOIN participants p ON p.id=pi.participant_id WHERE pi.identifier_type=? AND pi.identifier_value=?`), input.IdentifierType, input.IdentifierValue).Scan(&probeEmail, &probePhone, &probeDisplayName)
			if probeErr != nil && !errors.Is(probeErr, sql.ErrNoRows) {
				return ConversationParticipantResolution{}, probeErr
			}
			_, maybeFast := conversationParticipantFastPathEligible(input, probeEmail, probePhone, probeDisplayName)
			tryShared = probeErr == nil && maybeFast
		}
		if tryShared {
			var fastResult ConversationParticipantResolution
			var fastDone bool
			err := s.withConversationPolicySharedTx(ctx, nil, func(tx *loggedTx) error {
				if err := s.CheckConversationPolicyPublicationTx(ctx, tx.callerTransaction(), nil); err != nil {
					return err
				}
				var full bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conversations c WHERE c.id=? AND `+FullConversationWhere("c")+`)`, room).Scan(&full); err != nil {
					return err
				}
				if !full {
					return ErrConversationPolicyStale
				}
				res, ok, err := s.resolveConversationParticipantFastTx(ctx, tx, room, input)
				if err != nil || !ok {
					return err
				}
				fastResult = res
				fastDone = true
				return nil
			})
			if err != nil {
				return ConversationParticipantResolution{}, err
			}
			if fastDone {
				return fastResult, nil
			}
		}
	}
	var result ConversationParticipantResolution
	err = s.withPolicyAttributionTxContext(ctx, func(tx *loggedTx) error {
		if err := s.CheckConversationPolicyPublicationTx(ctx, tx.callerTransaction(), nil); err != nil {
			return err
		}
		var full bool
		if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM conversations c WHERE c.id=? AND `+FullConversationWhere("c")+`)`, room).Scan(&full); err != nil {
			return err
		}
		if !full {
			return ErrConversationPolicyStale
		}
		recordAdmittedObservations := func() error {
			var sourceID int64
			var sourceType string
			if err := tx.QueryRowContext(ctx, `SELECT c.source_id,src.source_type FROM conversations c JOIN sources src ON src.id=c.source_id WHERE c.id=?`, room).Scan(&sourceID, &sourceType); err != nil {
				return err
			}
			if input.RefreshDisplayName && sourceType == sourceTypeBeeper {
				if err := s.refreshBeeperNameTx(ctx, tx, result.ParticipantID, sourceID, room, input.DisplayName); err != nil {
					return err
				}
			}
			if email := cmp.Or(input.Email, input.UnverifiedEmail); email != "" {
				if err := s.recordProviderEmailObservationTx(ctx, tx, result.ParticipantID, sourceID, room, email); err != nil {
					return err
				}
			}
			// Beeper records richer phone evidence with its bridge and account
			// scope in observationRecorder. Avoid a second, unclassified copy;
			// other chat importers only have this room-scoped value.
			if input.Phone != "" && sourceType != sourceTypeBeeper {
				var serviceSlug *string
				var scopeKind, scopeValue *string
				if classification, ok := classifyParticipantIdentifier(input.IdentifierType, input.IdentifierValue); ok {
					serviceSlug = &classification.ServiceSlug
					scopeKind = classification.ScopeKind
					scopeValue = classification.ScopeValue
				}
				if err := s.recordConversationPolicyParticipantObservationTx(
					ctx, tx, result.ParticipantID, sourceID, room,
					ContactAddressPhone, serviceSlug, scopeKind, scopeValue, nil, input.Phone,
				); err != nil {
					return err
				}
			}
			if input.IdentifierType != sourceTypeBeeper {
				var serviceSlug *string
				var scopeKind, scopeValue *string
				if classification, ok := classifyParticipantIdentifier(input.IdentifierType, input.IdentifierValue); ok {
					serviceSlug = &classification.ServiceSlug
					scopeKind = classification.ScopeKind
					scopeValue = classification.ScopeValue
				}
				if err := s.recordConversationPolicyParticipantObservationTx(
					ctx, tx, result.ParticipantID, sourceID, room,
					ContactAddressProviderIdentity, serviceSlug, scopeKind, scopeValue,
					&input.IdentifierValue, input.IdentifierValue,
				); err != nil {
					return err
				}
			}
			if input.DisplayName != "" {
				var displayName sql.NullString
				if err := tx.QueryRowContext(ctx, `SELECT display_name FROM participants WHERE id=?`, result.ParticipantID).Scan(&displayName); err != nil {
					return err
				}
				// Legacy rows can keep surrounding whitespace; observations and the
				// name check compare trimmed names.
				if displayName.Valid && strings.TrimSpace(displayName.String) == input.DisplayName {
					return s.recordConversationPolicyParticipantObservationTx(
						ctx, tx, result.ParticipantID, sourceID, room,
						ContactAddressDisplayName, nil, nil, nil, nil, input.DisplayName,
					)
				}
			}
			return nil
		}
		var previous int64
		var previousEmail, previousPhone string
		err := tx.QueryRowContext(ctx, `SELECT p.id,COALESCE(p.email_address,''),COALESCE(p.phone_number,'') FROM participant_identifiers pi JOIN participants p ON p.id=pi.participant_id WHERE pi.identifier_type=? AND pi.identifier_value=?`, input.IdentifierType, input.IdentifierValue).Scan(&previous, &previousEmail, &previousPhone)
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		// Existing phone resolution is never downgraded by an email-only sighting.
		if input.Phone == "" && previousPhone != "" {
			result = ConversationParticipantResolution{ParticipantID: previous, ByPhone: true}
			return recordAdmittedObservations()
		}
		target := previous
		switch {
		case input.Phone != "":
			err = tx.QueryRowContext(ctx, `SELECT id FROM participants WHERE phone_number=?`, input.Phone).Scan(&target)
		case input.Email != "":
			err = tx.QueryRowContext(ctx, `SELECT id FROM participants WHERE email_address=?`, input.Email).Scan(&target)
		}
		if errors.Is(err, sql.ErrNoRows) {
			target = 0
		} else if err != nil {
			return err
		}
		// Never let an unverified Beeper profile email or phone silently fold a
		// participant into someone covered by send_allowed—whether matched via
		// an existing participant row or via a saved person_contact_points row.
		// Keep the chat participant separate and record the claimed address as
		// an observation only.
		if (input.Phone != "" || input.Email != "") && (target == 0 || target != previous) {
			protected, err := s.addressProtectedByDeliveryApprovalTx(ctx, tx, target, previous, input.Phone, input.Email, room)
			if err != nil {
				return err
			}
			if protected {
				if previous != 0 {
					result = ConversationParticipantResolution{ParticipantID: previous, ByPhone: previousPhone != ""}
				} else {
					result.ParticipantID, err = s.ensureParticipantByIdentifierTx(ctx, tx, input.IdentifierType, input.IdentifierValue, input.DisplayName)
					if err != nil {
						return err
					}
				}
				return recordAdmittedObservations()
			}
		}
		// Repeated sightings can still restore exact-room email support. Once the
		// mapping is stable and no profile write is needed, skip historical capture.
		if input.Phone == "" && previous != 0 && target == previous {
			stable := true
			if input.Email == "" && input.DisplayName != "" {
				var displayName sql.NullString
				if err := tx.QueryRowContext(ctx, `SELECT display_name FROM participants WHERE id=?`, previous).Scan(&displayName); err != nil {
					return err
				}
				stable = displayName.Valid && displayName.String != ""
			}
			if input.Email != "" {
				normalizedEmail, err := NormalizeServiceValue(nil, ContactAddressEmail, input.Email)
				if err != nil {
					return err
				}
				var sourceID int64
				if err := tx.QueryRowContext(ctx, `SELECT source_id FROM conversations WHERE id=?`, room).Scan(&sourceID); err != nil {
					return err
				}
				var observationExists bool
				if err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM participant_contact_observations
					WHERE participant_id=? AND source_id=? AND address_kind='email' AND normalized_value=?)`,
					previous, sourceID, normalizedEmail).Scan(&observationExists); err != nil {
					return err
				}
				stable = observationExists
			}
			if stable {
				result = ConversationParticipantResolution{ParticipantID: previous}
				return recordAdmittedObservations()
			}
		}
		var insertedEmail bool
		switch {
		case input.Phone != "":
			result.ParticipantID, _, err = s.ensureParticipantByPhoneTx(ctx, tx, input.Phone, input.DisplayName, input.IdentifierType)
			result.ByPhone = true
		case input.Email != "":
			_, domain, _ := strings.Cut(input.Email, "@")
			result.ParticipantID, err = ensureParticipantWith(boundQuerier{ctx: ctx, q: tx}, s.dialect, input.Email, input.DisplayName, domain, func() error {
				insertedEmail = true
				return s.bumpParticipantDisplayNameRevisionContext(ctx, tx)
			})
		default:
			result.ParticipantID, err = s.ensureParticipantByIdentifierTx(ctx, tx, input.IdentifierType, input.IdentifierValue, input.DisplayName)
		}
		if err != nil {
			return err
		}
		// Keep both addresses available for future mail imports.
		if previous != 0 && previousEmail != "" && insertedEmail {
			link, err := s.canLinkChatEmailTx(ctx, tx, input, previous, result.ParticipantID)
			if err != nil {
				return err
			}
			if link {
				if _, _, err := s.linkParticipantsTx(ctx, tx, previous, result.ParticipantID, 0, true, nil, nil); err != nil {
					return err
				}
			}
		}
		// Merge a bare fallback into a newly resolved email or phone participant,
		// and let an email participant gain a phone number that nobody has yet.
		// Never merge two contacts that both exist on their own. A profile can
		// change its email or number to one of somebody else, and only this
		// account moves to the other contact then.
		if previous != 0 && previous != result.ParticipantID && previousPhone == "" && (previousEmail == "" || input.Phone != "" && target == 0) {
			if err = s.mergeParticipantsTx(ctx, tx, previous, result.ParticipantID); err != nil {
				return err
			}
			result.MergedParticipantID = previous
		}
		if err = s.setParticipantIdentifierTx(ctx, tx, result.ParticipantID, input.IdentifierType, input.IdentifierValue); err != nil {
			return err
		}
		return recordAdmittedObservations()
	})
	if err != nil {
		return ConversationParticipantResolution{}, err
	}
	return result, nil
}

// linkedParticipantsCTE includes the incoming account’s saved person, the new participant, and their links.
const linkedParticipantsCTE = `WITH RECURSIVE linked(id) AS (
	SELECT id FROM participants WHERE id IN (?, ?)
	UNION
	SELECT participant_id FROM person_participants
	WHERE person_id IN (SELECT person_id FROM person_participants WHERE participant_id=?)
	UNION
	SELECT CASE WHEN l.participant_a=linked.id THEN l.participant_b ELSE l.participant_a END
	FROM linked JOIN participant_links l ON l.participant_a=linked.id OR l.participant_b=linked.id
) `

func (s *Store) canLinkChatEmailTx(ctx context.Context, tx *loggedTx, input ConversationParticipantIdentity, previous, next int64) (bool, error) {
	var link bool
	err := tx.QueryRowContext(ctx, linkedParticipantsCTE+`SELECT
		NOT EXISTS (SELECT 1 FROM participant_identifiers peer
			WHERE peer.participant_id=incoming.participant_id AND peer.identifier_type=incoming.identifier_type
			AND peer.id<>incoming.id AND COALESCE(peer.service_id,0)=COALESCE(incoming.service_id,0))
		AND NOT EXISTS (SELECT 1 FROM participant_identifiers
			WHERE `+s.dialect.UnicodeLowerExpression("identifier_value")+`=? AND participant_id NOT IN (SELECT id FROM linked))
		AND NOT EXISTS (SELECT 1 FROM participants
			WHERE `+s.dialect.UnicodeLowerExpression("email_address")+`=? AND id NOT IN (SELECT id FROM linked))
		AND NOT EXISTS (SELECT 1 FROM person_contact_points cp
			WHERE cp.address_kind='email' AND `+s.dialect.UnicodeLowerExpression("cp.normalized_value")+`=? AND cp.active_until IS NULL AND cp.superseded_at IS NULL
			AND NOT EXISTS (SELECT 1 FROM person_participants pp
				WHERE pp.person_id=cp.person_id AND pp.participant_id=incoming.participant_id))
		AND NOT EXISTS (SELECT 1 FROM participant_contact_observations
			WHERE address_kind='email' AND `+s.dialect.UnicodeLowerExpression("normalized_value")+`=? AND active_until IS NULL AND superseded_at IS NULL
			AND participant_id NOT IN (SELECT id FROM linked))
		FROM participant_identifiers incoming
		WHERE incoming.participant_id=? AND incoming.identifier_type=? AND incoming.identifier_value=?`,
		previous, next, previous, input.Email, input.Email, input.Email, input.Email,
		previous, input.IdentifierType, input.IdentifierValue).Scan(&link)
	return link, err
}

func (s *Store) addressProtectedByDeliveryApprovalTx(
	ctx context.Context, tx *loggedTx, target, previous int64, phone, email string, room int64,
) (bool, error) {
	if target != 0 && target != previous {
		var protected bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM conversations c
			JOIN sources src ON src.id = c.source_id
			JOIN person_participants pp ON pp.participant_id = ?
			WHERE c.id = ? AND src.source_type = ?
			  AND (
				EXISTS (
					SELECT 1 FROM delivery_policies dp
					WHERE dp.person_id = pp.person_id AND dp.mailbox = '' AND dp.policy = ?
				)
				OR (
					EXISTS (
						SELECT 1 FROM delivery_source_policies dsp
						JOIN sources dsp_src ON dsp_src.id = dsp.source_id
						LEFT JOIN source_settings dsp_ss ON dsp_ss.source_id = dsp.source_id
						WHERE dsp.policy = ?
						  AND dsp_src.source_type = ?
						  AND dsp_ss.merged_into_source_id IS NULL
						  AND dsp_ss.retired_at IS NULL
					)
					AND NOT EXISTS (
						SELECT 1 FROM delivery_policies dp
						WHERE dp.person_id = pp.person_id AND dp.mailbox = '' AND dp.policy <> ?
					)
				)
			  )
		)`, target, room, sourceTypeBeeper, DeliverySendAllowed, DeliverySendAllowed, sourceTypeBeeper, DeliverySendAllowed).Scan(&protected)
		if err != nil || protected {
			return protected, err
		}
	}
	var kind ContactAddressKind
	var rawValue string
	switch {
	case phone != "":
		kind, rawValue = ContactAddressPhone, phone
	case email != "":
		kind, rawValue = ContactAddressEmail, email
	default:
		return false, nil
	}
	normalized, err := NormalizeServiceValue(nil, kind, rawValue)
	if err != nil {
		if errors.Is(err, ErrNormalizationRejected) {
			return false, nil
		}
		return false, err
	}
	checkContactPoint := func(extraJoin, matchPredicate string) (bool, error) {
		var protected bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM conversations c
			JOIN sources src ON src.id = c.source_id`+extraJoin+`
			CROSS JOIN person_contact_points cp
			WHERE c.id = ? AND src.source_type = ?
			  AND `+matchPredicate+`
			  AND cp.active_until IS NULL AND cp.superseded_at IS NULL
			  AND (? = 0 OR NOT EXISTS (
				SELECT 1 FROM person_participants pp0
				WHERE pp0.person_id = cp.person_id AND pp0.participant_id = ?
			  ))
			  AND (
				EXISTS (
					SELECT 1 FROM delivery_policies dp
					WHERE dp.person_id = cp.person_id AND dp.mailbox = '' AND dp.policy = ?
				)
				OR (
					EXISTS (
						SELECT 1 FROM delivery_source_policies dsp
						JOIN sources dsp_src ON dsp_src.id = dsp.source_id
						LEFT JOIN source_settings dsp_ss ON dsp_ss.source_id = dsp.source_id
						WHERE dsp.policy = ?
						  AND dsp_src.source_type = ?
						  AND dsp_ss.merged_into_source_id IS NULL
						  AND dsp_ss.retired_at IS NULL
					)
					AND NOT EXISTS (
						SELECT 1 FROM delivery_policies dp
						WHERE dp.person_id = cp.person_id AND dp.mailbox = '' AND dp.policy <> ?
					)
				)
			  )
		)`, room, sourceTypeBeeper, normalized, previous, previous, DeliverySendAllowed, DeliverySendAllowed, sourceTypeBeeper, DeliverySendAllowed).Scan(&protected)
		return protected, err
	}
	if kind == ContactAddressEmail {
		// Literal address_kind='email' matches partial index idx_person_contact_points_email_mailbox.
		return checkContactPoint("", `cp.address_kind = 'email' AND cp.normalized_value = ?`)
	}
	// Match all 5 leading columns of idx_person_contact_points_current_lookup first.
	protected, err := checkContactPoint("", `cp.address_kind = 'phone' AND cp.service_id IS NULL AND cp.scope_kind IS NULL AND cp.scope_value IS NULL AND cp.normalized_value = ?`)
	if err != nil || protected {
		return protected, err
	}
	// Enumerate communication_services so service-scoped phones also probe all
	// 5 columns of idx_person_contact_points_current_lookup instead of scanning
	// every row for a service.
	return checkContactPoint("\n\t\t\tCROSS JOIN communication_services cs", `cp.address_kind = 'phone' AND cp.service_id = cs.id AND cp.scope_kind IS NULL AND cp.scope_value IS NULL AND cp.normalized_value = ?`)
}

func conversationParticipantFastPathEligible(
	input ConversationParticipantIdentity,
	previousEmail, previousPhone, previousDisplayName string,
) (byPhone bool, ok bool) {
	if input.Phone == "" && previousPhone != "" {
		return true, true
	}
	if input.Phone != "" {
		if previousPhone != input.Phone {
			return false, false
		}
		byPhone = true
	} else if input.Email != "" && previousEmail != input.Email {
		return false, false
	}
	if input.DisplayName != "" && previousDisplayName == "" {
		return false, false
	}
	return byPhone, true
}

func (s *Store) admittedConversationObservationsPresentTx(
	ctx context.Context, tx *loggedTx, room, participantID int64, storedDisplayName string, input ConversationParticipantIdentity,
) (bool, error) {
	needDisplayName := input.DisplayName != "" && strings.TrimSpace(storedDisplayName) == input.DisplayName
	checkRename := input.RefreshDisplayName && !needDisplayName && !beeperPlaceholder(input.DisplayName)
	email := cmp.Or(input.Email, input.UnverifiedEmail)
	if !checkRename && email == "" && input.Phone == "" && input.IdentifierType == sourceTypeBeeper && !needDisplayName {
		return true, nil
	}
	var sourceID int64
	var sourceType string
	if err := tx.QueryRowContext(ctx, `SELECT c.source_id,src.source_type FROM conversations c JOIN sources src ON src.id=c.source_id WHERE c.id=?`, room).Scan(&sourceID, &sourceType); err != nil {
		return false, err
	}
	if checkRename && sourceType == sourceTypeBeeper {
		rename, err := canRefreshBeeperNameTx(ctx, tx, participantID, sourceID, room, strings.TrimSpace(storedDisplayName))
		if err != nil || rename {
			return false, err
		}
	}
	hasEdge := func(obsID int64) (bool, error) {
		var ok bool
		err := tx.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM participant_contact_observation_conversations WHERE observation_id=? AND conversation_id=?)`, obsID, room).Scan(&ok)
		return ok, err
	}
	if email != "" {
		normalized, err := NormalizeServiceValue(nil, ContactAddressEmail, email)
		if err != nil {
			return false, err
		}
		obs, err := findParticipantObservationTx(ctx, tx, participantID, &sourceID, ContactAddressEmail, nil, nil, nil, normalized, nil, nil)
		if errors.Is(err, ErrProfileValueNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		if ok, err := hasEdge(obs.Envelope.ID); err != nil || !ok {
			return false, err
		}
	}
	checkPolicyObs := func(kind ContactAddressKind, serviceSlug, scopeKind, scopeValue, providerUserID *string, value string) (bool, error) {
		value = strings.TrimSpace(value)
		if value == "" {
			return false, nil
		}
		scopeKind = trimmedOrNil(scopeKind)
		scopeValue = trimmedOrNil(scopeValue)
		providerUserID = trimmedOrNil(providerUserID)
		service, hasService, err := resolveCommunicationServiceTx(ctx, tx, serviceSlug)
		if err != nil {
			return false, err
		}
		if err := ValidateServiceScope(service, scopeKind, scopeValue); err != nil {
			return false, err
		}
		var normalized string
		if kind == ContactAddressProviderIdentity {
			normalized = value
		} else {
			normalized, err = NormalizeServiceValue(service, kind, value)
			if err != nil {
				return false, err
			}
		}
		var serviceID any
		if hasService {
			serviceID = service.ID
		}
		obs, err := findParticipantObservationTx(ctx, tx, participantID, &sourceID, kind, serviceID, scopeKind, scopeValue, normalized, providerUserID, nil)
		if errors.Is(err, ErrProfileValueNotFound) {
			return false, nil
		}
		if err != nil {
			return false, err
		}
		return hasEdge(obs.Envelope.ID)
	}
	if input.Phone != "" && sourceType != sourceTypeBeeper {
		var serviceSlug, scopeKind, scopeValue *string
		if classification, ok := classifyParticipantIdentifier(input.IdentifierType, input.IdentifierValue); ok {
			serviceSlug = &classification.ServiceSlug
			scopeKind = classification.ScopeKind
			scopeValue = classification.ScopeValue
		}
		if ok, err := checkPolicyObs(ContactAddressPhone, serviceSlug, scopeKind, scopeValue, nil, input.Phone); err != nil || !ok {
			return false, err
		}
	}
	if input.IdentifierType != sourceTypeBeeper {
		var serviceSlug, scopeKind, scopeValue *string
		if classification, ok := classifyParticipantIdentifier(input.IdentifierType, input.IdentifierValue); ok {
			serviceSlug = &classification.ServiceSlug
			scopeKind = classification.ScopeKind
			scopeValue = classification.ScopeValue
		}
		if ok, err := checkPolicyObs(ContactAddressProviderIdentity, serviceSlug, scopeKind, scopeValue, &input.IdentifierValue, input.IdentifierValue); err != nil || !ok {
			return false, err
		}
	}
	if needDisplayName {
		if ok, err := checkPolicyObs(ContactAddressDisplayName, nil, nil, nil, nil, input.DisplayName); err != nil || !ok {
			return false, err
		}
	}
	return true, nil
}

func beeperPlaceholder(name string) bool {
	if name == "" || (strings.HasPrefix(name, "@") && strings.Contains(name, ":")) || strings.HasPrefix(name, "beeper:") {
		return true
	}
	_, err := textimport.NormalizePhone(name)
	return err == nil
}

func (s *Store) refreshBeeperNameTx(ctx context.Context, tx *loggedTx, participantID, sourceID, room int64, name string) error {
	if beeperPlaceholder(name) {
		return nil
	}
	var old string
	if err := tx.QueryRowContext(ctx, "SELECT COALESCE(display_name,'') FROM participants WHERE id=?", participantID).Scan(&old); err != nil {
		return err
	}
	current := strings.TrimSpace(old)
	if current == name {
		return nil
	}
	rename, err := canRefreshBeeperNameTx(ctx, tx, participantID, sourceID, room, current)
	if err != nil || !rename {
		return err
	}
	result, err := tx.ExecContext(ctx, "UPDATE participants SET display_name=? WHERE id=? AND COALESCE(display_name,'')=?", name, participantID, old)
	if err != nil {
		return err
	}
	changed, err := s.bumpParticipantDisplayNameRevisionIfChangedContext(ctx, tx, result)
	if err != nil || !changed {
		return err
	}
	return s.invalidateParticipantPersonEnrichmentTx(ctx, tx, participantID)
}

func canRefreshBeeperNameTx(ctx context.Context, tx *loggedTx, participantID, sourceID, room int64, current string) (bool, error) {
	if current == "" {
		return true, nil
	}
	var ours, external bool
	err := tx.QueryRowContext(ctx, `SELECT COUNT(CASE WHEN o.source_id=? AND oc.conversation_id=? THEN 1 END)>0,
            COUNT(CASE WHEN s.source_type IS NULL OR s.source_type<>? THEN 1 END)>0
            FROM participant_contact_observations o LEFT JOIN sources s ON s.id=o.source_id
            LEFT JOIN participant_contact_observation_conversations oc ON oc.observation_id=o.id
            WHERE o.participant_id=? AND o.address_kind=? AND o.original_value=?`, sourceID, room, sourceTypeBeeper, participantID, ContactAddressDisplayName, current).Scan(&ours, &external)
	return !external && (ours || beeperPlaceholder(current)), err
}
