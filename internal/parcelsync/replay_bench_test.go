package parcelsync

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

// BenchmarkParcelReplay exercises a large archive with 1,000 prefix-only hits
// and one exact dispatch email for each of 200 recent deliveries.
func BenchmarkParcelReplay(b *testing.B) {
	st, err := store.OpenForTest(b.Context(), filepath.Join(b.TempDir(), "parcel-replay.db"))
	require.NoError(b, err)
	b.Cleanup(func() { _ = st.Close() })
	require.NoError(b, st.InitSchemaContext(b.Context()))
	source, err := st.GetOrCreateSource("gmail", "user@example.test")
	require.NoError(b, err)
	conversation, err := st.EnsureConversation(b.Context(), source.ID, "mail", "Mail")
	require.NoError(b, err)
	tx, err := st.DB().BeginTx(b.Context(), nil)
	require.NoError(b, err)
	defer func() { _ = tx.Rollback() }()
	message, err := tx.PrepareContext(b.Context(), `INSERT INTO messages (id, source_id, conversation_id, source_message_id, message_type, subject, rfc822_message_id) VALUES (?, ?, ?, ?, 'email', ?, ?)`)
	require.NoError(b, err)
	defer func() { _ = message.Close() }()
	fts, err := tx.PrepareContext(b.Context(), `INSERT INTO messages_fts (rowid, message_id, subject, body, from_addr, to_addr, cc_addr) VALUES (?, ?, ?, '', '', '', '')`)
	require.NoError(b, err)
	defer func() { _ = fts.Close() }()
	number := func(i int) string { return fmt.Sprintf("%012d", 385900000000+i) }
	for i := range 130036 {
		id := i + 1
		subject := "ordinary mail"
		switch {
		case i < 100000:
			subject = fmt.Sprintf("tracking %s%d and %s%d", number(i/1000), i%1000, number(100+i/1000), i%1000)
		case i < 100200:
			subject = "tracking " + number(i-100000)
		}
		_, err = message.ExecContext(b.Context(), id, source.ID, conversation, fmt.Sprintf("mail-%d", id), subject, fmt.Sprintf("<mail-%d@example.test>", id))
		require.NoError(b, err)
		_, err = fts.ExecContext(b.Context(), id, id, subject)
		require.NoError(b, err)
	}
	require.NoError(b, message.Close())
	require.NoError(b, fts.Close())
	require.NoError(b, tx.Commit())
	rows := make([]delivery, 200)
	for i := range rows {
		status := 2
		rows[i] = delivery{CarrierCode: "fedex", TrackingNumber: number(i), StatusCode: &status, Events: []event{{Description: "scan", Date: "December 3, 2026 04:40"}}}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(b, json.NewEncoder(w).Encode(map[string]any{"success": true, "deliveries": rows}))
	}))
	defer server.Close()
	client, err := NewClient("key")
	require.NoError(b, err)
	client.base = server.URL
	syncer := NewSyncer(st, client, "parcel@example.test")
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		summary, err := syncer.Sync(b.Context())
		require.NoError(b, err)
		require.Zero(b, summary.Failed)
		b.StopTimer()
		for i := range rows {
			key := packageKey("fedex", number(i))
			scan := key + ":event:" + hashParts("December 3, 2026 04:40", "scan", "", "")[:16]
			stored, err := st.StoredMessagesContext(b.Context(), summary.SourceID, "message_json", []string{key, scan})
			require.NoError(b, err)
			require.NotZero(b, stored[scan].ID)
			require.NotZero(b, stored[key].ID)
			msg, err := st.GetMessageContext(b.Context(), stored[key].ID)
			require.NoError(b, err)
			require.Len(b, msg.LinkedMessageIDs, 1)
		}
		b.StartTimer()
	}
}

// BenchmarkParcelArchivedReplay measures a warm sync after deliveries leave the recent response.
func BenchmarkParcelArchivedReplay(b *testing.B) {
	st, err := store.OpenForTest(b.Context(), filepath.Join(b.TempDir(), "parcel-archived-replay.db"))
	require.NoError(b, err)
	b.Cleanup(func() { _ = st.Close() })
	require.NoError(b, st.InitSchemaContext(b.Context()))
	source, err := st.GetOrCreateSource("gmail", "user@example.test")
	require.NoError(b, err)
	conversation, err := st.EnsureConversation(b.Context(), source.ID, "mail", "Mail")
	require.NoError(b, err)
	tx, err := st.DB().BeginTx(b.Context(), nil)
	require.NoError(b, err)
	for i := range 11000 {
		_, err = tx.ExecContext(b.Context(), `INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, subject, rfc822_message_id) VALUES (?, ?, ?, 'email', ?, ?)`, source.ID, conversation, fmt.Sprintf("mail-%d", i), "ordinary mail", fmt.Sprintf("<mail-%d@example.test>", i))
		require.NoError(b, err)
	}
	require.NoError(b, tx.Commit())
	rows := make([]delivery, 1000)
	for i := range rows {
		status := 2
		rows[i] = delivery{CarrierCode: "fedex", TrackingNumber: fmt.Sprintf("%012d", 385900000000+i), StatusCode: &status}
		for j := range 5 {
			rows[i].Events = append(rows[i].Events, event{Description: fmt.Sprintf("scan %d", j), Date: "December 3, 2026 04:40"})
		}
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		assert.NoError(b, json.NewEncoder(w).Encode(map[string]any{"success": true, "deliveries": rows}))
	}))
	defer server.Close()
	client, err := NewClient("key")
	require.NoError(b, err)
	client.base = server.URL
	syncer := NewSyncer(st, client, "parcel@example.test")
	_, err = syncer.Sync(b.Context())
	require.NoError(b, err)
	rows = rows[:0]
	_, err = syncer.Sync(b.Context())
	require.NoError(b, err)
	b.ReportAllocs()
	b.ResetTimer()
	for b.Loop() {
		_, err = syncer.Sync(b.Context())
		require.NoError(b, err)
	}
}
