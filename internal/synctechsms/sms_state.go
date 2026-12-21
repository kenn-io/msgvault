package synctechsms

import (
	"context"
	"encoding/json/v2"
	"errors"
	"maps"
	"strconv"
	"strings"

	"go.kenn.io/msgvault/internal/store"
)

// resolvedSMS retains the selected archive row for completeness checks.
// Only the embedded SMS is serialized as raw.
type resolvedSMS struct {
	SMS

	key    string
	stored store.StoredMessage
	loaded bool
}

func smsHistoricalKey(sms SMS, state SMSType) string {
	return stableID("sms", sms.Address, sms.Timestamp.String(), strconv.Itoa(int(state)), sms.Body)
}

func smsOutgoingStage(state SMSType) int {
	switch state {
	case SMSTypeQueued:
		return 1
	case SMSTypeOutbox:
		return 2
	case SMSTypeSent:
		return 3
	default:
		return 0
	}
}

func (i *Importer) resolveSMSState(ctx context.Context, sourceID int64, sms SMS) (resolvedSMS, error) {
	original := smsHistoricalKey(sms, sms.Type)
	resolved := resolvedSMS{SMS: sms, key: original}
	address := strings.TrimSpace(sms.Address)
	if smsOutgoingStage(sms.Type) == 0 || sms.Timestamp.IsZero() || address == "" ||
		strings.EqualFold(address, "null") || address == "insert-address-token" {
		return resolved, nil
	}

	subscription := func(key string) string {
		return stableID("sms-subscription", strconv.FormatBool(sms.SubID.Valid), sms.SubID.String, key)
	}
	preferred, alternate := original, subscription(original)
	if sms.SubID.Valid {
		// The qualified key retains SIM evidence even when raw has yet
		// to commit. Readable historical rows still keep their own keys.
		preferred, alternate = alternate, preferred
	}
	keys := make([]string, 0, 6)
	for _, state := range []SMSType{SMSTypeQueued, SMSTypeOutbox, SMSTypeSent} {
		key := smsHistoricalKey(sms, state)
		keys = append(keys, key, subscription(key))
	}
	rows, err := i.store.StoredMessagesContext(ctx, sourceID, RawFormat, keys)
	if err != nil {
		return resolvedSMS{}, err
	}
	resolved.loaded = true
	resolved.key = preferred

	var matches, sameStage []resolvedSMS
	for key, stored := range rows {
		var previous SMS
		if stored.MessageType != "sms" || len(stored.Raw) == 0 ||
			json.Unmarshal(stored.Raw, &previous) != nil || !matchesOutgoingSMS(previous, sms) {
			continue
		}
		match := resolvedSMS{SMS: previous, key: key, stored: stored, loaded: true}
		matches = append(matches, match)
		if previous.Type == sms.Type {
			sameStage = append(sameStage, match)
		}
	}
	switch {
	case len(sameStage) == 1:
		resolved = sameStage[0]
	case len(sameStage) == 0 && canRepairSMSAtKey(rows[preferred], sms):
		resolved.stored = rows[preferred]
		return resolved, nil
	case len(matches) == 1:
		resolved = matches[0]
	default:
		if rows[preferred].ID == 0 {
			return resolved, nil
		}
		if rows[alternate].ID == 0 {
			resolved.key = alternate
			return resolved, nil
		}
		return resolvedSMS{}, errors.New("outgoing SMS keys are occupied without a unique matching record")
	}

	// Replaying an earlier snapshot can repair derived fields without
	// replacing the strongest archived SMS state.
	if sms.Type == resolved.Type || (smsOutgoingStage(sms.Type) > smsOutgoingStage(resolved.Type) &&
		(sms.Type == SMSTypeSent || !resolved.stored.IsSent.Valid || !resolved.stored.IsSent.Bool)) {
		resolved.SMS = sms
	}
	return resolved, nil
}

func canRepairSMSAtKey(stored store.StoredMessage, sms SMS) bool {
	if stored.ID == 0 || stored.MessageType != "sms" ||
		!stored.SourceIsFromMe.Valid || !stored.SourceIsFromMe.Bool ||
		!stored.SentAt.Valid || !stored.SentAt.Time.Equal(sms.Timestamp) ||
		stored.Snippet.String != sms.Body || !stored.IsSent.Valid ||
		stored.IsSent.Bool != (sms.Type == SMSTypeSent) {
		return false
	}
	var raw SMS
	return len(stored.Raw) == 0 || json.Unmarshal(stored.Raw, &raw) != nil
}

func matchesOutgoingSMS(previous, incoming SMS) bool {
	if smsOutgoingStage(previous.Type) == 0 || previous.Address != incoming.Address ||
		!previous.Timestamp.Equal(incoming.Timestamp) || previous.Body != incoming.Body ||
		previous.SubID != incoming.SubID {
		return false
	}
	if rawType, ok := previous.RawAttrs["type"]; ok && atoi(rawType) != int(previous.Type) {
		return false
	}
	if previous.Type == incoming.Type {
		for _, name := range []string{"_id", "id", "message_id", "sms_id"} {
			if a, b := previous.RawAttrs[name], incoming.RawAttrs[name]; a != "" && b != "" && a != b {
				return false
			}
		}
		return true
	}
	if previous.Protocol != incoming.Protocol || previous.Subject != incoming.Subject ||
		previous.ServiceCenter != incoming.ServiceCenter {
		return false
	}
	if len(previous.RawAttrs) == 0 || len(incoming.RawAttrs) == 0 {
		return true
	}
	attrs := func(sms SMS) map[string]string {
		values := maps.Clone(sms.RawAttrs)
		for _, name := range []string{"type", "sub_id", "read", "status", "contact_name", "readable_date", "date_sent", "locked"} {
			delete(values, name)
		}
		return values
	}
	return maps.Equal(attrs(previous), attrs(incoming))
}
