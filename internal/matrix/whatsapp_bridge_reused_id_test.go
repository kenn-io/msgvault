package matrix

import (
	"net/http"
	"net/http/httptest"
	"path"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/id"

	"go.kenn.io/msgvault/internal/testutil"
)

func TestWhatsAppBridgeKeepsMessageWhoseIDIsUsedAgain(t *testing.T) {
	const (
		me    = "@me:example.org"
		alice = "33611111111@s.whatsapp.net"
		bob   = "33622222222@s.whatsapp.net"
	)
	f := newBridgeFixture(t)
	f.exec(t, `INSERT INTO user_login VALUES ('whatsapp', ?, '33600000001')`, me)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', ?, '33600000001', '!alice:example.org', '')`, alice)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', ?, '33600000001', '!bob:example.org', '')`, bob)
	f.message(t, alice, "33600000001", alice, "WA-SAME", "$first", time.Now().Add(-2*time.Hour), 0)

	events := map[string]string{
		"$first":   `{"type":"m.room.message","event_id":"$first","sender":"@a:example.org","content":{"msgtype":"m.text","body":"from Alice"}}`,
		"$second":  `{"type":"m.room.message","event_id":"$second","sender":"@b:example.org","content":{"msgtype":"m.text","body":"from Bob"}}`,
		"$old":     `{"type":"m.room.message","event_id":"$old","sender":"@b:example.org","content":{"msgtype":"m.text","body":"old from Bob"}}`,
		"$reply":   `{"type":"m.room.message","event_id":"$reply","sender":"@b:example.org","content":{"msgtype":"m.text","body":"reply","m.relates_to":{"m.in_reply_to":{"event_id":"$second"}}}}`,
		"redacted": `{"type":"m.room.message","event_id":"$second","sender":"@b:example.org","unsigned":{"redacted_because":{"event_id":"$redact","type":"m.room.redaction"}},"content":{}}`,
	}
	var redacted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		event := path.Base(r.URL.Path)
		if event == "$second" && redacted.Load() {
			event = "redacted"
		}
		_, _ = w.Write([]byte(events[event]))
	}))
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, id.UserID(me), "token")
	require.NoError(t, err)
	client.DefaultHTTPRetries = 0
	bridge, err := OpenWhatsAppBridge(t.Context(), f.path)
	require.NoError(t, err)
	defer func() { _ = bridge.Close() }()
	st := testutil.NewTestStore(t)
	run := func(full bool) *WhatsAppBridgeSummary {
		t.Helper()
		sum, err := ImportWhatsAppBridge(t.Context(), st, &Runtime{Client: client}, bridge, WhatsAppBridgeOptions{UserID: me, Full: full})
		require.NoError(t, err)
		return sum
	}
	archived := func() map[string]bool { // text of each message, and whether it is marked as deleted
		t.Helper()
		rows, err := st.DB().QueryContext(t.Context(), `SELECT b.body_text, m.deleted_from_source_at IS NOT NULL
			FROM messages m JOIN message_bodies b ON b.message_id = m.id`)
		require.NoError(t, err)
		defer func() { require.NoError(t, rows.Close()) }()
		texts := make(map[string]bool)
		for rows.Next() {
			var text string
			var deleted bool
			require.NoError(t, rows.Scan(&text, &deleted))
			texts[text] = deleted
		}
		require.NoError(t, rows.Err())
		return texts
	}

	run(true)
	f.message(t, bob, "33600000001", bob, "WA-SAME", "$second", time.Now().Add(-time.Hour), 0)
	f.message(t, bob, "33600000001", bob, "WA-REPLY", "$reply", time.Now().Add(-time.Minute), 0)
	assert.Equal(t, int64(2), run(true).MessagesAdded)
	assert.Zero(t, run(true).MessagesAdded)
	assert.Equal(t, map[string]bool{"from Alice": false, "from Bob": false, "reply": false}, archived())
	var quoted string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT b.body_text FROM messages m
		JOIN message_bodies b ON b.message_id = m.reply_to_message_id`).Scan(&quoted))
	assert.Equal(t, "from Bob", quoted)

	// The bridge finds an old message later, and another one has its ID.
	f.message(t, bob, "33600000001", bob, "WA-SAME", "$old", time.Now().Add(-90*24*time.Hour), 0)
	assert.Equal(t, int64(1), run(false).MessagesAdded)
	assert.Zero(t, run(false).MessagesAdded)

	redacted.Store(true)
	run(true)
	assert.Equal(t, map[string]bool{"from Alice": false, "from Bob": true, "reply": false, "old from Bob": false}, archived())
}
