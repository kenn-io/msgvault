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
	"maps"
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

func tapbackValue(code int64, emoji string) (string, string) {
	if code >= 3000 {
		code -= 1000
	}
	switch code {
	case 2000, 2001, 2002, 2003, 2004, 2005:
		return "tapback", []string{"love", "like", "dislike", "laugh", "emphasis", "question"}[code-2000]
	case 2006:
		return "emoji", emoji
	case 2007:
		return "sticker", "sticker"
	}
	return "", ""
}

// appliedTapback stores hashed source keys and the minimum event payload.
// An empty actor denotes the owner.
type appliedTapback struct {
	GUID  string  `json:"guid"`
	RowID int64   `json:"rowid"`
	Date  int64   `json:"date"`
	Actor *string `json:"actor"`
	Code  int64   `json:"code"`
	Emoji string  `json:"emoji,omitempty"`
}

const tapbackEvidenceVersion = 1

type tapbackEvidence struct {
	Version int              `json:"version"`
	Events  []appliedTapback `json:"events"`
	Owner   string           `json:"owner,omitempty"`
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

func foldTapback(state *store.ReactionRef, event appliedTapback, pid int64) *store.ReactionRef {
	kind, value := tapbackValue(event.Code, event.Emoji)
	if event.Code < 3000 {
		return &store.ReactionRef{ParticipantID: pid, Type: kind, Value: value, CreatedAt: appleTimestampToTime(event.Date)}
	}
	if state != nil && state.Type == kind && (value == "" || state.Value == value) {
		return nil
	}
	return state
}

func tapbackTarget(associated *string) string {
	if associated == nil {
		return ""
	}
	guid := *associated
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

// Read only the requested GUIDs, including targets older than the import cursor.
func (c *Client) tapbackRowIDs(ctx context.Context, targets []string) (map[string]int64, error) {
	args := make([]any, len(targets))
	for i, guid := range targets {
		args[i] = guid
	}
	in := strings.Repeat("?,", len(args)-1) + "?"
	rows, err := c.db.QueryContext(ctx, `SELECT guid, MIN(ROWID) FROM message WHERE guid IN (`+in+`) GROUP BY guid`, args...)
	if err != nil {
		return nil, fmt.Errorf("look up tapback targets: %w", err)
	}
	defer func() { _ = rows.Close() }()
	ids := make(map[string]int64, len(targets))
	for rows.Next() {
		var guid string
		var id int64
		if err := rows.Scan(&guid, &id); err != nil {
			return nil, err
		}
		ids[guid] = id
	}
	return ids, rows.Err()
}

func (c *Client) flushTapbacks(
	ctx context.Context, s *store.Store, sourceID int64, groups map[string][]messageRow,
	ownerID int64, phones, emails map[string]int64, summary *ImportSummary,
) error {
	resolve := func(msg messageRow) (string, int64, error) {
		if msg.IsFromMe != 0 {
			return "", ownerID, nil
		}
		if msg.HandleID == nil {
			return "", 0, nil
		}
		pid, err := c.resolveImportedParticipant(ctx, s, sourceID, *msg.HandleID, phones, emails, summary)
		return tapbackActor(*msg.HandleID), pid, err
	}
	for targets := range slices.Chunk(slices.Collect(maps.Keys(groups)), sqliteBindChunkSize) {
		rowIDs, err := c.tapbackRowIDs(ctx, targets)
		if err != nil {
			return err
		}
		keys := make([]string, 0, len(rowIDs))
		for _, id := range rowIDs {
			keys = append(keys, strconv.FormatInt(id, 10))
		}
		stored, err := s.StoredMessagesContext(ctx, sourceID, rawFormatIMessage, keys)
		if err != nil {
			return err
		}
		metadata, err := s.MessageMetadataBatch(ctx, sourceID, keys)
		if err != nil {
			return err
		}
		ids := make([]int64, 0, len(stored))
		for _, item := range stored {
			ids = append(ids, item.ID)
		}
		reactions, err := s.MessageReactionsBatchContext(ctx, ids)
		if err != nil {
			return err
		}
		for _, target := range targets {
			rowID := rowIDs[target]
			key := strconv.FormatInt(rowID, 10)
			item := stored[key]
			matched, err := checkArchivedMessageGUID(rowID, target, item.Raw)
			if err != nil {
				return err
			}
			if !matched {
				summary.TapbacksDropped += len(groups[target])
				continue
			}
			var data tapbackMetadata
			if raw := metadata[key].Metadata; raw.Valid {
				if err := json.Unmarshal([]byte(raw.String), &data); err != nil {
					return fmt.Errorf("decode message metadata: %w", err)
				}
			}
			if err := data.apply(ctx, s, item.ID, groups[target], reactions[item.ID], c.ownerHandle, resolve, summary); err != nil {
				return fmt.Errorf("apply tapbacks to message %d: %w", item.ID, err)
			}
			if c.attachmentQuery == "" {
				continue
			}
			for _, event := range groups[target] {
				// A resumed import may not have visited the target chat this run.
				if event.ChatROWID != nil {
					if _, err := c.chatParticipantCount(ctx, s, item.ConversationID, *event.ChatROWID); err != nil {
						return err
					}
				}
				if err := c.finishMessageAttachments(ctx, s, item.ID, &event, summary, true, false); err != nil {
					if fatal := fatalImportError(ctx, err); fatal != nil {
						return fatal
					}
				}
			}
		}
	}
	if summary.TapbacksDropped > 0 {
		c.logger.Warn("skipped iMessage tapbacks", "count", summary.TapbacksDropped)
	}
	return nil
}

type tapbackMetadata struct {
	Evidence *tapbackEvidence          `json:"imessage_tapback_events"`
	Other    map[string]jsontext.Value `json:",embed"`
}

func validTapbackHash(value string) bool {
	key, err := hex.DecodeString(value)
	return err == nil && len(key) == sha256.Size
}

func (e *tapbackEvidence) validate() error {
	if e.Version != tapbackEvidenceVersion {
		return fmt.Errorf("unsupported tapback evidence version %d", e.Version)
	}
	if e.Owner != "" && !validTapbackHash(e.Owner) {
		return errors.New("invalid tapback evidence owner")
	}
	for _, event := range e.Events {
		if !validTapbackHash(event.GUID) || event.RowID <= 0 || !isTapback(&event.Code) ||
			event.Actor == nil || (*event.Actor != "" && !validTapbackHash(*event.Actor)) ||
			(event.Code == 2006 && event.Emoji == "") {
			return errors.New("invalid tapback evidence event")
		}
	}
	return nil
}

// Retained events can refer to handles merged since the last import.
// Only an unambiguous address identifies a participant.
func tapbackAliases(ctx context.Context, s *store.Store, selected map[int64]bool, existing []store.ReactionRef) (map[string]int64, error) {
	ids := slices.Collect(maps.Keys(selected))
	for _, r := range existing {
		ids = append(ids, r.ParticipantID)
	}
	identities, err := s.GetParticipantIdentityContext(ctx, ids)
	if err != nil {
		return nil, err
	}
	aliases := map[string]int64{}
	add := func(handle string, id int64) {
		if handle == "" {
			return
		}
		key := tapbackActor(handle)
		if previous, ok := aliases[key]; ok && previous != id {
			id = 0
		}
		aliases[key] = id
	}
	for _, m := range identities.Members {
		add(m.Email, m.ParticipantID)
		add(m.Phone, m.ParticipantID)
	}
	for _, identifier := range identities.Identifiers {
		add(identifier.Value, identifier.ParticipantID)
	}
	return aliases, nil
}

// Keep the union of previously imported events and this run's selection.
// A bounded import can deliver an older add after a newer removal.
func (data *tapbackMetadata) apply(
	ctx context.Context, s *store.Store, messageID int64, events []messageRow, existing []store.ReactionRef,
	ownerHandle string, resolve func(messageRow) (string, int64, error), summary *ImportSummary,
) error {
	if data.Evidence == nil {
		data.Evidence = &tapbackEvidence{Version: tapbackEvidenceVersion}
	} else if err := data.Evidence.validate(); err != nil {
		return err
	}
	e := data.Evidence
	seen := make(map[string]bool, len(e.Events))
	for _, event := range e.Events {
		seen[event.GUID] = true
	}
	previous := len(e.Events)
	actors := map[string]int64{}
	selected := map[int64]bool{}
	for _, msg := range events {
		actor, pid, err := resolve(msg)
		if err != nil {
			return err
		}
		if pid == 0 {
			summary.TapbacksDropped++
			continue
		}
		actors[actor], selected[pid] = pid, true
		key := tapbackHash(msg.GUID)
		if !seen[key] {
			event := appliedTapback{GUID: key, RowID: msg.ROWID, Date: msg.Date, Actor: &actor, Code: *msg.AssocType}
			if msg.AssocEmoji != nil {
				event.Emoji = *msg.AssocEmoji
			}
			e.Events = append(e.Events, event)
			seen[key] = true
		}
	}
	if len(selected) == 0 {
		return nil
	}

	owner := e.Owner
	ownerID := actors[""]
	if ownerID != 0 {
		owner = tapbackActor(cmp.Or(ownerHandle, defaultOwnerEmail))
	}
	retained := e.Events[:previous]
	var oldState *store.ReactionRef
	ownerChanged := owner != e.Owner && e.Owner != ""
	needsAlias := slices.ContainsFunc(retained, func(event appliedTapback) bool {
		return *event.Actor != "" && actors[*event.Actor] == 0
	})
	if ownerChanged || needsAlias {
		aliases, err := tapbackAliases(ctx, s, selected, existing)
		if err != nil {
			return err
		}
		oldOwner := aliases[e.Owner]
		for _, event := range e.Events {
			actor := *event.Actor
			if actor == "" {
				continue
			}
			if pid := aliases[actor]; selected[pid] {
				actors[actor] = pid
			}
			// Never remove a peer's reaction when the owner address changes.
			if aliases[actor] == oldOwner || actors[actor] == oldOwner {
				oldOwner = 0
			}
		}
		if ownerChanged && oldOwner != 0 && oldOwner != ownerID {
			for _, event := range retained {
				if *event.Actor == "" {
					oldState = foldTapback(oldState, event, oldOwner)
				}
			}
		}
	}
	desired, changed := e.replay(s, actors, existing, oldState)
	if !changed && previous == len(e.Events) && owner == e.Owner {
		return nil
	}
	e.Owner = owner
	encoded, err := json.Marshal(data, json.Deterministic(true))
	if err != nil {
		return err
	}
	metadata := sql.NullString{String: string(encoded), Valid: true}
	if !changed {
		return s.SetMessageMetadataContext(ctx, messageID, metadata)
	}
	return s.ReplaceReactionsAndMetadataContext(ctx, messageID, desired, metadata)
}

func (e *tapbackEvidence) replay(s *store.Store, actors map[string]int64, existing []store.ReactionRef, oldState *store.ReactionRef) ([]store.ReactionRef, bool) {
	slices.SortFunc(e.Events, func(a, b appliedTapback) int {
		return cmp.Or(appleTimestampToTime(a.Date).Compare(appleTimestampToTime(b.Date)), cmp.Compare(a.RowID, b.RowID))
	})
	states := map[int64]*store.ReactionRef{}
	latest := map[int64]time.Time{}
	for _, event := range e.Events {
		if pid := actors[*event.Actor]; pid != 0 {
			latest[pid] = appleTimestampToTime(event.Date)
			states[pid] = foldTapback(states[pid], event, pid)
		}
	}
	desired := make([]store.ReactionRef, 0, len(existing))
	changed := false
	for _, reaction := range existing {
		pid := reaction.ParticipantID
		if oldState != nil && s.ReactionMatches(reaction, *oldState) {
			changed = true
			continue
		}
		if last, affected := latest[pid]; !affected || reaction.CreatedAt.After(last) {
			desired = append(desired, reaction)
			delete(states, pid)
		} else if state := states[pid]; state == nil || !s.ReactionMatches(reaction, *state) {
			changed = true
		}
	}
	for _, reaction := range states {
		if reaction != nil {
			desired = append(desired, *reaction)
		}
	}
	return desired, changed || len(desired) != len(existing)
}
