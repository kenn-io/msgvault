package whatsapp

import (
	"context"
	"encoding/json/v2"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"go.kenn.io/msgvault/internal/store"
)

func textNoticeReplacer(senders map[string]string) func(string) string {
	var labels []string
	for label, original := range senders {
		if label != original {
			labels = append(labels, label)
		}
	}
	slices.SortFunc(labels, func(a, b string) int { return len(b) - len(a) })
	return func(body string) string {
		if len(labels) == 0 {
			return body
		}
		var out strings.Builder
		start := 0
		for i := range body {
			if i < start {
				continue
			}
			before, _ := utf8.DecodeLastRuneInString(body[:i])
			if unicode.IsLetter(before) || unicode.IsDigit(before) {
				continue
			}
			for _, label := range labels {
				if !strings.HasPrefix(body[i:], label) {
					continue
				}
				end := i + len(label)
				after, _ := utf8.DecodeRuneInString(body[end:])
				if unicode.IsLetter(after) || unicode.IsDigit(after) {
					continue
				}
				out.WriteString(body[start:i])
				out.WriteString(senders[label])
				start = end
				break
			}
		}
		out.WriteString(body[start:])
		return out.String()
	}
}

// A notice already archived as written keeps that ID under a new sender alias.
func textMessageIDs(ctx context.Context, st *store.Store, sourceID int64, opts TextOptions, rows []textRecord, senders map[string]string) ([]string, []int, error) {
	counts := make(map[string]int)
	ids := make([]string, len(rows))
	occurrences := make([]int, len(rows))
	notices := textNoticeReplacer(senders)
	for i, row := range rows {
		if row.Kind == "notice" {
			row.Body = notices(row.Body)
		} else if row.Sender != "" && row.Sender != opts.Me {
			row.Sender = senders[row.Sender]
		}
		if row.Body != rows[i].Body {
			id := textMessageKey(opts.ChatID, rows[i], counts[textMessageKey(opts.ChatID, rows[i], 0)])
			existing, err := st.MessageMetadataBatch(ctx, sourceID, []string{id})
			if err != nil {
				return nil, nil, err
			}
			if existing[id].ID != 0 {
				row = rows[i]
			}
		}
		base := textMessageKey(opts.ChatID, row, 0)
		occurrences[i] = counts[base]
		ids[i] = textMessageKey(opts.ChatID, row, counts[base])
		counts[base]++
	}
	return ids, occurrences, nil
}

// Blank out keys shared by different senders in either history.
func recordTextSender(index map[string]string, key, sender string) {
	if prev, ok := index[key]; ok && prev != sender {
		sender = ""
	}
	index[key] = sender
}

func matchTextOverlap(ctx context.Context, st *store.Store, sourceID int64, opts TextOptions, rows []textRecord, senders map[string]string, metadata *textChatMetadata) error {
	lines := make(map[string]string)
	for _, row := range rows {
		if senders[row.Sender] != "" {
			recordTextSender(lines, textHash(row.WallTime, row.Precision, row.Body), row.Sender)
		}
	}
	archived := make(map[string]string)
	originals := make(map[string]bool)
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
			var old textProvenance
			if err := json.Unmarshal(msg.RawData, &old); err != nil {
				return err
			}
			if old.Sender == "" || old.Sender == opts.Me {
				continue
			}
			original := old.OriginalSender
			if original == "" {
				original = old.Sender
			}
			originals[original] = true
			line := textHash(old.WallTime, old.Precision, old.Body)
			if lines[line] != "" {
				recordTextSender(archived, line, original)
			}
		}
	}
	matches := make(map[string]string)
	claimed := make(map[string]string)
	counts := make(map[string]int)
	for line, original := range archived {
		if original == "" {
			continue
		}
		label := lines[line]
		recordTextSender(matches, label, original)
		recordTextSender(claimed, original, label)
		counts[label]++
	}
	if metadata.Aliases == nil {
		metadata.Aliases = make(map[string]string)
	}
	for label, original := range matches {
		if original == "" || senders[original] != "" || claimed[original] != label {
			continue
		}
		// A trimmed export can repeat just one previously matched message.
		if metadata.Aliases[label] == original || (!originals[label] && counts[label] >= 2) {
			senders[label] = original
			metadata.Aliases[label] = original
		}
	}
	return nil
}
