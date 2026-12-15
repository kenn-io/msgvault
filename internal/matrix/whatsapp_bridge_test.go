package matrix

import (
	"database/sql"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func TestSplitBridgeMessageID(t *testing.T) {
	sender, waID, ok := splitBridgeMessageID("123@g.us:456@lid:3EB0ABC")
	assert.True(t, ok)
	assert.Equal(t, "456@lid", sender)
	assert.Equal(t, "3EB0ABC", waID)
	sender, waID, ok = splitBridgeMessageID("123@g.us:456@lid:abc:def")
	assert.True(t, ok)
	assert.Equal(t, "456@lid", sender)
	assert.Equal(t, "abc:def", waID)

	_, _, ok = splitBridgeMessageID("other@g.us:456@lid:3EB0ABC")
	assert.True(t, ok, "a re-keyed portal retains its original message key")
	_, _, ok = splitBridgeMessageID("123@g.us:456@lid:")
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
	assert.Equal(t, "888@lid", snap.canonicalChat("888@lid"))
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
	now := time.Now()

	f := newBridgeFixture(t)
	f.exec(t, `INSERT INTO user_login VALUES ('whatsapp', ?, '33600000001')`, me)
	f.exec(t, `INSERT INTO user_login VALUES ('whatsapp', '@other:example.org', '41700000009')`)
	f.exec(t, `INSERT INTO whatsmeow_lid_map VALUES ('111', '33600000001'), ('222', '33611111111'), ('333', '33622222222')`)
	f.exec(t, `INSERT INTO whatsmeow_contacts VALUES ('33600000001:4@s.whatsapp.net', '33611111111@s.whatsapp.net', 'Alice', 'Alice Martin', 'ali', '')`)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', '41711111111@s.whatsapp.net', '41700000009', '!theirs:example.org', '')`)
	f.message(t, "41711111111@s.whatsapp.net", "41700000009", "41711111111@s.whatsapp.net", "THEIRS", "$theirs", now, 0)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', '222@lid', '33600000001', '!dm:example.org', 'Alice (WA)')`)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', '120363@g.us', '', '!group:example.org', 'Bike ride')`)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', '999@g.us', '', '!later:example.org', 'Later')`)
	f.exec(t, `INSERT INTO user_portal VALUES ('whatsapp', ?, '33600000001', '999@g.us', '')`, me)
	f.message(t, "999@g.us", "", "333@lid", "WA-INCLUDED", "$included", now.Add(-32*24*time.Hour), 0)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', 'status@broadcast', '33600000001', '!status:example.org', 'Status')`)
	f.exec(t, `INSERT INTO user_portal VALUES ('whatsapp', ?, '33600000001', '120363@g.us', '')`, me)
	f.message(t, "222@lid", "33600000001", "222@lid", "WA-IN", "$in", now.Add(-3*time.Hour), 0)
	f.exec(t, `UPDATE message SET id = ? WHERE mxid = ?`, "33611111111@s.whatsapp.net:222@lid:WA-IN", "$in")
	f.exec(t, `INSERT INTO reaction VALUES ('whatsapp', ?, '', '333@lid', '👍', '222@lid', '33600000001', ?)`, "33611111111@s.whatsapp.net:222@lid:WA-IN", now.UnixNano())
	f.message(t, "222@lid", "33600000001", "111@lid", "WA-OUT", "$out", now.Add(-2*time.Hour), 1)
	f.message(t, "222@lid", "33600000001", "222@lid", "WA-DESKTOP", "$desktop", now.Add(-90*time.Minute), 0)
	f.message(t, "120363@g.us", "", "333@lid", "WA-GROUP", "$group", now.Add(-time.Hour), 0)
	f.message(t, "status@broadcast", "33600000001", "222@lid", "WA-STATUS", "$status", now.Add(-time.Hour), 0)
	f.message(t, "120363@g.us", "", "333@lid", "WA-OLD", "$old", now.Add(-30*24*time.Hour), 0)
	f.message(t, "120363@g.us", "", "333@lid", "WA-FAKE", "~fake:abc", now.Add(-time.Hour), 0)
	f.message(t, "120363@g.us", "", "333@lid", "WA-BAD", "$bad", now.Add(-time.Hour), 0)

	events := map[string]string{
		"$included": `{"type":"m.room.message","event_id":"$included","room_id":"!later:example.org","sender":"@a:example.org","content":{"msgtype":"m.text","body":"included"}}`,
		"$in":       `{"type":"m.room.message","event_id":"$in","room_id":"!dm:example.org","sender":"@whatsapp_lid-222:example.org","origin_server_ts":1,"content":{"msgtype":"m.text","body":"hello"}}`,
		"$out":      `{"type":"m.room.message","event_id":"$out","room_id":"!dm:example.org","sender":"@me:example.org","origin_server_ts":2,"content":{"msgtype":"m.text","body":"> <@whatsapp_lid-222:example.org> hello\n\nhi bak","m.relates_to":{"m.in_reply_to":{"event_id":"$in"}}}}`,
		"$desktop":  `{"type":"m.room.message","event_id":"$desktop","room_id":"!dm:example.org","sender":"@whatsapp_lid-222:example.org","origin_server_ts":3,"content":{"msgtype":"m.text","body":"from desktop too"}}`,
		"$group":    `{"type":"m.room.message","event_id":"$group","room_id":"!group:example.org","sender":"@whatsapp_lid-333:example.org","origin_server_ts":4,"content":{"msgtype":"m.image","body":"pic.jpg","filename":"pic.jpg","url":"mxc://example.org/pic"}}`,
		"$old":      `{"type":"m.room.message","event_id":"$old","room_id":"!group:example.org","sender":"@whatsapp_lid-333:example.org","origin_server_ts":0,"content":{"msgtype":"m.text","body":"last month"}}`,
	}
	var fetches atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/joined_members", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"joined":{"@me:example.org":{},"@other:example.org":{}}}`))
	})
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
		if r.URL.Query().Get("from") == "" {
			_, _ = w.Write([]byte(`{"chunk":[],"next_batch":"second"}`))
			return
		}
		assert.Equal("second", r.URL.Query().Get("from"))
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
	assert.Equal([]string{"!dm:example.org", "!group:example.org", "!later:example.org"}, portals)

	opts := WhatsAppBridgeOptions{UserID: me, ExcludeRooms: []string{"!later:example.org"}}
	sum, err := ImportWhatsAppBridge(t.Context(), st, &Runtime{Client: client}, bridge, opts)
	require.NoError(err)
	assert.Equal(int64(1), sum.Logins, "only the logins of the syncing Matrix account are imported")
	assert.Equal(int64(4), sum.MessagesAdded, "first run is full, so last month's group message is included")
	assert.Equal(int64(1), sum.MessagesSkipped, "the Desktop copy is left alone")
	assert.Equal(int64(1), sum.ErrorsCount, "a refused event is counted and skipped, the fake one never fetched")

	count, err := st.CountMessagesForSource(source.ID)
	require.NoError(err)
	assert.Equal(int64(5), count, "the shared message is stored once")
	_, err = st.GetSourceByTypeAndIdentifier(t.Context(), whatsAppSourceType, "+41700000009")
	require.ErrorIs(err, store.ErrSourceNotFound)

	ids, err := st.MessageExistsBatch(source.ID, []string{"WA-IN", "WA-OUT", "WA-GROUP", "WA-OLD", "WA-DESKTOP"})
	require.NoError(err)
	body, err := st.GetMessageBodyText(t.Context(), ids["WA-OUT"])
	require.NoError(err)
	assert.Equal("hi back", body, "latest edit by the original sender wins")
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

	var reactions int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM reactions WHERE message_id = ?`), ids["WA-IN"]).Scan(&reactions))
	assert.Equal(1, reactions)

	// The next run revisits the window and refetches bridge-stored and refused events.
	before := fetches.Load()
	sum, err = ImportWhatsAppBridge(t.Context(), st, &Runtime{Client: client}, bridge, opts)
	require.NoError(err)
	assert.Equal(int64(0), sum.MessagesAdded)
	assert.Equal(int64(0), sum.MessagesUpdated)
	assert.Equal(int64(5), sum.MessagesProcessed, "the month-old message is outside the window")
	assert.Equal(int64(4), fetches.Load()-before, "bridge messages are refetched to check redactions and replies")
	f.message(t, "120363@g.us", "", "333@lid", "WA-LATE", "$late", now.Add(-31*24*time.Hour), 0)
	events["$late"] = `{"type":"m.room.message","event_id":"$late","room_id":"!group:example.org","sender":"@a:example.org","content":{"msgtype":"m.text","body":"late"}}`
	opts.ExcludeRooms = nil
	sum, err = ImportWhatsAppBridge(t.Context(), st, &Runtime{Client: client}, bridge, opts)
	require.NoError(err)
	assert.Equal(int64(2), sum.MessagesAdded, "old new history and a newly included room are imported")
	beforeExcluded := fetches.Load()
	excluded, err := ImportWhatsAppBridge(t.Context(), st, &Runtime{Client: client}, bridge, WhatsAppBridgeOptions{UserID: me, ExcludeRooms: portals})
	require.NoError(err)
	assert.Zero(excluded.MessagesProcessed)
	assert.Equal(beforeExcluded, fetches.Load())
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
	f.message(t, "33611111111@s.whatsapp.net", "33600000001", "33611111111@s.whatsapp.net", "WA-SECOND", "$second", time.Now().Add(-29*24*time.Hour), 0)
	var status atomic.Int32
	status.Store(http.StatusUnauthorized)
	var redacted atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		eventID := "$old"
		if strings.HasSuffix(r.URL.Path, "/$second") {
			eventID = "$second"
		}
		if code := int(status.Load()); code != 0 && eventID == "$second" {
			w.WriteHeader(code)
			_, _ = w.Write([]byte(`{"errcode":"M_UNKNOWN_TOKEN","error":"retry"}`))
			return
		}
		if redacted.Load() >= 1 && eventID == "$old" || redacted.Load() >= 2 && eventID == "$second" {
			_, _ = fmt.Fprintf(w, `{"type":"m.room.message","event_id":%q,"sender":"@a:example.org","unsigned":{"redacted_because":{"event_id":"$redact","type":"m.room.redaction"}},"content":{}}`, eventID)
			return
		}
		_, _ = fmt.Fprintf(w, `{"type":"m.room.message","event_id":%q,"sender":"@a:example.org","content":{"msgtype":"m.text","body":"old"}}`, eventID)
	}))
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, id.UserID(me), "token")
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	client.DefaultHTTPRetries = 0
	bridge, err := OpenWhatsAppBridge(t.Context(), f.path)
	require.NoError(t, err)
	defer func() { _ = bridge.Close() }()
	runtime := &Runtime{Client: client}
	for _, code := range []int{http.StatusUnauthorized, http.StatusServiceUnavailable} {
		status.Store(int32(code))
		_, err = ImportWhatsAppBridge(t.Context(), st, runtime, bridge, WhatsAppBridgeOptions{UserID: me})
		require.Error(t, err)
	}
	source, err := st.GetSourceByTypeAndIdentifier(t.Context(), whatsAppSourceType, "+33600000001")
	require.NoError(t, err)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT message_count FROM conversations WHERE source_id = ?`), source.ID).Scan(&count))
	assert.Equal(t, 1, count)
	status.Store(0)
	sum, err := ImportWhatsAppBridge(t.Context(), st, runtime, bridge, WhatsAppBridgeOptions{UserID: me})
	require.NoError(t, err)
	assert.Equal(t, int64(1), sum.MessagesAdded)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT message_count FROM conversations WHERE source_id = ?`), source.ID).Scan(&count))
	assert.Equal(t, 2, count)
	redacted.Store(1)
	sum, err = ImportWhatsAppBridge(t.Context(), st, runtime, bridge, WhatsAppBridgeOptions{UserID: me, Full: true})
	require.NoError(t, err)
	assert.Equal(t, int64(1), sum.MessagesDeleted)
	f.exec(t, `DELETE FROM message WHERE mxid = '$second'`)
	redacted.Store(2)
	_, err = ImportWhatsAppBridge(t.Context(), st, runtime, bridge, WhatsAppBridgeOptions{UserID: me, Full: true})
	require.NoError(t, err)
	stored, err := st.StoredMessagesContext(t.Context(), source.ID, whatsAppBridgeRawFormat, []string{"WA-SECOND"})
	require.NoError(t, err)
	assert.True(t, stored["WA-SECOND"].DeletedFromSourceAt.Valid)
}

func TestWhatsAppBridgeHistoryWindowPerLogin(t *testing.T) {
	const me = "@me:example.org"
	f := newBridgeFixture(t)
	f.exec(t, `INSERT INTO user_login VALUES ('whatsapp', ?, '33600000001')`, me)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', '33611111111@s.whatsapp.net', '33600000001', '!dm:example.org', '')`)
	f.message(t, "33611111111@s.whatsapp.net", "33600000001", "33611111111@s.whatsapp.net", "OLD", "$old", time.Now().Add(-30*24*time.Hour), 0)
	var fetches atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		_, _ = w.Write([]byte(`{"type":"m.room.message","event_id":"$old","sender":"@a:example.org","content":{"msgtype":"m.text","body":"old"}}`))
	}))
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, me, "token")
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	bridge, err := OpenWhatsAppBridge(t.Context(), f.path)
	require.NoError(t, err)
	defer func() { _ = bridge.Close() }()
	_, err = ImportWhatsAppBridge(t.Context(), st, &Runtime{Client: client}, bridge, WhatsAppBridgeOptions{UserID: me})
	require.NoError(t, err)
	require.Equal(t, int32(1), fetches.Load())
	f.exec(t, `INSERT INTO user_login VALUES ('whatsapp', ?, '33600000002')`, me)
	_, err = ImportWhatsAppBridge(t.Context(), st, &Runtime{Client: client}, bridge, WhatsAppBridgeOptions{UserID: me})
	require.NoError(t, err)
	assert.Equal(t, int32(1), fetches.Load(), "a new login must not refetch another login's old messages")
}

func TestWhatsAppBridgeEncryptedMessageAndEdit(t *testing.T) {
	const me = "@me:example.org"
	f := newBridgeFixture(t)
	f.exec(t, `INSERT INTO user_login VALUES ('whatsapp', ?, '33600000001')`, me)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', '33611111111@s.whatsapp.net', '33600000001', '!room:example.org', '')`)
	f.message(t, "33611111111@s.whatsapp.net", "33600000001", "33611111111@s.whatsapp.net", "ENCRYPTED", "$encrypted", time.Now().Add(-time.Minute), 1)
	f.message(t, "33611111111@s.whatsapp.net", "33600000001", "33611111111@s.whatsapp.net", "GOOD", "$good", time.Now(), 0)
	backup := newBackupFixture(t)
	original := backup.encrypted(t, "$encrypted", 1, event.EventMessage, map[string]any{"msgtype": "m.text", "body": "secret"})
	edit := backup.encrypted(t, "$edit", 2, event.EventMessage, map[string]any{"msgtype": "m.text", "body": "* revised", "m.new_content": map[string]any{"msgtype": "m.text", "body": "revised"}, "m.relates_to": map[string]any{"rel_type": "m.replace", "event_id": "$encrypted"}})
	mux := http.NewServeMux()
	backup.handle(t, mux)
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/event/{event}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("event") == "$good" {
			_, _ = w.Write([]byte(`{"type":"m.room.message","event_id":"$good","sender":"@a:example.org","content":{"msgtype":"m.text","body":"hello"}}`))
			return
		}
		if r.PathValue("event") == "$plain" {
			_, _ = w.Write([]byte(`{"type":"m.room.message","event_id":"$plain","sender":"@member:example.org","content":{"msgtype":"m.text","body":"secret"}}`))
			return
		}
		writeMatrixJSON(t, w, original)
	})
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
	source, err := st.GetSourceByTypeAndIdentifier(t.Context(), whatsAppSourceType, "+33600000001")
	require.NoError(t, err)
	ids, err := st.MessageExistsBatchContext(t.Context(), source.ID, []string{"ENCRYPTED", "GOOD"})
	require.NoError(t, err)
	assert.Zero(t, ids["ENCRYPTED"])
	assert.NotZero(t, ids["GOOD"])
	_, err = st.GetLastSuccessfulSyncByType(t.Context(), source.ID, WhatsAppBridgeSyncType)
	require.ErrorIs(t, err, store.ErrSyncRunNotFound)
	_, err = ImportWhatsAppBridge(t.Context(), st, backupRuntime(t, server.URL, backup), bridge, WhatsAppBridgeOptions{UserID: me})
	require.NoError(t, err)
	ids, err = st.MessageExistsBatchContext(t.Context(), source.ID, []string{"ENCRYPTED"})
	require.NoError(t, err)
	body, err := st.GetMessageBodyText(t.Context(), ids["ENCRYPTED"])
	require.NoError(t, err)
	assert.Equal(t, "revised", body)
	plainEdit := backup.encrypted(t, "$plain-edit", 3, event.EventMessage, map[string]any{"msgtype": "m.text", "body": "* revised", "m.new_content": map[string]any{"msgtype": "m.text", "body": "revised"}, "m.relates_to": map[string]any{"rel_type": "m.replace", "event_id": "$plain"}})
	edit = plainEdit
	f.message(t, "33611111111@s.whatsapp.net", "33600000001", "33611111111@s.whatsapp.net", "PLAIN", "$plain", time.Now(), 1)
	_, err = ImportWhatsAppBridge(t.Context(), st, backupRuntime(t, server.URL, backup), bridge, WhatsAppBridgeOptions{UserID: me})
	require.NoError(t, err)
	ids, err = st.MessageExistsBatchContext(t.Context(), source.ID, []string{"PLAIN"})
	require.NoError(t, err)
	require.NotZero(t, ids["PLAIN"])
	backup.sessionResponse = map[string]any{"sessions": map[string]any{}}
	sum, err := ImportWhatsAppBridge(t.Context(), st, backupRuntime(t, server.URL, backup), bridge, WhatsAppBridgeOptions{UserID: me})
	require.NoError(t, err)
	assert.Equal(t, int64(2), sum.ErrorsCount)
	body, err = st.GetMessageBodyText(t.Context(), ids["PLAIN"])
	require.NoError(t, err)
	assert.Equal(t, "revised", body)
	backup.status = http.StatusServiceUnavailable
	_, err = ImportWhatsAppBridge(t.Context(), st, backupRuntime(t, server.URL, backup), bridge, WhatsAppBridgeOptions{UserID: me})
	require.ErrorIs(t, err, errRoomBackupFetch)
	backup.status = 0
	_, err = ImportWhatsAppBridge(t.Context(), st, &Runtime{Client: client}, bridge, WhatsAppBridgeOptions{UserID: me})
	require.ErrorContains(t, err, "backup key unavailable")
	body, err = st.GetMessageBodyText(t.Context(), ids["PLAIN"])
	require.NoError(t, err)
	assert.Equal(t, "revised", body)
}

func TestWhatsAppBridgeSkipsInaccessibleEdits(t *testing.T) {
	const me = "@me:example.org"
	const chat = "33611111111@s.whatsapp.net"
	f := newBridgeFixture(t)
	f.exec(t, `INSERT INTO user_login VALUES ('whatsapp', ?, '33600000001')`, me)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', ?, '33600000001', '!room:example.org', '')`, chat)
	f.message(t, chat, "33600000001", chat, "EDITED", "$edited", time.Now().Add(-time.Minute), 1)
	var status atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/relations/") {
			if code := int(status.Load()); code != 0 {
				w.WriteHeader(code)
				switch code {
				case http.StatusForbidden:
					_, _ = w.Write([]byte(`{"errcode":"M_FORBIDDEN","error":"refused"}`))
				case http.StatusNotFound:
					_, _ = w.Write([]byte(`{"errcode":"M_NOT_FOUND","error":"missing"}`))
				default:
					_, _ = w.Write([]byte(`{"errcode":"M_UNKNOWN_TOKEN","error":"expired"}`))
				}
				return
			}
			_, _ = w.Write([]byte(`{"chunk":[{"type":"m.room.message","event_id":"$edit","sender":"@a:example.org","origin_server_ts":2,"content":{"msgtype":"m.text","body":"* revised","m.new_content":{"msgtype":"m.text","body":"revised"},"m.relates_to":{"rel_type":"m.replace","event_id":"$edited"}}}]}`))
			return
		}
		eventID := "$edited"
		if strings.HasSuffix(r.URL.Path, "/$later") {
			eventID = "$later"
		}
		_, _ = fmt.Fprintf(w, `{"type":"m.room.message","event_id":%q,"sender":"@a:example.org","origin_server_ts":1,"content":{"msgtype":"m.text","body":"original"}}`, eventID)
	}))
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
	require.NoError(t, err)
	source, err := st.GetSourceByTypeAndIdentifier(t.Context(), whatsAppSourceType, "+33600000001")
	require.NoError(t, err)
	f.message(t, chat, "33600000001", chat, "LATER", "$later", time.Now(), 0)
	for _, code := range []int{http.StatusForbidden, http.StatusNotFound} {
		status.Store(int32(code))
		sum, syncErr := ImportWhatsAppBridge(t.Context(), st, runtime, bridge, WhatsAppBridgeOptions{UserID: me})
		require.NoError(t, syncErr)
		assert.Equal(t, int64(1), sum.ErrorsCount)
		ids, lookupErr := st.MessageExistsBatchContext(t.Context(), source.ID, []string{"EDITED", "LATER"})
		require.NoError(t, lookupErr)
		require.NotZero(t, ids["LATER"])
		body, bodyErr := st.GetMessageBodyText(t.Context(), ids["EDITED"])
		require.NoError(t, bodyErr)
		assert.Equal(t, "revised", body)
	}
	status.Store(http.StatusUnauthorized)
	_, err = ImportWhatsAppBridge(t.Context(), st, runtime, bridge, WhatsAppBridgeOptions{UserID: me})
	require.Error(t, err)
}

func TestWhatsAppBridgeLinksOldReplyWhenTargetArrivesLater(t *testing.T) {
	const me = "@me:example.org"
	const chat = "33611111111@s.whatsapp.net"
	f := newBridgeFixture(t)
	f.exec(t, `INSERT INTO user_login VALUES ('whatsapp', ?, '33600000001')`, me)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', ?, '33600000001', '!room:example.org', '')`, chat)
	f.message(t, chat, "33600000001", chat, "REPLY", "$reply", time.Now().Add(-30*24*time.Hour), 0)
	f.message(t, chat, "33600000001", chat, "DELETED", "$deleted", time.Now().Add(-25*24*time.Hour), 0)
	var deleted atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/event/{event}", func(w http.ResponseWriter, r *http.Request) {
		if r.PathValue("event") == "$deleted" {
			if deleted.Load() {
				_, _ = w.Write([]byte(`{"type":"m.room.message","event_id":"$deleted","sender":"@a:example.org","unsigned":{"redacted_because":{"event_id":"$redact","type":"m.room.redaction"}},"content":{}}`))
			} else {
				_, _ = w.Write([]byte(`{"type":"m.room.message","event_id":"$deleted","sender":"@a:example.org","content":{"msgtype":"m.text","body":"old"}}`))
			}
			return
		}
		if r.PathValue("event") == "$reply" {
			_, _ = w.Write([]byte(`{"type":"m.room.message","event_id":"$reply","sender":"@a:example.org","content":{"msgtype":"m.text","body":"reply","m.relates_to":{"m.in_reply_to":{"event_id":"$target"}}}}`))
			return
		}
		if r.PathValue("event") == "$gap" {
			_, _ = w.Write([]byte(`{"type":"m.room.message","event_id":"$gap","sender":"@a:example.org","content":{"msgtype":"m.text","body":"gap"}}`))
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
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT reply_to_message_id FROM messages WHERE id = ?`), ids["REPLY"]).Scan(&reply))
	assert.False(t, reply.Valid)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sync_runs SET started_at = ? WHERE source_id = ? AND sync_type = ?`), time.Now().Add(-20*24*time.Hour), source.ID, WhatsAppBridgeSyncType)
	require.NoError(t, err)
	f.exec(t, `DELETE FROM message WHERE mxid = '$deleted'`)
	deleted.Store(true)
	f.message(t, chat, "33600000001", chat, "GAP", "$gap", time.Now().Add(-15*24*time.Hour), 0)
	f.exec(t, `INSERT INTO whatsmeow_lid_map VALUES ('222', '33622222222')`)
	f.exec(t, `INSERT INTO reaction VALUES ('whatsapp', ?, '', ?, '👍', ?, '33600000001', ?), ('whatsapp', ?, '', ?, '👍', ?, '33600000001', ?)`, chat+":"+chat+":TARGET", "33611111111", chat, time.Now().UnixNano(), chat+":"+chat+":TARGET", "lid-222", chat, time.Now().UnixNano())
	f.message(t, chat, "33600000001", chat, "TARGET", "$target", time.Now(), 0)
	sum, err := ImportWhatsAppBridge(t.Context(), st, runtime, bridge, WhatsAppBridgeOptions{UserID: me})
	require.NoError(t, err)
	assert.Equal(t, int64(2), sum.MessagesAdded)
	stored, err := st.StoredMessagesContext(t.Context(), source.ID, whatsAppBridgeRawFormat, []string{"DELETED"})
	require.NoError(t, err)
	assert.True(t, stored["DELETED"].DeletedFromSourceAt.Valid)
	var reactionCount int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions WHERE removed_at IS NULL AND reaction_value = '👍'`).Scan(&reactionCount))
	assert.Equal(t, 2, reactionCount)
	f.exec(t, `UPDATE reaction SET emoji = '❤️'`)
	_, err = ImportWhatsAppBridge(t.Context(), st, runtime, bridge, WhatsAppBridgeOptions{UserID: me})
	require.NoError(t, err)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions WHERE removed_at IS NULL`).Scan(&reactionCount))
	assert.Equal(t, 2, reactionCount)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions WHERE removed_at IS NULL AND reaction_value = '❤️'`).Scan(&reactionCount))
	assert.Equal(t, 2, reactionCount)
	ids, err = st.MessageExistsBatchContext(t.Context(), source.ID, []string{"REPLY", "TARGET", "GAP"})
	assert.NotZero(t, ids["GAP"])
	require.NoError(t, err)
	require.NotZero(t, ids["TARGET"])
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT reply_to_message_id FROM messages WHERE id = ?`), ids["REPLY"]).Scan(&reply))
	assert.Equal(t, sql.NullInt64{Int64: ids["TARGET"], Valid: true}, reply)
}

func TestImportWhatsAppBridgeMedia(t *testing.T) {
	const me = "@me:example.org"
	f := newBridgeFixture(t)
	f.exec(t, `INSERT INTO user_login VALUES ('whatsapp', ?, '33600000001')`, me)
	f.exec(t, `INSERT INTO portal VALUES ('whatsapp', '120363@g.us', '', '!group:example.org', 'Group'), ('whatsapp', '41711111111@s.whatsapp.net', '33600000001', '!excluded:example.org', '')`)
	f.exec(t, `INSERT INTO user_portal VALUES ('whatsapp', ?, '33600000001', '120363@g.us', '')`, me)
	f.message(t, "120363@g.us", "", "33611111111@s.whatsapp.net", "PHOTO", "$photo", time.Now().Add(-30*24*time.Hour), 0)
	f.message(t, "41711111111@s.whatsapp.net", "33600000001", "41711111111@s.whatsapp.net", "EXCLUDED", "$excluded", time.Now(), 0)
	var fetches, downloads atomic.Int64
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/event/{event}", func(w http.ResponseWriter, r *http.Request) {
		fetches.Add(1)
		assert.Equal(t, "$photo", r.PathValue("event"))
		_, _ = w.Write([]byte(`{"type":"m.room.message","event_id":"$photo","sender":"@sender:example.org","content":{"msgtype":"m.image","body":"photo.jpg","url":"mxc://example.org/photo"}}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/joined_members", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"joined":{"@me:example.org":{},"@sender:example.org":{},"@third:example.org":{}}}`))
	})
	mux.HandleFunc("GET /_matrix/client/v1/media/download/example.org/photo", func(w http.ResponseWriter, _ *http.Request) {
		downloads.Add(1)
		_, _ = w.Write([]byte("photo bytes"))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	client, err := mautrix.NewClient(server.URL, id.UserID(me), "token")
	require.NoError(t, err)
	bridge, err := OpenWhatsAppBridge(t.Context(), f.path)
	require.NoError(t, err)
	t.Cleanup(func() { _ = bridge.Close() })
	st := testutil.NewTestStore(t)
	opts := WhatsAppBridgeOptions{UserID: me, ExcludeRooms: []string{"!excluded:example.org"}, NoMedia: true, AttachmentsDir: t.TempDir(), MediaPolicy: attachmentpolicy.Policy{MaxParticipants: 2}}
	_, err = ImportWhatsAppBridge(t.Context(), st, &Runtime{Client: client}, bridge, opts)
	require.NoError(t, err)
	source, err := st.GetSourceByTypeAndIdentifier(t.Context(), whatsAppSourceType, "+33600000001")
	require.NoError(t, err)
	ids, err := st.MessageExistsBatch(source.ID, []string{"PHOTO", "EXCLUDED"})
	require.NoError(t, err)
	require.NotContains(t, ids, "EXCLUDED")
	refs, err := st.MessageMatrixAttachments(t.Context(), ids["PHOTO"])
	require.NoError(t, err)
	require.Equal(t, attachmentpolicy.StateSkipped, refs["matrix:mxc://example.org/photo"].State)
	require.Zero(t, downloads.Load())
	opts.NoMedia = false
	_, err = ImportWhatsAppBridge(t.Context(), st, &Runtime{Client: client}, bridge, opts)
	require.NoError(t, err)
	require.EqualValues(t, 1, fetches.Load(), "old skipped media is not fetched while the policy excludes it")
	opts.NoMedia = true
	opts.MediaPolicy.MaxParticipants = 3
	_, err = ImportWhatsAppBridge(t.Context(), st, &Runtime{Client: client}, bridge, opts)
	require.NoError(t, err)
	refs, err = st.MessageMatrixAttachments(t.Context(), ids["PHOTO"])
	require.NoError(t, err)
	require.Equal(t, attachmentpolicy.StateSkipped, refs["matrix:mxc://example.org/photo"].State)
	require.EqualValues(t, 1, fetches.Load(), "old excluded media is not fetched with media disabled")
	opts.NoMedia = false
	_, err = ImportWhatsAppBridge(t.Context(), st, &Runtime{Client: client}, bridge, opts)
	require.NoError(t, err)
	refs, err = st.MessageMatrixAttachments(t.Context(), ids["PHOTO"])
	require.NoError(t, err)
	require.Equal(t, attachmentpolicy.StateStored, refs["matrix:mxc://example.org/photo"].State)
	file, err := os.ReadFile(filepath.Join(opts.AttachmentsDir, refs["matrix:mxc://example.org/photo"].StoragePath))
	require.NoError(t, err)
	require.Equal(t, "photo bytes", string(file))
	require.EqualValues(t, 1, downloads.Load())
	_, err = ImportWhatsAppBridge(t.Context(), st, &Runtime{Client: client}, bridge, opts)
	require.NoError(t, err)
	require.EqualValues(t, 2, fetches.Load(), "old stored media is not rewritten or fetched again")
}
