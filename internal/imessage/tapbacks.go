package imessage

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"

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

func tapbackTarget(guid string) string {
	if strings.HasPrefix(guid, "bp:") {
		return strings.TrimPrefix(guid, "bp:")
	}
	if strings.HasPrefix(guid, "p:") {
		prefix, rest, ok := strings.Cut(guid[2:], "/")
		if ok && prefix != "" && strings.Trim(prefix, "0123456789") == "" {
			return rest
		}
	}
	return guid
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

func (c *Client) flushTapbacks(ctx context.Context, s *store.Store, sourceID int64, events []messageRow, ownerID int64, phones, emails map[string]int64, summary *ImportSummary) error {
	groups := make(map[string][]messageRow)
	dropped := 0
	for _, event := range events {
		if event.AssocGUID == nil || tapbackTarget(*event.AssocGUID) == "" {
			dropped++
			continue
		}
		target := tapbackTarget(*event.AssocGUID)
		groups[target] = append(groups[target], event)
	}
	guids := make([]string, 0, len(groups))
	for guid := range groups {
		guids = append(guids, guid)
	}
	rowIDs := make(map[string]int64)
	counts := make(map[string]int)
	for start := 0; start < len(guids); start += sqliteBindChunkSize {
		chunk := guids[start:min(start+sqliteBindChunkSize, len(guids))]
		args := make([]any, len(chunk))
		for i, guid := range chunk {
			args[i] = guid
		}
		rows, err := c.db.QueryContext(ctx, `SELECT guid, ROWID FROM message WHERE guid IN (`+strings.TrimSuffix(strings.Repeat("?,", len(chunk)), ",")+`) ORDER BY ROWID`, args...)
		if err != nil {
			return fmt.Errorf("lookup tapback targets: %w", err)
		}
		for rows.Next() {
			var guid string
			var id int64
			if err := rows.Scan(&guid, &id); err != nil {
				_ = rows.Close()
				return err
			}
			counts[guid]++
			if counts[guid] == 1 {
				rowIDs[guid] = id
			} else {
				rowIDs[guid] = 0
			}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return err
		}
	}
	ids := make([]string, 0, len(rowIDs))
	for _, id := range rowIDs {
		if id != 0 {
			ids = append(ids, strconv.FormatInt(id, 10))
		}
	}
	stored, err := s.StoredMessagesContext(ctx, sourceID, rawFormatIMessage, ids)
	if err != nil {
		return err
	}
	targetIDs := make([]int64, 0, len(stored))
	for guid, id := range rowIDs {
		if id == 0 {
			continue
		}
		item, ok := stored[strconv.FormatInt(id, 10)]
		if !ok {
			continue
		}
		matched, err := checkArchivedMessageGUID(id, guid, item.Raw)
		if err != nil {
			return err
		}
		if !matched {
			continue
		}
		targetIDs = append(targetIDs, item.ID)
	}
	existing, err := s.MessageReactionsBatchContext(ctx, targetIDs)
	if err != nil {
		return err
	}
	for guid, group := range groups {
		id := rowIDs[guid]
		item, ok := stored[strconv.FormatInt(id, 10)]
		if !ok || id == 0 {
			dropped += len(group)
			continue
		}
		matched, err := checkArchivedMessageGUID(id, guid, item.Raw)
		if err != nil {
			return err
		}
		if !matched {
			dropped += len(group)
			continue
		}
		slices.SortFunc(group, func(a, b messageRow) int {
			ta, tb := appleTimestampToTime(a.Date), appleTimestampToTime(b.Date)
			if ta.Before(tb) {
				return -1
			}
			if ta.After(tb) {
				return 1
			}
			if a.ROWID < b.ROWID {
				return -1
			}
			if a.ROWID > b.ROWID {
				return 1
			}
			return 0
		})
		reactions := existing[item.ID]
		original := slices.Clone(reactions)
		for _, event := range group {
			kind, value, valid := tapbackValue(*event.AssocType, event.AssocEmoji)
			removal := *event.AssocType >= 3000
			if !valid && !(removal && kind == "emoji") {
				dropped++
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
				dropped++
				continue
			}
			at := appleTimestampToTime(event.Date)
			newer := false
			for _, r := range reactions {
				if r.ParticipantID == pid && (r.CreatedAt.After(at) || r.RemovedAt.After(at)) {
					newer = true
				}
			}
			if newer {
				continue
			}
			next := make([]store.ReactionRef, 0, len(reactions)+1)
			for _, r := range reactions {
				remove := r.ParticipantID == pid && (!removal || (r.Type == kind && (value == "" || r.Value == value)))
				if !remove {
					next = append(next, r)
				}
			}
			if !removal {
				next = append(next, store.ReactionRef{ParticipantID: pid, Type: kind, Value: value, CreatedAt: at})
			}
			reactions = next
		}
		same := func(a, b store.ReactionRef) bool {
			return a.ParticipantID == b.ParticipantID && a.Type == b.Type && a.Value == b.Value
		}
		var add, remove []store.ReactionRef
		for _, old := range original {
			if !slices.ContainsFunc(reactions, func(r store.ReactionRef) bool { return same(old, r) }) {
				remove = append(remove, old)
			}
		}
		for _, current := range reactions {
			idx := slices.IndexFunc(original, func(r store.ReactionRef) bool { return same(current, r) })
			if idx < 0 || !original[idx].CreatedAt.Equal(current.CreatedAt) || !original[idx].RemovedAt.Equal(current.RemovedAt) {
				add = append(add, current)
			}
		}
		if len(add) > 0 || len(remove) > 0 {
			if err := s.UpdateReactionsContext(ctx, item.ID, add, remove); err != nil {
				return fmt.Errorf("update tapback reactions: %w", err)
			}
		}
	}
	if dropped > 0 {
		c.logger.Info("skipped iMessage tapbacks", "count", dropped)
	}
	return nil
}
