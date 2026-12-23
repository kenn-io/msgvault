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

func textNameAt(body string, i int, name string) bool {
	if !strings.HasPrefix(body[i:], name) {
		return false
	}
	before, _ := utf8.DecodeLastRuneInString(body[:i])
	after, _ := utf8.DecodeRuneInString(body[i+len(name):])
	return !unicode.IsLetter(before) && !unicode.IsDigit(before) &&
		!unicode.IsLetter(after) && !unicode.IsDigit(after)
}

func originalNoticeBody(body string, names []string, senders map[string]string) string {
	var out strings.Builder
	start := 0
	for i := range body {
		if i < start {
			continue
		}
		for _, name := range names {
			if textNameAt(body, i, name) {
				out.WriteString(body[start:i])
				out.WriteString(senders[name])
				start = i + len(name)
				break
			}
		}
	}
	if start == 0 {
		return body
	}
	out.WriteString(body[start:])
	return out.String()
}

func seedTextSenders(senders map[string]string, rows []textRecord, me string) {
	for _, row := range rows {
		if row.Sender != "" && row.Sender != me {
			senders[row.Sender] = row.Sender
		}
	}
}

func textMessageIDs(ctx context.Context, st *store.Store, sourceID int64, opts TextOptions, rows []textRecord, senders map[string]string) ([]string, []int, error) {
	counts := make(map[string]int)
	ids := make([]string, len(rows))
	occurrences := make([]int, len(rows))
	var names, literalIDs []string
	for name, original := range senders {
		if name != original {
			names = append(names, name)
		}
	}
	slices.SortFunc(names, func(a, b string) int { return len(b) - len(a) })
	if len(names) > 0 {
		for i, row := range rows {
			if row.Kind == "notice" {
				base := textMessageKey(opts.ChatID, row, 0)
				ids[i] = textMessageKey(opts.ChatID, row, counts[base])
				literalIDs = append(literalIDs, ids[i])
				counts[base]++
			}
		}
		clear(counts)
	}
	archived, err := st.MessageExistsBatchContext(ctx, sourceID, literalIDs)
	if err != nil {
		return nil, nil, err
	}
	for i, row := range rows {
		if row.Kind == "notice" {
			if _, exists := archived[ids[i]]; !exists && len(names) > 0 {
				row.Body = originalNoticeBody(row.Body, names, senders)
			}
		} else if row.Sender != "" && row.Sender != opts.Me {
			row.Sender = senders[row.Sender]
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

func matchTextOverlap(ctx context.Context, st *store.Store, sourceID int64, opts TextOptions, rows []textRecord, senders map[string]string) error {
	var notices []string
	lines := make(map[string]string)
	for _, row := range rows {
		if row.Kind == "notice" {
			notices = append(notices, row.Body)
		} else if senders[row.Sender] != "" {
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
candidates:
	for label, original := range matches {
		if original == "" || senders[original] != "" || claimed[original] != label {
			continue
		}
		if !originals[label] && counts[label] >= 2 {
			for _, body := range notices {
				for i := range body {
					if textNameAt(body, i, original) {
						continue candidates
					}
				}
			}
			senders[label] = original
		}
	}
	return nil
}
