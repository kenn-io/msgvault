package matrix

import (
	"database/sql"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func TestSplitBridgeMessageID(t *testing.T) {
	sender, waID, ok := splitBridgeMessageID("123@g.us:456@lid:3EB0ABC", "123@g.us")
	assert.True(t, ok)
	assert.Equal(t, "456@lid", sender)
	assert.Equal(t, "3EB0ABC", waID)
	sender, waID, ok = splitBridgeMessageID("123@g.us:456@lid:abc:def", "123@g.us")
	assert.True(t, ok)
	assert.Equal(t, "456@lid", sender)
	assert.Equal(t, "abc:def", waID)

	_, _, ok = splitBridgeMessageID("other@g.us:456@lid:3EB0ABC", "123@g.us")
	assert.False(t, ok, "a key from another chat is rejected")
	_, _, ok = splitBridgeMessageID("123@g.us:456@lid:", "123@g.us")
	assert.False(t, ok, "an empty message ID is rejected")
}

func TestBridgeJIDPhoneResolution(t *testing.T) {
	snap := &bridgeSnapshot{lidPhones: map[string]string{"777": "+33612345678"}}
	assert.Equal(t, "+33612345678", snap.jidPhone("777@lid"))
	assert.Equal(t, "+41791234567", snap.jidPhone("41791234567:12@s.whatsapp.net"), "device part is dropped")
	assert.Equal(t, "+41791234567", snap.jidPhone("41791234567"), "bare user part is a phone")
	assert.Empty(t, snap.jidPhone("888@lid"), "unknown LID has no phone")
	assert.Empty(t, snap.jidPhone("status@broadcast"))

	assert.Equal(t, "33612345678@s.whatsapp.net", snap.canonicalChat("777@lid"),
		"a resolvable LID chat uses the phone key of the Desktop importer")
	assert.Equal(t, "888@lid", snap.canonicalChat("888@LID"))
	assert.Equal(t, "120363@g.us", snap.canonicalChat("120363@g.us"))
	assert.False(t, importableWhatsAppChat("status@broadcast"))
	assert.False(t, importableWhatsAppChat("123@newsletter"))
}

const bridgeTestSchema = `
CREATE TABLE user_login (bridge_id TEXT, user_mxid TEXT, id TEXT);
CREATE TABLE whatsmeow_lid_map (lid TEXT PRIMARY KEY, pn TEXT);
CREATE TABLE whatsmeow_contacts (our_jid TEXT, their_jid TEXT, first_name TEXT, full_name TEXT, push_name TEXT, business_name TEXT);
CREATE TABLE user_portal (bridge_id TEXT, user_mxid TEXT, login_id TEXT, portal_id TEXT, portal_receiver TEXT);
CREATE TABLE portal (bridge_id TEXT, id TEXT, receiver TEXT, mxid TEXT, name TEXT);
CREATE TABLE message (rowid INTEGER PRIMARY KEY, bridge_id TEXT, id TEXT, part_id TEXT, mxid TEXT,
	room_id TEXT, room_receiver TEXT, timestamp BIGINT, edit_count INTEGER);
CREATE TABLE reaction (bridge_id TEXT, message_id TEXT, message_part_id TEXT, sender_id TEXT, emoji TEXT, room_id TEXT, room_receiver TEXT, timestamp BIGINT);
`

type bridgeFixture struct {
	db   *sql.DB
	path string
}

func newBridgeFixture(t *testing.T) *bridgeFixture {
	t.Helper()
	path := filepath.Join(t.TempDir(), "mautrix-whatsapp.db")
	db, err := sql.Open("sqlite3", path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = db.Close() })
	_, err = db.ExecContext(t.Context(), bridgeTestSchema)
	require.NoError(t, err)
	return &bridgeFixture{db: db, path: path}
}

func (f *bridgeFixture) exec(t *testing.T, query string, args ...any) {
	t.Helper()
	_, err := f.db.ExecContext(t.Context(), query, args...)
	require.NoError(t, err)
}

func (f *bridgeFixture) message(t *testing.T, chat, receiver, sender, waID, mxid string, when time.Time, edits int) {
	t.Helper()
	f.exec(t, `INSERT INTO message (bridge_id, id, part_id, mxid, room_id, room_receiver, timestamp, edit_count)
		VALUES ('whatsapp', ?, '', ?, ?, ?, ?, ?)`, chat+":"+sender+":"+waID, mxid, chat, receiver, when.UnixNano(), edits)
}

func TestImportWhatsAppBridgeWritesNativeWhatsAppMessages(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	const me = "@me:example.org"
	now := time.Date(2026, 11, 13, 12, 0, 0, 0, time.UTC)

	f := newBridgeFixture(t)
	f.exec(t, `INSERT INTO user_login VALUES ('whatsapp', ?, '33600000001')`, me)
	f.exec(t, `INSERT INTO user_login VALUES ('whatsapp', '@other:example.org', '41700000009')`)
	f.exec(t, `INSERT INTO whatsmeow_lid_map VALUES ('111', '33600000001'), ('222', '33611111111'), ('333', '33622222222')`)
	f.exec(t, `INSERT INTO whatsmeow_contacts VALUES ('33600000001:4@s.whatsapp.net', '33611111111@s.whatsapp.net', 'Alice', 'Alice Martin', 'ali', '')`)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', '222@lid', '33600000001', '!dm:example.org', 'Alice (WA)')`)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', '120363@g.us', '', '!group:example.org', 'Bike ride')`)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', 'status@broadcast', '33600000001', '!status:example.org', 'Status')`)
	f.exec(t, `INSERT INTO user_portal VALUES ('whatsapp', ?, '33600000001', '120363@g.us', '')`, me)
	f.message(t, "222@lid", "33600000001", "222@lid", "WA-IN", "$in", now.Add(-3*time.Hour), 0)
	f.message(t, "222@lid", "33600000001", "111@lid", "WA-OUT", "$out", now.Add(-2*time.Hour), 1)
	f.message(t, "222@lid", "33600000001", "222@lid", "WA-DESKTOP", "$desktop", now.Add(-90*time.Minute), 0)
	f.message(t, "120363@g.us", "", "333@lid", "WA-GROUP", "$group", now.Add(-time.Hour), 0)
	f.message(t, "status@broadcast", "33600000001", "222@lid", "WA-STATUS", "$status", now.Add(-time.Hour), 0)
	f.message(t, "120363@g.us", "", "333@lid", "WA-OLD", "$old", now.Add(-30*24*time.Hour), 0)
	f.message(t, "120363@g.us", "", "333@lid", "WA-FAKE", "~fake:abc", now.Add(-time.Hour), 0)
	f.message(t, "120363@g.us", "", "333@lid", "WA-BAD", "$bad", now.Add(-time.Hour), 0)

	events := map[string]string{
		"$in":      `{"type":"m.room.message","event_id":"$in","room_id":"!dm:example.org","sender":"@whatsapp_lid-222:example.org","origin_server_ts":1,"content":{"msgtype":"m.text","body":"hello"}}`,
		"$out":     `{"type":"m.room.message","event_id":"$out","room_id":"!dm:example.org","sender":"@me:example.org","origin_server_ts":2,"content":{"msgtype":"m.text","body":"> <@whatsapp_lid-222:example.org> hello\n\nhi bak","m.relates_to":{"m.in_reply_to":{"event_id":"$in"}}}}`,
		"$desktop": `{"type":"m.room.message","event_id":"$desktop","room_id":"!dm:example.org","sender":"@whatsapp_lid-222:example.org","origin_server_ts":3,"content":{"msgtype":"m.text","body":"from desktop too"}}`,
		"$group":   `{"type":"m.room.message","event_id":"$group","room_id":"!group:example.org","sender":"@whatsapp_lid-333:example.org","origin_server_ts":4,"content":{"msgtype":"m.image","body":"pic.jpg","filename":"pic.jpg","url":"mxc://example.org/pic"}}`,
		"$old":     `{"type":"m.room.message","event_id":"$old","room_id":"!group:example.org","sender":"@whatsapp_lid-333:example.org","origin_server_ts":0,"content":{"msgtype":"m.text","body":"last month"}}`,
	}
	var fetches atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/event/{event}", func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		if r.PathValue("event") == "$bad" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errcode":"M_FORBIDDEN","error":"refused"}`))
			return
		}
		body, ok := events[r.PathValue("event")]
		if !ok {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"errcode":"M_NOT_FOUND","error":"no event"}`))
			return
		}
		_, _ = w.Write([]byte(body))
	})
	mux.HandleFunc("GET /_matrix/client/v1/rooms/{room}/relations/{event}/m.replace", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("$out", r.PathValue("event"))
		_, _ = w.Write([]byte(`{"chunk":[
			{"type":"m.room.message","event_id":"$edit1","room_id":"!dm:example.org","sender":"@me:example.org","origin_server_ts":5,"content":{"msgtype":"m.text","body":"* hi back","m.new_content":{"msgtype":"m.text","body":"hi back"},"m.relates_to":{"rel_type":"m.replace","event_id":"$out"}}},
			{"type":"m.room.message","event_id":"$edit0","room_id":"!dm:example.org","sender":"@me:example.org","origin_server_ts":4,"content":{"msgtype":"m.text","body":"* hi bak!","m.new_content":{"msgtype":"m.text","body":"hi bak!"},"m.relates_to":{"rel_type":"m.replace","event_id":"$out"}}},
			{"type":"m.room.message","event_id":"$forged","room_id":"!dm:example.org","sender":"@whatsapp_lid-222:example.org","origin_server_ts":9,"content":{"msgtype":"m.text","body":"* forged","m.new_content":{"msgtype":"m.text","body":"forged"},"m.relates_to":{"rel_type":"m.replace","event_id":"$out"}}}
		]}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, id.UserID(me), "token")
	require.NoError(err)

	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(whatsAppSourceType, "+33600000001")
	require.NoError(err)
	// WhatsApp Desktop already archived one of the bridged messages.
	desktopConv, err := st.EnsureConversationWithTypeContext(t.Context(), source.ID, "33611111111@s.whatsapp.net", "direct_chat", "")
	require.NoError(err)
	_, err = st.PersistMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{
			ConversationID: desktopConv, SourceID: source.ID, SourceMessageID: "WA-DESKTOP",
			MessageType: "whatsapp", SentAt: sql.NullTime{Time: now.Add(-90 * time.Minute), Valid: true},
		},
		BodyText: sql.NullString{String: "from desktop too", Valid: true},
		RawMIME:  []byte(`{}`), RawFormat: "whatsapp_apple_json",
	})
	require.NoError(err)

	bridge, err := OpenWhatsAppBridge(t.Context(), f.path)
	require.NoError(err)
	defer func() { _ = bridge.Close() }()
	portals, err := bridge.PortalRooms(t.Context(), me)
	require.NoError(err)
	assert.Equal([]string{"!dm:example.org", "!group:example.org"}, portals)

	opts := WhatsAppBridgeOptions{UserID: me, now: func() time.Time { return now }}
	sum, err := ImportWhatsAppBridge(t.Context(), st, &Runtime{Client: client}, bridge, opts)
	require.NoError(err)
	assert.Equal(int64(1), sum.Logins, "only the logins of the syncing Matrix account are imported")
	assert.Equal(int64(4), sum.MessagesAdded, "first run is full, so last month's group message is included")
	assert.Equal(int64(1), sum.MessagesSkipped, "the Desktop copy is left alone")
	assert.Equal(int64(1), sum.ErrorsCount, "a refused event is counted and skipped, the fake one never fetched")

	count, err := st.CountMessagesForSource(source.ID)
	require.NoError(err)
	assert.Equal(int64(5), count, "the shared message is stored once")
	other, err := st.GetSourceByTypeAndIdentifier(t.Context(), whatsAppSourceType, "+41700000009")
	assert.True(err != nil || other == nil, "another Matrix user's login gets no source")

	ids, err := st.MessageExistsBatch(source.ID, []string{"WA-IN", "WA-OUT", "WA-GROUP", "WA-OLD", "WA-DESKTOP"})
	require.NoError(err)
	body, err := st.GetMessageBodyText(t.Context(), ids["WA-OUT"])
	require.NoError(err)
	assert.Equal("hi back", body, "latest edit by the original sender wins; reply fallback is stripped")
	body, err = st.GetMessageBodyText(t.Context(), ids["WA-GROUP"])
	require.NoError(err)
	assert.Equal("[image]", body)

	type row struct {
		conv, phone, name string
		fromMe            bool
		replyTo           sql.NullInt64
		edited            bool
	}
	read := func(messageID int64) row {
		var r row
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT c.source_conversation_id, COALESCE(p.phone_number, ''), COALESCE(p.display_name, ''),
			       COALESCE(m.source_is_from_me, false), m.reply_to_message_id, COALESCE(m.is_edited, false)
			FROM messages m JOIN conversations c ON c.id = m.conversation_id
			LEFT JOIN participants p ON p.id = m.sender_id
			WHERE m.id = ?`), messageID).Scan(&r.conv, &r.phone, &r.name, &r.fromMe, &r.replyTo, &r.edited))
		return r
	}
	in := read(ids["WA-IN"])
	assert.Equal("33611111111@s.whatsapp.net", in.conv, "bridged DM joins the Desktop conversation")
	assert.Equal("+33611111111", in.phone, "LID sender resolves to the phone identity")
	assert.Equal("Alice Martin", in.name)
	assert.False(in.fromMe)
	out := read(ids["WA-OUT"])
	assert.True(out.fromMe, "own LID is the login")
	assert.Equal("+33600000001", out.phone)
	assert.Equal(ids["WA-IN"], out.replyTo.Int64, "reply links to the WhatsApp message it quotes")
	assert.True(out.edited)
	group := read(ids["WA-GROUP"])
	assert.Equal("120363@g.us", group.conv)
	assert.Equal("+33622222222", group.phone)
	var title string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COALESCE(title, '') FROM conversations WHERE source_id = ? AND source_conversation_id = '120363@g.us'`), source.ID).Scan(&title))
	assert.Equal("Bike ride", title)
	var identifiers int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM participant_identifiers WHERE identifier_type = 'whatsapp' AND identifier_value IN ('+33611111111', '+33622222222')`).Scan(&identifiers))
	assert.Equal(2, identifiers, "senders carry whatsapp phone identifiers, not Matrix ghost IDs")

	// The next run only revisits the window, and only refetches edited messages.
	before := fetches.Load()
	sum, err = ImportWhatsAppBridge(t.Context(), st, &Runtime{Client: client}, bridge, opts)
	require.NoError(err)
	assert.Equal(int64(0), sum.MessagesAdded)
	assert.Equal(int64(0), sum.MessagesUpdated)
	assert.Equal(int64(5), sum.MessagesProcessed, "the month-old message is outside the window")
	assert.Equal(int64(4), fetches.Load()-before, "bridge messages are refetched to check redactions and replies")
}

func TestOpenWhatsAppBridgeNeverWrites(t *testing.T) {
	f := newBridgeFixture(t)
	bridge, err := OpenWhatsAppBridge(t.Context(), f.path)
	require.NoError(t, err)
	defer func() { _ = bridge.Close() }()
	_, err = bridge.db.ExecContext(t.Context(), `INSERT INTO portal VALUES ('whatsapp', 'x', '', '!x:example.org', 'x')`)
	require.Error(t, err)
	assert.True(t, strings.Contains(strings.ToLower(err.Error()), "readonly") || strings.Contains(strings.ToLower(err.Error()), "read-only"), err.Error())
}

func TestWhatsAppBridgeRetriesFailedHistoryAndRedactions(t *testing.T) {
	const me = "@me:example.org"
	f := newBridgeFixture(t)
	f.exec(t, `INSERT INTO user_login VALUES ('whatsapp', ?, '33600000001')`, me)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', '33611111111@s.whatsapp.net', '33600000001', '!dm:example.org', '')`)
	f.message(t, "33611111111@s.whatsapp.net", "33600000001", "33611111111@s.whatsapp.net", "WA-OLD", "$old", time.Now().Add(-30*24*time.Hour), 0)
	var status atomic.Int32
	status.Store(http.StatusUnauthorized)
	var redacted atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if code := int(status.Load()); code != 0 {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`{"errcode":"M_UNKNOWN_TOKEN","error":"retry"}`))
			return
		}
		if redacted.Load() {
			_, _ = w.Write([]byte(`{"type":"m.room.message","event_id":"$old","sender":"@a:example.org","unsigned":{"redacted_because":{"event_id":"$redact","type":"m.room.redaction"}},"content":{}}`))
			return
		}
		_, _ = w.Write([]byte(`{"type":"m.room.message","event_id":"$old","sender":"@a:example.org","content":{"msgtype":"m.text","body":"old"}}`))
	}))
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, id.UserID(me), "token")
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	bridge, err := OpenWhatsAppBridge(t.Context(), f.path)
	require.NoError(t, err)
	defer func() { _ = bridge.Close() }()
	runtime := &Runtime{Client: client}
	for _, code := range []int{http.StatusUnauthorized, http.StatusTooManyRequests, http.StatusBadRequest} {
		status.Store(int32(code))
		_, err = ImportWhatsAppBridge(t.Context(), st, runtime, bridge, WhatsAppBridgeOptions{UserID: me})
		require.Error(t, err)
	}
	status.Store(0)
	sum, err := ImportWhatsAppBridge(t.Context(), st, runtime, bridge, WhatsAppBridgeOptions{UserID: me})
	require.NoError(t, err)
	assert.Equal(t, int64(1), sum.MessagesAdded)
	redacted.Store(true)
	sum, err = ImportWhatsAppBridge(t.Context(), st, runtime, bridge, WhatsAppBridgeOptions{UserID: me, Full: true})
	require.NoError(t, err)
	assert.Equal(t, int64(1), sum.MessagesDeleted)
}

func TestWhatsAppBridgeSelectsAccountAndRooms(t *testing.T) {
	const me = "@me:example.org"
	f := newBridgeFixture(t)
	f.exec(t, `INSERT INTO user_login VALUES ('whatsapp', ?, '33600000001'), ('whatsapp', '@other:example.org', '41700000009')`, me)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', '33611111111@s.whatsapp.net', '33600000001', '!mine:example.org', ''), ('whatsapp', '41711111111@s.whatsapp.net', '41700000009', '!theirs:example.org', '')`)
	f.message(t, "33611111111@s.whatsapp.net", "33600000001", "33611111111@s.whatsapp.net", "MINE", "$mine", time.Now(), 0)
	f.message(t, "41711111111@s.whatsapp.net", "41700000009", "41711111111@s.whatsapp.net", "THEIRS", "$theirs", time.Now(), 0)
	bridge, err := OpenWhatsAppBridge(t.Context(), f.path)
	require.NoError(t, err)
	defer func() { _ = bridge.Close() }()
	rooms, err := bridge.PortalRooms(t.Context(), me)
	require.NoError(t, err)
	assert.Equal(t, []string{"!mine:example.org"}, rooms)
	snap, err := bridge.snapshot(t.Context(), me, time.Unix(0, 0), rooms)
	require.NoError(t, err)
	require.Len(t, snap.messages, 1)
	assert.Equal(t, "MINE", snap.messages[0].WAID)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { assert.Fail(t, "excluded room was fetched") }))
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, id.UserID(me), "token")
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	sum, err := ImportWhatsAppBridge(t.Context(), st, &Runtime{Client: client}, bridge, WhatsAppBridgeOptions{UserID: me, ExcludeRooms: rooms})
	require.NoError(t, err)
	assert.Zero(t, sum.MessagesProcessed)
}

func TestWhatsAppBridgeResumesAfterLongGap(t *testing.T) {
	const me = "@me:example.org"
	f := newBridgeFixture(t)
	f.exec(t, `INSERT INTO user_login VALUES ('whatsapp', ?, '33600000001')`, me)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', '33611111111@s.whatsapp.net', '33600000001', '!dm:example.org', '')`)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"type":"m.room.message","event_id":"$gap","sender":"@a:example.org","content":{"msgtype":"m.text","body":"gap"}}`))
	}))
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, id.UserID(me), "token")
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	bridge, err := OpenWhatsAppBridge(t.Context(), f.path)
	require.NoError(t, err)
	defer func() { _ = bridge.Close() }()
	runtime := &Runtime{Client: client}
	_, err = ImportWhatsAppBridge(t.Context(), st, runtime, bridge, WhatsAppBridgeOptions{UserID: me})
	require.NoError(t, err)
	source, err := st.GetSourceByTypeAndIdentifier(t.Context(), whatsAppSourceType, "+33600000001")
	require.NoError(t, err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sync_runs SET started_at = ? WHERE source_id = ? AND sync_type = ?`), time.Now().Add(-20*24*time.Hour), source.ID, WhatsAppBridgeSyncType)
	require.NoError(t, err)
	f.message(t, "33611111111@s.whatsapp.net", "33600000001", "33611111111@s.whatsapp.net", "GAP", "$gap", time.Now().Add(-15*24*time.Hour), 0)
	sum, err := ImportWhatsAppBridge(t.Context(), st, runtime, bridge, WhatsAppBridgeOptions{UserID: me})
	require.NoError(t, err)
	assert.Equal(t, int64(1), sum.MessagesAdded)
}

func TestWhatsAppBridgeEditPagination(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("from") == "" {
			_, _ = w.Write([]byte(`{"chunk":[],"next_batch":"second"}`))
			return
		}
		_, _ = w.Write([]byte(`{"chunk":[{"type":"m.room.message","event_id":"$edit","sender":"@a:example.org","origin_server_ts":2,"content":{"msgtype":"m.text","body":"* edited","m.new_content":{"msgtype":"m.text","body":"edited"},"m.relates_to":{"rel_type":"m.replace","event_id":"$original"}}}]}`))
	}))
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, "@me:example.org", "token")
	require.NoError(t, err)
	imp := &whatsAppBridgeImporter{client: client}
	original := &event.Event{ID: "$original", RoomID: "!room:example.org", Sender: "@a:example.org", Type: event.EventMessage, Timestamp: 1}
	edit, err := imp.latestEdit(t.Context(), original)
	require.NoError(t, err)
	require.NotNil(t, edit)
	assert.Equal(t, id.EventID("$edit"), edit.ID)
}

func TestWhatsAppBridgeEncryptedMessageAndEdit(t *testing.T) {
	const me = "@me:example.org"
	f := newBridgeFixture(t)
	f.exec(t, `INSERT INTO user_login VALUES ('whatsapp', ?, '33600000001')`, me)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', '33611111111@s.whatsapp.net', '33600000001', '!room:example.org', '')`)
	f.message(t, "33611111111@s.whatsapp.net", "33600000001", "33611111111@s.whatsapp.net", "ENCRYPTED", "$encrypted", time.Now(), 1)
	backup := newBackupFixture(t)
	original := backup.encrypted(t, "$encrypted", 1, event.EventMessage, map[string]any{"msgtype": "m.text", "body": "secret"})
	edit := backup.encrypted(t, "$edit", 2, event.EventMessage, map[string]any{"msgtype": "m.text", "body": "* revised", "m.new_content": map[string]any{"msgtype": "m.text", "body": "revised"}, "m.relates_to": map[string]any{"rel_type": "m.replace", "event_id": "$encrypted"}})
	mux := http.NewServeMux()
	backup.handle(t, mux)
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/event/{event}", func(w http.ResponseWriter, r *http.Request) { writeMatrixJSON(t, w, original) })
	mux.HandleFunc("GET /_matrix/client/v1/rooms/{room}/relations/{event}/m.replace", func(w http.ResponseWriter, r *http.Request) {
		writeMatrixJSON(t, w, map[string]any{"chunk": []*event.Event{edit}})
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, me, "token")
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	bridge, err := OpenWhatsAppBridge(t.Context(), f.path)
	require.NoError(t, err)
	defer func() { _ = bridge.Close() }()
	_, err = ImportWhatsAppBridge(t.Context(), st, &Runtime{Client: client}, bridge, WhatsAppBridgeOptions{UserID: me})
	require.ErrorContains(t, err, "backup key unavailable")
	_, err = ImportWhatsAppBridge(t.Context(), st, backupRuntime(t, server.URL, backup), bridge, WhatsAppBridgeOptions{UserID: me})
	require.NoError(t, err)
	source, err := st.GetSourceByTypeAndIdentifier(t.Context(), whatsAppSourceType, "+33600000001")
	require.NoError(t, err)
	ids, err := st.MessageExistsBatchContext(t.Context(), source.ID, []string{"ENCRYPTED"})
	require.NoError(t, err)
	body, err := st.GetMessageBodyText(t.Context(), ids["ENCRYPTED"])
	require.NoError(t, err)
	assert.Equal(t, "revised", body)
}

func TestWhatsAppBridgeRetriesRepliesAndStats(t *testing.T) {
	const me = "@me:example.org"
	f := newBridgeFixture(t)
	f.exec(t, `INSERT INTO user_login VALUES ('whatsapp', ?, '33600000001')`, me)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', '33611111111@s.whatsapp.net', '33600000001', '!room:example.org', '')`)
	now := time.Now()
	f.message(t, "33611111111@s.whatsapp.net", "33600000001", "33611111111@s.whatsapp.net", "REPLY", "$reply", now.Add(-time.Hour), 0)
	f.message(t, "33611111111@s.whatsapp.net", "33600000001", "33611111111@s.whatsapp.net", "TARGET", "$target", now, 0)
	var failing atomic.Bool
	failing.Store(true)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/event/{event}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("event") == "$target" && failing.Load() {
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte(`{"errcode":"M_UNAVAILABLE","error":"retry"}`))
			return
		}
		if r.PathValue("event") == "$reply" {
			_, _ = w.Write([]byte(`{"type":"m.room.message","event_id":"$reply","sender":"@a:example.org","content":{"msgtype":"m.text","body":"reply","m.relates_to":{"m.in_reply_to":{"event_id":"$target"}}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"type":"m.room.message","event_id":"$target","sender":"@a:example.org","content":{"msgtype":"m.text","body":"target"}}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, me, "token")
	require.NoError(t, err)
	client.DefaultHTTPRetries = 0
	st := testutil.NewTestStore(t)
	bridge, err := OpenWhatsAppBridge(t.Context(), f.path)
	require.NoError(t, err)
	defer func() { _ = bridge.Close() }()
	runtime := &Runtime{Client: client}
	_, err = ImportWhatsAppBridge(t.Context(), st, runtime, bridge, WhatsAppBridgeOptions{UserID: me})
	require.Error(t, err)
	failing.Store(false)
	_, err = ImportWhatsAppBridge(t.Context(), st, runtime, bridge, WhatsAppBridgeOptions{UserID: me})
	require.NoError(t, err)
	_, err = ImportWhatsAppBridge(t.Context(), st, runtime, bridge, WhatsAppBridgeOptions{UserID: me})
	require.NoError(t, err)
	source, err := st.GetSourceByTypeAndIdentifier(t.Context(), whatsAppSourceType, "+33600000001")
	require.NoError(t, err)
	ids, err := st.MessageExistsBatchContext(t.Context(), source.ID, []string{"REPLY", "TARGET"})
	require.NoError(t, err)
	var reply sql.NullInt64
	var count int
	err = st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT m.reply_to_message_id, c.message_count FROM messages m JOIN conversations c ON c.id = m.conversation_id WHERE m.id = ?`), ids["REPLY"]).Scan(&reply, &count)
	require.NoError(t, err)
	assert.Equal(t, ids["TARGET"], reply.Int64)
	assert.Equal(t, 2, count)
}

func TestWhatsAppBridgePartialFailureAndMissingRedaction(t *testing.T) {
	const me = "@me:example.org"
	const chat = "33611111111@s.whatsapp.net"
	f := newBridgeFixture(t)
	f.exec(t, `INSERT INTO user_login VALUES ('whatsapp', ?, '33600000001')`, me)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', ?, '33600000001', '!room:example.org', '')`, chat)
	now := time.Now()
	f.message(t, chat, "33600000001", chat, "FIRST", "$first", now.Add(-time.Hour), 0)
	f.message(t, chat, "33600000001", chat, "SECOND", "$second", now, 0)
	var failure atomic.Bool
	failure.Store(true)
	var redacted atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/event/{event}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("event") == "$second" && failure.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"errcode":"M_UNKNOWN_TOKEN"}`))
			return
		}
		if r.PathValue("event") == "$first" && redacted.Load() {
			_, _ = w.Write([]byte(`{"type":"m.room.message","event_id":"$first","unsigned":{"redacted_because":{"type":"m.room.redaction"}},"content":{}}`))
			return
		}
		_, _ = w.Write([]byte(`{"type":"m.room.message","event_id":"$first","sender":"@a:example.org","content":{"msgtype":"m.text","body":"hello"}}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, me, "token")
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	bridge, err := OpenWhatsAppBridge(t.Context(), f.path)
	require.NoError(t, err)
	defer func() { _ = bridge.Close() }()
	_, err = ImportWhatsAppBridge(t.Context(), st, &Runtime{Client: client}, bridge, WhatsAppBridgeOptions{UserID: me})
	require.Error(t, err)
	source, err := st.GetSourceByTypeAndIdentifier(t.Context(), whatsAppSourceType, "+33600000001")
	require.NoError(t, err)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT message_count FROM conversations WHERE source_id = ?`, source.ID).Scan(&count))
	assert.Equal(t, 1, count)
	failure.Store(false)
	_, err = ImportWhatsAppBridge(t.Context(), st, &Runtime{Client: client}, bridge, WhatsAppBridgeOptions{UserID: me})
	require.NoError(t, err)
	f.exec(t, `DELETE FROM message WHERE mxid = '$first'`)
	redacted.Store(true)
	sum, err := ImportWhatsAppBridge(t.Context(), st, &Runtime{Client: client}, bridge, WhatsAppBridgeOptions{UserID: me, Full: true})
	require.NoError(t, err)
	assert.Equal(t, int64(1), sum.MessagesDeleted)
	stored, err := st.StoredMessagesContext(t.Context(), source.ID, whatsAppBridgeRawFormat, []string{"FIRST"})
	require.NoError(t, err)
	assert.True(t, stored["FIRST"].DeletedFromSourceAt.Valid)
}

func TestWhatsAppBridgeDecryptFailureContinues(t *testing.T) {
	const me = "@me:example.org"
	const chat = "33611111111@s.whatsapp.net"
	f := newBridgeFixture(t)
	f.exec(t, `INSERT INTO user_login VALUES ('whatsapp', ?, '33600000001')`, me)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', ?, '33600000001', '!room:example.org', '')`, chat)
	f.message(t, chat, "33600000001", chat, "BAD", "$bad", time.Now().Add(-time.Minute), 0)
	f.message(t, chat, "33600000001", chat, "GOOD", "$good", time.Now(), 0)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/event/{event}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("event") == "$bad" {
			_, _ = w.Write([]byte(`{"type":"m.room.encrypted","event_id":"$bad","content":{}}`))
			return
		}
		_, _ = w.Write([]byte(`{"type":"m.room.message","event_id":"$good","sender":"@a:example.org","content":{"msgtype":"m.text","body":"hello"}}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, me, "token")
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	bridge, err := OpenWhatsAppBridge(t.Context(), f.path)
	require.NoError(t, err)
	defer func() { _ = bridge.Close() }()
	_, err = ImportWhatsAppBridge(t.Context(), st, &Runtime{Client: client}, bridge, WhatsAppBridgeOptions{UserID: me})
	require.ErrorContains(t, err, "backup key unavailable")
	source, err := st.GetSourceByTypeAndIdentifier(t.Context(), whatsAppSourceType, "+33600000001")
	require.NoError(t, err)
	ids, err := st.MessageExistsBatchContext(t.Context(), source.ID, []string{"BAD", "GOOD"})
	require.NoError(t, err)
	assert.Zero(t, ids["BAD"])
	assert.NotZero(t, ids["GOOD"])
	_, err = st.GetLastSuccessfulSyncByType(t.Context(), source.ID, WhatsAppBridgeSyncType)
	require.ErrorIs(t, err, store.ErrSyncRunNotFound)
}

func TestWhatsAppBridgeReactionsOnOlderMessage(t *testing.T) {
	const me = "@me:example.org"
	const chat = "33611111111@s.whatsapp.net"
	f := newBridgeFixture(t)
	f.exec(t, `INSERT INTO user_login VALUES ('whatsapp', ?, '33600000001')`, me)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', ?, '33600000001', '!room:example.org', '')`, chat)
	f.message(t, chat, "33600000001", chat, "OLD", "$old", time.Now().Add(-30*24*time.Hour), 0)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/event/{event}", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"type":"m.room.message","event_id":"$old","sender":"@a:example.org","content":{"msgtype":"m.text","body":"hello"}}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, me, "token")
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	bridge, err := OpenWhatsAppBridge(t.Context(), f.path)
	require.NoError(t, err)
	defer func() { _ = bridge.Close() }()
	opts := WhatsAppBridgeOptions{UserID: me}
	_, err = ImportWhatsAppBridge(t.Context(), st, &Runtime{Client: client}, bridge, opts)
	require.NoError(t, err)
	f.exec(t, `INSERT INTO reaction VALUES ('whatsapp', ?, '', ?, '👍', ?, '33600000001', ?)`, chat+":"+chat+":OLD", chat, chat, time.Now().UnixNano())
	sum, err := ImportWhatsAppBridge(t.Context(), st, &Runtime{Client: client}, bridge, opts)
	require.NoError(t, err)
	assert.Equal(t, int64(1), sum.MessagesProcessed)
	var value string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT reaction_value FROM reactions WHERE removed_at IS NULL`).Scan(&value))
	assert.Equal(t, "👍", value)
	f.exec(t, `UPDATE reaction SET emoji = '❤️'`)
	_, err = ImportWhatsAppBridge(t.Context(), st, &Runtime{Client: client}, bridge, opts)
	require.NoError(t, err)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT reaction_value FROM reactions WHERE removed_at IS NULL`).Scan(&value))
	assert.Equal(t, "❤️", value)
}

func TestWhatsAppBridgeLinksOldReplyWhenTargetArrivesLater(t *testing.T) {
	const me = "@me:example.org"
	const chat = "33611111111@s.whatsapp.net"
	f := newBridgeFixture(t)
	f.exec(t, `INSERT INTO user_login VALUES ('whatsapp', ?, '33600000001')`, me)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', ?, '33600000001', '!room:example.org', '')`, chat)
	f.message(t, chat, "33600000001", chat, "REPLY", "$reply", time.Now().Add(-30*24*time.Hour), 0)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/event/{event}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("event") == "$reply" {
			_, _ = w.Write([]byte(`{"type":"m.room.message","event_id":"$reply","sender":"@a:example.org","content":{"msgtype":"m.text","body":"reply","m.relates_to":{"m.in_reply_to":{"event_id":"$target"}}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"type":"m.room.message","event_id":"$target","sender":"@a:example.org","content":{"msgtype":"m.text","body":"target"}}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, me, "token")
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	bridge, err := OpenWhatsAppBridge(t.Context(), f.path)
	require.NoError(t, err)
	defer func() { _ = bridge.Close() }()
	runtime := &Runtime{Client: client}
	_, err = ImportWhatsAppBridge(t.Context(), st, runtime, bridge, WhatsAppBridgeOptions{UserID: me})
	require.NoError(t, err)
	source, err := st.GetSourceByTypeAndIdentifier(t.Context(), whatsAppSourceType, "+33600000001")
	require.NoError(t, err)
	ids, err := st.MessageExistsBatchContext(t.Context(), source.ID, []string{"REPLY"})
	require.NoError(t, err)
	var reply sql.NullInt64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT reply_to_message_id FROM messages WHERE id = ?`, ids["REPLY"]).Scan(&reply))
	assert.False(t, reply.Valid)
	f.message(t, chat, "33600000001", chat, "TARGET", "$target", time.Now(), 0)
	_, err = ImportWhatsAppBridge(t.Context(), st, runtime, bridge, WhatsAppBridgeOptions{UserID: me})
	require.NoError(t, err)
	ids, err = st.MessageExistsBatchContext(t.Context(), source.ID, []string{"REPLY", "TARGET"})
	require.NoError(t, err)
	require.NotZero(t, ids["TARGET"])
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT reply_to_message_id FROM messages WHERE id = ?`, ids["REPLY"]).Scan(&reply))
	assert.Equal(t, sql.NullInt64{Int64: ids["TARGET"], Valid: true}, reply)
}

func TestWhatsAppBridgePortalRoomsRequireValidLogin(t *testing.T) {
	const me = "@me:example.org"
	f := newBridgeFixture(t)
	f.exec(t, `INSERT INTO user_login VALUES ('whatsapp', ?, 'bad'), ('whatsapp', ?, '33600000001')`, me, me)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', '111@s.whatsapp.net', 'bad', '!bad-dm:example.org', ''), ('whatsapp', '222@g.us', '', '!bad-group:example.org', ''), ('whatsapp', '333@g.us', '', '!shared-group:example.org', '')`)
	f.exec(t, `INSERT INTO user_portal VALUES ('whatsapp', ?, 'bad', '222@g.us', ''), ('whatsapp', ?, 'bad', '333@g.us', ''), ('whatsapp', ?, '33600000001', '333@g.us', '')`, me, me, me)
	bridge, err := OpenWhatsAppBridge(t.Context(), f.path)
	require.NoError(t, err)
	defer func() { _ = bridge.Close() }()
	rooms, err := bridge.PortalRooms(t.Context(), me)
	require.NoError(t, err)
	assert.Equal(t, []string{"!shared-group:example.org"}, rooms)
}
