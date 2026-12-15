package imessage

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"slices"
	"strconv"
	"time"

	"go.kenn.io/msgvault/internal/store"
)

func (c *Client) prepareMessageColumns(ctx context.Context) error {
	if c.messageColumns != nil {
		return nil
	}
	columns, err := c.sourceColumns(ctx, "message")
	if err != nil {
		return err
	}
	c.messageColumns = columns
	return nil
}

func isTapback(code *int64) bool {
	return code != nil && ((*code >= 2000 && *code <= 2007) || (*code >= 3000 && *code <= 3007))
}

func tapbackValue(code int64, emoji *string) (string, string, bool) {
	if code >= 3000 {
		code -= 1000
	}
	switch code {
	case 2000, 2001, 2002, 2003, 2004, 2005:
		return "tapback", []string{"love", "like", "dislike", "laugh", "emphasis", "question"}[code-2000], true
	case 2006:
		if emoji == nil || *emoji == "" {
			return "emoji", "", false
		}
		return "emoji", *emoji, true
	case 2007:
		return "sticker", "sticker", true
	}
	return "", "", false
}

// flushTapbacks replays source history once, grouping events by normalized target.
// Only senders observed in this run are authoritative; other archived reactions survive.
func (c *Client) flushTapbacks(ctx context.Context, s *store.Store, sourceID int64, sawTapback bool, ownerID int64, phones, emails map[string]int64, summary *ImportSummary) error {
	if !sawTapback {
		return nil
	}
	emoji := "NULL"
	if c.messageColumns["associated_message_emoji"] {
		emoji = "m.associated_message_emoji"
	}
	// Strip only recognized association prefixes; other GUIDs remain unchanged.
	target := `CASE WHEN substr(m.associated_message_guid,1,3) = 'bp:' THEN substr(m.associated_message_guid,4)
 WHEN substr(m.associated_message_guid,1,2) = 'p:' AND instr(substr(m.associated_message_guid,3),'/') > 1
 AND substr(m.associated_message_guid,3,instr(substr(m.associated_message_guid,3),'/')-1) NOT GLOB '*[^0-9]*'
 THEN substr(m.associated_message_guid,3+instr(substr(m.associated_message_guid,3),'/')) ELSE m.associated_message_guid END`
	filter, args := dateFilter("m.date", time.Time{}, c.beforeDate)
	currentFilter, currentArgs := c.dateFilter("m.date")
	query := `WITH events AS (SELECT m.ROWID AS rid, m.date, m.is_from_me, h.id AS sender, m.associated_message_type AS kind, ` + emoji + ` AS emoji, ` + target + ` AS target
	, CASE WHEN m.ROWID > ? AND m.ROWID <= ?` + currentFilter + ` THEN 1 ELSE 0 END AS current
 , CASE WHEN m.ROWID <= ?` + filter + ` THEN 1 ELSE 0 END AS eligible
 FROM message m LEFT JOIN handle h ON h.ROWID = m.handle_id
 WHERE (m.associated_message_type BETWEEN 2000 AND 2007 OR m.associated_message_type BETWEEN 3000 AND 3007))
	, affected AS (SELECT *, max(current) OVER (PARTITION BY target) AS has_current FROM events)
 SELECT e.rid,e.date,e.is_from_me,e.sender,e.kind,e.emoji,e.target,t.ROWID,e.current,e.eligible
 FROM affected e LEFT JOIN message t ON t.guid=e.target WHERE e.has_current = 1 ORDER BY e.target,e.rid`
	args = append(append(append([]any{c.afterROWID, summary.LastROWID}, currentArgs...), summary.LastROWID), args...)
	rows, err := c.db.QueryContext(ctx, query, args...)
	if err != nil {
		return fmt.Errorf("read tapback history: %w", err)
	}
	defer rows.Close()
	var group []messageRow
	pending := map[int64]bool{}
	eligible := map[int64]bool{}
	var current string
	var targetID sql.NullInt64
	dropped := map[string]int{}
	flush := func() error {
		if len(group) == 0 {
			return nil
		}
		defer func() { group = nil; clear(pending); clear(eligible) }()
		if !targetID.Valid {
			dropped["target unavailable"] += len(pending)
			return nil
		}
		items, err := s.StoredMessagesContext(ctx, sourceID, rawFormatIMessage, []string{strconv.FormatInt(targetID.Int64, 10)})
		if err != nil {
			return err
		}
		item, ok := items[strconv.FormatInt(targetID.Int64, 10)]
		if !ok {
			dropped["target unavailable"] += len(pending)
			return nil
		}
		matched, err := checkArchivedMessageGUID(targetID.Int64, current, item.Raw)
		if err != nil {
			return err
		}
		if !matched {
			dropped["target unavailable"] += len(pending)
			return nil
		}
		existing, err := s.MessageReactionsBatchContext(ctx, []int64{item.ID})
		if err != nil {
			return err
		}
		original := existing[item.ID]
		slices.SortFunc(group, func(a, b messageRow) int {
			at, bt := appleTimestampToTime(a.Date), appleTimestampToTime(b.Date)
			if at.Before(bt) {
				return -1
			}
			if at.After(bt) {
				return 1
			}
			return cmp.Compare(a.ROWID, b.ROWID)
		})
		type state struct {
			reaction *store.ReactionRef
			last     time.Time
			affected bool
			blocked  bool
		}
		states := map[int64]*state{}
		for _, event := range group {
			kind, value, valid := tapbackValue(*event.AssocType, event.AssocEmoji)
			removal := *event.AssocType >= 3000
			if !valid && !(removal && kind == "emoji") {
				continue
			}
			pid := ownerID
			if event.IsFromMe == 0 {
				pid = 0
				if event.HandleID != nil {
					pid, err = c.resolveImportedParticipant(ctx, s, sourceID, *event.HandleID, phones, emails, summary)
					if err != nil {
						return err
					}
				}
			}
			if pid == 0 {
				continue
			}
			st := states[pid]
			if st == nil {
				st = &state{}
				states[pid] = st
			}
			// A later excluded event makes the archived sender state authoritative.
			if !eligible[event.ROWID] {
				st.blocked = true
				continue
			}
			st.blocked = false
			if pending[event.ROWID] {
				st.affected = true
			}
			st.last = appleTimestampToTime(event.Date)
			if removal {
				if st.reaction != nil && st.reaction.Type == kind && (value == "" || st.reaction.Value == value) {
					st.reaction = nil
				}
			} else {
				st.reaction = &store.ReactionRef{ParticipantID: pid, Type: kind, Value: value, CreatedAt: st.last}
			}
		}
		desired := make([]store.ReactionRef, 0, len(original)+len(states))
		for _, r := range original {
			if st := states[r.ParticipantID]; st != nil && (st.blocked || r.CreatedAt.After(st.last)) {
				st.affected = false
			}
		}
		for _, r := range original {
			st := states[r.ParticipantID]
			if st == nil || !st.affected {
				desired = append(desired, r)
			}
		}
		for _, st := range states {
			if st.affected && !st.blocked && st.reaction != nil {
				desired = append(desired, *st.reaction)
			}
		}
		equal := func(a, b store.ReactionRef) bool {
			return a.ParticipantID == b.ParticipantID && a.Type == b.Type && a.Value == b.Value && a.CreatedAt.Equal(b.CreatedAt)
		}
		same := len(original) == len(desired)
		for _, r := range original {
			if !slices.ContainsFunc(desired, func(d store.ReactionRef) bool { return equal(r, d) }) {
				same = false
				break
			}
		}
		if !same {
			if err := s.ReplaceReactionsContext(ctx, item.ID, desired); err != nil {
				return fmt.Errorf("replace tapback reactions: %w", err)
			}
		}
		return nil
	}
	for rows.Next() {
		var event messageRow
		var guid sql.NullString
		var id sql.NullInt64
		var inRun, inBounds bool
		if err := rows.Scan(&event.ROWID, &event.Date, &event.IsFromMe, &event.HandleID, &event.AssocType, &event.AssocEmoji, &guid, &id, &inRun, &inBounds); err != nil {
			return err
		}
		if !guid.Valid || guid.String == "" {
			if inRun {
				dropped["missing target GUID"]++
			}
			continue
		}
		if inRun {
			kind, _, valid := tapbackValue(*event.AssocType, event.AssocEmoji)
			if !valid && !(*event.AssocType >= 3000 && kind == "emoji") {
				dropped["missing emoji"]++
				continue
			} else if event.IsFromMe == 0 {
				phone, email := "", ""
				if event.HandleID != nil {
					phone, email, _ = resolveHandle(*event.HandleID)
				}
				if phone == "" && email == "" {
					dropped["unresolvable sender"]++
					continue
				}
			}
		}
		if current != guid.String {
			if err := flush(); err != nil {
				return err
			}
			current = guid.String
			targetID = id
		}
		if inRun {
			pending[event.ROWID] = true
		}
		if inBounds {
			eligible[event.ROWID] = true
		}
		group = append(group, event)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	if err := flush(); err != nil {
		return err
	}
	for _, count := range dropped {
		summary.TapbacksDropped += count
	}
	if summary.TapbacksDropped > 0 {
		c.logger.Warn("skipped iMessage tapbacks", "count", summary.TapbacksDropped, "reasons", dropped)
	}
	return nil
}
