package synctechsms

import (
	"context"
	"encoding/json/v2"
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

	states := []SMSType{SMSTypeSent, SMSTypeOutbox, SMSTypeQueued}
	keys := make([]string, 0, len(states))
	for _, state := range states {
		keys = append(keys, smsHistoricalKey(sms, state))
	}
	rows, err := i.store.StoredMessagesContext(ctx, sourceID, RawFormat, keys)
	if err != nil {
		return resolvedSMS{}, err
	}
	resolved.loaded = true
	// Prefer the incoming stage's key when historical duplicates already exist.
	if rows[original].ID != 0 {
		keys = append([]string{original}, keys...)
	}
	for _, key := range keys {
		stored := rows[key]
		if stored.ID == 0 {
			continue
		}
		var previous SMS
		if json.Unmarshal(stored.Raw, &previous) != nil || smsOutgoingStage(previous.Type) == 0 {
			if key != original {
				continue
			}
		} else if smsOutgoingStage(previous.Type) > smsOutgoingStage(sms.Type) {
			resolved.SMS = previous
		}
		resolved.key = key
		resolved.stored = stored
		break
	}
	return resolved, nil
}
