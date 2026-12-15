package imessage

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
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

// appliedTapback stores hashed source keys and the minimum event payload.
// An empty actor denotes the owner.
type appliedTapback struct {
	GUID  string `json:"guid"`
	RowID int64  `json:"rowid"`
	Date  int64  `json:"date"`
	Actor string `json:"actor"`
	Code  int64  `json:"code"`
	Emoji string `json:"emoji,omitempty"`
}

const tapbackMetadataKey = "imessage_tapback_events"
const tapbackEvidenceVersion = 1

type tapbackEvidence struct {
	Version int              `json:"version"`
	Events  []appliedTapback `json:"events"`
}

func tapbackHash(value string) string {
	digest := sha256.Sum256([]byte(value))
	return hex.EncodeToString(digest[:])
}

func tapbackActor(handle string) string {
	phone, email, name := resolveHandle(handle)
	identity := "name:" + name
	if phone != "" {
		identity = "phone:" + phone
	} else if email != "" {
		identity = "email:" + email
	}
	return tapbackHash(identity)
}

func sameReactions(a, b []store.ReactionRef, postgres bool) bool {
	if len(a) != len(b) {
		return false
	}
	for _, x := range a {
		if !slices.ContainsFunc(b, func(y store.ReactionRef) bool {
			created := y.CreatedAt
			if postgres {
				created = created.Truncate(time.Microsecond)
			}
			return x.ParticipantID == y.ParticipantID && x.Type == y.Type && x.Value == y.Value && x.CreatedAt.Equal(created)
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
func (c *Client) flushTapbacks(ctx context.Context, s *store.Store, sourceID int64, selected []messageRow, ownerID int64, phones, emails map[string]int64, summary *ImportSummary) error {
	groups := map[string][]messageRow{}
	for _, event := range selected {
		if event.AssocGUID == nil || tapbackTarget(*event.AssocGUID) == "" {
			summary.TapbacksDropped++
			continue
		}
		target := tapbackTarget(*event.AssocGUID)
		groups[target] = append(groups[target], event)
	}
	for target, events := range groups {
		var rowID int64
		err := c.db.QueryRowContext(ctx, `SELECT ROWID FROM message WHERE guid = ? ORDER BY ROWID LIMIT 1`, target).Scan(&rowID)
		if errors.Is(err, sql.ErrNoRows) {
			summary.TapbacksDropped += len(events)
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
			summary.TapbacksDropped += len(events)
			continue
		}
		matched, err := checkArchivedMessageGUID(rowID, target, item.Raw)
		if err != nil {
			return err
		}
		if !matched {
			summary.TapbacksDropped += len(events)
			continue
		}
		metadata, err := s.GetMessageMetadataContext(ctx, item.ID)
		if err != nil {
			return err
		}
		fields := map[string]jsontext.Value{}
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
			var envelope struct {
				Events []map[string]jsontext.Value `json:"events"`
			}
			if err := json.Unmarshal(raw, &envelope); err != nil || len(envelope.Events) != len(evidence.Events) {
				return errors.New("invalid tapback evidence events")
			}
			for i, event := range evidence.Events {
				actor, present := envelope.Events[i]["actor"]
				key, keyErr := hex.DecodeString(event.GUID)
				if !present || string(actor) == "null" || keyErr != nil || len(key) != sha256.Size || event.RowID <= 0 || !isTapback(&event.Code) {
					return errors.New("invalid tapback evidence event")
				}
				if event.Actor != "" {
					key, err := hex.DecodeString(event.Actor)
					if err != nil || len(key) != sha256.Size {
						return errors.New("invalid tapback evidence actor")
					}
				}
				if event.Code == 2006 && event.Emoji == "" {
					return errors.New("invalid tapback evidence emoji")
				}
			}
		}
		applied := evidence.Events
		previousEvents := slices.Clone(applied)
		changedEvidence := false
		seen := map[string]bool{}
		for _, event := range applied {
			seen[event.GUID] = true
		}
		affected := map[string]int64{} // source actor -> resolved participant
		for _, event := range events {
			kind, _, valid := tapbackValue(*event.AssocType, event.AssocEmoji)
			if !valid && (*event.AssocType < 3000 || kind != "emoji") {
				summary.TapbacksDropped++
				continue
			}
			actor, pid := "", ownerID
			if event.IsFromMe == 0 {
				if event.HandleID == nil {
					summary.TapbacksDropped++
					continue
				}
				actor = tapbackActor(*event.HandleID)
				pid, err = c.resolveImportedParticipant(ctx, s, sourceID, *event.HandleID, phones, emails, summary)
				if err != nil {
					return err
				}
			}
			if pid == 0 {
				summary.TapbacksDropped++
				continue
			}
			affected[actor] = pid
			eventKey := tapbackHash(event.GUID)
			if !seen[eventKey] {
				entry := appliedTapback{GUID: eventKey, RowID: event.ROWID, Date: event.Date, Actor: actor, Code: *event.AssocType}
				if event.AssocEmoji != nil {
					entry.Emoji = *event.AssocEmoji
				}
				applied = append(applied, entry)
				changedEvidence = true
				seen[eventKey] = true
			}
		}
		retainedPeers := map[int64]bool{}
		// Resolve retained actors through their source rows, never through archive
		// participant IDs. Merges can make different handles the same sender.
		for _, event := range applied {
			if event.Actor == "" {
				continue
			}
			if _, ok := affected[event.Actor]; ok {
				continue
			}
			var guid, handle string
			var associated sql.NullString
			var fromMe int
			var code, date int64
			err := c.db.QueryRowContext(ctx, `SELECT m.guid, COALESCE(h.id, ''), m.associated_message_guid, m.is_from_me, m.associated_message_type, m.date
				FROM message m LEFT JOIN handle h ON h.ROWID = m.handle_id WHERE m.ROWID = ?`, event.RowID).Scan(&guid, &handle, &associated, &fromMe, &code, &date)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return err
			}
			if fromMe != 0 || tapbackHash(guid) != event.GUID || tapbackActor(handle) != event.Actor || !associated.Valid || tapbackTarget(associated.String) != target || code != event.Code || date != event.Date {
				continue
			}
			pid, err := c.resolveImportedParticipant(ctx, s, sourceID, handle, phones, emails, summary)
			if err != nil {
				return err
			}
			if pid != 0 {
				retainedPeers[pid] = true
				// Only replay other handles when they resolve to a selected sender.
				for _, selectedPID := range affected {
					if selectedPID == pid {
						affected[event.Actor] = pid
						break
					}
				}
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
		// Older imports attributed owner events to the fixed fallback identity.
		// Remove only a reaction that exactly matches the previously projected
		// owner evidence, and never one also attributed to a selected peer.
		var oldOwner int64
		if _, ownerSelected := affected[""]; ownerSelected && c.ownerHandle != "" {
			oldOwner, err = s.EmailParticipantContext(ctx, "me@imessage.local")
			if err != nil {
				return err
			}
			if retainedPeers[oldOwner] {
				oldOwner = 0
			}
			for actor, pid := range affected {
				if actor != "" && pid == oldOwner {
					oldOwner = 0
				}
			}
		}
		var oldState *store.ReactionRef
		slices.SortFunc(previousEvents, func(a, b appliedTapback) int {
			at, bt := appleTimestampToTime(a.Date), appleTimestampToTime(b.Date)
			if at.Before(bt) {
				return -1
			}
			if at.After(bt) {
				return 1
			}
			return cmp.Compare(a.RowID, b.RowID)
		})
		for _, event := range previousEvents {
			if event.Actor != "" {
				continue
			}
			if oldOwner != 0 {
				var guid string
				var assoc, emoji sql.NullString
				emojiColumn := "NULL"
				if c.messageColumns["associated_message_emoji"] {
					emojiColumn = "associated_message_emoji"
				}
				var code, date int64
				var fromMe int
				err := c.db.QueryRowContext(ctx, `SELECT guid, associated_message_guid, associated_message_type, date, is_from_me, `+emojiColumn+` FROM message WHERE ROWID = ?`, event.RowID).Scan(&guid, &assoc, &code, &date, &fromMe, &emoji)
				if errors.Is(err, sql.ErrNoRows) {
					oldOwner = 0
				} else if err != nil {
					return err
				} else if fromMe == 0 || tapbackHash(guid) != event.GUID || !assoc.Valid || tapbackTarget(assoc.String) != target || code != event.Code || date != event.Date || emoji.String != event.Emoji {
					oldOwner = 0
				}
			}
			var emoji *string
			if event.Emoji != "" {
				emoji = &event.Emoji
			}
			kind, value, _ := tapbackValue(event.Code, emoji)
			if event.Code >= 3000 {
				if oldState != nil && oldState.Type == kind && (value == "" || oldState.Value == value) {
					oldState = nil
				}
			} else {
				oldState = &store.ReactionRef{ParticipantID: oldOwner, Type: kind, Value: value, CreatedAt: appleTimestampToTime(event.Date)}
			}
		}
		desired := make([]store.ReactionRef, 0, len(existing[item.ID])+len(states))
		for _, reaction := range existing[item.ID] {
			if oldOwner != 0 && oldOwner != ownerID && oldState != nil && sameReactions([]store.ReactionRef{reaction}, []store.ReactionRef{*oldState}, s.IsPostgreSQL()) {
				continue
			}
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
		reactionsChanged := !sameReactions(existing[item.ID], desired, s.IsPostgreSQL())
		if !changedEvidence && !reactionsChanged {
			continue
		}
		evidence.Events = applied
		raw, err := json.Marshal(evidence)
		if err != nil {
			return err
		}
		fields[tapbackMetadataKey] = raw
		encoded, err := json.Marshal(fields, json.Deterministic(true))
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
	if summary.TapbacksDropped > 0 {
		c.logger.Warn("skipped iMessage tapbacks", "count", summary.TapbacksDropped)
	}
	return nil
}
