package imessage

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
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

// appliedTapback stores source keys and the minimum payload needed to replay an
// event even after its message row disappears from chat.db. Actor is a handle
// ROWID (zero denotes the owner), never an archive participant ID.
type appliedTapback struct {
	GUID  string `json:"guid"`
	RowID int64  `json:"rowid"`
	Date  int64  `json:"date"`
	Actor int64  `json:"actor"`
	Code  int64  `json:"code"`
	Emoji string `json:"emoji,omitempty"`
}

const tapbackMetadataKey = "imessage_tapback_events"
const tapbackEvidenceVersion = 1

type tapbackEvidence struct {
	Version int              `json:"version"`
	Events  []appliedTapback `json:"events"`
}

type tapbackRow struct {
	AssocGUID, AssocEmoji, HandleID *string
	AssocType, HandleROWID          *int64
	ROWID, Date                     int64
	GUID                            string
	IsFromMe                        int
}

func slimTapback(row messageRow) tapbackRow {
	return tapbackRow{
		AssocGUID: row.AssocGUID, AssocEmoji: row.AssocEmoji, HandleID: row.HandleID,
		AssocType: row.AssocType, HandleROWID: row.HandleROWID, ROWID: row.ROWID,
		Date: row.Date, GUID: row.GUID, IsFromMe: row.IsFromMe,
	}
}

func sameReactions(a, b []store.ReactionRef) bool {
	if len(a) != len(b) {
		return false
	}
	for _, x := range a {
		if !slices.ContainsFunc(b, func(y store.ReactionRef) bool {
			return x.ParticipantID == y.ParticipantID && x.Type == y.Type && x.Value == y.Value && x.CreatedAt.Equal(y.CreatedAt)
		}) {
			return false
		}
	}
	return true
}

func tapbackTarget(guid string) string {
	if strings.HasPrefix(guid, "bp:") {
		return guid[3:]
	}
	if strings.HasPrefix(guid, "p:") {
		if i := strings.IndexByte(guid, '/'); i > 2 {
			if _, err := strconv.ParseUint(guid[2:i], 10, 64); err == nil {
				return guid[i+1:]
			}
		}
	}
	return guid
}

// flushTapbacks merges only events selected by this run with previously applied
// evidence, then projects each affected sender's complete ordered history.
func (c *Client) flushTapbacks(ctx context.Context, s *store.Store, sourceID int64, selected []tapbackRow, ownerID int64, phones, emails map[string]int64, summary *ImportSummary) error {
	groups := map[string][]tapbackRow{}
	dropped := map[string]int{}
	for _, event := range selected {
		if event.AssocGUID == nil || tapbackTarget(*event.AssocGUID) == "" {
			dropped["missing target GUID"]++
			continue
		}
		target := tapbackTarget(*event.AssocGUID)
		groups[target] = append(groups[target], event)
	}
	for target, events := range groups {
		var rowID int64
		err := c.db.QueryRowContext(ctx, `SELECT ROWID FROM message WHERE guid = ? ORDER BY ROWID LIMIT 1`, target).Scan(&rowID)
		if errors.Is(err, sql.ErrNoRows) {
			dropped["target unavailable"] += len(events)
			continue
		}
		if err != nil {
			return err
		}
		sourceKey := strconv.FormatInt(rowID, 10)
		items, err := s.StoredMessagesContext(ctx, sourceID, rawFormatIMessage, []string{sourceKey})
		if err != nil {
			return err
		}
		item, ok := items[sourceKey]
		if !ok {
			dropped["target unavailable"] += len(events)
			continue
		}
		matched, err := checkArchivedMessageGUID(rowID, target, item.Raw)
		if err != nil {
			return err
		}
		if !matched {
			dropped["target unavailable"] += len(events)
			continue
		}
		metadata, err := s.GetMessageMetadataContext(ctx, item.ID)
		if err != nil {
			return err
		}
		fields := map[string]json.RawMessage{}
		if metadata.Valid {
			if err := json.Unmarshal([]byte(metadata.String), &fields); err != nil {
				return fmt.Errorf("decode message metadata: %w", err)
			}
		}
		evidence := tapbackEvidence{Version: tapbackEvidenceVersion}
		if raw := fields[tapbackMetadataKey]; len(raw) > 0 {
			evidence = tapbackEvidence{}
			if err := json.Unmarshal(raw, &evidence); err != nil {
				return fmt.Errorf("decode tapback evidence: %w", err)
			}
			if evidence.Version != tapbackEvidenceVersion {
				return fmt.Errorf("unsupported tapback evidence version %d", evidence.Version)
			}
		}
		applied := evidence.Events
		changedEvidence := false
		seen := map[string]bool{}
		for _, event := range applied {
			seen[event.GUID] = true
		}
		affected := map[int64]int64{} // source actor -> resolved participant
		for _, event := range events {
			kind, _, valid := tapbackValue(*event.AssocType, event.AssocEmoji)
			if !valid && (*event.AssocType < 3000 || kind != "emoji") {
				dropped["missing emoji"]++
				continue
			}
			actor, pid := int64(0), ownerID
			if event.IsFromMe == 0 {
				if event.HandleROWID == nil || event.HandleID == nil {
					dropped["unresolvable sender"]++
					continue
				}
				actor = *event.HandleROWID
				pid, err = c.resolveImportedParticipant(ctx, s, sourceID, *event.HandleID, phones, emails, summary)
				if err != nil {
					return err
				}
			}
			if pid == 0 {
				dropped["unresolvable sender"]++
				continue
			}
			affected[actor] = pid
			if !seen[event.GUID] {
				entry := appliedTapback{GUID: event.GUID, RowID: event.ROWID, Date: event.Date, Actor: actor, Code: *event.AssocType}
				if event.AssocEmoji != nil {
					entry.Emoji = *event.AssocEmoji
				}
				applied = append(applied, entry)
				changedEvidence = true
				seen[event.GUID] = true
			}
		}
		if len(affected) == 0 {
			continue
		}
		slices.SortFunc(applied, func(a, b appliedTapback) int {
			at, bt := appleTimestampToTime(a.Date), appleTimestampToTime(b.Date)
			if at.Before(bt) {
				return -1
			}
			if at.After(bt) {
				return 1
			}
			return cmp.Compare(a.RowID, b.RowID)
		})
		existing, err := s.MessageReactionsBatchContext(ctx, []int64{item.ID})
		if err != nil {
			return err
		}
		states := map[int64]*store.ReactionRef{}
		latest := map[int64]time.Time{}
		for _, event := range applied {
			pid, ok := affected[event.Actor]
			if !ok {
				continue
			}
			var emoji *string
			if event.Emoji != "" {
				emoji = &event.Emoji
			}
			kind, value, _ := tapbackValue(event.Code, emoji)
			latest[pid] = appleTimestampToTime(event.Date)
			if event.Code >= 3000 {
				if r := states[pid]; r != nil && r.Type == kind && (value == "" || r.Value == value) {
					delete(states, pid)
				}
			} else {
				states[pid] = &store.ReactionRef{ParticipantID: pid, Type: kind, Value: value, CreatedAt: appleTimestampToTime(event.Date)}
			}
		}
		desired := make([]store.ReactionRef, 0, len(existing[item.ID])+len(states))
		for _, reaction := range existing[item.ID] {
			changed := false
			for _, pid := range affected {
				if reaction.ParticipantID == pid {
					changed = true
					break
				}
			}
			if !changed || reaction.CreatedAt.After(latest[reaction.ParticipantID]) {
				desired = append(desired, reaction)
				if changed {
					delete(states, reaction.ParticipantID)
				}
			}
		}
		for _, reaction := range states {
			desired = append(desired, *reaction)
		}
		reactionsChanged := !sameReactions(existing[item.ID], desired)
		if !changedEvidence && !reactionsChanged {
			continue
		}
		evidence.Events = applied
		raw, err := json.Marshal(evidence)
		if err != nil {
			return err
		}
		fields[tapbackMetadataKey] = raw
		encoded, err := json.Marshal(fields)
		if err != nil {
			return err
		}
		newMetadata := sql.NullString{String: string(encoded), Valid: true}
		if reactionsChanged {
			err = s.ReplaceReactionsAndMetadataContext(ctx, item.ID, desired, newMetadata)
		} else {
			err = s.SetMessageMetadataContext(ctx, item.ID, newMetadata)
		}
		if err != nil {
			return fmt.Errorf("save tapback projection: %w", err)
		}
	}
	for _, count := range dropped {
		summary.TapbacksDropped += count
	}
	if summary.TapbacksDropped > 0 {
		c.logger.Warn("skipped iMessage tapbacks", "count", summary.TapbacksDropped, "reasons", dropped)
	}
	return nil
}
