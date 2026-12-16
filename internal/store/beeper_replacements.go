package store

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
)

const conversationGroupingRevisionKey = "conversation_grouping_revision"

// ConversationGroupingRevision reads the navigation revision from a live
// SQLite archive or the cache builder's pinned SQLite snapshot.
func ConversationGroupingRevision(ctx context.Context, q contextRowQuerier) (int64, error) {
	return readArchiveMetadataRevisionContext(ctx, q, conversationGroupingRevisionKey, "conversation grouping")
}

// BeeperReplacementPair names archive conversation IDs, never provider keys.
type BeeperReplacementPair struct{ OldID, NewID int64 }

type BeeperReplacementRequest struct {
	SourceID    int64
	Pairs       []BeeperReplacementPair
	Undo, Apply bool
}

func (req BeeperReplacementRequest) Validate() error {
	if req.SourceID <= 0 {
		return errors.New("a positive --source-id is required")
	}
	if len(req.Pairs) == 0 && (req.Undo || req.Apply) {
		return errors.New("--undo and --yes require --pair")
	}
	return nil
}

type BeeperReplacementRoom struct {
	ID                     int64  `json:"id"`
	RoomKey                string `json:"room_key"`
	OriginalConversationID string `json:"original_conversation_id,omitempty"`
	Messages               int64  `json:"messages"`
}

type BeeperReplacementRow struct {
	Old           BeeperReplacementRoom `json:"old"`
	New           BeeperReplacementRoom `json:"new"`
	TerminalID    int64                 `json:"terminal_id"`
	GroupMessages int64                 `json:"group_messages"`
}

type BeeperReplacementReport struct {
	SourceID     int64                  `json:"source_id"`
	Operation    string                 `json:"operation"`
	State        string                 `json:"state"`
	Pairs        []BeeperReplacementRow `json:"pairs"`
	Conflicts    []string               `json:"conflicts"`
	CopiesHidden int64                  `json:"copies_hidden"`
}

// BeeperReplacementsContext lists direct links or previews/applies a whole batch.
// In particular, even a rejected preview takes no execution or writer lock.
func (s *Store) BeeperReplacementsContext(ctx context.Context, req BeeperReplacementRequest) (report BeeperReplacementReport, retErr error) {
	if err := req.Validate(); err != nil {
		return report, err
	}
	report.SourceID = req.SourceID
	report.Operation = "link"
	if req.Undo {
		report.Operation = "undo"
	}
	if len(req.Pairs) == 0 {
		report.Operation = "list"
	}
	if !req.Apply {
		err := s.withReadSnapshotContext(ctx, func(tx *loggedTx) error { return s.beeperReplacementsTx(ctx, tx, req, &report) })
		return report, err
	}
	// As in merge-account, refuse running rows without recovering abandoned runs.
	lock, err := s.acquireSyncExecutionLock(ctx, req.SourceID)
	if err != nil {
		if errors.Is(err, ErrSyncAlreadyActive) {
			return report, errors.Join(ErrSyncAlreadyRunning, err)
		}
		return report, err
	}
	defer func() { retErr = errors.Join(retErr, s.abandonSyncExecutionLock(req.SourceID, lock)) }()
	// Cache readers and publishers hold the shared fence while checking
	// navigation keys. Keep the link write and its revision inside it.
	if !s.IsPostgreSQL() {
		release, err := s.AcquireSQLiteConversationPolicyFence(ctx, ConversationPolicyExclusive)
		if err != nil {
			return report, err
		}
		defer release()
	}
	err = s.runMaintenance(ctx, func(ctx context.Context, tx *loggedTx) error {
		if err := lockSourceMaintenance(ctx, tx); err != nil {
			return err
		}
		if err := s.lockSyncSourceTx(ctx, tx, req.SourceID); err != nil {
			return err
		}
		return s.beeperReplacementsTx(ctx, tx, req, &report)
	})
	if err == nil && report.State == "preview" {
		report.State = "applied"
		if req.Undo {
			report.State = "undone"
		}
	}
	return report, err
}

func (s *Store) beeperReplacementsTx(ctx context.Context, tx *loggedTx, req BeeperReplacementRequest, report *BeeperReplacementReport) error {
	src, err := scanSource(tx.QueryRowContext(ctx, `SELECT `+sourceCatalogColumns+` FROM sources WHERE id = ?`, req.SourceID))
	if err != nil {
		return fmt.Errorf("read source %d: %w", req.SourceID, err)
	}
	if src.SourceType != "beeper" {
		return fmt.Errorf("%w: expected a Beeper source", ErrSourceSettingsInvalid)
	}
	if src.MergedIntoSourceID != 0 {
		return ErrSourceRetired
	}
	if len(req.Pairs) > 0 {
		running, err := sourceSyncBusy(ctx, tx, req.SourceID)
		if err != nil {
			return err
		}
		if running {
			return ErrSyncAlreadyRunning
		}
	}
	rooms, stored, previous, err := readReplacementRooms(ctx, tx, req)
	if err != nil {
		return err
	}
	links, ends, err := planReplacements(req, report, rooms, stored)
	if err != nil || !req.Apply || report.State == "unchanged" {
		return err
	}
	for id := range stored {
		if links[id] == 0 {
			if _, err := tx.ExecContext(ctx, `DELETE FROM conversation_replacements WHERE conversation_id=?`, id); err != nil {
				return err
			}
		}
	}
	for id, next := range links {
		if previous[id] == ends[id] {
			continue
		}
		if _, err := tx.ExecContext(ctx, `
			INSERT INTO conversation_replacements(conversation_id, replacement_id, terminal_id)
			VALUES(?,?,?) ON CONFLICT(conversation_id) DO UPDATE SET terminal_id=excluded.terminal_id`, id, next, ends[id]); err != nil {
			return err
		}
	}
	// Old Explore anchors may no longer belong to their cached conversation.
	// Invalidate navigation without changing room policy or message facts.
	_, err = tx.ExecContext(ctx, `INSERT INTO archive_metadata(key,value) VALUES (?,'1')
		ON CONFLICT(key) DO UPDATE SET value=CAST(CAST(archive_metadata.value AS BIGINT)+1 AS TEXT)`, conversationGroupingRevisionKey)
	return err
}

func readReplacementRooms(ctx context.Context, tx *loggedTx, req BeeperReplacementRequest) (
	map[int64]BeeperReplacementRoom, map[int64]int64, map[int64]int64, error,
) {
	// A batch can only change components containing one of its endpoints.
	// Avoid counting every unrelated room's messages on each preview.
	scope := `r.conversation_id IS NOT NULL OR EXISTS (SELECT 1 FROM conversation_replacements cr WHERE cr.terminal_id=c.id)`
	args := []any{req.SourceID}
	if len(req.Pairs) > 0 {
		for _, pair := range req.Pairs {
			args = append(args, pair.OldID, pair.NewID)
		}
		scope = "c.id IN (" + conversationRoomIDsSQL(ConversationGroupSQL("requested.id"), placeholders(len(args)-1)) + " SELECT id FROM room_ids)"
	}
	rows, err := tx.QueryContext(ctx, `
		SELECT c.id, COALESCE(c.source_conversation_id,''), COALESCE(sm.original_conversation_id,''),
		       COALESCE(r.replacement_id,0), COALESCE(r.terminal_id,0),
		       (SELECT COUNT(*) FROM messages m WHERE m.conversation_id=c.id AND `+LiveMessagesWhere("m", false)+`)
		FROM conversations c
		LEFT JOIN conversation_replacements r ON r.conversation_id=c.id
		LEFT JOIN source_merge_conversations sm ON sm.conversation_id=c.id
		WHERE c.source_id=? AND (`+scope+`)`, args...)
	if err != nil {
		return nil, nil, nil, err
	}
	defer func() { _ = rows.Close() }()
	rooms := map[int64]BeeperReplacementRoom{}
	stored, previous := map[int64]int64{}, map[int64]int64{}
	for rows.Next() {
		var room BeeperReplacementRoom
		var next, end int64
		if err := rows.Scan(&room.ID, &room.RoomKey, &room.OriginalConversationID, &next, &end, &room.Messages); err != nil {
			return nil, nil, nil, err
		}
		rooms[room.ID] = room
		if next != 0 {
			stored[room.ID], previous[room.ID] = next, end
		}
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, nil, nil, err
	}
	return rooms, stored, previous, nil
}

func planReplacements(
	req BeeperReplacementRequest, report *BeeperReplacementReport,
	rooms map[int64]BeeperReplacementRoom, stored map[int64]int64,
) (map[int64]int64, map[int64]int64, error) {
	if report.Operation == "list" {
		for _, id := range slices.Sorted(maps.Keys(stored)) {
			req.Pairs = append(req.Pairs, BeeperReplacementPair{id, stored[id]})
		}
	}
	links := maps.Clone(stored)
	seen := map[BeeperReplacementPair]bool{}
	for _, p := range req.Pairs {
		if seen[p] {
			continue
		}
		seen[p] = true
		old, next := rooms[p.OldID], rooms[p.NewID]
		old.ID, next.ID = p.OldID, p.NewID
		report.Pairs = append(report.Pairs, BeeperReplacementRow{Old: old, New: next})
		var conflict string
		switch {
		case rooms[p.OldID].ID == 0 || rooms[p.NewID].ID == 0:
			conflict = "both rooms must belong to this source"
		case p.OldID == p.NewID:
			conflict = "cannot replace a room with itself"
		case req.Undo && links[p.OldID] != p.NewID:
			conflict = "no such direct link"
		case req.Undo:
			delete(links, p.OldID)
		case links[p.OldID] != 0 && links[p.OldID] != p.NewID:
			conflict = fmt.Sprintf("already points to %d", links[p.OldID])
		default:
			links[p.OldID] = p.NewID
		}
		if conflict != "" {
			report.Conflicts = append(report.Conflicts, fmt.Sprintf("%d=%d: %s", p.OldID, p.NewID, conflict))
		}
	}
	ends, cycles := replacementTerminals(links)
	report.Conflicts = append(report.Conflicts, cycles...)
	if len(report.Conflicts) > 0 {
		report.State = "conflicts"
		return nil, nil, errors.New("conflicting Beeper replacements")
	}
	counts := map[int64]int64{}
	for id, end := range ends {
		counts[end] += rooms[id].Messages
	}
	for i, row := range report.Pairs {
		end := ends[row.Old.ID]
		if end == 0 {
			end = row.Old.ID
		}
		report.Pairs[i].TerminalID = end
		report.Pairs[i].GroupMessages = counts[end] + rooms[end].Messages
	}
	switch {
	case len(report.Pairs) == 0:
		report.State = "empty"
	case report.Operation == "list":
		report.State = "listed"
	case maps.Equal(links, stored):
		report.State = "unchanged"
	default:
		report.State = "preview"
	}
	return links, ends, nil
}

// Walk each edge once. A zero terminal marks a path currently being visited.
func replacementTerminals(links map[int64]int64) (map[int64]int64, []string) {
	ends := make(map[int64]int64, len(links))
	var conflicts []string
	for _, start := range slices.Sorted(maps.Keys(links)) {
		var path []int64
		id := start
		for links[id] != 0 {
			if end, ok := ends[id]; ok {
				if end == 0 {
					conflicts = append(conflicts, fmt.Sprintf("cycle at conversation %d", id))
					end = -1
				}
				id = end
				break
			}
			path = append(path, id)
			ends[id] = 0
			id = links[id]
		}
		for _, member := range path {
			ends[member] = id
		}
	}
	return ends, conflicts
}
