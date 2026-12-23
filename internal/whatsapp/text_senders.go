package whatsapp

import (
	"context"
	"encoding/json/v2"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/store"
)

// Store sender keys inside the strict assumptions so older importers reject
// chats whose message IDs depend on a rename.
type textChatSettings struct {
	textAssumptions
	Senders map[string]string `json:"senders,omitempty"`
}

func matchTextSenders(ctx context.Context, st *store.Store, sourceID int64, opts TextOptions, rows []textRecord, settings textChatSettings, existing bool) ([]byte, error) {
	senders := settings.Senders
	present := make(map[string]bool)
	unknown := false
	for _, row := range rows {
		if row.Sender != "" && row.Sender != opts.Me {
			present[row.Sender] = true
			unknown = unknown || senders[row.Sender] == ""
		}
	}
	if unknown && existing {
		if err := matchTextOverlap(ctx, st, sourceID, opts, rows, present, senders); err != nil {
			return nil, err
		}
	}
	for label := range present {
		if senders[label] == "" {
			senders[label] = label
		}
	}
	raw, err := json.Marshal(settings)
	if err != nil {
		return nil, err
	}
	// Labels appearing together in one export belong to distinct senders.
	uses := make(map[string]int)
	for label := range present {
		uses[senders[label]]++
	}
	for label := range present {
		if uses[senders[label]] > 1 {
			senders[label] = label
		}
	}
	return raw, nil
}

func textNoticeReplacer(senders map[string]string) *strings.Replacer {
	var labels []string
	for label, original := range senders {
		if label != original {
			labels = append(labels, label)
		}
	}
	slices.SortFunc(labels, func(a, b string) int { return len(b) - len(a) })
	var pairs []string
	for _, label := range labels {
		pairs = append(pairs, label, senders[label])
	}
	return strings.NewReplacer(pairs...)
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
	// Require two distinct matching lines and a one-to-one mapping.
	type candidate struct {
		original, firstLine string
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
			line := textHash(old.WallTime, old.Precision, old.Body)
			label := lines[line]
			if label == "" {
				continue
			}
			m := matches[label]
			if m.original == "" {
				m.original, m.firstLine = original, line
			}
			m.conflict = m.conflict || m.original != original
			m.confirmed = m.confirmed || m.firstLine != line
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
