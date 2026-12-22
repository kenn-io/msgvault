package synctechsms

import (
	"cmp"
	"context"
	"encoding/json/v2"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/msgvault/internal/store"
)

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

// claimable repairs an archived record's broken body and reports whether sms
// may take over its row: same SIM and same text.
func claimable(previous *SMS, sms SMS, oldBody string) bool {
	if previous.SubID.Valid && previous.SubID.String != "-1" && sms.SubID.Valid && sms.SubID.String != "-1" && previous.SubID.String != sms.SubID.String {
		return false
	}
	if previous.Body == oldBody && previous.Body != sms.Body {
		previous.Body = sms.Body
		if previous.RawAttrs != nil {
			previous.RawAttrs["body"] = sms.Body
		}
	}
	return previous.Body == sms.Body
}

func (i *Importer) resolveSMSState(ctx context.Context, sourceID int64, sms SMS) (string, SMS, *store.StoredMessage, error) {
	original := smsHistoricalKey(sms, sms.Type)
	effective := sms
	legacy := sms
	legacy.Body = oldKeyText(cmp.Or(sms.oldBody, sms.Body), sms.Body)
	states := []SMSType{SMSTypeSent, SMSTypeOutbox, SMSTypeQueued}
	address := strings.TrimSpace(sms.Address)
	if smsOutgoingStage(sms.Type) == 0 || sms.Timestamp.IsZero() || address == "" ||
		strings.EqualFold(address, "null") || address == "insert-address-token" {
		if legacy.Body == sms.Body {
			return original, effective, nil, nil
		}
		states = []SMSType{sms.Type}
	}

	keys := make([]string, 0, len(states))
	for _, state := range states {
		keys = append(keys, smsHistoricalKey(sms, state))
	}
	if legacy.Body != sms.Body {
		for _, state := range states {
			keys = append(keys, smsHistoricalKey(legacy, state))
		}
	}
	rows, err := i.store.StoredMessagesContext(ctx, sourceID, RawFormat, keys)
	if err != nil {
		return "", SMS{}, nil, err
	}
	current := keys[:len(states)]
	if len(keys) > len(states) && !slices.ContainsFunc(current, func(key string) bool { return rows[key].ID != 0 }) {
		keys = keys[len(states):]
		original = smsHistoricalKey(legacy, sms.Type)
	} else {
		keys = current
	}
	var selected store.StoredMessage
	var selectedKey string
	var selectedPrevious SMS
	var selectedParsed bool
	matches := 0
	for _, key := range keys {
		stored := rows[key]
		if stored.ID == 0 {
			continue
		}
		var previous SMS
		parsed := json.Unmarshal(stored.Raw, &previous) == nil
		if parsed && !claimable(&previous, sms, cmp.Or(sms.oldBody, sms.Body)) {
			continue
		}
		if key == original {
			if parsed && smsOutgoingStage(previous.Type) > smsOutgoingStage(sms.Type) {
				effective = previous
			}
			return original, effective, &stored, nil
		}
		matches++
		selectedKey = key
		selected = stored
		selectedPrevious = previous
		selectedParsed = parsed
	}
	if matches == 1 {
		if selectedParsed && smsOutgoingStage(selectedPrevious.Type) > smsOutgoingStage(sms.Type) {
			effective = selectedPrevious
		}
		return selectedKey, effective, &selected, nil
	}
	original = smsHistoricalKey(sms, sms.Type)
	fallback := rows[original]
	return original, effective, &fallback, nil
}
