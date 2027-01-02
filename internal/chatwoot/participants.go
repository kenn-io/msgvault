package chatwoot

import (
	"context"
	"fmt"
	"strings"

	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sqltrace"
)

func actorKind(a Actor) string {
	switch strings.ToLower(a.Type) {
	case actorUser, "agent":
		return actorUser
	case "contact":
		return "contact"
	case "agent_bot", "agentbot":
		return "agent_bot"
	case "captain_assistant", "captain::assistant":
		return "captain_assistant"
	default:
		return "unknown"
	}
}

func (imp *Importer) actorIdentifier(a Actor) string {
	return fmt.Sprintf("%s/accounts/%d/%s/%d", imp.client.baseURL, imp.client.accountID, actorKind(a), a.ID)
}

// envelopeEmail keeps staff, bot, and unproven addresses out of message envelopes. Store
// then attributes their ownership through provider identifiers alone.
func envelopeEmail(a Actor, channel string) string {
	if email, _ := provenAddresses(a, channel); actorKind(a) == "contact" {
		return email
	}
	return ""
}

// provenAddresses returns the addresses of a contact that the inbox channel
// itself uses to reach them. A visitor of a website can enter any others.
func provenAddresses(a Actor, channel string) (email, phone string) {
	switch channel {
	case "Channel::Email":
		return a.Email, ""
	case "Channel::Whatsapp", "Channel::TwilioSms", "Channel::Sms", "Channel::Voice":
		return "", a.PhoneNumber
	default:
		return "", ""
	}
}

func actorName(a Actor) string {
	if a.Name != "" {
		return a.Name
	}
	return a.AvailableName
}

// resolveActor returns the participant of a. channel is the type of the inbox
// that a contact wrote to, and is not used for others.
func (imp *Importer) resolveActor(ctx context.Context, sourceID int64, a Actor, channel string) (int64, error) {
	if a.ID <= 0 || actorKind(a) == "unknown" {
		return 0, nil
	}
	if actorKind(a) == actorUser {
		if richer, ok := imp.agents[a.ID]; ok {
			if a.Email == "" {
				a.Email = richer.Email
			}
			if actorName(a) == "" {
				a.Name = actorName(richer)
			}
		}
	}
	identifier := imp.actorIdentifier(a)
	cacheKey := identifier + "\x00" + a.Email + "\x00" + a.PhoneNumber + "\x00" + actorName(a)
	if pid, ok := imp.resolvedActors[cacheKey]; ok {
		return pid, nil
	}
	// Skip unusable phones for both identity matching and contact observations.
	if a.PhoneNumber != "" {
		if _, err := store.NormalizeServiceValue(nil, store.ContactAddressPhone, a.PhoneNumber); err != nil {
			sqltrace.FromContext(ctx).Logger.Warn("Skipping invalid Chatwoot phone number", "actor_id", a.ID)
			a.PhoneNumber = ""
		}
	}
	pid, _, err := imp.store.ParticipantByIdentifierContext(ctx, SourceType, identifier)
	if err != nil {
		return 0, err
	}
	if pid == 0 {
		bindIdentifier := true
		// Proven contact addresses can join native mail/phone archives. Staff
		// and bot identities remain provider-scoped; names are never identities.
		email, phone := provenAddresses(a, channel)
		switch {
		case actorKind(a) == "contact" && strings.HasPrefix(phone, "+"):
			pid, err = imp.store.EnsureParticipantByPhone(ctx, phone, actorName(a), SourceType)
		case actorKind(a) == "contact" && strings.Contains(email, "@"):
			email = strings.ToLower(strings.TrimSpace(email))
			pid, err = imp.store.EnsureParticipantContext(ctx, email, actorName(a), email[strings.LastIndex(email, "@")+1:])
		default:
			pid, err = imp.store.EnsureParticipantByIdentifierContext(ctx, SourceType, identifier, actorName(a))
			bindIdentifier = false
		}
		if err != nil {
			return 0, err
		}
		if bindIdentifier {
			if err = imp.store.SetParticipantIdentifierContext(ctx, pid, SourceType, identifier); err != nil {
				return 0, err
			}
		}
	} else if actorName(a) != "" {
		// An actor first seen without a name gets one from a later sighting.
		if _, err = imp.store.EnsureParticipantByIdentifierContext(ctx, SourceType, identifier, actorName(a)); err != nil {
			return 0, err
		}
	}
	for _, address := range []struct {
		kind  store.ContactAddressKind
		value string
	}{
		{store.ContactAddressEmail, a.Email}, {store.ContactAddressPhone, a.PhoneNumber},
	} {
		if strings.TrimSpace(address.value) == "" {
			continue
		}
		_, err = imp.store.RecordContactObservationContext(ctx, pid, store.ParticipantContactObservationInput{
			SourceID: &sourceID, AddressKind: address.kind, ProviderUserID: &identifier, OriginalValue: address.value,
			Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceArchiveObservation, SourceRef: &identifier},
		})
		if err != nil {
			return 0, fmt.Errorf("record Chatwoot actor address: %w", err)
		}
	}
	imp.resolvedActors[cacheKey] = pid
	return pid, nil
}
