package fbmessenger

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"fmt"
	"path"
	"slices"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/store"
)

// messageIdentity is the evidence that identifies an incoming or stored message.
type messageIdentity struct {
	id                 int64
	key, sender, body  string
	sent               time.Time
	coarse, positional bool // sent omits seconds; key is from an older version
	attachments        []string
	reactions          []string
	details            [2]string // sorted reactions and attachment URIs
	match              *messageIdentity
}

func (m *messageIdentity) setEvidence(sender, body string) {
	if sender != "" {
		m.sender = Address(sender).Email
	}
	m.body = strings.Join(strings.Fields(stripReactionSuffix(body)), " ") // JSON and HTML differ in whitespace
	lists := [2][]string{m.reactions, m.attachments}
	for i, list := range lists {
		slices.Sort(list)
		m.details[i] = fmt.Sprintf("%q", slices.Compact(list))
	}
}

// tier ranks the evidence that two messages in one minute are the same. 1 is the
// strongest, 9 counts only for a single candidate, and 0 is none.
func (m *messageIdentity) tier(old *messageIdentity) int {
	exact, sameText := m.sent.Equal(old.sent), m.sender == old.sender && m.body == old.body
	tier, sameFiles := 1, m.details[1] == old.details[1]
	if m.details[0] != old.details[0] || m.id != old.id && m.id == 0 && m.details[0] == `[""]` { // no reactions proves nothing
		tier++
	}
	switch {
	case sameFiles && sameText && exact:
		return tier
	case sameFiles && sameText && m.coarse != old.coarse:
		return tier + 4
	case sameFiles && exact && !m.sent.IsZero() && !m.coarse && !old.coarse && (m.sender == old.sender || m.body == old.body),
		// A positional import could leave another message's attachments beside these.
		sameText && exact && old.positional && !slices.ContainsFunc(m.attachments, func(a string) bool { return !strings.Contains(old.details[1], path.Base(a)+`"`) }):
		return 9
	}
	return 0
}

// matchMessages gives each message its stored row or a new key before anything is written. It fails if
// another pairing would give a stored row different details. Only the html_ prefix matches html_ rows.
func matchMessages(ctx context.Context, st *store.Store, sourceID int64, threadKey, prefix string, thread *Thread) ([]*messageIdentity, error) {
	rows, err := st.DB().QueryContext(ctx, st.Rebind(`SELECT m.id, m.source_message_id, m.sent_at,
			COALESCE((SELECT mr.display_name FROM message_recipients mr WHERE mr.message_id = m.id AND mr.recipient_type = 'from' LIMIT 1), ''),
			COALESCE(a.source_attachment_id, a.filename, ''), COALESCE(p.email_address || ' ' || r.reaction_value, '')
		FROM conversations c JOIN messages m ON m.conversation_id = c.id LEFT JOIN attachments a ON a.message_id = m.id
		LEFT JOIN reactions r ON r.message_id = m.id LEFT JOIN participants p ON p.id = r.participant_id
		WHERE m.source_id = ? AND c.source_conversation_id = ? ORDER BY m.id`), sourceID, threadKey)
	if err != nil {
		return nil, fmt.Errorf("query stored messages: %w", err)
	}
	defer func() { _ = rows.Close() }()
	var stored []*messageIdentity
	for rows.Next() {
		old, sent, a, reaction := &messageIdentity{reactions: []string{""}}, sql.NullTime{}, "", ""
		if err := rows.Scan(&old.id, &old.key, &sent, &old.sender, &a, &reaction); err != nil {
			return nil, fmt.Errorf("scan stored message: %w", err)
		}
		if strings.HasPrefix(old.key, threadKey+"__html_") != (prefix != "") {
			continue
		}
		if n := len(stored); n == 0 || stored[n-1].id != old.id {
			stored, old.sent = append(stored, old), sent.Time
			old.positional = !strings.Contains(old.key[strings.LastIndex(old.key, "__")+1:], "-")
			old.coarse = !strings.HasSuffix(old.key, "-s") && sent.Time.Equal(sent.Time.Truncate(time.Minute))
		}
		old = stored[len(stored)-1]
		if a != "" && !slices.Contains(old.attachments, a) {
			old.attachments = append(old.attachments, a)
		}
		old.reactions = append(old.reactions, reaction)
	}
	for _, old := range stored {
		body, bodyErr := st.GetMessageBodyText(ctx, old.id)
		err = cmp.Or(err, bodyErr)
		old.setEvidence(old.sender, body)
	}
	if err := cmp.Or(rows.Err(), err); err != nil {
		return nil, fmt.Errorf("read stored messages: %w", err)
	}
	incoming := make([]*messageIdentity, len(thread.Messages))
	for i, m := range thread.Messages {
		in := &messageIdentity{reactions: []string{""}, sent: m.SentAt, coarse: thread.Format == "html" && !m.HTMLHasSeconds}
		for _, att := range m.Attachments {
			in.attachments = append(in.attachments, att.URI)
		}
		for _, r := range m.Reactions {
			in.reactions = append(in.reactions, Address(r.Actor).Email+" "+r.Reaction)
		}
		in.setEvidence(m.SenderName, m.Body)
		incoming[i] = in
	}
	minute := func(m *messageIdentity) int64 { return m.sent.Truncate(time.Minute).Unix() }
	minutes, used := make(map[int64][]*messageIdentity), make(map[string]bool)
	for _, m := range slices.Concat(stored, incoming) {
		minutes[minute(m)] = append(minutes[minute(m)], m)
	}
	mixed := func(all []*messageIdentity) bool {
		return slices.ContainsFunc(all, func(m *messageIdentity) bool { return m.tier(all[0]) != 1 })
	}
	for tier := 1; tier <= 9; tier++ {
		for _, in := range incoming {
			var ins, olds []*messageIdentity
			for _, m := range minutes[minute(in)] { // stored rows come first
				if free := in.match == nil && m.match == nil; free && m.id != 0 && in.tier(m) == tier {
					olds = append(olds, m)
				} else if free && m.id == 0 && len(olds) > 0 && m.tier(olds[0]) == tier {
					ins = append(ins, m)
				}
			}
			if len(ins)*len(olds) > 1 && (tier == 9 || (len(ins) < len(olds) || mixed(ins)) && (len(ins) > len(olds) || mixed(olds))) {
				return nil, fmt.Errorf("messages in %s match more than one stored message; left its %s messages unchanged", threadKey, thread.Format)
			}
			for i := range min(len(ins), len(olds)) {
				ins[i].match, ins[i].key, olds[i].match, used[olds[i].key] = olds[i], olds[i].key, ins[i], true
			}
		}
	}
	for _, in := range incoming {
		for n := 0; in.match == nil && (in.key == "" || used[in.key]); n++ {
			content := fmt.Appendf(nil, "%v %q %q %s", in.sent.UTC(), in.sender, in.body, in.details[1]) // lets a retry finish an interrupted row
			in.key = fmt.Sprintf("%s__%s%x-%d%s", threadKey, prefix, sha256.Sum256(content), n, map[bool]string{false: "-s"}[in.coarse])
		}
		used[in.key] = true
	}
	return incoming, nil
}
