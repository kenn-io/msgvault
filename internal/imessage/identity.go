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

	identitySampleLimit = 5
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
	if len(rowIDs) == 0 {
		return map[int64]string{}, nil
	}
	placeholders := strings.Repeat("?,", len(rowIDs))
	placeholders = placeholders[:len(placeholders)-1]
	args := make([]any, len(rowIDs))
	for i, id := range rowIDs {
		args[i] = id
	}
	rows, err := c.db.QueryContext(ctx, `SELECT ROWID, COALESCE(guid, '') FROM message WHERE ROWID IN (`+placeholders+`)`, args...)
	if err != nil {
		return nil, fmt.Errorf("lookup chat.db message GUIDs: %w", err)
	}
	defer func() { _ = rows.Close() }()
	result := make(map[int64]string, len(rowIDs))
	for rows.Next() {
		var rowID int64
		var guid string
		if err := rows.Scan(&rowID, &guid); err != nil {
			return nil, fmt.Errorf("scan chat.db message GUID: %w", err)
		}
		result[rowID] = guid
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate chat.db message GUIDs: %w", err)
	}
	return result, nil
}

func (c *Client) sampleChatDBMessages(ctx context.Context, perEndLimit int) ([]messageAnchor, error) {
	if perEndLimit <= 0 {
		return nil, nil
	}
	result := make([]messageAnchor, 0, perEndLimit*2)
	seen := make(map[int64]struct{}, perEndLimit*2)
	for _, dir := range []string{"ASC", "DESC"} {
		if err := c.appendChatDBSample(ctx, dir, perEndLimit, seen, &result); err != nil {
			return nil, err
		}
	}
	slices.SortFunc(result, func(a, b messageAnchor) int {
		return cmp.Compare(a.ROWID, b.ROWID)
	})
	return result, nil
}

func (c *Client) appendChatDBSample(
	ctx context.Context, dir string, limit int, seen map[int64]struct{}, result *[]messageAnchor,
) error {
	rows, err := c.db.QueryContext(ctx, `SELECT ROWID, COALESCE(guid, '') FROM message ORDER BY ROWID `+dir+` LIMIT ?`, limit)
	if err != nil {
		return fmt.Errorf("sample chat.db messages (%s): %w", dir, err)
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var anchor messageAnchor
		if err := rows.Scan(&anchor.ROWID, &anchor.GUID); err != nil {
			return fmt.Errorf("scan chat.db sample: %w", err)
		}
		if _, ok := seen[anchor.ROWID]; ok {
			continue
		}
		seen[anchor.ROWID] = struct{}{}
		*result = append(*result, anchor)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("iterate chat.db sample (%s): %w", dir, err)
	}
	return nil
}

// verifySourceIdentity confirms that c.db matches the database previously
// archived into sourceID before any writes occur.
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

	anchors, err := collectSourceAnchors(ctx, s, sourceID, check.cursor, check.hasCursor)
	if err != nil {
		return check, err
	}
	if len(anchors) == 0 {
		return check, nil
	}

	rowIDs := make([]int64, 0, len(anchors))
	seenRowID := make(map[int64]struct{}, len(anchors))
	for _, a := range anchors {
		if _, ok := seenRowID[a.ROWID]; !ok {
			seenRowID[a.ROWID] = struct{}{}
			rowIDs = append(rowIDs, a.ROWID)
		}
	}
	dbGUIDs, err := c.lookupMessageGUIDs(ctx, rowIDs)
	if err != nil {
		return check, err
	}
	matched := 0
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
	// Always check chat.db's oldest and newest messages against the archive as
	// well. This catches a restored older backup that shares the oldest messages
	// with the archive but diverges before the archive's newest ROWIDs (stopping
	// before earlier pages overwrite newer text), and also confirms identity when
	// ordinary deletions removed messages at both ends of the same chat.db.
	dbSamples, err := c.sampleChatDBMessages(ctx, identitySampleLimit)
	if err != nil {
		return check, err
	}
	sampleIDs := make([]string, 0, len(dbSamples))
	for _, sample := range dbSamples {
		if _, alreadyChecked := seenRowID[sample.ROWID]; alreadyChecked {
			continue
		}
		sampleIDs = append(sampleIDs, strconv.FormatInt(sample.ROWID, 10))
	}
	if len(sampleIDs) > 0 {
		stored, err := s.StoredMessagesContext(ctx, sourceID, rawFormatIMessage, sampleIDs)
		if err != nil {
			return check, fmt.Errorf("verify chat.db sample against archive: %w", err)
		}
		for _, sample := range dbSamples {
			existing, ok := stored[strconv.FormatInt(sample.ROWID, 10)]
			if !ok {
				continue
			}
			if err := checkArchivedMessageGUID(sample.ROWID, sample.GUID, existing.Raw); err != nil {
				return check, err
			}
			if _, hasGUID := archivedMessageGUID(existing.Raw); hasGUID {
				matched++
			}
		}
	}
	if matched > 0 {
		return check, nil
	}

	return check, &SourceDatabaseMismatchError{
		ExpectedROWID: anchors[0].ROWID,
		ExpectedGUID:  anchors[0].GUID,
		ActualROWID:   dbFirst.ROWID,
		ActualGUID:    dbFirst.GUID,
	}
}

func collectSourceAnchors(
	ctx context.Context, s *store.Store, sourceID int64, cursor SyncCursor, hasCursor bool,
) ([]messageAnchor, error) {
	seen := make(map[messageAnchor]struct{})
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

	if hasCursor {
		add(cursor.FirstROWID, cursor.FirstGUID)
		add(cursor.ROWID, cursor.GUID)
	}

	samples, err := s.SampleArchivedMessagesRawContext(ctx, sourceID, rawFormatIMessage, identitySampleLimit)
	if err != nil {
		return nil, fmt.Errorf("sample archived iMessages: %w", err)
	}
	for _, sample := range samples {
		rowID, err := strconv.ParseInt(sample.SourceMessageID, 10, 64)
		if err != nil || rowID <= 0 {
			continue
		}
		if guid, ok := archivedMessageGUID(sample.Raw); ok {
			add(rowID, guid)
		}
	}

	slices.SortFunc(anchors, func(a, b messageAnchor) int {
		if c := cmp.Compare(a.ROWID, b.ROWID); c != 0 {
			return c
		}
		return cmp.Compare(a.GUID, b.GUID)
	})
	return anchors, nil
}
