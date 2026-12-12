package store

import (
	"strconv"
	"strings"
)

type participantIdentifierClassification struct {
	ServiceSlug string
	ScopeKind   *string
	ScopeValue  *string
}

func classifyParticipantIdentifier(
	identifierType, identifierValue string,
) (participantIdentifierClassification, bool) {
	kind := strings.ToLower(strings.TrimSpace(identifierType))
	value := strings.TrimSpace(identifierValue)
	classification := participantIdentifierClassification{}
	switch {
	case kind == "imessage":
		classification.ServiceSlug = "imessage"
	case kind == "reddit":
		classification.ServiceSlug = "reddit"
	case kind == "telegram":
		classification.ServiceSlug = "telegram"
	case kind == "line":
		classification.ServiceSlug = "line"
	case kind == "whatsapp":
		classification.ServiceSlug = "whatsapp"
	case kind == "signal" || kind == "signal_aci" || kind == "signal_pni":
		classification.ServiceSlug = "signal"
	case kind == "matrix":
		classification.ServiceSlug = "matrix"
		if separator := strings.Index(value, ":"); separator > 0 && separator+1 < len(value) {
			classification.ScopeKind = new("server")
			classification.ScopeValue = new(value[separator+1:])
		} else {
			return participantIdentifierClassification{}, false
		}
	case kind == "discord" || strings.HasPrefix(kind, "discord_"):
		classification.ServiceSlug = "discord"
	case kind == "synctech-sms" || kind == "synctech_sms" || kind == "sms":
		classification.ServiceSlug = "sms"
	case kind == "google_voice" || kind == "google-voice":
		classification.ServiceSlug = "google-voice"
	case kind == "inline":
		server, userID, found := strings.Cut(value, ":user:")
		id, err := strconv.ParseInt(userID, 10, 64)
		if !found || server != "api.inline.chat" || err != nil || id <= 0 || id > 1<<53-1 || strconv.FormatInt(id, 10) != userID {
			return participantIdentifierClassification{}, false
		}
		classification.ServiceSlug = "inline"
		classification.ScopeKind = new("server")
		classification.ScopeValue = new(server)
	case kind == "slack":
		classification.ServiceSlug = "slack"
		if separator := strings.Index(value, ":"); separator > 0 {
			classification.ScopeKind = new("workspace")
			classification.ScopeValue = new(value[:separator])
		} else {
			return participantIdentifierClassification{}, false
		}
	case kind == "irc":
		classification.ServiceSlug = "irc"
		if separator := strings.Index(value, ":"); separator > 0 {
			classification.ScopeKind = new("network")
			classification.ScopeValue = new(value[:separator])
		} else {
			return participantIdentifierClassification{}, false
		}
	default:
		return participantIdentifierClassification{}, false
	}
	return classification, true
}

func participantIdentifierClassificationValues(
	identifierType, identifierValue string,
) (serviceSlug, scopeKind, scopeValue any) {
	classification, ok := classifyParticipantIdentifier(identifierType, identifierValue)
	if !ok {
		return nil, nil, nil
	}
	return classification.ServiceSlug,
		stringValue(classification.ScopeKind), stringValue(classification.ScopeValue)
}
