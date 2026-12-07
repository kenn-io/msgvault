package imessage

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"go.kenn.io/msgvault/internal/store"
)

const (
	rawFormatIMessage = "imessage_json"
	// CursorVersion is the current sync_cursor JSON schema version for
	// apple_messages sources.
	// 1: initial scheduled incremental cursor.
	// 2: unreadable message text became a run error.
	// 3: records bound chat.db origin message (first_rowid, first_guid).
	CursorVersion = 3

	sqliteBindChunkSize = 500
)

// ErrSourceIdentityMismatch reports that chat.db does not match the database
// previously archived into this iMessage source.
var ErrSourceIdentityMismatch = errors.New("iMessage source identity mismatch")

// MessageIdentityMismatchError reports that a chat.db ROWID already exists in
// the archive under a different message GUID.
type MessageIdentityMismatchError struct {
	ROWID        int64
	ArchivedGUID string
	IncomingGUID string
}

func (e *MessageIdentityMismatchError) Error() string {
	return fmt.Sprintf(
		"%v: chat.db ROWID %d has guid %q, archive has guid %q (refusing to overwrite archived message; verify --db-path or [imessage].db_path points to the original chat.db)",
		ErrSourceIdentityMismatch, e.ROWID, e.IncomingGUID, e.ArchivedGUID,
	)
}

func (e *MessageIdentityMismatchError) Unwrap() error {
	return ErrSourceIdentityMismatch
}

// SourceDatabaseMismatchError reports that a non-empty chat.db contains none of
// the messages previously archived into this source.
type SourceDatabaseMismatchError struct {
	ExpectedROWID int64
	ExpectedGUID  string
	ActualROWID   int64
	ActualGUID    string
}

func (e *SourceDatabaseMismatchError) Error() string {
	return fmt.Sprintf(
		"%v: chat.db starts at ROWID %d (guid %q), but none of the archived messages (including ROWID %d, guid %q) exist in this database (verify --db-path or [imessage].db_path points to the original chat.db)",
		ErrSourceIdentityMismatch, e.ActualROWID, e.ActualGUID, e.ExpectedROWID, e.ExpectedGUID,
	)
}

func (e *SourceDatabaseMismatchError) Unwrap() error {
	return ErrSourceIdentityMismatch
}

// SyncCursor persists scheduled incremental progress and the bound chat.db
// origin message on an apple_messages source.
type SyncCursor struct {
	Version     int    `json:"version"`
	FullReadDay string `json:"full_read_day,omitempty"`
	ROWID       int64  `json:"rowid,omitempty"`
	GUID        string `json:"guid,omitempty"`
	FirstROWID  int64  `json:"first_rowid,omitempty"`
	FirstGUID   string `json:"first_guid,omitempty"`
}

// ParseSyncCursor parses a stored apple_messages sync_cursor JSON blob.
// Returns (cursor, true, nil) when valid, (zero, false, nil) when empty or
// malformed, and an error when the cursor declares an unsupported future version.
func ParseSyncCursor(raw string) (SyncCursor, bool, error) {
	if strings.TrimSpace(raw) == "" {
		return SyncCursor{}, false, nil
	}
	var header struct {
		Version int `json:"version"`
	}
	if json.Unmarshal([]byte(raw), &header) == nil {
		if header.Version > CursorVersion {
			return SyncCursor{}, false, fmt.Errorf("unsupported iMessage cursor version %d", header.Version)
		}
		var cursor SyncCursor
		if json.Unmarshal([]byte(raw), &cursor) == nil {
			return cursor, true, nil
		}
	}
	return SyncCursor{}, false, nil
}

type messageAnchor struct {
	ROWID int64
	GUID  string
}

type sourceIdentityCheck struct {
	cursor     SyncCursor
	hasCursor  bool
	dbFirst    messageAnchor
	hasDBFirst bool
}

func archivedMessageGUID(raw []byte) (string, bool) {
	if len(raw) == 0 {
		return "", false
	}
	var payload struct {
		GUID string `json:"guid"`
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		return "", false
	}
	return payload.GUID, payload.GUID != ""
}

func checkArchivedMessageGUID(rowID int64, incomingGUID string, archivedRaw []byte) error {
	archivedGUID, ok := archivedMessageGUID(archivedRaw)
	if !ok {
		return nil
	}
	if incomingGUID != archivedGUID {
		return &MessageIdentityMismatchError{
			ROWID:        rowID,
			ArchivedGUID: archivedGUID,
			IncomingGUID: incomingGUID,
		}
	}
	return nil
}

func checkPageGUIDs(rows []messageRow, stored map[string]store.StoredMessage) error {
	for i, msg := range rows {
		if i > 0 && msg.ROWID == rows[i-1].ROWID {
			continue
		}
		if existing, ok := stored[strconv.FormatInt(msg.ROWID, 10)]; ok {
			if err := checkArchivedMessageGUID(msg.ROWID, msg.GUID, existing.Raw); err != nil {
				return err
			}
		}
	}
	return nil
}

func (c *Client) firstMessage(ctx context.Context) (messageAnchor, bool, error) {
	var anchor messageAnchor
	err := c.db.QueryRowContext(ctx, `SELECT ROWID, COALESCE(guid, '') FROM message ORDER BY ROWID ASC LIMIT 1`).
		Scan(&anchor.ROWID, &anchor.GUID)
	if errors.Is(err, sql.ErrNoRows) {
		return messageAnchor{}, false, nil
	}
	if err != nil {
		return messageAnchor{}, false, fmt.Errorf("read first chat.db message: %w", err)
	}
	return anchor, true, nil
}

func (c *Client) lookupMessageGUIDs(ctx context.Context, rowIDs []int64) (map[int64]string, error) {
	result := make(map[int64]string, len(rowIDs))
	for start := 0; start < len(rowIDs); start += sqliteBindChunkSize {
		end := min(start+sqliteBindChunkSize, len(rowIDs))
		if err := c.lookupMessageGUIDChunk(ctx, rowIDs[start:end], result); err != nil {
			return nil, err
		}
	}
	return result, nil
}

func (c *Client) lookupMessageGUIDChunk(ctx context.Context, chunk []int64, result map[int64]string) error {
	if len(chunk) == 0 {
		return nil
	}
	placeholders := strings.Repeat("?,", len(chunk))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, len(chunk))
	for i, id := range chunk {
		args[i] = id
	}
	rows, err := c.db.QueryContext(ctx, `SELECT ROWID, COALESCE(guid, '') FROM message WHERE ROWID IN (`+placeholders+`)`, args...)
	if err != nil {
		return fmt.Errorf("lookup chat.db message GUIDs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var rowID int64
		var guid string
		if err := rows.Scan(&rowID, &guid); err != nil {
			return fmt.Errorf("scan chat.db message GUID: %w", err)
		}
		result[rowID] = guid
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate chat.db message GUIDs: %w", err)
	}
	return nil
}

func (c *Client) fetchIdentityPage(ctx context.Context, afterROWID int64, limit int) ([]messageAnchor, error) {
	rows, err := c.db.QueryContext(ctx,
		`SELECT ROWID, COALESCE(guid, '') FROM message WHERE ROWID > ? ORDER BY ROWID ASC LIMIT ?`,
		afterROWID, limit,
	)
	if err != nil {
		return nil, fmt.Errorf("scan chat.db message identities: %w", err)
	}
	defer func() { _ = rows.Close() }()

	result := make([]messageAnchor, 0, limit)
	for rows.Next() {
		var anchor messageAnchor
		if err := rows.Scan(&anchor.ROWID, &anchor.GUID); err != nil {
			return nil, fmt.Errorf("scan chat.db message identity: %w", err)
		}
		result = append(result, anchor)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate chat.db message identities: %w", err)
	}
	return result, nil
}

// verifySourceIdentity confirms that c.db matches the database previously
// archived into sourceID and that no incoming row collides with an archived
// message under a different GUID, before any writes occur.
func (c *Client) verifySourceIdentity(ctx context.Context, s *store.Store, sourceID int64) (sourceIdentityCheck, error) {
	var check sourceIdentityCheck

	src, err := s.GetSourceByIDContext(ctx, sourceID)
	if err != nil {
		return check, fmt.Errorf("load iMessage source: %w", err)
	}
	if src != nil && src.SyncCursor.Valid {
		cursor, ok, err := ParseSyncCursor(src.SyncCursor.String)
		if err != nil {
			return check, err
		}
		check.cursor, check.hasCursor = cursor, ok
	}

	dbFirst, hasDBFirst, err := c.firstMessage(ctx)
	if err != nil {
		return check, err
	}
	check.dbFirst, check.hasDBFirst = dbFirst, hasDBFirst
	if !hasDBFirst {
		// An empty chat.db writes nothing and leaves archived messages and cursor untouched.
		return check, nil
	}

	// 1. Check any saved cursor anchors against chat.db.
	cursorAnchors := collectCursorAnchors(check.cursor, check.hasCursor)
	matched := 0
	if len(cursorAnchors) > 0 {
		rowIDs := make([]int64, 0, len(cursorAnchors))
		for _, a := range cursorAnchors {
			rowIDs = append(rowIDs, a.ROWID)
		}
		dbGUIDs, err := c.lookupMessageGUIDs(ctx, rowIDs)
		if err != nil {
			return check, err
		}
		for _, anchor := range cursorAnchors {
			incomingGUID, exists := dbGUIDs[anchor.ROWID]
			if !exists {
				continue
			}
			if incomingGUID != anchor.GUID {
				return check, &MessageIdentityMismatchError{
					ROWID:        anchor.ROWID,
					ArchivedGUID: anchor.GUID,
					IncomingGUID: incomingGUID,
				}
			}
			matched++
		}
	}

	// 2. Verify overlapping rows in chat.db against the archive before writing
	// anything, ignoring --after/--before date filters so a conflict outside the
	// date window still stops a diverged backup from overwriting archived rows.
	// Same-day incremental runs (afterROWID > 0) start after the verified cursor
	// ROWID because they never read or write rows <= afterROWID, preserving O(new)
	// incremental runtime.
	batchSize := c.pageSize
	if batchSize <= 0 {
		batchSize = defaultPageSize
	}
	scanAfter := c.afterROWID
	for {
		if err := ctx.Err(); err != nil {
			return check, err
		}
		page, err := c.fetchIdentityPage(ctx, scanAfter, batchSize)
		if err != nil {
			return check, err
		}
		if len(page) == 0 {
			break
		}
		ids := make([]string, 0, len(page))
		for _, msg := range page {
			ids = append(ids, strconv.FormatInt(msg.ROWID, 10))
		}
		stored, err := s.StoredMessagesContext(ctx, sourceID, rawFormatIMessage, ids)
		if err != nil {
			return check, fmt.Errorf("verify incoming iMessage identities: %w", err)
		}
		for _, msg := range page {
			existing, ok := stored[strconv.FormatInt(msg.ROWID, 10)]
			if !ok {
				continue
			}
			if err := checkArchivedMessageGUID(msg.ROWID, msg.GUID, existing.Raw); err != nil {
				return check, err
			}
			if _, hasGUID := archivedMessageGUID(existing.Raw); hasGUID {
				matched++
			}
		}
		scanAfter = page[len(page)-1].ROWID
	}
	if matched > 0 {
		return check, nil
	}

	// 3. Neither cursor anchors nor the incoming scan overlapped any archived
	// row (for example, a fresh archive, a filtered --after import after
	// deletions, or a disjoint database). Walk archived rows in batches to
	// distinguish an empty archive or surviving interior matches from a
	// different database.
	var firstExpected *messageAnchor
	if len(cursorAnchors) > 0 {
		firstExpected = &cursorAnchors[0]
	}
	var afterMsgID int64
	for {
		if err := ctx.Err(); err != nil {
			return check, err
		}
		archivedPage, err := s.ListArchivedMessagesRawPageContext(ctx, sourceID, rawFormatIMessage, afterMsgID, batchSize)
		if err != nil {
			return check, fmt.Errorf("scan archived iMessages for identity check: %w", err)
		}
		if len(archivedPage) == 0 {
			break
		}
		anchors := make([]messageAnchor, 0, len(archivedPage))
		rowIDs := make([]int64, 0, len(archivedPage))
		for _, item := range archivedPage {
			afterMsgID = item.MessageID
			rowID, err := strconv.ParseInt(item.SourceMessageID, 10, 64)
			if err != nil || rowID <= 0 {
				continue
			}
			guid, ok := archivedMessageGUID(item.Raw)
			if !ok {
				continue
			}
			anchor := messageAnchor{ROWID: rowID, GUID: guid}
			if firstExpected == nil || anchor.ROWID < firstExpected.ROWID {
				firstExpected = &anchor
			}
			anchors = append(anchors, anchor)
			rowIDs = append(rowIDs, rowID)
		}
		if len(anchors) == 0 {
			continue
		}
		dbGUIDs, err := c.lookupMessageGUIDs(ctx, rowIDs)
		if err != nil {
			return check, err
		}
		for _, anchor := range anchors {
			incomingGUID, exists := dbGUIDs[anchor.ROWID]
			if !exists {
				continue
			}
			if incomingGUID != anchor.GUID {
				return check, &MessageIdentityMismatchError{
					ROWID:        anchor.ROWID,
					ArchivedGUID: anchor.GUID,
					IncomingGUID: incomingGUID,
				}
			}
			matched++
		}
	}
	if firstExpected == nil || matched > 0 {
		return check, nil
	}

	return check, &SourceDatabaseMismatchError{
		ExpectedROWID: firstExpected.ROWID,
		ExpectedGUID:  firstExpected.GUID,
		ActualROWID:   dbFirst.ROWID,
		ActualGUID:    dbFirst.GUID,
	}
}

func collectCursorAnchors(cursor SyncCursor, hasCursor bool) []messageAnchor {
	if !hasCursor {
		return nil
	}
	seen := make(map[messageAnchor]struct{}, 2)
	var anchors []messageAnchor
	add := func(rowID int64, guid string) {
		if rowID <= 0 || guid == "" {
			return
		}
		a := messageAnchor{ROWID: rowID, GUID: guid}
		if _, ok := seen[a]; ok {
			return
		}
		seen[a] = struct{}{}
		anchors = append(anchors, a)
	}
	add(cursor.FirstROWID, cursor.FirstGUID)
	add(cursor.ROWID, cursor.GUID)
	slices.SortFunc(anchors, func(a, b messageAnchor) int {
		if c := cmp.Compare(a.ROWID, b.ROWID); c != 0 {
			return c
		}
		return cmp.Compare(a.GUID, b.GUID)
	})
	return anchors
}
