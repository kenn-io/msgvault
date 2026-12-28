package matrix

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"maunium.net/go/mautrix"
	"maunium.net/go/mautrix/event"
	"maunium.net/go/mautrix/id"
)

func TestImporterBackfillsJoinedRoomAndPersistsCheckpoint(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/state/m.room.name/", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"name":"Example room"}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/sync", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("offline", r.URL.Query().Get("set_presence"),
			"every Matrix sync request must keep the archival account offline")
		_, _ = w.Write([]byte(`{"next_batch":"next-1","rooms":{"join":{"!room:example.org":{"state":{"events":[{"type":"m.room.name","state_key":"","content":{"name":"Example room"}}]},"timeline":{"events":[{"type":"m.room.message","event_id":"$edit","sender":"@member:example.org","origin_server_ts":3000,"content":{"msgtype":"m.text","body":"* updated","m.new_content":{"msgtype":"m.text","body":"updated"},"m.relates_to":{"rel_type":"m.replace","event_id":"$one"}}},{"type":"m.room.message","event_id":"$foreign-edit","sender":"@intruder:example.org","origin_server_ts":3500,"content":{"msgtype":"m.text","body":"* replaced by someone else","m.new_content":{"msgtype":"m.text","body":"replaced by someone else"},"m.relates_to":{"rel_type":"m.replace","event_id":"$one"}}},{"type":"m.reaction","event_id":"$reaction","sender":"@archive:example.org","origin_server_ts":4000,"content":{"m.relates_to":{"rel_type":"m.annotation","event_id":"$one","key":"👍"}}},{"type":"m.reaction","event_id":"$reaction-removed","sender":"@archive:example.org","origin_server_ts":4250,"content":{"m.relates_to":{"rel_type":"m.annotation","event_id":"$one","key":"👎"}}},{"type":"m.room.redaction","event_id":"$redact-reaction","sender":"@archive:example.org","origin_server_ts":4500,"redacts":"$reaction-removed","content":{}},{"type":"m.room.redaction","event_id":"$redact-message","sender":"@archive:example.org","origin_server_ts":4750,"redacts":"$delete-me","content":{}},{"type":"org.matrix.msc4075.rtc.notification","event_id":"$unsupported-call","sender":"@member:example.org","origin_server_ts":4900,"content":{"notification_type":"ring"}},{"type":"m.room.encrypted","event_id":"$encrypted","sender":"@member:example.org","origin_server_ts":5000,"content":{"algorithm":"m.megolm.v1.aes-sha2","ciphertext":"opaque","session_id":"session","sender_key":"key"}},{"type":"m.room.message","event_id":"$reply","sender":"@archive:example.org","origin_server_ts":5500,"content":{"msgtype":"m.text","body":"reply","m.relates_to":{"m.in_reply_to":{"event_id":"$one"}}}},{"type":"m.room.message","event_id":"$image","sender":"@member:example.org","origin_server_ts":6000,"content":{"msgtype":"m.image","body":"photo.jpg","url":"mxc://example.org/image","info":{"mimetype":"image/jpeg","size":1234}}},{"type":"m.room.message","event_id":"$orphan-reply","sender":"@member:example.org","origin_server_ts":6500,"content":{"msgtype":"m.text","body":"visible reply","m.relates_to":{"m.in_reply_to":{"event_id":"$not-visible"}}}}],"prev_batch":"older-1"}}}}}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/!room:example.org/messages", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("older-1", r.URL.Query().Get("from"))
		assert.Equal("b", r.URL.Query().Get("dir"))
		_, _ = w.Write([]byte(`{"chunk":[{"type":"m.room.message","event_id":"$delete-me","sender":"@member:example.org","origin_server_ts":1500,"content":{"msgtype":"m.text","body":"remove this"}},{"type":"m.room.message","event_id":"$one","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.text","body":"original"}}],"end":""}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/user/@archive:example.org/account_data/m.direct", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"@member:example.org":["!room:example.org"]}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/!room:example.org/joined_members", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"joined":{"@archive:example.org":{"display_name":"Archive"},"@member:example.org":{"display_name":"Member"}}}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, id.UserID("@archive:example.org"), "token")
	require.NoError(err)

	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	sum, err := NewImporter(st, &Runtime{Client: client}).Import(t.Context(), ImportOptions{UserID: "@archive:example.org"})
	require.NoError(err)
	assert.Equal(int64(6), sum.MessagesAdded)
	assert.Equal(int64(1), sum.PendingEncrypted)
	assert.Equal(int64(1), sum.EventsSkipped)
	count, err := st.CountMessagesForSource(source.ID)
	require.NoError(err)
	assert.Equal(int64(5), count)
	before, after := testutil.SearchAroundFTSRebuild(t, st, "Member")
	assert.NotEmpty(before["Member"])
	assert.Equal(before, after)
	messageIDs, err := st.MessageExistsBatch(source.ID, []string{"$one", "$delete-me", "$encrypted", "$reply", "$image", "$orphan-reply"})
	require.NoError(err)
	body, err := st.GetMessageBodyText(t.Context(), messageIDs["$one"])
	require.NoError(err)
	assert.Equal("updated", body)
	originalRaw, err := st.GetMessageRaw(messageIDs["$one"])
	require.NoError(err)
	var original event.Event
	require.NoError(json.Unmarshal(originalRaw, &original))
	require.NoError(original.Content.ParseRaw(original.Type))
	assert.Equal(id.EventID("$one"), original.ID)
	assert.Equal("original", original.Content.AsMessage().Body)
	body, err = st.GetMessageBodyText(t.Context(), messageIDs["$encrypted"])
	require.NoError(err)
	assert.Equal(encryptedPlaceholder, body)
	rawRows, err := st.ScanArchivedRawMessages(source.ID, rawFormat, 0, 10)
	require.NoError(err)
	var encrypted event.Event
	for _, row := range rawRows {
		var evt event.Event
		require.NoError(json.Unmarshal(row.RawData, &evt))
		if evt.ID == "$encrypted" {
			encrypted = evt
		}
	}
	assert.Equal(id.RoomID("!room:example.org"), encrypted.RoomID)
	var replyToMessageID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT reply_to_message_id FROM messages WHERE id = ?`), messageIDs["$reply"]).Scan(&replyToMessageID))
	assert.Equal(messageIDs["$one"], replyToMessageID)
	var orphanReplyTargetValid bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT reply_to_message_id IS NOT NULL FROM messages WHERE id = ?`), messageIDs["$orphan-reply"]).Scan(&orphanReplyTargetValid))
	assert.False(orphanReplyTargetValid)
	var deletedAtValid bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT deleted_from_source_at IS NOT NULL FROM messages WHERE id = ?`), messageIDs["$delete-me"]).Scan(&deletedAtValid))
	assert.True(deletedAtValid)
	var reactions int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM reactions WHERE message_id = ?`), messageIDs["$one"]).Scan(&reactions))
	assert.Equal(1, reactions)
	var sourceReactionID string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT rse.source_reaction_id
		FROM reaction_source_events rse
		JOIN reactions r ON r.id = rse.reaction_id
		WHERE r.message_id = ?`), messageIDs["$one"]).Scan(&sourceReactionID))
	assert.Equal("$reaction", sourceReactionID)
	assert.Equal(int64(1), sum.RelationsUnresolved)
	var conversationType string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT conversation_type FROM conversations WHERE source_id = ?`), source.ID).Scan(&conversationType))
	assert.Equal("direct_chat", conversationType)
	run, err := st.GetLastSuccessfulSync(source.ID)
	require.NoError(err)
	state, err := loadSyncState(run.CursorAfter.String)
	require.NoError(err)
	assert.Equal("next-1", state.NextBatch)
	assert.True(state.Rooms["!room:example.org"].Backfilled)

	fullSummary, err := NewImporter(st, &Runtime{Client: client}).Import(t.Context(), ImportOptions{
		UserID: "@archive:example.org", Full: true,
	})
	require.NoError(err)
	assert.Equal(int64(0), fullSummary.MessagesAdded)
	assert.Equal(int64(1), fullSummary.RelationsUnresolved, "the orphan reply still has no target")
	body, err = st.GetMessageBodyText(t.Context(), messageIDs["$one"])
	require.NoError(err)
	assert.Equal("updated", body)
}

func TestImporterFullSyncIgnoresMalformedSavedCursor(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/sync", func(w http.ResponseWriter, r *http.Request) {
		assert.Empty(r.URL.Query().Get("since"))
		_, _ = w.Write([]byte(`{"next_batch":"fresh","rooms":{"join":{}}}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/user/@archive:example.org/account_data/m.direct", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, id.UserID("@archive:example.org"), "token")
	require.NoError(err)

	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	syncID, err := st.StartSync(source.ID, SourceType)
	require.NoError(err)
	require.NoError(st.CompleteSync(syncID, "malformed saved cursor"))

	_, err = NewImporter(st, &Runtime{Client: client}).Import(t.Context(), ImportOptions{
		UserID: source.Identifier, Full: true,
	})
	require.NoError(err)
}

func TestImporterDoesNotRecreateRemovedSource(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	_, _, err = st.RemoveSourceSerialized(t.Context(), source.ID)
	require.NoError(err)
	client, err := mautrix.NewClient("https://example.invalid", id.UserID(source.Identifier), "token")
	require.NoError(err)

	_, err = NewImporter(st, &Runtime{Client: client}).Import(t.Context(), ImportOptions{
		UserID: source.Identifier,
	})

	require.ErrorIs(err, store.ErrSourceNotFound)
	sources, listErr := st.ListSources(SourceType)
	require.NoError(listErr)
	assert.Empty(sources)
}

func TestRoomIncluded(t *testing.T) {
	tests := []struct {
		name    string
		include []string
		exclude []string
		want    bool
	}{
		{name: "all rooms by default", want: true},
		{name: "included room", include: []string{"!room:example.org"}, want: true},
		{name: "not in include list", include: []string{"!other:example.org"}},
		{name: "excluded room", exclude: []string{"!room:example.org"}},
		{name: "exclude wins", include: []string{"!room:example.org"}, exclude: []string{"!room:example.org"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, roomIncluded("!room:example.org", tt.include, tt.exclude))
		})
	}
}

func TestImporterReclassifiesDirectRoomAcrossFullAndIncrementalSync(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	var syncCalls int
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/sync", func(w http.ResponseWriter, _ *http.Request) {
		syncCalls++
		if syncCalls == 1 {
			_, _ = w.Write([]byte(`{"next_batch":"next-1","rooms":{"join":{"!room:example.org":{"state":{"events":[]},"timeline":{"events":[]}}}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"next_batch":"next-2","rooms":{"join":{}}}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/user/@archive:example.org/account_data/m.direct", func(w http.ResponseWriter, _ *http.Request) {
		if syncCalls == 1 || syncCalls == 3 {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		_, _ = w.Write([]byte(`{"@member:example.org":["!room:example.org"]}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/!room:example.org/joined_members", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"joined":{"@archive:example.org":{"display_name":"Archive"},"@member:example.org":{"display_name":"Member"}}}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, id.UserID("@archive:example.org"), "token")
	require.NoError(err)

	st := testutil.NewTestStore(t)
	_, err = st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	importer := NewImporter(st, &Runtime{Client: client})
	_, err = importer.Import(t.Context(), ImportOptions{UserID: "@archive:example.org"})
	require.NoError(err)
	_, err = NewImporter(st, &Runtime{Client: client}).Import(t.Context(), ImportOptions{UserID: "@archive:example.org"})
	require.NoError(err)
	var conversationType string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT conversation_type FROM conversations WHERE source_conversation_id = ?`), "!room:example.org").Scan(&conversationType))
	assert.Equal("direct_chat", conversationType)
	_, err = NewImporter(st, &Runtime{Client: client}).Import(t.Context(), ImportOptions{UserID: "@archive:example.org", Full: true})
	require.NoError(err)
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT conversation_type FROM conversations WHERE source_conversation_id = ?`), "!room:example.org").Scan(&conversationType))
	assert.Equal("group_chat", conversationType)
}

func TestImporterEmptyRoomNameUsesMemberFallback(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	var syncCalls int
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/state/m.room.name/", func(w http.ResponseWriter, _ *http.Request) {
		if syncCalls == 1 {
			_, _ = w.Write([]byte(`{"name":"Named room"}`))
		} else {
			_, _ = w.Write([]byte(`{}`))
		}
	})
	mux.HandleFunc("GET /_matrix/client/v3/sync", func(w http.ResponseWriter, _ *http.Request) {
		syncCalls++
		name := "Named room"
		if syncCalls > 1 {
			name = ""
		}
		_, _ = fmt.Fprintf(w, `{"next_batch":"next-%d","rooms":{"join":{"!room:example.org":{"state":{"events":[{"type":"m.room.name","state_key":"","content":{"name":%q}}]},"timeline":{"events":[]}}}}}`, syncCalls, name)
	})
	mux.HandleFunc("GET /_matrix/client/v3/user/@archive:example.org/account_data/m.direct", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/!room:example.org/joined_members", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"joined":{"@archive:example.org":{"display_name":"Archive"},"@member:example.org":{"display_name":"Member fallback"}}}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, id.UserID("@archive:example.org"), "token")
	require.NoError(err)

	st := testutil.NewTestStore(t)
	_, err = st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	_, err = NewImporter(st, &Runtime{Client: client}).Import(t.Context(), ImportOptions{UserID: "@archive:example.org"})
	require.NoError(err)
	_, err = NewImporter(st, &Runtime{Client: client}).Import(t.Context(), ImportOptions{UserID: "@archive:example.org"})
	require.NoError(err)
	var title string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT title FROM conversations WHERE source_conversation_id = ?`), "!room:example.org").Scan(&title))
	assert.Equal("Member fallback", title)
}

func TestLatestEditWinsOriginalAtEqualTimestamp(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "!room:example.org", "group_chat", "Example")
	require.NoError(err)
	client, err := mautrix.NewClient("https://example.invalid", id.UserID("@archive:example.org"), "token")
	require.NoError(err)
	imp := NewImporter(st, &Runtime{Client: client})
	sum := &ImportSummary{}
	require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID,
		matrixTestEvent(t, `{"type":"m.room.message","event_id":"$z-original","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.text","body":"original"}}`), attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID,
		matrixTestEvent(t, `{"type":"m.room.message","event_id":"$a-edit","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.text","body":"* edited","m.new_content":{"msgtype":"m.text","body":"edited"},"m.relates_to":{"rel_type":"m.replace","event_id":"$z-original"}}}`), attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	messageIDs, err := st.MessageExistsBatch(source.ID, []string{"$z-original"})
	require.NoError(err)
	body, err := st.GetMessageBodyText(t.Context(), messageIDs["$z-original"])
	require.NoError(err)
	assert.Equal("edited", body)
}

func TestImporterSkipsFirstSeenStrippedMessage(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "!room:example.org", "group_chat", "Example")
	require.NoError(err)
	client, err := mautrix.NewClient("https://example.invalid", id.UserID("@archive:example.org"), "token")
	require.NoError(err)
	imp := NewImporter(st, &Runtime{Client: client})
	require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID,
		matrixTestEvent(t, `{"type":"m.room.message","event_id":"$already-redacted","sender":"@member:example.org","origin_server_ts":1000,"content":{},"unsigned":{"redacted_because":{"type":"m.room.redaction","event_id":"$redaction","sender":"@member:example.org","content":{}}}}`), attachmentpolicy.Conversation{}, ImportOptions{}, &ImportSummary{}))
	messageIDs, err := st.MessageExistsBatch(source.ID, []string{"$already-redacted"})
	require.NoError(err)
	assert.Zero(messageIDs["$already-redacted"])
}

func TestImporterKeepsNewestEditAndRecomputesAfterRedaction(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "!room:example.org", "group_chat", "Example")
	require.NoError(err)
	imp := NewImporter(st, &Runtime{Client: relationsClient(t, map[id.EventID]string{
		"$original": `{"type":"m.room.message","event_id":"$older","sender":"@member:example.org","origin_server_ts":2000,"content":{"msgtype":"m.text","body":"* old","m.new_content":{"msgtype":"m.text","body":"old"},"m.relates_to":{"rel_type":"m.replace","event_id":"$original"}}}`,
	})})
	sum := &ImportSummary{}

	original := matrixTestEvent(t, `{"type":"m.room.message","event_id":"$original","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.text","body":"original"}}`)
	newer := matrixTestEvent(t, `{"type":"m.room.message","event_id":"$newer","sender":"@member:example.org","origin_server_ts":3000,"content":{"msgtype":"m.text","body":"* newer version","m.new_content":{"msgtype":"m.text","body":"newer version"},"m.relates_to":{"rel_type":"m.replace","event_id":"$original"}}}`)
	older := matrixTestEvent(t, `{"type":"m.room.message","event_id":"$older","sender":"@member:example.org","origin_server_ts":2000,"content":{"msgtype":"m.text","body":"* old","m.new_content":{"msgtype":"m.text","body":"old"},"m.relates_to":{"rel_type":"m.replace","event_id":"$original"}}}`)
	redaction := matrixTestEvent(t, `{"type":"m.room.redaction","event_id":"$redact","sender":"@member:example.org","origin_server_ts":4000,"redacts":"$newer","content":{}}`)
	for _, evt := range []*event.Event{original, newer, older} {
		require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID, evt, attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	}
	messageIDs, err := st.MessageExistsBatch(source.ID, []string{"$original"})
	require.NoError(err)
	body, err := st.GetMessageBodyText(t.Context(), messageIDs["$original"])
	require.NoError(err)
	assert.Equal("newer version", body, "an older edit from a later sync must not win")
	var sizeEstimate int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT size_estimate FROM messages WHERE id = ?`), messageIDs["$original"]).Scan(&sizeEstimate))
	assert.Equal(int64(len("newer version")), sizeEstimate)
	labelID, err := st.EnsureLabel(t.Context(), source.ID, "local-review", "Local review", "user")
	require.NoError(err)
	require.NoError(st.AddMessageLabels(t.Context(), messageIDs["$original"], []int64{labelID}))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE messages SET embed_gen = 7 WHERE id = ?`), messageIDs["$original"])
	require.NoError(err)
	require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID, original, attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	var embedGen int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT embed_gen FROM messages WHERE id = ?`), messageIDs["$original"]).Scan(&embedGen))
	assert.Equal(int64(7), embedGen, "unchanged full replay must preserve the selected edit's embedding generation")
	labelIDs, err := st.MessageLabelIDsContext(t.Context(), messageIDs["$original"])
	require.NoError(err)
	assert.Equal([]int64{labelID}, labelIDs, "provider replay must preserve locally assigned labels")
	require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID, redaction, attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	body, err = st.GetMessageBodyText(t.Context(), messageIDs["$original"])
	require.NoError(err)
	assert.Equal("old", body, "redacting the winning edit selects the latest survivor")
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT size_estimate FROM messages WHERE id = ?`), messageIDs["$original"]).Scan(&sizeEstimate))
	assert.Equal(int64(len("old")), sizeEstimate)
}

func TestImporterRejectsCrossRoomRelations(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	roomA, err := st.EnsureConversationWithType(source.ID, "!room-a:example.org", "group_chat", "Room A")
	require.NoError(err)
	roomB, err := st.EnsureConversationWithType(source.ID, "!room-b:example.org", "group_chat", "Room B")
	require.NoError(err)
	client, err := mautrix.NewClient("https://example.invalid", id.UserID("@archive:example.org"), "token")
	require.NoError(err)
	imp := NewImporter(st, &Runtime{Client: client})
	sum := &ImportSummary{}
	original := matrixTestEvent(t, `{"type":"m.room.message","event_id":"$room-a-message","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.text","body":"room A"}}`)
	edit := matrixTestEvent(t, `{"type":"m.room.message","event_id":"$room-a-edit","sender":"@member:example.org","origin_server_ts":2000,"content":{"msgtype":"m.text","body":"* edited","m.new_content":{"msgtype":"m.text","body":"edited"},"m.relates_to":{"rel_type":"m.replace","event_id":"$room-a-message"}}}`)
	reaction := matrixTestEvent(t, `{"type":"m.reaction","event_id":"$room-a-reaction","sender":"@member:example.org","origin_server_ts":3000,"content":{"m.relates_to":{"rel_type":"m.annotation","event_id":"$room-a-message","key":"ok"}}}`)
	for _, evt := range []*event.Event{original, edit, reaction} {
		require.NoError(imp.persistEvent(t.Context(), source.ID, roomA, evt, attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	}
	crossRoomReaction := matrixTestEvent(t, `{"type":"m.reaction","event_id":"$room-b-reaction","sender":"@member:example.org","origin_server_ts":4000,"content":{"m.relates_to":{"rel_type":"m.annotation","event_id":"$room-a-message","key":"no"}}}`)
	require.NoError(imp.persistEvent(t.Context(), source.ID, roomB, crossRoomReaction, attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	for i, target := range []string{"$room-a-message", "$room-a-edit", "$room-a-reaction"} {
		redaction := matrixTestEvent(t, fmt.Sprintf(`{"type":"m.room.redaction","event_id":"$room-b-redaction-%d","sender":"@member:example.org","origin_server_ts":%d,"redacts":%q,"content":{}}`, i, 5000+i, target))
		if err := imp.persistEvent(t.Context(), source.ID, roomB, redaction, attachmentpolicy.Conversation{}, ImportOptions{}, sum); err != nil {
			require.ErrorIs(err, errRelationTargetMissing)
		}
	}
	var reactions int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions`).Scan(&reactions))
	assert.Equal(1, reactions)
	messageIDs, err := st.MessageExistsBatch(source.ID, []string{"$room-a-message"})
	require.NoError(err)
	body, err := st.GetMessageBodyText(t.Context(), messageIDs["$room-a-message"])
	require.NoError(err)
	assert.Equal("edited", body)
	var deleted bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT deleted_from_source_at IS NOT NULL FROM messages WHERE id = ?`),
		messageIDs["$room-a-message"]).Scan(&deleted))
	assert.False(deleted)
}

func TestImporterDoesNotRestoreRedactedRelationPayloads(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "!room:example.org", "group_chat", "Example")
	require.NoError(err)
	imp := NewImporter(st, &Runtime{Client: relationsClient(t, nil)})
	sum := &ImportSummary{}
	original := matrixTestEvent(t, `{"type":"m.room.message","event_id":"$original","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.text","body":"original"}}`)
	reaction := matrixTestEvent(t, `{"type":"m.reaction","event_id":"$reaction","sender":"@member:example.org","origin_server_ts":2000,"content":{"m.relates_to":{"rel_type":"m.annotation","event_id":"$original","key":"ok"}}}`)
	edit := matrixTestEvent(t, `{"type":"m.room.message","event_id":"$edit","sender":"@member:example.org","origin_server_ts":3000,"content":{"msgtype":"m.text","body":"* edited","m.new_content":{"msgtype":"m.text","body":"edited"},"m.relates_to":{"rel_type":"m.replace","event_id":"$original"}}}`)
	for _, evt := range []*event.Event{original, reaction, edit} {
		require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID, evt, attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	}
	for _, target := range []string{"$reaction", "$edit"} {
		redaction := matrixTestEvent(t, `{"type":"m.room.redaction","event_id":"$redact","sender":"@member:example.org","origin_server_ts":4000,"redacts":"`+target+`","content":{}}`)
		require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID, redaction, attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	}
	// The homeserver serves redacted events stripped, with the redaction attached.
	for _, eventID := range []string{"$reaction", "$edit"} {
		stripped := matrixTestEvent(t, `{"type":"m.room.message","event_id":"`+eventID+`","sender":"@member:example.org","origin_server_ts":2000,"content":{},"unsigned":{"redacted_because":{"type":"m.room.redaction","event_id":"$redact","sender":"@member:example.org","content":{}}}}`)
		require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID, stripped, attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	}
	var reactions int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions`).Scan(&reactions))
	assert.Zero(reactions)
	messageIDs, err := st.MessageExistsBatch(source.ID, []string{"$original"})
	require.NoError(err)
	body, err := st.GetMessageBodyText(t.Context(), messageIDs["$original"])
	require.NoError(err)
	assert.Equal("original", body)
}

func TestImporterFullReplayPreservesRedactedMessageContent(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "!room:example.org", "group_chat", "Example")
	require.NoError(err)
	client, err := mautrix.NewClient("https://example.invalid", id.UserID("@archive:example.org"), "token")
	require.NoError(err)
	imp := NewImporter(st, &Runtime{Client: client})
	sum := &ImportSummary{}
	require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID,
		matrixTestEvent(t, `{"type":"m.room.message","event_id":"$one","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.text","body":"retained"}}`), attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID,
		matrixTestEvent(t, `{"type":"m.room.message","event_id":"$one","sender":"@member:example.org","origin_server_ts":1000,"content":{},"unsigned":{"redacted_because":{"type":"m.room.redaction","event_id":"$redaction","sender":"@member:example.org","content":{}}}}`), attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	messageIDs, err := st.MessageExistsBatch(source.ID, []string{"$one"})
	require.NoError(err)
	body, err := st.GetMessageBodyText(t.Context(), messageIDs["$one"])
	require.NoError(err)
	assert.Equal("retained", body)
	var deleted bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT deleted_from_source_at IS NOT NULL FROM messages WHERE id = ?`), messageIDs["$one"]).Scan(&deleted))
	assert.True(deleted)
}

func TestImporterAppliesTargetOfStrippedRedaction(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "!room:example.org", "group_chat", "Example")
	require.NoError(err)
	client, err := mautrix.NewClient("https://example.invalid", "@archive:example.org", "token")
	require.NoError(err)
	imp := NewImporter(st, &Runtime{Client: client})
	sum := &ImportSummary{}
	require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID,
		matrixTestEvent(t, `{"type":"m.room.message","event_id":"$message","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.text","body":"retained"}}`), attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID,
		matrixTestEvent(t, `{"type":"m.room.redaction","event_id":"$redaction","sender":"@member:example.org","origin_server_ts":2000,"content":{"redacts":"$message"},"unsigned":{"redacted_because":{"type":"m.room.redaction","event_id":"$redact-redaction","sender":"@member:example.org","content":{}}}}`), attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	messageIDs, err := st.MessageExistsBatch(source.ID, []string{"$message"})
	require.NoError(err)
	var deleted bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT deleted_from_source_at IS NOT NULL FROM messages WHERE id = ?`), messageIDs["$message"]).Scan(&deleted))
	assert.True(deleted)
}

func TestImporterFullReplayRedactedEditDoesNotCreateMessage(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "!room:example.org", "group_chat", "Example")
	require.NoError(err)
	imp := NewImporter(st, &Runtime{Client: relationsClient(t, nil)})
	sum := &ImportSummary{}
	require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID,
		matrixTestEvent(t, `{"type":"m.room.message","event_id":"$original-edit-target","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.text","body":"original"}}`), attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID,
		matrixTestEvent(t, `{"type":"m.room.message","event_id":"$stripped-edit","sender":"@member:example.org","origin_server_ts":2000,"content":{"msgtype":"m.text","body":"* edited","m.new_content":{"msgtype":"m.text","body":"edited"},"m.relates_to":{"rel_type":"m.replace","event_id":"$original-edit-target"}}}`), attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID,
		matrixTestEvent(t, `{"type":"m.room.message","event_id":"$stripped-edit","sender":"@member:example.org","origin_server_ts":2000,"content":{},"unsigned":{"redacted_because":{"type":"m.room.redaction","event_id":"$redaction","sender":"@member:example.org","content":{}}}}`), attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	messageIDs, err := st.MessageExistsBatch(source.ID, []string{"$original-edit-target", "$stripped-edit"})
	require.NoError(err)
	assert.Zero(messageIDs["$stripped-edit"])
	body, err := st.GetMessageBodyText(t.Context(), messageIDs["$original-edit-target"])
	require.NoError(err)
	assert.Equal("original", body)
}

func matrixTestEvent(t *testing.T, raw string) *event.Event {
	t.Helper()
	var evt event.Event
	require.NoError(t, json.Unmarshal([]byte(raw), &evt))
	evt.RoomID = "!room:example.org"
	return &evt
}

func TestMessageBodyStripsMatrixReplyFallback(t *testing.T) {
	assert := assert.New(t)
	t.Parallel()
	content := &event.MessageEventContent{
		MsgType:       event.MsgText,
		Body:          "> <@other:example.org> quoted text\n>\nreply text",
		Format:        event.FormatHTML,
		FormattedBody: `<mx-reply><blockquote>quoted text</blockquote></mx-reply><p>reply <a href="https://example.org">text</a></p>`,
		RelatesTo:     &event.RelatesTo{InReplyTo: &event.InReplyTo{EventID: "$target"}},
	}
	originalBody := content.Body
	originalFormattedBody := content.FormattedBody

	body := messageBody(content)

	assert.Equal("reply text (https://example.org)", body)
	assert.NotContains(body, "quoted text")
	assert.Equal(originalBody, content.Body, "raw event content must remain unchanged")
	assert.Equal(originalFormattedBody, content.FormattedBody,
		"raw formatted event content must remain unchanged")
}

func TestOnlyMutatingMessageRelationsAreDeferred(t *testing.T) {
	assert := assert.New(t)
	reply := &event.Event{Type: event.EventMessage, Content: event.Content{Parsed: &event.MessageEventContent{
		MsgType:   event.MsgText,
		RelatesTo: &event.RelatesTo{InReplyTo: &event.InReplyTo{EventID: "$target"}},
	}}}
	assert.False(shouldDeferRelation(reply), "reply messages must exist before reactions are replayed")

	edit := &event.Event{Type: event.EventMessage, Content: event.Content{Parsed: &event.MessageEventContent{
		MsgType:   event.MsgText,
		RelatesTo: &event.RelatesTo{Type: event.RelReplace, EventID: "$target"},
	}}}
	assert.True(shouldDeferRelation(edit))
}

func TestPersistExistingReplyKeepsEditedBodyAndLinksTarget(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	conversationID, err := st.EnsureConversation(t.Context(), source.ID, "!room:example.org", "Example room")
	require.NoError(err)
	targetID, err := st.UpsertMessage(&store.Message{
		ConversationID: conversationID, SourceID: source.ID,
		SourceMessageID: "$target", MessageType: SourceType,
	})
	require.NoError(err)
	replyID, err := st.PersistMessage(&store.MessagePersistData{
		Message: &store.Message{
			ConversationID: conversationID, SourceID: source.ID,
			SourceMessageID: "$reply", MessageType: SourceType,
		},
		BodyText: sql.NullString{String: "newest edit", Valid: true},
	})
	require.NoError(err)
	reply := &event.Event{
		ID: "$reply", Type: event.EventMessage,
		Content: event.Content{Parsed: &event.MessageEventContent{
			MsgType: event.MsgText, Body: "original reply",
			RelatesTo: &event.RelatesTo{InReplyTo: &event.InReplyTo{EventID: "$target"}},
		}},
	}
	require.NoError(NewImporter(st, nil).persistEvent(
		t.Context(), source.ID, conversationID, reply, attachmentpolicy.Conversation{}, ImportOptions{}, &ImportSummary{},
	))
	body, err := st.GetMessageBodyText(t.Context(), replyID)
	require.NoError(err)
	assert.Equal("newest edit", body)
	var replyTo int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT reply_to_message_id FROM messages WHERE id = ?`), replyID).Scan(&replyTo))
	assert.Equal(targetID, replyTo)
}

func TestImporterResumesFailedRoomBackfillCheckpoint(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	var requestedFrom, requestedTo []string
	failedOnce := false
	var syncCalls int
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/sync", func(w http.ResponseWriter, _ *http.Request) {
		syncCalls++
		if syncCalls == 1 {
			_, _ = w.Write([]byte(`{"next_batch":"next-1","rooms":{"join":{"!room:example.org":{"state":{"events":[]},"timeline":{"events":[{"type":"m.room.message","event_id":"$recent","sender":"@member:example.org","origin_server_ts":3000,"content":{"msgtype":"m.text","body":"recent"}},{"type":"m.room.message","event_id":"$edit-oldest","sender":"@member:example.org","origin_server_ts":3500,"content":{"msgtype":"m.text","body":"* edited","m.new_content":{"msgtype":"m.text","body":"edited"},"m.relates_to":{"rel_type":"m.replace","event_id":"$oldest"}}}],"prev_batch":"older-1"}}}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"next_batch":"next-2","rooms":{"join":{"!room:example.org":{"state":{"events":[]},"timeline":{"events":[{"type":"m.room.message","event_id":"$new","sender":"@member:example.org","origin_server_ts":5000,"content":{"msgtype":"m.text","body":"new"}}],"limited":true,"prev_batch":"fresh-gap"}}}}}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/user/@archive:example.org/account_data/m.direct", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/!room:example.org/joined_members", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"joined":{"@archive:example.org":{"display_name":"Archive"},"@member:example.org":{"display_name":"Member"}}}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/!room:example.org/messages", func(w http.ResponseWriter, r *http.Request) {
		from := r.URL.Query().Get("from")
		requestedFrom = append(requestedFrom, from)
		requestedTo = append(requestedTo, r.URL.Query().Get("to"))
		if from == "fresh-gap" {
			_, _ = w.Write([]byte(`{"chunk":[{"type":"m.room.message","event_id":"$between","sender":"@member:example.org","origin_server_ts":4000,"content":{"msgtype":"m.text","body":"between"}}]}`))
			return
		}
		if from == "older-1" {
			_, _ = w.Write([]byte(`{"chunk":[{"type":"m.room.message","event_id":"$middle","sender":"@member:example.org","origin_server_ts":2000,"content":{"msgtype":"m.text","body":"middle"}}],"end":"older-2"}`))
			return
		}
		if !failedOnce {
			failedOnce = true
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte(`{"errcode":"M_UNKNOWN","error":"temporary test interruption"}`))
			return
		}
		_, _ = w.Write([]byte(`{"chunk":[{"type":"m.room.message","event_id":"$oldest","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.text","body":"oldest"}}],"end":""}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, id.UserID("@archive:example.org"), "token")
	require.NoError(err)

	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	options := ImportOptions{UserID: "@archive:example.org"}
	_, err = NewImporter(st, &Runtime{Client: client}).Import(t.Context(), options)
	require.Error(err)
	_, err = NewImporter(st, &Runtime{Client: client}).Import(t.Context(), options)
	require.NoError(err)
	require.Equal([]string{"older-1", "older-2", "fresh-gap", "older-2"}, requestedFrom)
	assert.Equal([]string{"", "", "next-1", ""}, requestedTo,
		"the gap after an interrupted first run stops at that run's sync token")

	count, err := st.CountMessagesForSource(source.ID)
	require.NoError(err)
	assert.Equal(int64(5), count)
	messages, err := st.MessageExistsBatch(source.ID, []string{"$oldest"})
	require.NoError(err)
	body, err := st.GetMessageBodyText(t.Context(), messages["$oldest"])
	require.NoError(err)
	assert.Equal("edited", body, "an edit deferred before the interruption applies once its target arrives")
}

func TestImporterAppliesBackfillEditsOldestFirst(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/sync", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"next_batch":"next","rooms":{"join":{"!room:example.org":{"state":{"events":[]},"timeline":{"events":[],"prev_batch":"newer-page"}}}}}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/user/@archive:example.org/account_data/m.direct", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/!room:example.org/joined_members", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"joined":{"@member:example.org":{"display_name":"Member"}}}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/!room:example.org/messages", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("from") == "newer-page" {
			_, _ = w.Write([]byte(`{"chunk":[],"end":"middle-page"}`))
			return
		}
		if r.URL.Query().Get("from") == "middle-page" {
			_, _ = w.Write([]byte(`{"chunk":[{"type":"m.room.message","event_id":"$latest-edit","sender":"@member:example.org","origin_server_ts":3000,"content":{"msgtype":"m.text","body":"* latest","m.new_content":{"msgtype":"m.text","body":"latest"},"m.relates_to":{"rel_type":"m.replace","event_id":"$original"}}}],"end":"older-page"}`))
			return
		}
		_, _ = w.Write([]byte(`{"chunk":[{"type":"m.room.message","event_id":"$older-edit","sender":"@member:example.org","origin_server_ts":2000,"content":{"msgtype":"m.text","body":"* older","m.new_content":{"msgtype":"m.text","body":"older"},"m.relates_to":{"rel_type":"m.replace","event_id":"$original"}}},{"type":"m.room.message","event_id":"$original","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.text","body":"original"}}],"end":""}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, id.UserID("@archive:example.org"), "token")
	require.NoError(err)

	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	_, err = NewImporter(st, &Runtime{Client: client}).Import(t.Context(), ImportOptions{UserID: "@archive:example.org"})
	require.NoError(err)
	messages, err := st.MessageExistsBatch(source.ID, []string{"$original"})
	require.NoError(err)
	body, err := st.GetMessageBodyText(t.Context(), messages["$original"])
	require.NoError(err)
	assert.Equal("latest", body)
}

func TestImporterFillsLimitedIncrementalTimelineGap(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	var gapRequests []string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/sync", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("since") == "next-1" {
			_, _ = w.Write([]byte(`{"next_batch":"next-2","rooms":{"join":{"!room:example.org":{"state":{"events":[]},"timeline":{"limited":true,"events":[{"type":"m.room.message","event_id":"$new","sender":"@member:example.org","origin_server_ts":3000,"content":{"msgtype":"m.text","body":"new"}}],"prev_batch":"gap-1"}}}}}`))
			return
		}
		_, _ = w.Write([]byte(`{"next_batch":"next-1","rooms":{"join":{"!room:example.org":{"state":{"events":[]},"timeline":{"events":[{"type":"m.room.message","event_id":"$known","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.text","body":"known"}}],"prev_batch":"initial-backfill"}}}}}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/user/@archive:example.org/account_data/m.direct", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/!room:example.org/joined_members", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"joined":{"@archive:example.org":{"display_name":"Archive"},"@member:example.org":{"display_name":"Member"}}}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/!room:example.org/messages", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		switch query.Get("from") {
		case "initial-backfill":
			_, _ = w.Write([]byte(`{"chunk":[{"type":"m.room.message","event_id":"$old","sender":"@member:example.org","origin_server_ts":500,"content":{"msgtype":"m.text","body":"old"}}]}`))
		case "gap-1":
			gapRequests = append(gapRequests, query.Get("to"))
			// An empty page with an end token is not the end of the gap.
			_, _ = w.Write([]byte(`{"chunk":[],"end":"gap-2"}`))
		case "gap-2":
			gapRequests = append(gapRequests, query.Get("to"))
			_, _ = w.Write([]byte(`{"chunk":[{"type":"m.room.message","event_id":"$gap","sender":"@member:example.org","origin_server_ts":2000,"content":{"msgtype":"m.text","body":"gap"}}]}`))
		default:
			http.Error(w, "unexpected history cursor", http.StatusBadRequest)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, id.UserID("@archive:example.org"), "token")
	require.NoError(err)

	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	opts := ImportOptions{UserID: "@archive:example.org"}
	_, err = NewImporter(st, &Runtime{Client: client}).Import(t.Context(), opts)
	require.NoError(err)
	second, err := NewImporter(st, &Runtime{Client: client}).Import(t.Context(), opts)
	require.NoError(err)
	assert.Equal(int64(2), second.MessagesAdded)
	assert.Equal([]string{"next-1", "next-1"}, gapRequests, "the gap walk stops at the previous sync token")

	count, err := st.CountMessagesForSource(source.ID)
	require.NoError(err)
	assert.Equal(int64(4), count)
	run, err := st.GetLastSuccessfulSync(source.ID)
	require.NoError(err)
	state, err := loadSyncState(run.CursorAfter.String)
	require.NoError(err)
	assert.Equal(&RoomState{Backfilled: true, SyncedTo: "next-2"}, state.Rooms["!room:example.org"])
}

func TestImporterResumesInterruptedGapFromSavedPage(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	msg := func(eventID string, ts int) string {
		return fmt.Sprintf(`{"type":"m.room.message","event_id":"%s","sender":"@member:example.org","origin_server_ts":%d,"content":{"msgtype":"m.text","body":"%s"}}`, eventID, ts, eventID)
	}
	var historyRequests []string
	var resumedSyncs int
	failed := map[string]bool{}
	interruptOnce := func(w http.ResponseWriter, page string) bool {
		if failed[page] {
			return false
		}
		failed[page] = true
		w.WriteHeader(http.StatusInternalServerError)
		_, _ = w.Write([]byte(`{"errcode":"M_UNKNOWN","error":"temporary test interruption"}`))
		return true
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/sync", func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("since") != "next-1" {
			_, _ = fmt.Fprintf(w, `{"next_batch":"next-1","rooms":{"join":{"!room:example.org":{"state":{"events":[]},"timeline":{"events":[%s],"prev_batch":"initial-backfill"}}}}}`, msg("$known", 1000))
			return
		}
		// A failed run never saves its token, so every later run syncs from next-1.
		resumedSyncs++
		switch resumedSyncs {
		case 1:
			_, _ = fmt.Fprintf(w, `{"next_batch":"next-2","rooms":{"join":{"!room:example.org":{"state":{"events":[]},"timeline":{"limited":true,"events":[%s],"prev_batch":"gap-1"}}}}}`, msg("$new", 4000))
		case 2:
			_, _ = fmt.Fprintf(w, `{"next_batch":"next-3","rooms":{"join":{"!room:example.org":{"state":{"events":[]},"timeline":{"limited":true,"events":[%s],"prev_batch":"fresh-gap"}}}}}`, msg("$newer", 6000))
		default:
			_, _ = fmt.Fprintf(w, `{"next_batch":"next-4","rooms":{"join":{"!room:example.org":{"state":{"events":[]},"timeline":{"limited":true,"events":[%s],"prev_batch":"last-gap"}}}}}`, msg("$newest", 8000))
		}
	})
	mux.HandleFunc("GET /_matrix/client/v3/user/@archive:example.org/account_data/m.direct", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/!room:example.org/joined_members", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"joined":{"@archive:example.org":{"display_name":"Archive"},"@member:example.org":{"display_name":"Member"}}}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/!room:example.org/messages", func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		from := query.Get("from")
		if from != "initial-backfill" {
			historyRequests = append(historyRequests, from+"->"+query.Get("to"))
		}
		switch from {
		case "initial-backfill":
			_, _ = fmt.Fprintf(w, `{"chunk":[%s]}`, msg("$old", 500))
		case "gap-1":
			_, _ = fmt.Fprintf(w, `{"chunk":[%s],"end":"gap-2"}`, msg("$gap-newer", 3000))
		case "gap-2":
			if !interruptOnce(w, from) {
				_, _ = fmt.Fprintf(w, `{"chunk":[%s]}`, msg("$gap-older", 2000))
			}
		case "fresh-gap":
			_, _ = fmt.Fprintf(w, `{"chunk":[%s],"end":"fresh-2"}`, msg("$fresh-newer", 5500))
		case "fresh-2":
			if !interruptOnce(w, from) {
				_, _ = fmt.Fprintf(w, `{"chunk":[%s,%s]}`, msg("$fresh-older", 5000), msg("$new", 4000))
			}
		case "last-gap":
			_, _ = fmt.Fprintf(w, `{"chunk":[%s,%s]}`, msg("$late", 7000), msg("$newer", 6000))
		default:
			http.Error(w, "unexpected history cursor", http.StatusBadRequest)
		}
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, id.UserID("@archive:example.org"), "token")
	require.NoError(err)

	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	opts := ImportOptions{UserID: "@archive:example.org"}
	_, err = NewImporter(st, &Runtime{Client: client}).Import(t.Context(), opts)
	require.NoError(err)
	_, err = NewImporter(st, &Runtime{Client: client}).Import(t.Context(), opts)
	require.Error(err)
	checkpoint, err := st.GetLatestCheckpointedSyncByType(t.Context(), source.ID, SourceType)
	require.NoError(err)
	interrupted, err := loadSyncState(checkpoint.CursorBefore.String)
	require.NoError(err)
	assert.Equal("gap-2", interrupted.Rooms["!room:example.org"].GapFrom)
	assert.Equal("next-2", interrupted.Rooms["!room:example.org"].GapTo)

	_, err = NewImporter(st, &Runtime{Client: client}).Import(t.Context(), opts)
	require.Error(err, "the next gap is interrupted too")
	_, err = NewImporter(st, &Runtime{Client: client}).Import(t.Context(), opts)
	require.NoError(err)
	assert.Equal([]string{
		"gap-1->next-1", "gap-2->next-1",
		"gap-2->next-1", "fresh-gap->next-2", "fresh-2->next-2",
		"fresh-2->next-2", "last-gap->next-3",
	}, historyRequests, "each run finishes the saved gap from its page before walking newer events")

	ids := []string{"$known", "$old", "$new", "$gap-newer", "$gap-older", "$fresh-newer", "$fresh-older", "$newer", "$late", "$newest"}
	found, err := st.MessageExistsBatch(source.ID, ids)
	require.NoError(err)
	for _, eventID := range ids {
		assert.NotZero(found[eventID], eventID)
	}
	count, err := st.CountMessagesForSource(source.ID)
	require.NoError(err)
	assert.Equal(int64(len(ids)), count)
	run, err := st.GetLastSuccessfulSync(source.ID)
	require.NoError(err)
	state, err := loadSyncState(run.CursorAfter.String)
	require.NoError(err)
	assert.Equal(&RoomState{Backfilled: true, SyncedTo: "next-4"}, state.Rooms["!room:example.org"])
}

func TestImporterEditMustKeepEventType(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "!room:example.org", "group_chat", "Example")
	require.NoError(err)
	imp := NewImporter(st, &Runtime{Client: relationsClient(t, nil)})
	sum := &ImportSummary{}
	require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID,
		matrixTestEvent(t, `{"type":"m.sticker","event_id":"$sticker","sender":"@member:example.org","origin_server_ts":1000,"content":{"body":"party parrot","url":"mxc://example.org/parrot"}}`), attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID,
		matrixTestEvent(t, `{"type":"m.room.message","event_id":"$text-edit","sender":"@member:example.org","origin_server_ts":2000,"content":{"msgtype":"m.text","body":"* replaced","m.new_content":{"msgtype":"m.text","body":"replaced"},"m.relates_to":{"rel_type":"m.replace","event_id":"$sticker"}}}`), attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	messageIDs, err := st.MessageExistsBatch(source.ID, []string{"$sticker"})
	require.NoError(err)
	body, err := st.GetMessageBodyText(t.Context(), messageIDs["$sticker"])
	require.NoError(err)
	assert.Equal("party parrot", body)
	var edited bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT is_edited FROM messages WHERE id = ?`), messageIDs["$sticker"]).Scan(&edited))
	assert.False(edited)
	require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID,
		matrixTestEvent(t, `{"type":"m.room.message","event_id":"$file","sender":"@member:example.org","origin_server_ts":3000,"content":{"msgtype":"m.file","body":"report.pdf","url":"mxc://example.org/report"}}`), attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID,
		matrixTestEvent(t, `{"type":"m.room.message","event_id":"$file-edit","sender":"@member:example.org","origin_server_ts":4000,"content":{"msgtype":"m.text","body":"* gone","m.new_content":{"msgtype":"m.text","body":"gone"},"m.relates_to":{"rel_type":"m.replace","event_id":"$file"}}}`), attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	messageIDs, err = st.MessageExistsBatch(source.ID, []string{"$file"})
	require.NoError(err)
	body, err = st.GetMessageBodyText(t.Context(), messageIDs["$file"])
	require.NoError(err)
	assert.Equal("gone", body, "Matrix lets an edit change a file into text")
}

// relationsClient serves each original's surviving m.replace events.
func relationsClient(t *testing.T, edits map[id.EventID]string) *mautrix.Client {
	t.Helper()
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v1/rooms/{room}/relations/{event}/m.replace", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{"chunk":[` + edits[id.EventID(r.PathValue("event"))] + `]}`))
	})
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	client, err := mautrix.NewClient(server.URL, id.UserID("@archive:example.org"), "token")
	require.NoError(t, err)
	return client
}

func TestImporterArchivesEventsPostgresCannotStoreAsSent(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("matrix", "@archive:example.org")
	require.NoError(err)
	room, err := st.EnsureConversationWithType(source.ID, "!room:example.org", "group_chat", "Room")
	require.NoError(err)
	client, err := mautrix.NewClient("https://example.invalid", id.UserID("@archive:example.org"), "token")
	require.NoError(err)
	imp := NewImporter(st, &Runtime{Client: client})
	// Hashes do not compress, so PostgreSQL cannot fit this in an index entry.
	var key strings.Builder
	for i := range 125 {
		_, _ = fmt.Fprintf(&key, "%x", sha256.Sum256([]byte{byte(i)}))
	}
	for _, raw := range []string{
		`{"type":"m.room.message","event_id":"$message","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.text","body":"before\u0000after"}}`,
		`{"type":"m.reaction","event_id":"$nul","sender":"@member:example.org","origin_server_ts":2000,"content":{"m.relates_to":{"rel_type":"m.annotation","event_id":"$message","key":"ok\u0000"}}}`,
		`{"type":"m.reaction","event_id":"$long","sender":"@member:example.org","origin_server_ts":3000,"content":{"m.relates_to":{"rel_type":"m.annotation","event_id":"$message","key":"` + key.String() + `"}}}`,
	} {
		require.NoError(imp.persistEvent(t.Context(), source.ID, room, matrixTestEvent(t, raw), attachmentpolicy.Conversation{}, ImportOptions{}, &ImportSummary{}))
	}
	ids, err := st.MessageExistsBatch(source.ID, []string{"$message"})
	require.NoError(err)
	reactions, err := st.MessageReactionsBatchContext(t.Context(), []int64{ids["$message"]})
	require.NoError(err)
	assert.Len(reactions[ids["$message"]], 2)
}

func TestImporterReplaysRedactionsAfterReactionsDespiteClockSkew(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/sync", func(w http.ResponseWriter, _ *http.Request) {
		// The redaction's server timestamp is older than the reaction it removes.
		_, _ = w.Write([]byte(`{"next_batch":"next-1","rooms":{"join":{"!room:example.org":{"state":{"events":[]},"timeline":{"events":[{"type":"m.room.message","event_id":"$one","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.text","body":"one"}},{"type":"m.reaction","event_id":"$late-reaction","sender":"@member:example.org","origin_server_ts":5000,"content":{"m.relates_to":{"rel_type":"m.annotation","event_id":"$one","key":"ok"}}},{"type":"m.room.redaction","event_id":"$early-redaction","sender":"@member:example.org","origin_server_ts":4000,"redacts":"$late-reaction","content":{}}]}}}}}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/user/@archive:example.org/account_data/m.direct", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/!room:example.org/joined_members", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"joined":{"@member:example.org":{"display_name":"Member"}}}`))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, id.UserID("@archive:example.org"), "token")
	require.NoError(err)

	st := testutil.NewTestStore(t)
	_, err = st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	sum, err := NewImporter(st, &Runtime{Client: client}).Import(t.Context(), ImportOptions{UserID: "@archive:example.org"})
	require.NoError(err)
	assert.Zero(sum.RelationsUnresolved)
	var reactions int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM reactions`).Scan(&reactions))
	assert.Zero(reactions)
}

func TestImporterWritesEditTextAndPointerTogether(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := newRecoveryFixture(t)
	original := matrixTestEvent(t, `{"type":"m.room.message","event_id":"$original","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.text","body":"original"}}`)
	edit := matrixTestEvent(t, `{"type":"m.room.message","event_id":"$edit","sender":"@member:example.org","origin_server_ts":2000,"content":{"msgtype":"m.text","body":"* edited","m.new_content":{"msgtype":"m.text","body":"edited"},"m.relates_to":{"rel_type":"m.replace","event_id":"$original"}}}`)
	f.timeline = []*event.Event{original}
	_, err := f.run(t, false, false)
	require.NoError(err)
	// Fail the edit's metadata write; its text must not stay behind without it.
	resume := f.interrupt(t, "UPDATE OF metadata", "messages", "NEW", "NEW.source_message_id = '$original'")
	f.timeline = []*event.Event{edit}
	_, err = f.run(t, false, false)
	require.ErrorContains(err, "interrupted recovery")
	assert.Equal("original", f.body(t, "$original"))
	resume()
	f.timeline = []*event.Event{edit, {ID: "$redact", Type: event.EventRedaction, Redacts: "$edit", Content: event.Content{Raw: map[string]any{}}}}
	_, err = f.run(t, false, true)
	require.NoError(err)
	assert.Equal("original", f.body(t, "$original"), "redacting the edit restores the original text")
}

func TestImporterIgnoresInvalidReplacements(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "!room:example.org", "group_chat", "Example")
	require.NoError(err)
	imp := NewImporter(st, &Runtime{Client: relationsClient(t, nil)})
	sum := &ImportSummary{}
	for _, raw := range []string{
		`{"type":"m.room.message","event_id":"$original","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.text","body":"original"}}`,
		`{"type":"m.room.message","event_id":"$bare-edit","sender":"@member:example.org","origin_server_ts":2000,"content":{"msgtype":"m.text","body":"* bare","m.relates_to":{"rel_type":"m.replace","event_id":"$original"}}}`,
		`{"type":"m.room.message","event_id":"$state-edit","state_key":"","sender":"@member:example.org","origin_server_ts":3000,"content":{"msgtype":"m.text","body":"* state","m.new_content":{"msgtype":"m.text","body":"state"},"m.relates_to":{"rel_type":"m.replace","event_id":"$original"}}}`,
	} {
		require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID, matrixTestEvent(t, raw), attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	}
	messageIDs, err := st.MessageExistsBatch(source.ID, []string{"$original", "$bare-edit"})
	require.NoError(err)
	assert.Zero(messageIDs["$bare-edit"], "a replacement without new content is not a message")
	body, err := st.GetMessageBodyText(t.Context(), messageIDs["$original"])
	require.NoError(err)
	assert.Equal("original", body)
}

func TestImporterSkipsMalformedEventAndKeepsGoing(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "!room:example.org", "group_chat", "Example")
	require.NoError(err)
	imp := NewImporter(st, &Runtime{Client: relationsClient(t, nil)})
	sum := &ImportSummary{}
	malformed := matrixTestEvent(t, `{"type":"m.room.message","event_id":"$bad","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.text","body":42}}`)
	assert.False(shouldDeferRelation(malformed))
	require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID, malformed, attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID,
		matrixTestEvent(t, `{"type":"m.room.message","event_id":"$good","sender":"@member:example.org","origin_server_ts":2000,"content":{"msgtype":"m.text","body":"good"}}`), attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	assert.Equal(int64(1), sum.EventsSkipped)
	ids, err := st.MessageExistsBatch(source.ID, []string{"$bad", "$good"})
	require.NoError(err)
	assert.Zero(ids["$bad"])
	assert.NotZero(ids["$good"])
}

func TestMessageBodyFormattedText(t *testing.T) {
	for _, tc := range []struct{ html, want string }{
		{`<a href="https://matrix.to/#/@bob:example.org">@bob</a> <img data-mx-emoticon alt=":wave:"><pre>  hi</pre>`, "@bob (https://matrix.to/#/@bob:example.org) :wave:\n  hi"},
		{`thanks <img data-mx-emoticon src="mxc://example.org/id" alt=":blobcat:">`, "thanks :blobcat:"},
		{"one\u200b\u200ftwo", "one\u200b\u200ftwo"},
		{`<img alt=':blobcat:' data-mx-emoticon="" />`, ":blobcat:"},
		{`<img alt="photo">a   <b>word</b>`, "a word"},
		{`<title><b>x</b></title>`, "x"},
		{`<noscript><p>x</p></noscript>`, "x"},
		{`<textarea><b>x</b></textarea>`, "x"},
		{`<iframe><b>x</b></iframe>`, "x"},
		{"<pre><code>  if a &lt; b:\n      run()\n\n\n  done()</code></pre>", "  if a < b:\n      run()\n\n\n  done()"},
		{"<pre><code>if a < b:\n    go()</code></pre>", "if a < b:\n    go()"},
		{"<p>a</p><pre>\ncode</pre>", "a\n\ncode"},
		{"<p>a</p><pre>\n\ncode</pre>", "a\n\n\ncode"},
		{"<p>a</p><pre><code>\ncode</code></pre>", "a\n\n\ncode"},
		{"<pre></pre><p>hello</p><pre></pre>", "hello"},
		{"<pre><code>b: 1\n</code></pre><p>done</p>", "b: 1\n\ndone"},
		{"<p>Some   YAML</p><pre>key:<br>  value</pre><p>End</p>", "Some YAML\n\nkey:\n  value\n\nEnd"},
		{"<script>hidden<pre>secret</pre></script>visible", "visible"},
		{"<head>hidden<pre>secret</pre></head>visible", "visible"},
		{"<style>hidden<pre>secret</pre></style>visible", "visible"},
		{"price <USD", "price <USD"},
		{"<pre>price <USD", "price <USD"},
		{"<p>before</p><pre></pre><p>after</p>", "before\n\nafter"},
		{"<p>before</p><pre><code></code></pre><p>after</p>", "before\n\nafter"},
	} {
		content := &event.MessageEventContent{MsgType: event.MsgText, Format: event.FormatHTML, FormattedBody: tc.html, Body: "fallback"}
		assert.Equal(t, tc.want, messageBody(content), tc.html)
	}
}

func TestMessageBodyKeepsCaptionsAndDropsReplyFallbacks(t *testing.T) {
	for name, tc := range map[string]struct {
		raw  string
		want string
	}{
		"image caption":        {`{"msgtype":"m.image","body":"Meter reading 12345","filename":"photo.jpg","url":"mxc://example.org/p"}`, "[image] Meter reading 12345"},
		"file without caption": {`{"msgtype":"m.file","body":"report.pdf","url":"mxc://example.org/r"}`, "[file: report.pdf]"},
		"plain reply fallback": {`{"msgtype":"m.text","body":"> <@other:example.org> their words\n\nmy answer","m.relates_to":{"m.in_reply_to":{"event_id":"$x"}}}`, "my answer"},
		"html reply fallback":  {`{"msgtype":"m.text","body":"> <@other:example.org> their words\n\nmy answer","format":"org.matrix.custom.html","formatted_body":"<mx-reply><blockquote>their words</blockquote></mx-reply>my answer","m.relates_to":{"m.in_reply_to":{"event_id":"$x"}}}`, "my answer"},
	} {
		t.Run(name, func(t *testing.T) {
			evt := matrixTestEvent(t, `{"type":"m.room.message","event_id":"$e","sender":"@member:example.org","origin_server_ts":1,"content":`+tc.raw+`}`)
			require.NoError(t, evt.Content.ParseRaw(evt.Type))
			assert.Equal(t, tc.want, messageBody(evt.Content.AsMessage()))
		})
	}
}

func TestImporterEditedReplyKeepsQuotedFallbackOut(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "!room:example.org", "group_chat", "Example")
	require.NoError(err)
	imp := NewImporter(st, &Runtime{Client: relationsClient(t, nil)})
	sum := &ImportSummary{}
	reply := `{"type":"m.room.message","event_id":"$reply","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.text","body":"answer","m.relates_to":{"m.in_reply_to":{"event_id":"$quoted"}}}}`
	edit := `{"type":"m.room.message","event_id":"$edit","sender":"@member:example.org","origin_server_ts":2000,"content":{"msgtype":"m.text","body":"* fixed","m.new_content":{"msgtype":"m.text","body":"> <@other:example.org> their words\n\nfixed answer"},"m.relates_to":{"rel_type":"m.replace","event_id":"$reply"}}}`
	require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID, matrixTestEvent(t, reply), attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID, matrixTestEvent(t, edit), attachmentpolicy.Conversation{}, ImportOptions{}, sum))
	ids, err := st.MessageExistsBatch(source.ID, []string{"$reply"})
	require.NoError(err)
	body, err := st.GetMessageBodyText(t.Context(), ids["$reply"])
	require.NoError(err)
	assert.Equal("fixed answer", body)
}

func TestImporterKeepsMergedRoomTypeAcrossSync(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := newRecoveryFixture(t)
	old, err := f.store.GetOrCreateSource(SourceType, "@old:example.org")
	require.NoError(err)
	dm, err := f.store.EnsureConversationWithType(old.ID, "!dm:example.org", "direct_chat", "Old DM")
	require.NoError(err)
	_, err = f.store.PersistMessageContext(t.Context(), &store.MessagePersistData{Message: &store.Message{SourceID: old.ID, ConversationID: dm, SourceMessageID: "$dm", MessageType: SourceType}})
	require.NoError(err)
	_, err = f.store.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: old.ID, IntoSourceID: f.sourceID})
	require.NoError(err)

	// The account's m.direct does not list the merged room's archive-internal ID.
	_, err = f.run(t, false, false)
	require.NoError(err)

	var conversationType string
	require.NoError(f.store.DB().QueryRowContext(t.Context(), f.store.Rebind(`SELECT conversation_type FROM conversations WHERE id = ?`), dm).Scan(&conversationType))
	assert.Equal("direct_chat", conversationType)
}

func TestImporterSkipsMergedRoomPlaceholdersDuringRecovery(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := newRecoveryFixture(t)
	old, err := f.store.GetOrCreateSource(SourceType, "@old:example.org")
	require.NoError(err)
	room, err := f.store.EnsureConversationWithType(old.ID, "!room:example.org", "group_chat", "Old room")
	require.NoError(err)
	_, err = f.store.PersistMatrixMessageContext(t.Context(), &store.MessagePersistData{
		Message: &store.Message{SourceID: old.ID, ConversationID: room, SourceMessageID: "$old", MessageType: SourceType, Snippet: sql.NullString{String: encryptedPlaceholder, Valid: true}},
		RawMIME: []byte(`{"type":"m.room.encrypted","event_id":"$old","content":{"algorithm":"m.megolm.v1.aes-sha2","session_id":"session","ciphertext":"opaque"}}`), RawFormat: rawFormat,
	}, store.MatrixPersist{SessionID: "session"})
	require.NoError(err)
	_, err = f.store.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: old.ID, IntoSourceID: f.sourceID})
	require.NoError(err)

	f.quiet = true
	sum, err := f.run(t, true, false)
	require.NoError(err)
	assert.Zero(sum.PendingEncrypted, "merged rooms cannot be decrypted, so they are not pending")
	assert.Zero(f.backup.roomFetches, "recovery never asks for a merged room's backup")
}

func TestImporterKeepsMergedMatrixHistoryOutOfProviderWork(t *testing.T) {
	require, assert := require.New(t), assert.New(t)
	st := testutil.NewTestStore(t)
	history, err := st.GetOrCreateSource(SourceType, "@history:example.org")
	require.NoError(err)
	archive, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	room, err := st.EnsureConversationWithType(history.ID, "!room:example.org", "direct_chat", "History")
	require.NoError(err)
	persist := func(eventID, snippet, raw string) int64 {
		t.Helper()
		messageID, err := st.PersistMessageContext(t.Context(), &store.MessagePersistData{
			Message: &store.Message{
				SourceID: history.ID, ConversationID: room, SourceMessageID: eventID,
				MessageType: SourceType, Snippet: sql.NullString{String: snippet, Valid: true},
			},
			BodyText: sql.NullString{String: snippet, Valid: true}, RawMIME: []byte(raw), RawFormat: rawFormat,
		})
		require.NoError(err)
		return messageID
	}
	persist("$encrypted", encryptedPlaceholder, `{"type":"m.room.encrypted","content":{"ciphertext":"opaque"}}`)
	legacyID := persist("$legacy", "legacy file", `{"type":"m.room.message","content":{"msgtype":"m.file","body":"legacy","url":"mxc://example.org/legacy"}}`)
	retryID := persist("$retry", "pending file", `{"type":"m.room.message","content":{"msgtype":"m.file","body":"pending","url":"mxc://example.org/pending"}}`)
	storedID := persist("$stored", "stored file", `{"type":"m.room.message","content":{"msgtype":"m.file","body":"stored","url":"mxc://example.org/stored"}}`)
	require.NoError(st.ReplaceMessageMatrixAttachments(t.Context(), retryID, []store.AttachmentRef{{
		SourceAttachmentID: "matrix:mxc://example.org/pending", StoragePath: "mxc://example.org/pending", State: attachmentpolicy.StatePending,
	}}))
	hash := strings.Repeat("a", 64)
	require.NoError(st.ReplaceMessageMatrixAttachments(t.Context(), storedID, []store.AttachmentRef{{
		SourceAttachmentID: "matrix:mxc://example.org/stored", StoragePath: hash[:2] + "/" + hash,
		ContentHash: hash, Size: 100, State: attachmentpolicy.StateStored,
	}}))
	_, err = st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: history.ID, IntoSourceID: archive.ID})
	require.NoError(err)

	var mediaRequests []string
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/sync", func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("offline", r.URL.Query().Get("set_presence"))
		_, _ = w.Write([]byte(`{"next_batch":"next-1","rooms":{"join":{}}}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/user/@archive:example.org/account_data/m.direct", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"@member:example.org":["!room:example.org"]}`))
	})
	mux.HandleFunc("GET /_matrix/client/v1/media/download/example.org/{mediaID}", func(w http.ResponseWriter, r *http.Request) {
		mediaRequests = append(mediaRequests, r.PathValue("mediaID"))
		_, _ = w.Write([]byte("media"))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, id.UserID(archive.Identifier), "token")
	require.NoError(err)
	sum, err := NewImporter(st, &Runtime{Client: client}).Import(t.Context(), ImportOptions{
		UserID: archive.Identifier, AttachmentsDir: t.TempDir(),
		MediaPolicy: attachmentpolicy.Policy{Scope: attachmentpolicy.ScopeDirect}, SkipKeyBackup: true,
	})
	require.NoError(err)
	assert.Zero(sum.PendingEncrypted)
	assert.Empty(mediaRequests)
	var conversationType string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT conversation_type FROM conversations WHERE id = ?`), room).Scan(&conversationType))
	assert.Equal("direct_chat", conversationType)
	var retryState string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT attachment_state FROM attachments WHERE message_id = ?`), retryID).Scan(&retryState))
	assert.Equal(string(attachmentpolicy.StatePending), retryState)
	var legacyAttachments int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM attachments WHERE message_id = ?`), legacyID).Scan(&legacyAttachments))
	assert.Zero(legacyAttachments)
	candidates, err := st.ListAttachmentPolicyCandidates(t.Context())
	require.NoError(err)
	assert.Empty(candidates)
}

func TestImporterArchivesStickerAttachment(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v1/media/download/example.org/sticker", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("sticker bytes"))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, "@archive:example.org", "token")
	require.NoError(err)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "!room:example.org", "group_chat", "Stickers")
	require.NoError(err)
	imp := NewImporter(st, &Runtime{Client: client})
	opts := ImportOptions{AttachmentsDir: t.TempDir(), MediaPolicy: attachmentpolicy.Policy{Scope: attachmentpolicy.ScopeAll}}
	conversation := attachmentpolicy.Conversation{Type: "group_chat", ParticipantCount: 2}
	evt := matrixTestEvent(t, `{"type":"m.sticker","event_id":"$sticker","sender":"@member:example.org","origin_server_ts":1000,"content":{"body":"wave","url":"mxc://example.org/sticker","info":{"mimetype":"image/png","size":13}}}`)

	require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID, evt, conversation, opts, &ImportSummary{}))
	messageIDs, err := st.MessageExistsBatch(source.ID, []string{"$sticker"})
	require.NoError(err)
	attachments, err := st.MessageMatrixAttachments(t.Context(), messageIDs["$sticker"])
	require.NoError(err)
	require.Contains(attachments, "matrix:mxc://example.org/sticker")
	assert.Equal(attachmentpolicy.StateStored, attachments["matrix:mxc://example.org/sticker"].State)
	assert.Equal(store.AttachmentRoleSticker, attachments["matrix:mxc://example.org/sticker"].Role)
	page, err := st.ListVisualCandidates(t.Context(), store.VisualCandidateFilter{MessageIDs: []int64{messageIDs["$sticker"]}})
	require.NoError(err)
	assert.Empty(page.Candidates)
	assert.Equal(int64(1), page.Counts.IneligibleOccurrences)
}

func TestImporterMediaEditReplacesAttachmentAndStoresEmptyFiles(t *testing.T) {
	req := require.New(t)
	check := assert.New(t)
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v1/media/download/example.org/original", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("original bytes"))
	})
	mux.HandleFunc("GET /_matrix/client/v1/media/download/example.org/replacement", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("GET /_matrix/client/v1/rooms/{room}/relations/{event}/m.replace", func(w http.ResponseWriter, _ *http.Request) {
		writeMatrixJSON(t, w, map[string]any{"chunk": []*event.Event{}})
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, "@archive:example.org", "token")
	req.NoError(err)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	req.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "!room:example.org", "group_chat", "Media")
	req.NoError(err)
	imp := NewImporter(st, &Runtime{Client: client})
	opts := ImportOptions{AttachmentsDir: t.TempDir(), MediaPolicy: attachmentpolicy.Policy{Scope: attachmentpolicy.ScopeAll}}
	conversation := attachmentpolicy.Conversation{Type: "group_chat", ParticipantCount: 2}
	sum := &ImportSummary{}
	original := matrixTestEvent(t, `{"type":"m.room.message","event_id":"$media","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.file","body":"original.txt","filename":"original.txt","url":"mxc://example.org/original","info":{"mimetype":"text/plain","size":14}}}`)
	edit := matrixTestEvent(t, `{"type":"m.room.message","event_id":"$media-edit","sender":"@member:example.org","origin_server_ts":2000,"content":{"msgtype":"m.file","body":"* replacement.txt","m.new_content":{"msgtype":"m.file","body":"replacement.txt","filename":"replacement.txt","url":"mxc://example.org/replacement","info":{"mimetype":"text/plain","size":0}},"m.relates_to":{"rel_type":"m.replace","event_id":"$media"}}}`)
	req.NoError(imp.persistEvent(t.Context(), source.ID, conversationID, original, conversation, opts, sum))
	req.NoError(imp.persistEvent(t.Context(), source.ID, conversationID, edit, conversation, opts, sum))
	messageIDs, err := st.MessageExistsBatch(source.ID, []string{"$media"})
	req.NoError(err)
	attachments, err := st.MessageMatrixAttachments(t.Context(), messageIDs["$media"])
	req.NoError(err)
	req.Len(attachments, 1)
	replacement := attachments["matrix:mxc://example.org/replacement"]
	check.Equal("replacement.txt", replacement.Filename)
	check.Equal(attachmentpolicy.StateStored, replacement.State)
	check.NotEmpty(replacement.StoragePath, "a present zero-byte response retains a blob and occurrence")
	stored, err := os.ReadFile(filepath.Join(opts.AttachmentsDir, replacement.StoragePath))
	req.NoError(err)
	check.Empty(stored)
	redaction := matrixTestEvent(t, `{"type":"m.room.redaction","event_id":"$redact-media-edit","sender":"@member:example.org","origin_server_ts":3000,"redacts":"$media-edit","content":{}}`)
	req.NoError(imp.persistEvent(t.Context(), source.ID, conversationID, redaction, conversation, opts, sum))
	attachments, err = st.MessageMatrixAttachments(t.Context(), messageIDs["$media"])
	req.NoError(err)
	restored := attachments["matrix:mxc://example.org/original"]
	check.Equal(attachmentpolicy.StatePending, restored.State)
	check.Equal(restored.SourceAttachmentID, restored.StoragePath)
	check.Equal(int64(2), sum.AttachmentsDownloaded, "restoring the original adds no download to this run")
	req.NoError(imp.retryArchivedMedia(t.Context(), source.ID, opts, sum))
	attachments, err = st.MessageMatrixAttachments(t.Context(), messageIDs["$media"])
	req.NoError(err)
	check.Equal(attachmentpolicy.StatePending, attachments["matrix:mxc://example.org/original"].State)
	renamed := matrixTestEvent(t, `{"type":"m.room.message","event_id":"$media-renamed","sender":"@member:example.org","origin_server_ts":3500,"content":{"msgtype":"m.file","body":"* renamed.bin","m.new_content":{"msgtype":"m.file","body":"renamed.bin","filename":"renamed.bin","url":"mxc://example.org/original","info":{"mimetype":"application/octet-stream","size":999}} ,"m.relates_to":{"rel_type":"m.replace","event_id":"$media"}}}`)
	req.NoError(imp.persistEvent(t.Context(), source.ID, conversationID, renamed, conversation,
		ImportOptions{NoMedia: true}, sum))
	attachments, err = st.MessageMatrixAttachments(t.Context(), messageIDs["$media"])
	req.NoError(err)
	restored = attachments["matrix:mxc://example.org/original"]
	check.Equal("renamed.bin", restored.Filename, "pending media retains the selected filename")
	check.Equal("application/octet-stream", restored.MimeType, "pending media retains the selected MIME type")
	check.Equal(999, restored.Size)

	later := &ImportSummary{}
	req.NoError(NewImporter(st, imp.runtime).retryArchivedMedia(t.Context(), source.ID, opts, later))
	check.Equal(int64(1), later.AttachmentsDownloaded)
	t.Run("sticker edit chain", func(t *testing.T) {
		req, check := require.New(t), assert.New(t)
		for name, data := range map[string]string{"older": "older", "newer": "newer"} {
			mux.HandleFunc("GET /_matrix/client/v1/media/download/example.org/"+name, func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(data)) })
		}
		convID, err := st.EnsureConversationWithType(source.ID, "!stickers:example.org", "group_chat", "Stickers")
		req.NoError(err)
		original := matrixTestEvent(t, `{"type":"m.sticker","event_id":"$sticker","sender":"@member:example.org","content":{"body":"original","url":"mxc://example.org/original"}}`)
		older := matrixTestEvent(t, `{"type":"m.sticker","event_id":"$older","sender":"@member:example.org","origin_server_ts":20,"content":{"body":"* older","m.new_content":{"body":"older","url":"mxc://example.org/older"},"m.relates_to":{"rel_type":"m.replace","event_id":"$sticker"}}}`)
		newer := matrixTestEvent(t, `{"type":"m.sticker","event_id":"$newer","sender":"@member:example.org","origin_server_ts":30,"content":{"body":"* newer","m.new_content":{"body":"newer","url":"mxc://example.org/newer"},"m.relates_to":{"rel_type":"m.replace","event_id":"$sticker"}}}`)
		imp := NewImporter(st, &Runtime{Client: client})
		opts := ImportOptions{Rooms: []string{"!stickers:example.org"}, NoMedia: true, AttachmentsDir: t.TempDir(), MediaPolicy: attachmentpolicy.Policy{Scope: attachmentpolicy.ScopeAll}}
		conversation := attachmentpolicy.Conversation{Type: "group_chat", ParticipantCount: 2}
		for _, evt := range []*event.Event{original, older, newer} {
			req.NoError(imp.persistEvent(t.Context(), source.ID, convID, evt, conversation, opts, &ImportSummary{}))
		}
		ids, err := st.MessageExistsBatch(source.ID, []string{"$sticker"})
		req.NoError(err)
		body, err := st.GetMessageBodyText(t.Context(), ids["$sticker"])
		req.NoError(err)
		check.Equal("newer", body)
		refs, err := st.MessageMatrixAttachments(t.Context(), ids["$sticker"])
		req.NoError(err)
		check.Equal(attachmentpolicy.StatePending, refs["matrix:mxc://example.org/newer"].State)
		opts.NoMedia = false
		sum := &ImportSummary{}
		req.NoError(imp.retryArchivedMedia(t.Context(), source.ID, opts, sum))
		check.Equal(int64(1), sum.AttachmentsDownloaded)
		refs, err = st.MessageMatrixAttachments(t.Context(), ids["$sticker"])
		req.NoError(err)
		stored, err := os.ReadFile(filepath.Join(opts.AttachmentsDir, refs["matrix:mxc://example.org/newer"].StoragePath))
		req.NoError(err)
		check.Equal("newer", string(stored))
		mux.HandleFunc("GET /_matrix/client/v1/rooms/!stickers:example.org/relations/$sticker/m.replace", func(w http.ResponseWriter, _ *http.Request) {
			writeMatrixJSON(t, w, map[string]any{"chunk": []*event.Event{older}})
		})
		redaction := matrixTestEvent(t, `{"type":"m.room.redaction","event_id":"$redact","redacts":"$newer","content":{}}`)
		redaction.RoomID = "!stickers:example.org"
		req.NoError(imp.persistEvent(t.Context(), source.ID, convID, redaction, conversation, opts, &ImportSummary{}))
		body, err = st.GetMessageBodyText(t.Context(), ids["$sticker"])
		req.NoError(err)
		check.Equal("older", body)
		refs, err = st.MessageMatrixAttachments(t.Context(), ids["$sticker"])
		req.NoError(err)
		check.Equal(attachmentpolicy.StateStored, refs["matrix:mxc://example.org/older"].State)
		stored, err = os.ReadFile(filepath.Join(opts.AttachmentsDir, refs["matrix:mxc://example.org/older"].StoragePath))
		req.NoError(err)
		check.Equal("older", string(stored))
	})
}

func TestImporterMediaReplayUsesObservedOversize(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	var downloads int
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v1/media/download/example.org/large", func(w http.ResponseWriter, _ *http.Request) {
		downloads++
		assert.NoError(http.NewResponseController(w).Flush())
		_, _ = w.Write([]byte("larger than the cap"))
	})
	server := httptest.NewServer(mux)
	defer server.Close()
	client, err := mautrix.NewClient(server.URL, "@archive:example.org", "token")
	require.NoError(err)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "!room:example.org", "group_chat", "Media")
	require.NoError(err)
	imp := NewImporter(st, &Runtime{Client: client})
	opts := ImportOptions{AttachmentsDir: t.TempDir(), MediaPolicy: attachmentpolicy.Policy{Scope: attachmentpolicy.ScopeAll, MaxBytes: 4}}
	conversation := attachmentpolicy.Conversation{Type: "group_chat", ParticipantCount: 2}
	evt := matrixTestEvent(t, `{"type":"m.room.message","event_id":"$large","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.file","body":"large.bin","url":"mxc://example.org/large","info":{"mimetype":"application/octet-stream","size":0}}}`)

	require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID, evt, conversation, opts, &ImportSummary{}))
	messageIDs, err := st.MessageExistsBatch(source.ID, []string{"$large"})
	require.NoError(err)
	attachments, err := st.MessageMatrixAttachments(t.Context(), messageIDs["$large"])
	require.NoError(err)
	require.Len(attachments, 1)
	observedSize := attachments["matrix:mxc://example.org/large"].Size
	require.Greater(observedSize, int(opts.MediaPolicy.MaxBytes))
	edit := matrixTestEvent(t, `{"type":"m.room.message","event_id":"$large-edit","sender":"@member:example.org","origin_server_ts":2000,"content":{"msgtype":"m.file","body":"* renamed.bin","m.new_content":{"msgtype":"m.file","body":"renamed.bin","url":"mxc://example.org/large","info":{"size":1}},"m.relates_to":{"rel_type":"m.replace","event_id":"$large"}}}`)
	imp = NewImporter(st, &Runtime{Client: client})
	require.NoError(imp.persistEvent(t.Context(), source.ID, conversationID, edit, conversation, opts, &ImportSummary{}))
	attachments, err = st.MessageMatrixAttachments(t.Context(), messageIDs["$large"])
	require.NoError(err)
	require.Len(attachments, 1)
	attachment := attachments["matrix:mxc://example.org/large"]
	assert.Equal(observedSize, attachment.Size)
	assert.Equal(attachmentpolicy.StateSkipped, attachment.State)
	assert.Equal(attachmentpolicy.SkipSizeCap, attachment.SkipReason)
	assert.Equal(1, downloads)
}

func TestNewlyIncludedRooms(t *testing.T) {
	for _, tc := range []struct {
		name         string
		old, current roomSelection
	}{
		{name: "narrow all", current: roomSelection{ExcludeRooms: []string{"a"}}},
		{name: "remove exclusion", old: roomSelection{ExcludeRooms: []string{"a", "b"}}, current: roomSelection{ExcludeRooms: []string{"b"}}},
		{name: "expand include list", old: roomSelection{Rooms: []string{"a"}}, current: roomSelection{Rooms: []string{"a", "b"}}},
		{name: "remove include list", old: roomSelection{Rooms: []string{"a", "b"}, ExcludeRooms: []string{"b"}}, current: roomSelection{ExcludeRooms: []string{"c"}}},
		{name: "exclude wins", old: roomSelection{Rooms: []string{"a"}}, current: roomSelection{Rooms: []string{"a", "b"}, ExcludeRooms: []string{"b"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			filter, needed := newlyIncluded(tc.old, tc.current)
			for _, room := range []string{"a", "b", "c", "d"} {
				want := roomIncluded(room, tc.current.Rooms, tc.current.ExcludeRooms) && !roomIncluded(room, tc.old.Rooms, tc.old.ExcludeRooms)
				got := needed && roomIncluded(room, filter.Rooms, filter.ExcludeRooms)
				assert.Equal(t, want, got, "room %s", room)
			}
		})
	}
}

func TestImporterCatchesUpRoomAddedBackToSelection(t *testing.T) {
	for _, tc := range []struct {
		name        string
		archived    bool
		interrupted bool
		active      bool
		retry       bool
		overlap     bool
	}{
		{name: "new quiet room"},
		{name: "archived quiet room", archived: true},
		{name: "snapshot timeline without a gap", archived: true, active: true},
		{name: "snapshot and incremental overlap", archived: true, overlap: true},
		{name: "retry interrupted room catch-up", archived: true, retry: true},
		{name: "selection restored after interrupted discovery", archived: true, interrupted: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			phase := 0
			refused := false
			var historyRequests []string
			var since []string
			mux := http.NewServeMux()
			mux.HandleFunc("GET /_matrix/client/v3/sync", func(w http.ResponseWriter, r *http.Request) {
				since = append(since, r.URL.Query().Get("since"))
				if r.URL.Query().Get("since") != "" {
					assert.Empty(t, r.URL.Query().Get("filter"))
				}
				if phase == 1 && tc.archived {
					assert.Equal(t, "first", r.URL.Query().Get("since"))
				}
				if phase == 2 && r.URL.Query().Get("since") == "" {
					if tc.active {
						_, _ = w.Write([]byte(`{"next_batch":"snapshot","rooms":{"join":{"!room:example.org":{"timeline":{"events":[{"type":"m.room.message","event_id":"$missed","sender":"@member:example.org","origin_server_ts":2000,"content":{"msgtype":"m.text","body":"missed"}},{"type":"m.room.message","event_id":"$latest","sender":"@member:example.org","origin_server_ts":3000,"content":{"msgtype":"m.text","body":"latest"}}]}}}}}`))
						return
					}
					assert.JSONEq(t, `{"room":{"rooms":["!room:example.org"]}}`, r.URL.Query().Get("filter"))
				}
				if phase == 0 && tc.archived {
					_, _ = w.Write([]byte(`{"next_batch":"first","rooms":{"join":{"!room:example.org":{"timeline":{"events":[{"type":"m.room.message","event_id":"$old","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.text","body":"old"}}]}},"!other:example.org":{"timeline":{"events":[{"type":"m.room.message","event_id":"$legacy","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.text","body":"legacy"}}]}}}}}`))
					return
				}
				if phase == 2 && r.URL.Query().Get("since") == "" {
					history := "history-new"
					if tc.archived {
						history = "history"
					}
					_, _ = fmt.Fprintf(w, `{"next_batch":"snapshot","rooms":{"join":{"!room:example.org":{"timeline":{"limited":true,"prev_batch":%q,"events":[{"type":"m.room.message","event_id":"$latest","sender":"@member:example.org","origin_server_ts":3000,"content":{"msgtype":"m.text","body":"latest"}}]}}}}}`, history)
					return
				}
				if phase == 2 {
					if tc.overlap {
						_, _ = w.Write([]byte(`{"next_batch":"returned","rooms":{"join":{"!room:example.org":{"timeline":{"limited":true,"prev_batch":"incremental-history","events":[{"type":"m.room.message","event_id":"$later","sender":"@member:example.org","origin_server_ts":4000,"content":{"msgtype":"m.text","body":"later"}}]}}}}}`))
						return
					}
					if tc.interrupted {
						_, _ = w.Write([]byte(`{"next_batch":"returned","rooms":{"join":{"!other:example.org":{"timeline":{"events":[{"type":"m.room.message","event_id":"$other-new","sender":"@member:example.org","origin_server_ts":4000,"content":{"msgtype":"m.text","body":"new"}}]}}}}}`))
						return
					}
					_, _ = w.Write([]byte(`{"next_batch":"returned"}`))
					return
				}
				if phase == 1 && !tc.archived {
					_, _ = w.Write([]byte(`{"next_batch":"phase-1","rooms":{"join":{"!room:example.org":{"timeline":{"events":[]}}}}}`))
					return
				}
				_, _ = fmt.Fprintf(w, `{"next_batch":"phase-%d"}`, phase)
			})
			mux.HandleFunc("GET /_matrix/client/v3/rooms/!room:example.org/messages", func(w http.ResponseWriter, r *http.Request) {
				historyRequests = append(historyRequests, r.URL.Query().Get("from"))
				if r.URL.Query().Get("from") == "incremental-history" {
					assert.Equal(t, "first", r.URL.Query().Get("to"))
					_, _ = w.Write([]byte(`{"chunk":[{"type":"m.room.message","event_id":"$between","sender":"@member:example.org","origin_server_ts":3500,"content":{"msgtype":"m.text","body":"between"}},{"type":"m.room.message","event_id":"$missed","sender":"@member:example.org","origin_server_ts":2000,"content":{"msgtype":"m.text","body":"missed"}}],"end":""}`))
					return
				}
				if tc.archived {
					assert.Equal(t, "history", r.URL.Query().Get("from"))
					assert.Equal(t, "first", r.URL.Query().Get("to"))
				} else {
					assert.Equal(t, "history-new", r.URL.Query().Get("from"))
					assert.Empty(t, r.URL.Query().Get("to"))
				}
				_, _ = w.Write([]byte(`{"chunk":[{"type":"m.room.message","event_id":"$missed","sender":"@member:example.org","origin_server_ts":2000,"content":{"msgtype":"m.text","body":"missed"}}],"end":""}`))
			})
			mux.HandleFunc("GET /_matrix/client/v3/user/@archive:example.org/account_data/m.direct", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) })
			mux.HandleFunc("GET /_matrix/client/v3/rooms/!room:example.org/joined_members", func(w http.ResponseWriter, _ *http.Request) {
				if phase == 2 && tc.retry && !refused {
					refused = true
					w.WriteHeader(http.StatusForbidden)
					return
				}
				_, _ = w.Write([]byte(`{"joined":{"@member:example.org":{}}}`))
			})
			mux.HandleFunc("GET /_matrix/client/v3/rooms/!other:example.org/joined_members", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"joined":{}}`))
			})
			mux.HandleFunc("GET /_matrix/client/v3/rooms/!other:example.org/event/$edit", func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusUnauthorized) })
			server := httptest.NewServer(mux)
			defer server.Close()
			client, err := mautrix.NewClient(server.URL, id.UserID("@archive:example.org"), "token")
			require.NoError(t, err)
			st := testutil.NewTestStore(t)
			source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
			require.NoError(t, err)
			opts := ImportOptions{UserID: source.Identifier, NoMedia: true}
			if tc.archived {
				_, err = NewImporter(st, &Runtime{Client: client}).Import(t.Context(), opts)
				require.NoError(t, err)
			}
			if tc.interrupted {
				ids, err := st.MessageExistsBatch(source.ID, []string{"$legacy"})
				require.NoError(t, err)
				require.NoError(t, st.SetMessageMetadata(ids["$legacy"], sql.NullString{String: `{"matrix_edit_event_id":"$edit","matrix_edit_ts":20}`, Valid: true}))
			}
			phase = 1
			opts.ExcludeRooms = []string{"!room:example.org"}
			_, err = NewImporter(st, &Runtime{Client: client}).Import(t.Context(), opts)
			if tc.interrupted {
				require.ErrorContains(t, err, "authenticate legacy Matrix edit lookup")
				ids, err := st.MessageExistsBatch(source.ID, []string{"$legacy"})
				require.NoError(t, err)
				require.NoError(t, st.SetMessageMetadata(ids["$legacy"], sql.NullString{}))
			} else {
				require.NoError(t, err)
			}
			phase = 2
			opts.ExcludeRooms = nil
			if !tc.interrupted {
				opts.Rooms = []string{"!room:example.org"}
			}
			sum, err := NewImporter(st, &Runtime{Client: client}).Import(t.Context(), opts)
			if tc.retry {
				require.ErrorContains(t, err, "list Matrix room !room:example.org members")
				sum, err = NewImporter(st, &Runtime{Client: client}).Import(t.Context(), opts)
			}
			require.NoError(t, err)
			if tc.overlap {
				assert.Equal(t, int64(1), sum.RoomsProcessed)
				assert.Equal(t, []string{"incremental-history"}, historyRequests)
				ids, err := st.MessageExistsBatch(source.ID, []string{"$later", "$between"})
				require.NoError(t, err)
				assert.Contains(t, ids, "$later")
				assert.Contains(t, ids, "$between")
			}
			phase = 3
			_, err = NewImporter(st, &Runtime{Client: client}).Import(t.Context(), opts)
			require.NoError(t, err)
			assert.Equal(t, "returned", since[len(since)-1])
			ids, err := st.MessageExistsBatch(source.ID, []string{"$missed"})
			require.NoError(t, err)
			assert.Contains(t, ids, "$missed")
			if tc.interrupted {
				ids, err = st.MessageExistsBatch(source.ID, []string{"$other-new"})
				require.NoError(t, err)
				assert.Contains(t, ids, "$other-new")
			}
			if tc.active {
				ids, err = st.MessageExistsBatch(source.ID, []string{"$latest"})
				require.NoError(t, err)
				assert.Contains(t, ids, "$latest")
			}
		})
	}
}

func newRefusalServer(t *testing.T, mux *http.ServeMux) (*store.Store, *store.Source, *mautrix.Client) {
	t.Helper()
	mux.HandleFunc("GET /_matrix/client/v3/user/@archive:example.org/account_data/m.direct", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{}`)) })
	server := httptest.NewServer(mux)
	t.Cleanup(server.Close)
	client, err := mautrix.NewClient(server.URL, id.UserID("@archive:example.org"), "token")
	require.NoError(t, err)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(SourceType, "@archive:example.org")
	require.NoError(t, err)
	return st, source, client
}

func TestImporterRefusedRoomsDoNotBlockOthers(t *testing.T) {
	phase := 0
	attempts := map[string]int{}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/sync", func(w http.ResponseWriter, _ *http.Request) {
		switch phase {
		case 0:
			_, _ = w.Write([]byte(`{"next_batch":"first","rooms":{"join":{"!b:example.org":{"timeline":{"events":[]}}}}}`))
		case 1:
			_, _ = w.Write([]byte(`{"next_batch":"second","rooms":{"join":{"!a:example.org":{"timeline":{"prev_batch":"a-history","events":[{"type":"m.room.message","event_id":"$initial","sender":"@member:example.org","origin_server_ts":2500,"content":{"msgtype":"m.text","body":"initial"}}]}},"!b:example.org":{"timeline":{"limited":true,"prev_batch":"b-history"}},"!c:example.org":{"timeline":{"events":[{"type":"m.room.message","event_id":"$c","sender":"@member:example.org","origin_server_ts":3000,"content":{"msgtype":"m.text","body":"new"}}]}}}}}`))
		case 5:
			_, _ = w.Write([]byte(`{"next_batch":"phase-5","rooms":{"join":{"!b:example.org":{"timeline":{"limited":true,"prev_batch":"gap"}}}}}`))
		default:
			_, _ = fmt.Fprintf(w, `{"next_batch":"phase-%d"}`, phase)
		}
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/joined_members", func(w http.ResponseWriter, r *http.Request) {
		room := r.PathValue("room")
		attempts[room]++
		if room == "!a:example.org" && phase == 1 {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errcode":"M_FORBIDDEN","error":"room denied"}`))
			return
		}
		_, _ = w.Write([]byte(`{"joined":{"@member:example.org":{"display_name":"Member"}}}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/messages", func(w http.ResponseWriter, r *http.Request) {
		room := r.PathValue("room")
		if room == "!b:example.org" && (phase == 1 || phase == 5) {
			w.WriteHeader(http.StatusForbidden)
			_, _ = w.Write([]byte(`{"errcode":"M_FORBIDDEN","error":"history denied"}`))
			return
		}
		if r.URL.Query().Get("from") == "phase-7" {
			_, _ = w.Write([]byte(`{"chunk":[{"type":"m.room.message","event_id":"$window","sender":"@member:example.org","origin_server_ts":4000,"content":{"msgtype":"m.text","body":"missed"}}]}`))
			return
		}
		if room == "!a:example.org" && r.URL.Query().Get("from") == "second" {
			_, _ = w.Write([]byte(`{"chunk":[{"type":"m.room.message","event_id":"$initial","sender":"@member:example.org","origin_server_ts":2500,"content":{"msgtype":"m.text","body":"initial"}},{"type":"m.room.message","event_id":"$!a","sender":"@member:example.org","origin_server_ts":2000,"content":{"msgtype":"m.text","body":"missed"}}],"end":""}`))
			return
		}
		eventID := "$!b"
		if room == "!a:example.org" {
			eventID = "$!a"
		}
		_, _ = fmt.Fprintf(w, `{"chunk":[{"type":"m.room.message","event_id":"%s","sender":"@member:example.org","origin_server_ts":2000,"content":{"msgtype":"m.text","body":"missed"}}],"end":""}`, eventID)
	})
	st, source, client := newRefusalServer(t, mux)
	opts := ImportOptions{UserID: source.Identifier, NoMedia: true}
	_, err := NewImporter(st, &Runtime{Client: client}).Import(t.Context(), opts)
	require.NoError(t, err)
	for phase = 1; phase <= 3; phase++ {
		sum, err := NewImporter(st, &Runtime{Client: client}).Import(t.Context(), opts)
		require.NoError(t, err)
		if phase == 1 {
			assert.EqualValues(t, 2, sum.ErrorsCount)
			ids, err := st.MessageExistsBatch(source.ID, []string{"$initial", "$c"})
			require.NoError(t, err)
			assert.NotContains(t, ids, "$initial")
			assert.Contains(t, ids, "$c")
			assert.Contains(t, strings.Join(sum.RefusedRooms, " "), "!a:example.org")
			assert.Contains(t, strings.Join(sum.RefusedRooms, " "), "!b:example.org")
			run, err := st.GetLastSuccessfulSyncByType(t.Context(), source.ID, SourceType)
			require.NoError(t, err)
			assert.EqualValues(t, 2, run.ErrorsCount)
			items, err := st.ListSyncRunItems(run.ID, store.SyncRunItemStatusError, 10)
			require.NoError(t, err)
			require.Len(t, items, 2)
			assert.ElementsMatch(t, []string{"!a:example.org", "!b:example.org"}, []string{items[0].SourceMessageID, items[1].SourceMessageID})
		} else {
			assert.Zero(t, sum.ErrorsCount)
			ids, err := st.MessageExistsBatch(source.ID, []string{"$initial"})
			require.NoError(t, err)
			assert.Contains(t, ids, "$initial")
		}
	}
	ids, err := st.MessageExistsBatch(source.ID, []string{"$c", "$!a", "$!b"})
	require.NoError(t, err)
	assert.Len(t, ids, 3)
	assert.Equal(t, 2, attempts["!a:example.org"])
	assert.Equal(t, 3, attempts["!b:example.org"])
	t.Run("newer checkpoint interrupted", func(t *testing.T) {
		testutil.SkipIfPostgres(t, "SQLite trigger interrupts the checkpoint")
		phase = 5
		_, err := NewImporter(st, &Runtime{Client: client}).Import(t.Context(), opts)
		require.NoError(t, err)
		_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_newer_gap BEFORE UPDATE ON sync_runs WHEN NEW.cursor_before LIKE '%"gap_from":"phase-6"%' BEGIN SELECT RAISE(ABORT, 'checkpoint interrupted'); END`)
		require.NoError(t, err)
		phase = 6
		_, err = NewImporter(st, &Runtime{Client: client}).Import(t.Context(), opts)
		require.ErrorContains(t, err, "checkpoint interrupted")
		_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER reject_newer_gap`)
		require.NoError(t, err)
		phase = 7
		_, err = NewImporter(st, &Runtime{Client: client}).Import(t.Context(), opts)
		require.NoError(t, err)
		ids, err := st.MessageExistsBatch(source.ID, []string{"$window"})
		require.NoError(t, err)
		assert.Contains(t, ids, "$window")
	})
}

func TestImporterRetriesRefusedReadsForSavedRoom(t *testing.T) {
	for _, tc := range []struct{ name, change, want string }{
		{"rename", `{"type":"m.room.name","state_key":"","content":{"name":"Renamed"}}`, "Renamed"},
		{"members", `{"type":"m.room.name","state_key":"","content":{}}`, "@member:example.org"},
		{"cleared name", `{"type":"m.room.name","state_key":"","content":{}}`, "#rust:hs.example"},
		{"added alias", `{"type":"m.room.canonical_alias","state_key":"","content":{"alias":"#rust:hs.example"}}`, "#rust:hs.example"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			phase := 0
			responses := []string{
				`{"next_batch":"first","rooms":{"join":{"!room:example.org":{"state":{"events":[{"type":"m.room.name","state_key":"","content":{"name":"Original"}}]}}}}}`,
				fmt.Sprintf(`{"next_batch":"second","rooms":{"join":{"!room:example.org":{"state":{"events":[%s]}}}}}`, tc.change),
				`{"next_batch":"fourth"}`,
			}
			mux := http.NewServeMux()
			mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/state/m.room.name/", func(w http.ResponseWriter, _ *http.Request) {
				if tc.name == "rename" || phase == 0 {
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"errcode":"M_FORBIDDEN","error":"room denied"}`))
					return
				}
				_, _ = w.Write([]byte(`{}`))
			})
			mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/state/m.room.canonical_alias/", func(w http.ResponseWriter, _ *http.Request) {
				if tc.name == "members" {
					w.WriteHeader(http.StatusNotFound)
					return
				}
				if phase == 1 {
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"errcode":"M_FORBIDDEN","error":"room denied"}`))
					return
				}
				_, _ = w.Write([]byte(`{"alias":"#rust:hs.example"}`))
			})
			mux.HandleFunc("GET /_matrix/client/v3/sync", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(responses[phase])) })
			mux.HandleFunc("GET /_matrix/client/v3/rooms/!room:example.org/joined_members", func(w http.ResponseWriter, _ *http.Request) {
				if phase == 1 && (tc.name == "members" || tc.name == "rename") {
					w.WriteHeader(http.StatusForbidden)
					_, _ = w.Write([]byte(`{"errcode":"M_FORBIDDEN","error":"room denied"}`))
					return
				}
				_, _ = w.Write([]byte(`{"joined":{"@member:example.org":{}}}`))
			})
			mux.HandleFunc("GET /_matrix/client/v3/rooms/!room:example.org/messages", func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte(`{"chunk":[]}`)) })
			st, source, client := newRefusalServer(t, mux)
			opts := ImportOptions{UserID: source.Identifier, NoMedia: true}
			for currentPhase := range 3 {
				phase = currentPhase
				_, err := NewImporter(st, &Runtime{Client: client}).Import(t.Context(), opts)
				require.NoError(t, err)
			}
			var storedTitle string
			require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT title FROM conversations WHERE source_conversation_id = ?`), "!room:example.org").Scan(&storedTitle))
			assert.Equal(t, tc.want, storedTitle)
		})
	}
}

func TestImporterRefusedRoomDoesNotHideOtherErrors(t *testing.T) {
	for _, tc := range []struct {
		name, body string
		status     int
	}{
		{name: "suspended account", status: http.StatusForbidden, body: `{"errcode":"M_USER_ACCOUNT_SUSPENDED","error":"suspended"}`},
		{name: "unknown token", status: http.StatusUnauthorized, body: `{"errcode":"M_UNKNOWN_TOKEN","error":"expired"}`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			mux := http.NewServeMux()
			mux.HandleFunc("GET /_matrix/client/v3/sync", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"next_batch":"next","rooms":{"join":{"!room:example.org":{}}}}`))
			})
			mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/joined_members", func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			})
			st, _, client := newRefusalServer(t, mux)
			_, err := NewImporter(st, &Runtime{Client: client}).Import(t.Context(), ImportOptions{UserID: "@archive:example.org", NoMedia: true})
			require.Error(t, err)
			require.NotErrorIs(t, err, errRoomRefused)
		})
	}
}

func TestImporterRefusedEditRelationsDoesNotBlockRooms(t *testing.T) {
	for _, tc := range []struct {
		code   string
		status int
		full   bool
	}{
		{"M_FORBIDDEN", http.StatusForbidden, false},
		{"M_FORBIDDEN", http.StatusForbidden, true},
		{"M_UNKNOWN", http.StatusForbidden, false},
	} {
		t.Run(fmt.Sprintf("%s/full=%t", tc.code, tc.full), func(t *testing.T) {
			phase := 0
			mux := http.NewServeMux()
			mux.HandleFunc("GET /_matrix/client/v3/sync", func(w http.ResponseWriter, _ *http.Request) {
				switch phase {
				case 0:
					_, _ = w.Write([]byte(`{"next_batch":"one","rooms":{"join":{"!a:example.org":{"timeline":{"events":[{"type":"m.room.message","event_id":"$original","sender":"@member:example.org","origin_server_ts":1000,"content":{"msgtype":"m.text","body":"original"}},{"type":"m.room.message","event_id":"$edit","sender":"@member:example.org","origin_server_ts":2000,"content":{"msgtype":"m.text","body":"* edited","m.new_content":{"msgtype":"m.text","body":"edited"},"m.relates_to":{"rel_type":"m.replace","event_id":"$original"}}}]}}}}}`))
				case 1:
					_, _ = w.Write([]byte(`{"next_batch":"two","rooms":{"join":{"!a:example.org":{"timeline":{"events":[{"type":"m.room.message","event_id":"$edit","sender":"@member:example.org","origin_server_ts":2000,"content":{},"unsigned":{"redacted_because":{"type":"m.room.redaction","event_id":"$redact","sender":"@member:example.org","content":{}}}},{"type":"m.room.message","event_id":"$missed","sender":"@member:example.org","origin_server_ts":3500,"content":{"msgtype":"m.text","body":"missed"}}]}},"!b:example.org":{"timeline":{"events":[{"type":"m.room.message","event_id":"$other","sender":"@member:example.org","origin_server_ts":4000,"content":{"msgtype":"m.text","body":"other"}}]}}}}}`))
				default:
					_, _ = w.Write([]byte(`{"next_batch":"three"}`))
				}
			})
			mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/joined_members", func(w http.ResponseWriter, _ *http.Request) {
				_, _ = w.Write([]byte(`{"joined":{"@member:example.org":{"display_name":"Member"}}}`))
			})
			mux.HandleFunc("GET /_matrix/client/v1/rooms/{room}/relations/{event}/m.replace", func(w http.ResponseWriter, _ *http.Request) {
				if phase == 1 {
					w.WriteHeader(tc.status)
					_, _ = fmt.Fprintf(w, `{"errcode":%q,"error":"room denied"}`, tc.code)
					return
				}
				_, _ = w.Write([]byte(`{"chunk":[]}`))
			})
			mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/messages", func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Query().Get("from") != "two" || r.URL.Query().Get("to") == "two" {
					_, _ = w.Write([]byte(`{"chunk":[]}`))
					return
				}
				_, _ = w.Write([]byte(`{"chunk":[{"type":"m.room.message","event_id":"$missed","sender":"@member:example.org","origin_server_ts":3500,"content":{"msgtype":"m.text","body":"missed"}},{"type":"m.room.message","event_id":"$edit","sender":"@member:example.org","origin_server_ts":2000,"content":{},"unsigned":{"redacted_because":{"type":"m.room.redaction","event_id":"$redact","sender":"@member:example.org","content":{}}}}]}`))
			})
			st, source, client := newRefusalServer(t, mux)
			opts := ImportOptions{UserID: source.Identifier, NoMedia: true}
			_, err := NewImporter(st, &Runtime{Client: client}).Import(t.Context(), opts)
			require.NoError(t, err)
			phase = 1
			opts.Full = tc.full
			sum, err := NewImporter(st, &Runtime{Client: client}).Import(t.Context(), opts)
			require.NoError(t, err)
			assert.EqualValues(t, 1, sum.ErrorsCount)
			require.Len(t, sum.RefusedRooms, 1)
			assert.Contains(t, sum.RefusedRooms[0], "!a:example.org")
			ids, err := st.MessageExistsBatch(source.ID, []string{"$other"})
			require.NoError(t, err)
			assert.Contains(t, ids, "$other")
			phase = 2
			opts.Full = false
			sum, err = NewImporter(st, &Runtime{Client: client}).Import(t.Context(), opts)
			require.NoError(t, err)
			assert.Zero(t, sum.ErrorsCount)
			ids, err = st.MessageExistsBatch(source.ID, []string{"$original", "$other", "$missed"})
			require.NoError(t, err)
			assert.Len(t, ids, 3)
			body, err := st.GetMessageBodyText(t.Context(), ids["$original"])
			require.NoError(t, err)
			assert.Equal(t, "original", body)
		})
	}
}

func TestImporterRoomAliasAndMemberLimit(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/state/m.room.canonical_alias/", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"alt_aliases":"bad","alias":"#rust:hs.example"}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/sync", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"next_batch":"next","rooms":{"join":{"!room:example.org":{"state":{"events":[{"type":"m.room.canonical_alias","state_key":"","content":{"alias":"#rust:hs.example"}}]}},"!other:example.org":{}}}}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/joined_members", func(w http.ResponseWriter, _ *http.Request) {
		joined := make(map[string]any)
		for i := range 7 {
			joined[fmt.Sprintf("@user%d:example.org", i)] = map[string]string{"display_name": fmt.Sprintf("User%03d", i)}
		}
		writeMatrixJSON(t, w, map[string]any{"joined": joined})
	})
	st, _, client := newRefusalServer(t, mux)
	_, err := NewImporter(st, &Runtime{Client: client}).Import(t.Context(), ImportOptions{UserID: "@archive:example.org"})
	require.NoError(t, err)
	for room, want := range map[string]string{"!room:example.org": "#rust:hs.example", "!other:example.org": "User000, User001, User002, User003, User004 and 2 others"} {
		var title string
		require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT title FROM conversations WHERE source_conversation_id = ?`), room).Scan(&title))
		assert.Equal(t, want, title)
	}
}

func TestImporterPollStart(t *testing.T) {
	f := newRecoveryFixture(t)
	f.timeline = []*event.Event{matrixTestEvent(t, `{"type":"org.matrix.msc3381.poll.start","event_id":"$poll","sender":"@member:example.org","origin_server_ts":10,"content":{"org.matrix.msc1767.text":"Friday or Saturday?\n1. Friday\n2. Saturday"}}`)}
	_, err := f.run(t, false, false)
	require.NoError(t, err)
	assert.Equal(t, "Friday or Saturday?\n1. Friday\n2. Saturday", f.body(t, "$poll"))
}

func TestImporterLocationEdit(t *testing.T) {
	f := newRecoveryFixture(t)
	f.timeline = []*event.Event{matrixTestEvent(t, `{"type":"m.room.message","event_id":"$pin","sender":"@member:example.org","origin_server_ts":10,"content":{"msgtype":"m.location","body":"Pickup","geo_uri":"geo:40.70001,-74.00001"}}`)}
	_, err := f.run(t, false, false)
	require.NoError(t, err)
	assert.Equal(t, "Pickup geo:40.70001,-74.00001", f.body(t, "$pin"))
	f.timeline = []*event.Event{matrixTestEvent(t, `{"type":"m.room.message","event_id":"$edit","sender":"@member:example.org","origin_server_ts":20,"content":{"msgtype":"m.location","body":"* Pickup","m.new_content":{"msgtype":"m.location","body":"Pickup","geo_uri":"geo:40.75002,-74.00001"},"m.relates_to":{"rel_type":"m.replace","event_id":"$pin"}}}`)}
	_, err = f.run(t, false, false)
	require.NoError(t, err)
	assert.Equal(t, "Pickup geo:40.75002,-74.00001", f.body(t, "$pin"))
}

func TestImporterAliasChangeKeepsCurrentName(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /_matrix/client/v3/sync", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"next_batch":"next","rooms":{"join":{"!room:example.org":{"timeline":{"events":[{"type":"m.room.canonical_alias","state_key":"","content":{"alias":"#rust:hs.example"}}]}}}}}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/state/m.room.name/", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"name":"Current room"}`))
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/state/m.room.canonical_alias/", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "unexpected alias read", http.StatusBadRequest)
	})
	mux.HandleFunc("GET /_matrix/client/v3/rooms/{room}/joined_members", func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"joined":{}}`))
	})
	st, _, client := newRefusalServer(t, mux)
	_, err := NewImporter(st, &Runtime{Client: client}).Import(t.Context(), ImportOptions{UserID: "@archive:example.org"})
	require.NoError(t, err)
	var title string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT title FROM conversations WHERE source_conversation_id = '!room:example.org'`).Scan(&title))
	assert.Equal(t, "Current room", title)
}

func TestImporterFormerMemberNamesOnReplay(t *testing.T) {
	for _, tc := range []struct {
		name, previous string
		replay         bool
	}{
		{"full", "", true},
		{"latest", "", false},
		{"previous", `,"unsigned":{"prev_content":{"membership":"join","displayname":"Ann Latest"}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newRecoveryFixture(t)
			msg := f.message(t, "$old", "hello", 10)
			msg.Sender = "@ann:example.org"
			if tc.replay {
				f.timeline = []*event.Event{msg}
				_, err := f.run(t, false, false)
				require.NoError(t, err)
			}
			f.timeline = []*event.Event{matrixTestEvent(t, `{"type":"m.room.member","event_id":"$join","state_key":"@ann:example.org","content":{"membership":"join","displayname":"Ann"}}`)}
			if tc.previous == "" {
				f.timeline = append(f.timeline, matrixTestEvent(t, `{"type":"m.room.member","event_id":"$rename","state_key":"@ann:example.org","content":{"membership":"join","displayname":"Ann Latest"}}`))
			}
			f.timeline = append(f.timeline, msg, matrixTestEvent(t, `{"type":"m.room.member","event_id":"$leave","state_key":"@ann:example.org","sender":"@mod:example.org","content":{"membership":"leave","displayname":"Moderator supplied"}`+tc.previous+`}`))
			_, err := f.run(t, false, tc.replay)
			require.NoError(t, err)
			var name string
			require.NoError(t, f.store.DB().QueryRowContext(t.Context(), `SELECT COALESCE(p.display_name, '') FROM messages m JOIN participants p ON p.id = m.sender_id WHERE m.source_message_id = '$old'`).Scan(&name))
			assert.Equal(t, "Ann Latest", name)
		})
	}
}

func TestImporterPollEdit(t *testing.T) {
	f := newRecoveryFixture(t)
	f.timeline = []*event.Event{
		matrixTestEvent(t, `{"type":"org.matrix.msc3381.poll.start","event_id":"$edit","sender":"@member:example.org","origin_server_ts":20,"content":{"m.relates_to":{"rel_type":"m.replace","event_id":"$poll"},"m.new_content":{"org.matrix.msc1767.text":"Saturday or Sunday?"}}}`),
		matrixTestEvent(t, `{"type":"org.matrix.msc3381.poll.start","event_id":"$poll","sender":"@member:example.org","origin_server_ts":10,"content":{"org.matrix.msc1767.text":"Friday or Saturday?"}}`),
	}
	_, err := f.run(t, false, false)
	require.NoError(t, err)
	assert.Equal(t, "Saturday or Sunday?", f.body(t, "$poll"))
}

func TestMessageBodyLocationPrefix(t *testing.T) {
	pin := &event.MessageEventContent{MsgType: event.MsgLocation, Body: "Pickup geo:1,23", GeoURI: "geo:1,2"}
	assert.Equal(t, "Pickup geo:1,23 geo:1,2", messageBody(pin))
	pin.Body = "Pickup geo:1,2 today"
	assert.Equal(t, pin.Body, messageBody(pin))
}

func TestImporterLaterMembershipNamesArchivedSender(t *testing.T) {
	f := newRecoveryFixture(t)
	msg := f.message(t, "$old", "hello", 10)
	msg.Sender = "@ann:example.org"
	f.timeline = []*event.Event{msg}
	_, err := f.run(t, false, false)
	require.NoError(t, err)
	f.timeline = []*event.Event{matrixTestEvent(t, `{"type":"m.room.member","event_id":"$leave","state_key":"@ann:example.org","content":{"membership":"leave"},"unsigned":{"prev_content":{"membership":"join","displayname":"Ann"}}}`)}
	_, err = f.run(t, false, false)
	require.NoError(t, err)
	var name string
	require.NoError(t, f.store.DB().QueryRowContext(t.Context(), `SELECT COALESCE(p.display_name, '') FROM messages m JOIN participants p ON p.id = m.sender_id WHERE m.source_message_id = '$old'`).Scan(&name))
	assert.Equal(t, "Ann", name)
}

func TestImporterPreservesRawPoll(t *testing.T) {
	f := newRecoveryFixture(t)
	poll := matrixTestEvent(t, `{"type":"org.matrix.msc3381.poll.start","event_id":"$poll","sender":"@member:example.org","origin_server_ts":10,"content":{"org.matrix.msc1767.text":"Friday or Saturday?"}}`)
	f.timeline = []*event.Event{poll}
	want, err := json.Marshal(poll)
	require.NoError(t, err)
	_, err = f.run(t, false, false)
	require.NoError(t, err)
	found, err := f.store.MessageExistsBatch(f.sourceID, []string{"$poll"})
	require.NoError(t, err)
	raw, err := f.store.GetMessageRawContext(t.Context(), found["$poll"])
	require.NoError(t, err)
	assert.JSONEq(t, string(want), string(raw))
}

func TestImporterSkipsPollEditWithoutTarget(t *testing.T) {
	f := newRecoveryFixture(t)
	f.timeline = []*event.Event{
		matrixTestEvent(t, `{"type":"org.matrix.msc3381.poll.start","event_id":"$edit","sender":"@member:example.org","origin_server_ts":20,"content":{"org.matrix.msc1767.text":"* Saturday or Sunday?","m.relates_to":{"rel_type":"m.replace"},"m.new_content":{"org.matrix.msc1767.text":"Saturday or Sunday?"}}}`),
	}
	sum, err := f.run(t, false, false)
	require.NoError(t, err)
	assert.Equal(t, int64(1), sum.EventsSkipped)
	assert.Zero(t, sum.MessagesAdded)
}

func TestJoinedNamePreservesDirectionMarks(t *testing.T) {
	member := &event.MemberEventContent{Membership: event.MembershipJoin, Displayname: "Ann\u200f\nLee"}
	assert.Equal(t, "Ann\u200f Lee", joinedName(member))
}

func TestCurrentMemberWithoutDisplayName(t *testing.T) {
	imp := &Importer{memberNames: map[id.UserID]string{"@ann:example.org": ""}, store: newRecoveryFixture(t).store}
	old := matrixTestEvent(t, `{"type":"m.room.member","state_key":"@ann:example.org","content":{"membership":"join","displayname":"Ann"}}`)
	require.NoError(t, imp.rememberMember(t.Context(), old))
	assert.Empty(t, imp.memberNames["@ann:example.org"])
}

func TestParsedPollReusesMessage(t *testing.T) {
	poll := matrixTestEvent(t, `{"type":"org.matrix.msc3381.poll.start","content":{"org.matrix.msc1767.text":"When?"}}`)
	require.True(t, parseContent(poll))
	first := messageContent(poll)
	assert.Same(t, first, messageContent(poll))
}

func TestIgnoredPreviousInviteName(t *testing.T) {
	imp := &Importer{memberNames: make(map[id.UserID]string), store: newRecoveryFixture(t).store}
	leave := matrixTestEvent(t, `{"type":"m.room.member","state_key":"@ann:example.org","content":{"membership":"leave"},"unsigned":{"prev_content":{"membership":"invite","displayname":"Inviter supplied"}}}`)
	require.NoError(t, imp.rememberMember(t.Context(), leave))
	assert.NotContains(t, imp.memberNames, id.UserID("@ann:example.org"))
}
