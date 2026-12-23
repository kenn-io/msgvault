package whatsapp

import (
	"context"
	"encoding/json/v2"
	"regexp"
	"strings"

	"go.kenn.io/msgvault/internal/store"
)

// The parts of a notice that name participants: who acted, and who was added or removed.
var textNoticeFields = regexp.MustCompile(`(?s)^\x{200e}*(.+?) (?:(?:added|removed) (.+)|(?:left|joined|changed|created group|cambió la descripción del grupo|hat den Gruppenbetreff geändert)(?:$| .*))$`)

var textNameSeparator = regexp.MustCompile(`, | and `)

// Saved matches apply even when a trimmed export has no messages from the contact,
// so a notice keeps its ID. An export showing both names keeps them separate.
func textNoticeAliases(senders, aliases map[string]string) map[string]string {
	names := make(map[string]string)
	for label, original := range aliases {
		if senders[label] == "" || senders[original] == "" {
			names[label] = original
		}
	}
	return names
}

func replaceTextNames(field string, names map[string]string) string {
	if original, ok := names[field]; ok {
		return original
	}
	var out strings.Builder
	start := 0
	for _, sep := range append(textNameSeparator.FindAllStringIndex(field, -1), []int{len(field), len(field)}) {
		name := field[start:sep[0]]
		if original, ok := names[name]; ok {
			name = original
		}
		out.WriteString(name)
		out.WriteString(field[sep[0]:sep[1]])
		start = sep[1]
	}
	return out.String()
}

// Only participant fields change: a subject or description may repeat a name.
func textNoticeReplacer(names map[string]string) func(string) string {
	return func(body string) string {
		fields := textNoticeFields.FindStringSubmatchIndex(body)
		if fields == nil {
			return body
		}
		// Replace the later field first so the earlier offsets stay valid.
		for i := len(fields) - 2; i >= 2; i -= 2 {
			if start, end := fields[i], fields[i+1]; start >= 0 {
				body = body[:start] + replaceTextNames(body[start:end], names) + body[end:]
			}
		}
		return body
	}
}

func seedTextSenders(senders map[string]string, rows []textRecord, me string) {
	for _, row := range rows {
		if row.Sender != "" && row.Sender != me {
			senders[row.Sender] = row.Sender
		}
	}
}

// A notice already archived as written keeps that ID under a new sender alias.
func textMessageIDs(ctx context.Context, st *store.Store, sourceID int64, opts TextOptions, rows []textRecord, senders, names map[string]string) ([]string, []int, error) {
	counts := make(map[string]int)
	ids := make([]string, len(rows))
	occurrences := make([]int, len(rows))
	notices := textNoticeReplacer(names)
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
