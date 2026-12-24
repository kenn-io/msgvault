package store

import (
	"cmp"
	"context"
	"database/sql"
	"errors"
	"strings"
)

// ConversationParticipantIdentity contains already-fetched provider metadata.
// Directory/network lookup belongs to the caller, outside the policy fence.
type ConversationParticipantIdentity struct {
	IdentifierType  string
	IdentifierValue string
	DisplayName     string
	Email           string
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
		var sourceID int64
		var sourceType string
		if err := tx.QueryRowContext(ctx, `SELECT c.source_id,src.source_type FROM conversations c JOIN sources src ON src.id=c.source_id WHERE c.id=?`, room).Scan(&sourceID, &sourceType); err != nil {
			return err
		}
		recordAdmittedObservations := func() error {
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
			if err := s.recordProviderIdentitySightingTx(ctx, tx, result.ParticipantID, sourceID, room, input); err != nil {
				return err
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
			result.ParticipantID, err = s.ensureParticipantByPhoneTx(ctx, tx, input.Phone, input.DisplayName, input.IdentifierType)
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
		// Keep both email rows for future mail imports. Count past IDs too:
		// the last account to leave a shared mailbox must not take its history.
		// Older archives lack sightings, so record one before the identifier moves.
		if previous != 0 && previousEmail != "" && previous != result.ParticipantID {
			if err := s.recordProviderIdentitySightingTx(ctx, tx, previous, sourceID, room, input); err != nil {
				return err
			}
		}
		if previous != 0 && previousEmail != "" && insertedEmail {
			link, err := canLinkChatEmailTx(ctx, tx, input, previous, result.ParticipantID)
			if err != nil {
				return err
			}
			if link {
				if _, _, err := s.linkParticipantsTx(ctx, tx, previous, result.ParticipantID, 0, true, nil, nil); err != nil {
					return err
				}
			}
		} else if previous != 0 && previous != result.ParticipantID && previousPhone == "" &&
			(previousEmail == "" || input.Phone != "" && target == 0) {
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

// recordProviderIdentitySightingTx records that the chat account in input was
// seen on the participant. Beeper records its own, account-scoped sightings.
func (s *Store) recordProviderIdentitySightingTx(
	ctx context.Context, tx *loggedTx, participantID, sourceID, room int64, input ConversationParticipantIdentity,
) error {
	if input.IdentifierType == sourceTypeBeeper {
		return nil
	}
	var serviceSlug, scopeKind, scopeValue *string
	if classification, ok := classifyParticipantIdentifier(input.IdentifierType, input.IdentifierValue); ok {
		serviceSlug = &classification.ServiceSlug
		scopeKind = classification.ScopeKind
		scopeValue = classification.ScopeValue
	}
	return s.recordConversationPolicyParticipantObservationTx(
		ctx, tx, participantID, sourceID, room,
		ContactAddressProviderIdentity, serviceSlug, scopeKind, scopeValue,
		&input.IdentifierValue, input.IdentifierValue,
	)
}

func canLinkChatEmailTx(ctx context.Context, tx *loggedTx, input ConversationParticipantIdentity, previous, next int64) (bool, error) {
	app := input.IdentifierType
	if classification, ok := classifyParticipantIdentifier(input.IdentifierType, input.IdentifierValue); ok {
		app = classification.ServiceSlug
	}
	// Beeper gives each bridge its own service and may record several provider IDs for one account.
	var link bool
	err := tx.QueryRowContext(ctx, `SELECT
		NOT EXISTS (SELECT 1 FROM participant_identifiers peer
			WHERE peer.participant_id=incoming.participant_id AND peer.identifier_type=incoming.identifier_type
			AND peer.id<>incoming.id AND COALESCE(peer.service_id,0)=COALESCE(incoming.service_id,0))
		AND (SELECT COUNT(DISTINCT COALESCE(o.source_ref,o.provider_user_id))
			FROM participant_contact_observations o JOIN sources src ON src.id=o.source_id
			WHERE o.participant_id=incoming.participant_id AND `+chatSourceServiceSQL("src")+`=?
			AND COALESCE(o.service_id,0)=COALESCE(incoming.service_id,0)) <= 1
		AND NOT EXISTS (SELECT 1 FROM participant_identifiers
			WHERE LOWER(identifier_value)=? AND participant_id<>incoming.participant_id)
		AND NOT EXISTS (SELECT 1 FROM participants
			WHERE LOWER(email_address)=? AND id NOT IN (incoming.participant_id,?))
		AND NOT EXISTS (SELECT 1 FROM person_contact_points cp
			WHERE cp.address_kind='email' AND cp.normalized_value=? AND cp.active_until IS NULL AND cp.superseded_at IS NULL
			AND NOT EXISTS (SELECT 1 FROM person_participants pp
				WHERE pp.person_id=cp.person_id AND pp.participant_id=incoming.participant_id))
		AND NOT EXISTS (SELECT 1 FROM participant_contact_observations
			WHERE address_kind='email' AND normalized_value=? AND active_until IS NULL AND superseded_at IS NULL
			AND participant_id NOT IN (incoming.participant_id,?))
		FROM participant_identifiers incoming
		WHERE incoming.participant_id=? AND incoming.identifier_type=? AND incoming.identifier_value=?`,
		app, input.Email, input.Email, next, input.Email, input.Email, next,
		previous, input.IdentifierType, input.IdentifierValue).Scan(&link)
	return link, err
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
	email := cmp.Or(input.Email, input.UnverifiedEmail)
	if email == "" && input.Phone == "" && input.IdentifierType == sourceTypeBeeper && !needDisplayName {
		return true, nil
	}
	var sourceID int64
	var sourceType string
	if err := tx.QueryRowContext(ctx, `SELECT c.source_id,src.source_type FROM conversations c JOIN sources src ON src.id=c.source_id WHERE c.id=?`, room).Scan(&sourceID, &sourceType); err != nil {
		return false, err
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
