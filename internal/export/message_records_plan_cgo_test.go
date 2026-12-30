//go:build cgo

package export

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/dbtest"
	"go.kenn.io/msgvault/internal/testutil/sqlobserve"
)

// messageLineWriter calls onMessage after each message record is written.
type messageLineWriter struct {
	bytes.Buffer

	messages  int
	onMessage func(messages int) error
}

func (w *messageLineWriter) Write(p []byte) (int, error) {
	n, err := w.Buffer.Write(p)
	if err != nil {
		return n, err
	}
	for range bytes.Count(p, []byte(`"record_type":"message"`)) {
		w.messages++
		if err := w.onMessage(w.messages); err != nil {
			return n, err
		}
	}
	return n, nil
}

func TestExportMessagesReadsWindowOnce(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	path := filepath.Join(t.TempDir(), "message-export-window.db")
	s := testutil.NewSQLiteTestStoreAt(t, path)
	db, observer := sqlobserve.OpenFile(t, path, nil)
	ctx := store.WithReadSnapshotReaderContext(t.Context(), s.DB(), db)
	const messageCount = 769
	const hiddenDuringExport = 257
	dbtest.SeedLiveMessages(t, s.DB(), messageCount)
	_, err := s.DB().ExecContext(t.Context(), "ANALYZE")
	requirements.NoError(err)

	observer.Reset()
	start := time.Date(2015, 1, 1, 0, 0, 0, 0, time.UTC)
	stream := &messageLineWriter{onMessage: func(messages int) error {
		if messages != hiddenDuringExport-1 {
			return nil
		}
		// A row hidden during the export must remain in its original snapshot.
		_, err := s.DB().ExecContext(t.Context(), `UPDATE messages SET deleted_at = ? WHERE source_id = ? AND source_message_id = ?`,
			start, 1, fmt.Sprintf("m%d", hiddenDuringExport))
		return err
	}}
	counts, err := writeMessageRecords(ctx, s, messageFilter{
		start: start, end: start.Add(24 * time.Hour),
	}, jsontext.NewEncoder(stream))
	requirements.NoError(err)
	assertions.Equal(messageCount, counts.Messages)
	var messageIDs []string
	for line := range bytes.Lines(stream.Bytes()) {
		var record messagesMessageRecord
		requirements.NoError(json.Unmarshal(line, &record))
		if record.RecordType == "message" {
			messageIDs = append(messageIDs, record.ID)
		}
	}
	requirements.Len(messageIDs, messageCount)
	for i, id := range messageIDs {
		assertions.Equal(fmt.Sprintf("m%d", i+1), id)
	}
	var hidden bool
	requirements.NoError(s.DB().QueryRowContext(t.Context(),
		`SELECT deleted_at IS NOT NULL FROM messages WHERE source_message_id = ?`, fmt.Sprintf("m%d", hiddenDuringExport)).Scan(&hidden))
	assertions.True(hidden, "the row was hidden while the export was streaming")
	var messageQueries []string
	for _, query := range observer.Statements() {
		if strings.Contains(query, "JOIN conversations c") &&
			strings.Contains(query, "SELECT metadata.*,") {
			messageQueries = append(messageQueries, query)
		}
	}
	requirements.Len(messageQueries, 1)
	query := messageQueries[0]
	planRows, err := db.QueryContext(t.Context(), "EXPLAIN QUERY PLAN "+query, start, start.Add(24*time.Hour))
	requirements.NoError(err)
	defer func() { requirements.NoError(planRows.Close()) }()
	parents := make(map[int]int)
	sortParent, bodySearch := -1, -1
	for planRows.Next() {
		var id, parent, unused int
		var detail string
		requirements.NoError(planRows.Scan(&id, &parent, &unused, &detail))
		parents[id] = parent
		if strings.Contains(detail, "USE TEMP B-TREE FOR ") && strings.HasSuffix(detail, "ORDER BY") {
			sortParent = parent
		}
		if strings.Contains(detail, "SEARCH message_bodies USING INTEGER PRIMARY KEY (rowid=?)") {
			bodySearch = id
		}
	}
	requirements.NoError(planRows.Err())
	requirements.Positive(sortParent, "sort metadata in a subquery before reading bodies")
	requirements.Positive(bodySearch, "read bodies by primary key")
	// The body lookup must run outside the sorted subquery. Opcode addresses
	// alone cannot establish execution order across coroutine jumps.
	for ancestor := bodySearch; ancestor != 0; ancestor = parents[ancestor] {
		assertions.NotEqual(sortParent, ancestor, "keep body reads out of the sorted input")
	}
	rows, err := db.QueryContext(t.Context(), "EXPLAIN "+query, start, start.Add(24*time.Hour))
	requirements.NoError(err)
	defer func() { requirements.NoError(rows.Close()) }()
	var sorters int
	for rows.Next() {
		var addr, p1, p2, p3, p5 int
		var opcode string
		var p4, comment any
		requirements.NoError(rows.Scan(&addr, &opcode, &p1, &p2, &p3, &p4, &p5, &comment))
		if opcode == "SorterOpen" {
			sorters++
		}
	}
	requirements.NoError(rows.Err())
	assertions.Equal(1, sorters, "sort the window once")
}
