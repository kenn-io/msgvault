package imessage

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/msgvault/internal/store"
)

// Read only the requested GUIDs, including targets older than the import cursor.
func (c *Client) messageRowIDs(ctx context.Context, targets []string) (map[string]int64, error) {
	args := make([]any, len(targets))
	for i, guid := range targets {
		args[i] = guid
	}
	in := strings.Repeat("?,", len(args)-1) + "?"
	rows, err := c.db.QueryContext(ctx, `SELECT guid, MIN(ROWID) FROM message WHERE guid IN (`+in+`) GROUP BY guid`, args...)
	if err != nil {
		return nil, fmt.Errorf("look up message GUIDs: %w", err)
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

func (c *Client) storedTargets(
	ctx context.Context, s *store.Store, sourceID int64, targets []string,
) (map[string]int64, []string, map[string]store.StoredMessage, error) {
	rowIDs, err := c.messageRowIDs(ctx, targets)
	if err != nil {
		return nil, nil, nil, err
	}
	keys := make([]string, 0, len(rowIDs))
	for _, id := range rowIDs {
		keys = append(keys, strconv.FormatInt(id, 10))
	}
	stored, err := s.StoredMessagesContext(ctx, sourceID, rawFormatIMessage, keys)
	if err != nil {
		return nil, nil, nil, err
	}
	return rowIDs, keys, stored, nil
}

type inlineReply struct {
	child         string
	priorParentID int64
}

// Resolve after the scan because a parent can have a higher ROWID than its reply.
func (c *Client) flushReplies(ctx context.Context, s *store.Store, sourceID int64, replies map[string][]inlineReply) error {
	for targets := range slices.Chunk(slices.Collect(maps.Keys(replies)), sqliteBindChunkSize) {
		rowIDs, _, stored, err := c.storedTargets(ctx, s, sourceID, targets)
		if err != nil {
			return err
		}
		for guid, rowID := range rowIDs {
			key := strconv.FormatInt(rowID, 10)
			parent := stored[key]
			matched, err := checkArchivedMessageGUID(rowID, guid, parent.Raw)
			if err != nil {
				return err
			}
			if !matched {
				continue
			}
			for _, reply := range replies[guid] {
				if reply.priorParentID == parent.ID {
					continue
				}
				if err := s.SetReplyToContext(ctx, sourceID, reply.child, key); err != nil {
					return fmt.Errorf("link inline reply %s: %w", reply.child, err)
				}
			}
		}
	}
	return nil
}
