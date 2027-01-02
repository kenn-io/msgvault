package synctechsms

import (
	"context"
	"encoding/json/v2"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store"
)

// recordTime identifies the time of a record in its source ID. A date that the
// archive cannot hold is unset, so its original value keeps records apart.
func recordTime(t time.Time, attrs map[string]string) string {
	if t.IsZero() {
		if ms, _ := strconv.ParseInt(attrs["date"], 10, 64); ms != 0 {
			return attrs["date"]
		}
	}
	return t.String()
}

func smsHistoricalKey(sms SMS, state SMSType) string {
	return stableID("sms", sms.Address, recordTime(sms.Timestamp, sms.RawAttrs), strconv.Itoa(int(state)), sms.Body)
}

// hasNumber reports whether a text names the other person. The app writes
// "null" or a placeholder when it has no number.
func hasNumber(sms SMS) bool {
	address := strings.TrimSpace(sms.Address)
	return address != "" && !strings.EqualFold(address, "null") && address != "insert-address-token"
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

// storedRows reads the rows under keys. Different emoji share an old-form ID,
// so a row under one of oldKeys counts only when holds accepts its raw record.
// A batch holding one of keys is saved first, so the read sees its row.
func (i *Importer) storedRows(ctx context.Context, sourceID int64, batch *recordBatch, keys, oldKeys []string, holds func([]byte) bool) (map[string]store.StoredMessage, error) {
	if slices.ContainsFunc(keys, func(key string) bool { return batch.keys[key] }) {
		if err := batch.flush(ctx, i.store); err != nil {
			return nil, err
		}
	}
	rows, err := i.store.StoredMessagesContext(ctx, sourceID, RawFormat, keys)
	if err != nil {
		return nil, err
	}
	for _, key := range oldKeys {
		if row, ok := rows[key]; ok && !holds(row.Raw) {
			delete(rows, key)
		}
	}
	return rows, nil
}

// holdsText reports whether a raw record's text is one of want.
func holdsText[T any](text func(T) string, want ...string) func([]byte) bool {
	return func(raw []byte) bool {
		var record T
		return json.Unmarshal(raw, &record) == nil && slices.Contains(want, text(record))
	}
}

func (i *Importer) resolveSMSState(ctx context.Context, sourceID int64, sms SMS, batch *recordBatch) (string, SMS, *store.StoredMessage, error) {
	original := smsHistoricalKey(sms, sms.Type)
	effective := sms
	legacy := sms
	legacy.Body = legacySurrogateText(sms.Body)
	states := []SMSType{SMSTypeSent, SMSTypeOutbox, SMSTypeQueued}
	if smsOutgoingStage(sms.Type) == 0 || sms.Timestamp.IsZero() || !hasNumber(sms) {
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
	rows, err := i.storedRows(ctx, sourceID, batch, keys, keys[len(states):], holdsText(func(m SMS) string { return m.Body }, legacy.Body, sms.Body))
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
		if parsed && previous.SubID.Valid && previous.SubID.String != "-1" && sms.SubID.Valid && sms.SubID.String != "-1" && previous.SubID.String != sms.SubID.String {
			continue
		}
		if key == original {
			if parsed && smsOutgoingStage(previous.Type) > smsOutgoingStage(sms.Type) {
				effective, effective.Body = previous, sms.Body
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
			effective, effective.Body = selectedPrevious, sms.Body
		}
		return selectedKey, effective, &selected, nil
	}
	original = smsHistoricalKey(sms, sms.Type)
	fallback := rows[original]
	return original, effective, &fallback, nil
}
