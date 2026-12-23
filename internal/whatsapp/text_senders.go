package whatsapp

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"

	"go.kenn.io/msgvault/internal/store"
)

// Keep the original label for message and participant keys. The raw export
// and search document still record the label shown on the phone.
func matchTextSenders(ctx context.Context, st *store.Store, sourceID int64, opts TextOptions, rows []textRecord, metadata map[string]jsontext.Value, senders map[string]string) error {
	const key = "whatsapp_txt_senders"
	if raw, ok := metadata[key]; ok {
		if err := json.Unmarshal(raw, &senders); err != nil {
			return err
		}
	}
	present := make(map[string]bool)
	unknown := false
	for _, row := range rows {
		if row.Sender != "" && row.Sender != opts.Me {
			present[row.Sender] = true
			unknown = unknown || senders[row.Sender] == ""
		}
	}
	if unknown && metadata["whatsapp_txt"] != nil {
		if err := matchTextOverlap(ctx, st, sourceID, opts, rows, present, senders); err != nil {
			return err
		}
	}
	// Labels appearing together in one export belong to distinct senders.
	uses := make(map[string]int)
	for label := range present {
		uses[senders[label]]++
	}
	for label := range present {
		if senders[label] == "" || uses[senders[label]] > 1 {
			senders[label] = label
		}
	}
	raw, err := json.Marshal(senders)
	if err != nil {
		return err
	}
	metadata[key] = raw
	return nil
}

func matchTextOverlap(ctx context.Context, st *store.Store, sourceID int64, opts TextOptions, rows []textRecord, present map[string]bool, senders map[string]string) error {
	// Count identical lines once. A shared line can't identify a sender.
	lines := make(map[string]string)
	for _, row := range rows {
		if !present[row.Sender] {
			continue
		}
		key := textHash(row.WallTime, row.Precision, row.Body)
		if prev, ok := lines[key]; ok && prev != row.Sender {
			lines[key] = ""
		} else {
			lines[key] = row.Sender
		}
	}
	// Require matches at two different times and a one-to-one mapping.
	type candidate struct {
		original, firstTime string
		confirmed, conflict bool
	}
	matches := make(map[string]candidate)
	claimed := make(map[string]string)
	var after int64
	for {
		batch, err := st.ScanArchivedRawMessagesForConversation(ctx, sourceID, textChatKey(opts.ChatID), "whatsapp_txt", after, 500)
		if err != nil {
			return err
		}
		if len(batch) == 0 {
			break
		}
		for _, msg := range batch {
			after = msg.MessageID
			var old textRecord
			if err := json.Unmarshal(msg.RawData, &old); err != nil {
				return err
			}
			if old.Sender == "" || old.Sender == opts.Me {
				continue
			}
			original := senders[old.Sender]
			if original == "" {
				original = old.Sender
				senders[original] = original
			}
			label := lines[textHash(old.WallTime, old.Precision, old.Body)]
			if label == "" {
				continue
			}
			m := matches[label]
			if m.original == "" {
				m.original, m.firstTime = original, old.WallTime
			}
			m.conflict = m.conflict || m.original != original
			m.confirmed = m.confirmed || m.firstTime != old.WallTime
			matches[label] = m
			if prev, ok := claimed[original]; ok && prev != label {
				claimed[original] = ""
			} else {
				claimed[original] = label
			}
		}
	}
	for label := range present {
		if original := senders[label]; original != "" {
			claimed[original] = ""
		}
	}
	for label, m := range matches {
		if senders[label] == "" && m.confirmed && !m.conflict && claimed[m.original] == label {
			senders[label] = m.original
		}
	}
	return nil
}
