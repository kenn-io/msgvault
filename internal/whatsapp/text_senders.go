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

// Blank out keys shared by different senders in either history.
func recordTextSender(index map[string]string, key, sender string) {
	if prev, ok := index[key]; ok && prev != sender {
		sender = ""
	}
	index[key] = sender
}

func matchTextOverlap(ctx context.Context, st *store.Store, sourceID int64, opts TextOptions, rows []textRecord, senders map[string]string) error {
	lines := make(map[string]string)
	for _, row := range rows {
		if senders[row.Sender] != "" {
			recordTextSender(lines, textHash(row.WallTime, row.Precision, row.Body), row.Sender)
		}
	}
	archived := make(map[string]string)
	originals := make(map[string]bool)
	repeated := make(map[string]bool)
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
			if label := lines[line]; label != "" {
				if label == old.Sender {
					repeated[line] = true
				}
				recordTextSender(archived, line, original)
			}
		}
	}
	matches := make(map[string]string)
	claimed := make(map[string]string)
	counts := make(map[string]int)
	known := make(map[string]bool)
	for line, original := range archived {
		if original == "" {
			continue
		}
		label := lines[line]
		recordTextSender(matches, label, original)
		recordTextSender(claimed, original, label)
		counts[label]++
		known[label] = known[label] || repeated[line]
	}
	for label, original := range matches {
		if original == "" || senders[original] != "" || claimed[original] != label {
			continue
		}
		// A trimmed export can repeat just one previously matched message.
		if known[label] || (!originals[label] && counts[label] >= 2) {
			senders[label] = original
		}
	}
	return nil
}
