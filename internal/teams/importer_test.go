package teams

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/msgraph"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/msginspect"
	"golang.org/x/oauth2"
)

type recordingEnqueuer struct {
	ids []int64
}

func TestImporterScopesParticipantResolver(t *testing.T) {
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(sourceTypeTeams, "user@example.test")
	requirements.NoError(err)
	runID, err := st.StartSync(source.ID, sourceTypeTeams)
	requirements.NoError(err)
	scoped := NewImporter(st, nil).scopedToSync(source.ID, runID)
	requirements.NoError(st.FailSync(runID, "worker stopped"))

	_, err = scoped.res.resolve(t.Context(), &Identity{ID: "user-a"}, 0)
	requirements.ErrorIs(err, store.ErrSyncRunSuperseded)
}

func (e *recordingEnqueuer) EnqueueMessages(_ context.Context, ids []int64) error {
	e.ids = append(e.ids, ids...)
	return nil
}

// selfChatAbsent answers the self-chat probe the way Graph answers for an
// account that has never used that chat. These fakes route on a path suffix,
// so without this they serve the self chat another chat's messages.
func selfChatAbsent(w http.ResponseWriter, r *http.Request) bool {
	if strings.Contains(r.URL.Path, SelfChatID) {
		http.Error(w, "404", http.StatusNotFound)
		return true
	}
	return false
}

func fakeChatGraph(t *testing.T, addMessage *atomic.Bool) *httptest.Server {
	t.Helper()

	return httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"19:x@thread.v2","chatType":"oneOnOne","topic":"DM"}]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.Contains(r.URL.Path, "/messages"):
			added := ""
			if addMessage != nil && addMessage.Load() {
				added = `,{"id":"m2","createdDateTime":"2025-01-02T00:00:00Z","lastModifiedDateTime":"2025-01-02T00:00:00Z","body":{"contentType":"text","content":"second"}}`
			}
			_, _ = w.Write([]byte(`{"value":[
			  {"id":"m1","createdDateTime":"2025-01-01T00:00:00Z","lastModifiedDateTime":"2025-01-01T00:00:00Z",
			   "from":{"user":{"id":"alice@example.org","displayName":"Marina","userIdentityType":"emailUser"}},
			   "body":{"contentType":"text","content":"hello world"}}` + added + `
			]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
}

func TestImportChatsEndToEnd(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	srv := fakeChatGraph(t, nil)
	defer srv.Close()
	st := testutil.NewTestStore(t)

	c := NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited)
	imp := NewImporter(st, c)
	sum, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com", IncludeChannels: false})
	require.NoError(err)
	assert.EqualValues(1, sum.ChatsProcessed)
	assert.EqualValues(1, sum.MessagesAdded)
	before, after := testutil.SearchAroundFTSRebuild(t, st, "Marina", "alice@example.org")
	assert.Len(before, 2, "every sender term matches after import")
	assert.Equal(before, after)

	var cnt int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='teams'`).Scan(&cnt))
	assert.Equal(1, cnt)
}

func TestImportMarksEditedChatMessages(t *testing.T) {
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"19:x@thread.v2","chatType":"group","topic":"Garden"}]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		default:
			_, _ = w.Write([]byte(`{"value":[
			  {"id":"edited","createdDateTime":"2025-01-01T00:00:00Z","lastModifiedDateTime":"2025-01-02T00:00:00Z",
			   "lastEditedDateTime":"2025-01-02T00:00:00Z","body":{"contentType":"text","content":"Plant the beans on Friday"}},
			  {"id":"reacted","createdDateTime":"2025-01-01T00:00:00Z","lastModifiedDateTime":"2025-01-02T00:00:00Z",
			   "lastEditedDateTime":null,"body":{"contentType":"text","content":"Sounds good"}}
			]}`))
		}
	}))
	t.Cleanup(srv.Close)
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	_, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com"})
	require.NoError(t, err)
	for id, want := range map[string]bool{"edited": true, "reacted": false} {
		var edited bool
		require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT is_edited FROM messages WHERE source_message_id = ?`),
			chatSourceMessageID("19:x@thread.v2", id)).Scan(&edited))
		assert.Equal(t, want, edited, id)
	}
}

func TestImportNamesUntitledChatsWithSignInAlias(t *testing.T) {
	var onlySelf atomic.Bool
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = io.WriteString(w, `{"value":[{"id":"group","chatType":"group"},{"id":"named","chatType":"group","topic":"Project"},{"id":"direct","chatType":"oneOnOne"}]}`)
		case r.URL.Path == "/chats/direct/members":
			_, _ = io.WriteString(w, `{"value":[
				{"userId":"user-0","tenantId":"home","displayName":"Me"},
				{"userId":"guest","tenantId":"external","email":"alias@example.com"}
			]}`)
		case strings.HasSuffix(r.URL.Path, "/members"):
			if onlySelf.Load() {
				_, _ = io.WriteString(w, `{"value":[{"userId":"user-0","displayName":"Me"}]}`)
				return
			}
			_, _ = io.WriteString(w, `{"value":[
				{"userId":"user-0","email":"primary@example.com","displayName":"Me"},
				{"userId":"user-1","displayName":"Priya Nair"},
				{"userId":"user-2","displayName":"Ana Gomez"},
				{"userId":"user-3","displayName":"Priya Nair"}
			]}`)
		case strings.HasSuffix(r.URL.Path, "/messages"):
			_, _ = io.WriteString(w, `{"value":[]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	sum, err := imp.Import(t.Context(), ImportOptions{Email: "alias@example.com"})
	require.NoError(t, err)
	titles, err := st.ConversationTitlesBatchContext(t.Context(), sum.SourceID, []string{"group", "named", "direct"})
	require.NoError(t, err)
	assert.Equal(t, map[string]string{"group": "Ana Gomez, Priya Nair, Priya Nair", "named": "Project", "direct": ""}, titles)

	onlySelf.Store(true)
	_, err = imp.Import(t.Context(), ImportOptions{Email: "alias@example.com"})
	require.NoError(t, err)
	updated, err := st.ConversationTitlesBatchContext(t.Context(), sum.SourceID, []string{"group"})
	require.NoError(t, err)
	assert.Equal(t, titles["group"], updated["group"])
}

func TestImportChatsPopulatesConversationParticipantsAndStats(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"19:stats@thread.v2","chatType":"group","topic":"Stats"}]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			_, _ = w.Write([]byte(`{"value":[
				{"id":"mem1","userId":"user-0","tenantId":"home","email":"alice@example.com","displayName":"Alice"},
				{"id":"mem2","userId":"aad-bob","tenantId":"home","email":"bob@example.com","displayName":"Bob"}
			]}`))
		case strings.Contains(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"value":[
				{"id":"m1","createdDateTime":"2025-01-01T00:00:00Z","lastModifiedDateTime":"2025-01-01T00:00:00Z",
				 "from":{"user":{"id":"alice@example.com","displayName":"Alice","userIdentityType":"emailUser"}},
				 "body":{"contentType":"text","content":"hello stats"}}
			]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	st := testutil.NewTestStore(t)

	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	_, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com", IncludeChannels: false})
	require.NoError(err)

	var conversationID int64
	var messageCount, participantCount int
	var lastMessageAt sql.NullTime
	var preview sql.NullString
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT id, message_count, participant_count, last_message_at, last_message_preview
		FROM conversations
		WHERE source_conversation_id = ?
	`), "19:stats@thread.v2").Scan(&conversationID, &messageCount, &participantCount, &lastMessageAt, &preview))
	assert.Equal(1, messageCount)
	assert.Equal(2, participantCount)
	assert.True(lastMessageAt.Valid)
	assert.Equal("hello stats", preview.String)

	var linkedParticipants int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*)
		FROM conversation_participants cp
		JOIN participants p ON p.id = cp.participant_id
		WHERE cp.conversation_id = ?
		  AND p.email_address IN ('alice@example.com', 'bob@example.com')
	`), conversationID).Scan(&linkedParticipants))
	assert.Equal(2, linkedParticipants)
}

// A meeting chat keeps its join link, which a calendar event carries too.
func TestImportChatsKeepsTheMeetingJoinURL(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	const joinURL = "https://teams.microsoft.com/l/meetup-join/19%3ameeting_x%40thread.v2/0"

	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[
				{"id":"19:meeting@thread.v2","chatType":"meeting","topic":"Review","onlineMeetingInfo":{"joinWebUrl":"` + joinURL + `"}},
				{"id":"19:group@thread.v2","chatType":"group","topic":"Team"}
			]}`))
		case strings.HasSuffix(r.URL.Path, "/members"), strings.Contains(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	st := testutil.NewTestStore(t)

	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	_, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com"})
	require.NoError(err)

	joinURLOf := func(chatID string) string {
		var conversationID int64
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
			`SELECT id FROM conversations WHERE source_conversation_id = ?`), chatID).Scan(&conversationID))
		metadata, err := st.GetConversationMetadataContext(t.Context(), conversationID)
		require.NoError(err)
		var decoded struct {
			JoinURL string `json:"join_url"`
		}
		if metadata.Valid {
			require.NoError(json.Unmarshal([]byte(metadata.String), &decoded))
		}
		return decoded.JoinURL
	}
	assert.Equal(joinURL, joinURLOf("19:meeting@thread.v2"))
	assert.Empty(joinURLOf("19:group@thread.v2"))
}

func TestImportChatsArchivesAMeetingCallAsANote(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	const tombstone = `{"id":"m1","deletedDateTime":"2026-11-22T00:00:00Z",
		"createdDateTime":"2026-11-20T15:30:00Z","lastModifiedDateTime":"2026-11-22T00:00:00Z","body":{"contentType":"html","content":""}}`
	const connected = `{"id":"m1","messageType":"systemEventMessage",
		"createdDateTime":"2026-11-20T15:30:00Z","lastModifiedDateTime":"2026-11-20T15:30:00Z",
		"body":{"contentType":"html","content":"<systemEventMessage/>"},
		"eventDetail":{"@odata.type":"#microsoft.graph.callEndedEventMessageDetail","callId":"call-1","callDuration":"PT30M",
			"initiator":{"user":{"id":"u1","displayName":"Alice","userIdentityType":"aadUser"}},
			"callParticipants":[
				{"participant":{"user":{"id":"u1","displayName":"Alice","userIdentityType":"aadUser"}}},
				{"participant":{"user":{"id":"u2","displayName":"Bob","userIdentityType":"aadUser"}}}]}}`
	const missed = `{"id":"m2","messageType":"systemEventMessage",
		"createdDateTime":"2026-11-21T15:00:00Z","lastModifiedDateTime":"2026-11-21T15:00:00Z",
		"body":{"contentType":"html","content":"<systemEventMessage/>"},
		"eventDetail":{"@odata.type":"#microsoft.graph.callEndedEventMessageDetail","callId":"call-2","callDuration":"PT0S",
			"initiator":{"user":{"id":"u1","displayName":"Alice","userIdentityType":"aadUser"}},"callParticipants":[]}}`
	var deleted atomic.Bool
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[
				{"id":"19:meeting@thread.v2","chatType":"meeting","topic":"Review","onlineMeetingInfo":{"joinWebUrl":"https://teams.microsoft.com/l/meetup-join/x"}},
				{"id":"19:nolink@thread.v2","chatType":"meeting","topic":"Sync"},
				{"id":"19:group@thread.v2","chatType":"group","topic":"Team","onlineMeetingInfo":{"joinWebUrl":"https://teams.microsoft.com/l/meetup-join/y"}}
			]}`))
		case r.URL.Path == "/users/u1":
			_, _ = w.Write([]byte(`{"id":"u1","mail":"alice@example.com"}`))
		case r.URL.Path == "/users/u2":
			_, _ = w.Write([]byte(`{"id":"u2","mail":"bob@example.com"}`))
		case strings.HasSuffix(r.URL.Path, "/messages"):
			first := connected
			if deleted.Load() && strings.Contains(r.URL.Path, "meeting@") {
				first = tombstone
			}
			_, _ = w.Write([]byte(`{"value":[` + first + `,` + missed + `]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))

	type note struct {
		id       int64
		subject  string
		sentAt   time.Time
		duration float64
		deleted  bool
	}
	notes := func() []note {
		_, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com", Full: true})
		require.NoError(err)
		var out []note
		rows, err := st.DB().QueryContext(t.Context(), `SELECT m.id, m.subject, m.sent_at, d.duration_seconds, m.deleted_from_source_at IS NOT NULL
			FROM messages m JOIN meeting_details d ON d.message_id = m.id WHERE m.message_type = 'meeting_transcript' ORDER BY m.subject`)
		require.NoError(err)
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var n note
			require.NoError(rows.Scan(&n.id, &n.subject, &n.sentAt, &n.duration, &n.deleted))
			out = append(out, n)
		}
		require.NoError(rows.Err())
		return out
	}

	got := notes()
	// Both meeting chats keep their connected call, with or without a join
	// link. The group chat and the call that never connected add no note.
	require.Len(got, 2)
	assert.Equal([]string{"Review", "Sync"}, []string{got[0].subject, got[1].subject})
	assert.Equal(time.Date(2026, 11, 20, 15, 0, 0, 0, time.UTC), got[0].sentAt.UTC())
	assert.InDelta(1800.0, got[0].duration, 1e-9)
	assert.False(got[0].deleted)

	var people []string
	rows, err := st.DB().QueryContext(t.Context(), st.Rebind(`SELECT mr.recipient_type || ':' || p.email_address || ':' || COALESCE(mr.email_address, '')
		FROM message_recipients mr JOIN participants p ON p.id = mr.participant_id WHERE mr.message_id = ? ORDER BY 1`), got[0].id)
	require.NoError(err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var p string
		require.NoError(rows.Scan(&p))
		people = append(people, p)
	}
	require.NoError(rows.Err())
	assert.Equal([]string{"from:alice@example.com:alice@example.com", "to:bob@example.com:bob@example.com"}, people)

	for _, addr := range []string{"alice@example.com", "bob@example.com"} {
		matches, _, err := st.SearchMessagesContext(t.Context(), addr, 0, 50)
		require.NoError(err)
		var matchedNotes []string
		for _, m := range matches {
			if m.MessageType == "meeting_transcript" {
				matchedNotes = append(matchedNotes, m.Subject)
			}
		}
		assert.ElementsMatch([]string{"Review", "Sync"}, matchedNotes, "searching %s must find imported Teams call notes", addr)
	}

	deleted.Store(true)
	got = notes()
	require.Len(got, 2)
	assert.True(got[0].deleted, "a deleted call event deletes its note")
	assert.False(got[1].deleted)

	deleted.Store(false)
	got = notes()
	require.Len(got, 2)
	assert.False(got[0].deleted, "a call event that comes back restores its note")
}

func TestISODurationSeconds(t *testing.T) {
	for in, want := range map[string]float64{"PT30M": 1800, "PT1H5M21.5S": 3921.5, "P1DT1H": 90000, "P2D": 172800, "PT0S": 0} {
		got, ok := isoDurationSeconds(in)
		assert.True(t, ok, in)
		assert.InDelta(t, want, got, 1e-9, in)
	}
	for _, in := range []string{"", "P", "PT", "1H", "P1W", "PT-5S"} {
		_, ok := isoDurationSeconds(in)
		assert.False(t, ok, in)
	}
}

func fakeChannelGraph(t *testing.T, addReply *atomic.Bool) *httptest.Server {
	t.Helper()

	serverURL := ""
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[]}`))
		case r.URL.Path == "/me/joinedTeams":
			_, _ = w.Write([]byte(`{"value":[{"id":"team1","displayName":"Acme"}]}`))
		case strings.HasSuffix(r.URL.Path, "/channels"):
			_, _ = w.Write([]byte(`{"value":[{"id":"chanA","displayName":"General","membershipType":"standard"}]}`))
		case strings.HasSuffix(r.URL.Path, "/messages/delta"):
			_, _ = w.Write([]byte(`{"value":[{"id":"c1","createdDateTime":"2025-02-01T00:00:00Z","lastModifiedDateTime":"2025-02-01T00:00:00Z","body":{"contentType":"text","content":"channel post"}}],"@odata.deltaLink":"` + serverURL + `/delta?token=next"}`))
		case strings.HasSuffix(r.URL.Path, "/replies"):
			if addReply != nil && addReply.Load() {
				_, _ = w.Write([]byte(`{"value":[{"id":"c2","replyToId":"c1","createdDateTime":"2025-02-01T00:00:00Z","lastModifiedDateTime":"2025-02-01T00:00:00Z","body":{"contentType":"text","content":"reply"}}]}`))
			} else {
				_, _ = w.Write([]byte(`{"value":[]}`))
			}
		case strings.HasSuffix(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"value":[{"id":"c1","createdDateTime":"2025-02-01T00:00:00Z","lastModifiedDateTime":"2025-02-01T00:00:00Z","body":{"contentType":"text","content":"channel post"}}]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	serverURL = srv.URL
	return srv
}

func TestInlineImageDownloaded(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	serverURL := ""
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		switch {
		case strings.Contains(r.URL.Path, "/hostedContents/") && strings.HasSuffix(r.URL.Path, "/$value"):
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("PNGDATA"))
		case r.URL.Path == "/me/chats":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"value":[{"id":"19:x@thread.v2","chatType":"oneOnOne"}]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.Contains(r.URL.Path, "/messages"):
			w.Header().Set("Content-Type", "application/json")
			body := `<div><img src="` + serverURL + `/chats/19:x@thread.v2/messages/m1/hostedContents/1/$value"></div>`
			_, _ = w.Write([]byte(`{"value":[{"id":"m1","createdDateTime":"2025-01-01T00:00:00Z","body":{"contentType":"html","content":` + jsonString(t, body) + `}}]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	serverURL = srv.URL
	defer srv.Close()
	st := testutil.NewTestStore(t)
	dir := t.TempDir()

	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	sum, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com", AttachmentsDir: dir})
	require.NoError(err)
	assert.EqualValues(1, sum.InlineImagesCopied)
	assert.EqualValues(0, sum.Errors)
	var role, roleSource string
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT attachment_role, role_source FROM attachments LIMIT 1`).Scan(&role, &roleSource))
	assert.Equal("inline", role)
	assert.Equal("importer_semantics", roleSource)
	var sizeEstimate int64
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT size_estimate FROM messages LIMIT 1`).Scan(&sizeEstimate))
	assert.EqualValues(7, sizeEstimate, "the downloaded image contributes its bytes")

	_, err = imp.Import(t.Context(), ImportOptions{Email: "me@example.com", AttachmentsDir: dir, Full: true})
	require.NoError(err)
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT size_estimate FROM messages LIMIT 1`).Scan(&sizeEstimate))
	assert.EqualValues(7, sizeEstimate, "reimport retains cached image bytes without counting them twice")
}

func TestContentlessGraphAttachmentDoesNotSetMessageAttachmentStats(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"19:card@thread.v2","chatType":"oneOnOne","topic":"Card"}]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.Contains(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"value":[
				{"id":"m1","createdDateTime":"2025-01-01T00:00:00Z","lastModifiedDateTime":"2025-01-01T00:00:00Z",
				 "body":{"contentType":"text","content":"card"},
				 "attachments":[{"id":"card1","contentType":"application/vnd.microsoft.card.adaptive","name":"card"}]}
			]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	st := testutil.NewTestStore(t)

	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	_, err := imp.Import(t.Context(), ImportOptions{
		Email:           "me@example.com",
		IncludeChannels: false,
	})
	require.NoError(err)

	var hasAttachments bool
	var messageAttachmentCount int
	var actualAttachmentRows int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT m.has_attachments, m.attachment_count, COUNT(a.id)
		FROM messages m
		LEFT JOIN attachments a ON a.message_id = m.id
		WHERE m.source_message_id = ?
		GROUP BY m.id, m.has_attachments, m.attachment_count
	`), chatSourceMessageID("19:card@thread.v2", "m1")).Scan(&hasAttachments, &messageAttachmentCount, &actualAttachmentRows))
	assert.False(hasAttachments)
	assert.Equal(0, messageAttachmentCount)
	assert.Equal(0, actualAttachmentRows)
}

func TestTeamsReimportRemovesStaleInlineAttachments(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	includeImage := true
	serverURL := ""
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		switch {
		case strings.Contains(r.URL.Path, "/hostedContents/") && strings.HasSuffix(r.URL.Path, "/$value"):
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("PNGDATA"))
		case r.URL.Path == "/me/chats":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"value":[{"id":"19:inline-edit@thread.v2","chatType":"oneOnOne","topic":"DM"}]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.Contains(r.URL.Path, "/messages"):
			w.Header().Set("Content-Type", "application/json")
			body := `<p>edited</p>`
			if includeImage {
				body = `<div><img src="` + serverURL + `/chats/19:inline-edit@thread.v2/messages/m1/hostedContents/1/$value"></div>`
			}
			_, _ = w.Write([]byte(`{"value":[{"id":"m1","createdDateTime":"2025-01-01T00:00:00Z","lastModifiedDateTime":"2025-01-01T00:00:00Z","body":{"contentType":"html","content":` + jsonString(t, body) + `}}]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	serverURL = srv.URL
	defer srv.Close()
	st := testutil.NewTestStore(t)
	attachmentsDir := t.TempDir()

	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	_, err := imp.Import(t.Context(), ImportOptions{
		Email:           "me@example.com",
		IncludeChannels: false,
		AttachmentsDir:  attachmentsDir,
		Full:            true,
	})
	require.NoError(err)

	var messageID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT id FROM messages WHERE source_message_id = ?
	`), chatSourceMessageID("19:inline-edit@thread.v2", "m1")).Scan(&messageID))
	var attachmentCount int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT COUNT(*) FROM attachments WHERE message_id = ?`),
		messageID,
	).Scan(&attachmentCount))
	require.Equal(1, attachmentCount)
	var sizeEstimate int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT size_estimate FROM messages WHERE id = ?`), messageID).Scan(&sizeEstimate))
	assert.EqualValues(7, sizeEstimate)

	includeImage = false
	_, err = imp.Import(t.Context(), ImportOptions{
		Email:           "me@example.com",
		IncludeChannels: false,
		AttachmentsDir:  attachmentsDir,
		Full:            true,
	})
	require.NoError(err)

	var hasAttachments bool
	var denormalizedCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT m.has_attachments, m.attachment_count, COUNT(a.id)
		FROM messages m
		LEFT JOIN attachments a ON a.message_id = m.id
		WHERE m.id = ?
		GROUP BY m.id, m.has_attachments, m.attachment_count
	`), messageID).Scan(&hasAttachments, &denormalizedCount, &attachmentCount))
	assert.False(hasAttachments)
	assert.Equal(0, denormalizedCount)
	assert.Equal(0, attachmentCount)
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT size_estimate FROM messages WHERE id = ?`), messageID).Scan(&sizeEstimate))
	assert.EqualValues(6, sizeEstimate, "removing the image leaves only the edited body bytes")
}

// TestTeamsInlineMarkerSurvivesLinkAttachmentReplacement guards the ordering
// hazard inside persistMessage: inline hosted-content markers are written
// first and carry the raw Graph URL as their storage path, so the link
// attachment replacement that runs afterwards must not treat them as stale
// links. Losing the marker loses the recorded skip and makes the next sync
// re-fetch media the size cap already excluded.
func TestTeamsInlineMarkerSurvivesLinkAttachmentReplacement(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	hostedFetches := 0
	serverURL := ""
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		switch {
		case strings.Contains(r.URL.Path, "/hostedContents/") && strings.HasSuffix(r.URL.Path, "/$value"):
			hostedFetches++
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("12345678901"))
		case r.URL.Path == "/me/chats":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"value":[{"id":"19:marker@thread.v2","chatType":"oneOnOne","topic":"DM"}]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.Contains(r.URL.Path, "/messages"):
			w.Header().Set("Content-Type", "application/json")
			body := `<div><img src="` + serverURL + `/chats/19:marker@thread.v2/messages/m1/hostedContents/1/$value"></div>`
			_, _ = w.Write([]byte(`{"value":[{"id":"m1","createdDateTime":"2025-01-01T00:00:00Z","lastModifiedDateTime":"2025-01-01T00:00:00Z",
				"body":{"contentType":"html","content":` + jsonString(t, body) + `},
				"attachments":[{"id":"a1","contentType":"reference","name":"spec.pdf","contentUrl":"https://example.com/spec.pdf"}]}]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	serverURL = srv.URL
	defer srv.Close()
	st := testutil.NewTestStore(t)

	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	opts := ImportOptions{
		Email: "me@example.com", AttachmentsDir: t.TempDir(), Full: true,
		MediaPolicy: attachmentpolicy.Policy{Scope: attachmentpolicy.ScopeAll, MaxBytes: 10},
	}
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	require.EqualValues(1, sum.InlineImagesSkipped)
	require.Equal(1, hostedFetches)

	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.Equal(1, hostedFetches,
		"the surviving oversize marker must keep the second sync from re-fetching")

	var messageID int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE source_message_id = ?`),
		chatSourceMessageID("19:marker@thread.v2", "m1")).Scan(&messageID))
	markerID := "teams:inline:/chats/19:marker@thread.v2/messages/m1/hostedContents/1/$value"
	markers, err := st.MessageTeamsInlineAttachments(t.Context(), messageID)
	require.NoError(err)
	require.Contains(markers, markerID)
	assert.Equal(attachmentpolicy.StateSkipped, markers[markerID].State)
	assert.Equal(attachmentpolicy.SkipSizeCap, markers[markerID].SkipReason)
	assert.Greater(markers[markerID].Size, 10, "the observed oversize must survive the link replacement")
	var sizeEstimate int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT size_estimate FROM messages WHERE id = ?`), messageID).Scan(&sizeEstimate))
	assert.Zero(sizeEstimate, "an oversize marker does not report downloaded bytes")

	var linkRows int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM attachments WHERE message_id = ? AND storage_path = ?
	`), messageID, "https://example.com/spec.pdf").Scan(&linkRows))
	assert.Equal(1, linkRows, "the link attachment must still be recorded")
}

func jsonString(t *testing.T, s string) string {
	t.Helper()

	b, err := json.Marshal(s)
	require.NoError(t, err)
	return string(b)
}

// TestBackfillInlineMedia exercises the path fix end-to-end: it pre-seeds a
// message whose stored HTML body contains a hostedContents URL, then runs
// BackfillInlineMedia and asserts the inline image was fetched (with the
// correct non-doubled version path) and recorded as an attachment.
func TestBackfillInlineMedia(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		// Regression guard: a doubled version segment ("/v1.0/v1.0") must 404.
		if strings.Contains(r.URL.Path, "/v1.0/v1.0") {
			http.Error(w, "404", http.StatusNotFound)
			return
		}
		if r.URL.Path == "/v1.0/chats/19:x@thread.v2/messages/m1/hostedContents/1/$value" {
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("PNGDATA"))
			return
		}
		http.Error(w, "404", http.StatusNotFound)
	}))
	defer srv.Close()

	st := testutil.NewTestStore(t)

	// Pre-seed: source, conversation, message, and an HTML body that contains a
	// hostedContents inline-image URL.
	src, err := st.GetOrCreateSource("teams", "me@example.com")
	require.NoError(err)
	convID, err := st.EnsureConversationWithType(src.ID, "19:x@thread.v2", "oneOnOne", "DM")
	require.NoError(err)
	msgID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "m1",
		MessageType:     "teams",
	})
	require.NoError(err)
	bodyHTML := `<div><img src="` + srv.URL + `/v1.0/chats/19:x@thread.v2/messages/m1/hostedContents/1/$value"></div>`
	require.NoError(st.UpsertMessageBody(msgID,
		sql.NullString{String: "café", Valid: true},
		sql.NullString{String: bodyHTML, Valid: true}))

	// baseURL carries the version segment, exactly like production, so the fix
	// (stripping baseURL's path) is what makes the fetch path resolve correctly.
	client := NewClient(srv.URL+"/v1.0", func(context.Context) (string, error) { return "t", nil }, unlimited)
	imp := NewImporter(st, client)

	sum, err := imp.BackfillInlineMedia(t.Context(), ImportOptions{
		Email:          "me@example.com",
		AttachmentsDir: t.TempDir(),
	})
	require.NoError(err)
	assert.EqualValues(1, sum.InlineImagesCopied)
	assert.EqualValues(0, sum.Errors)

	var attCount int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT COUNT(*) FROM attachments WHERE message_id = ?`),
		msgID,
	).Scan(&attCount))
	assert.Equal(1, attCount, "an inline-image attachment row should exist for the message")

	var hasAttachments bool
	var messageAttachmentCount int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT has_attachments, attachment_count FROM messages WHERE id = ?`),
		msgID,
	).Scan(&hasAttachments, &messageAttachmentCount))
	assert.True(hasAttachments, "backfill should refresh the message attachment flag")
	assert.Equal(1, messageAttachmentCount, "backfill should refresh the message attachment count")
	var sizeEstimate int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT size_estimate FROM messages WHERE id = ?`), msgID).Scan(&sizeEstimate))
	assert.EqualValues(12, sizeEstimate, "backfill includes five UTF-8 body bytes and seven image bytes")
}

func TestBackfillInlineMediaSkipsMergedHistoryAndPreservesCopiedAttachments(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	var requestedPaths []string
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		requestedPaths = append(requestedPaths, r.URL.Path)
		if r.URL.Path == "/v1.0/chats/shared/messages/live/hostedContents/1/$value" {
			_, _ = w.Write([]byte("current-image"))
			return
		}
		if r.URL.Path == "/v1.0/chats/history/messages/old/hostedContents/1/$value" {
			_, _ = w.Write([]byte("old-image"))
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	st := testutil.NewTestStore(t)
	from, err := st.GetOrCreateSource("teams", "history@example.test")
	require.NoError(err)
	into, err := st.GetOrCreateSource("teams", "current@example.test")
	require.NoError(err)
	sender, err := st.EnsureParticipant("sender@example.test", "Example Sender", "example.test")
	require.NoError(err)
	makeConversation := func(sourceID int64, chatID string) int64 {
		t.Helper()
		conversationID, err := st.EnsureConversationWithType(sourceID, chatID, "direct_chat", "Example chat")
		require.NoError(err)
		return conversationID
	}
	makeMessage := func(sourceID, conversationID int64, providerID, bodyURL string, withIdentity bool) int64 {
		t.Helper()
		message := &store.Message{SourceID: sourceID, ConversationID: conversationID,
			SourceMessageID: providerID, MessageType: "teams"}
		if withIdentity {
			message.SenderID = sql.NullInt64{Int64: sender, Valid: true}
			message.SentAt = sql.NullTime{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Valid: true}
		}
		messageID, err := st.UpsertMessage(message)
		require.NoError(err)
		html := `<img src="` + bodyURL + `">`
		require.NoError(st.UpsertMessageBody(messageID,
			sql.NullString{String: "same body", Valid: true}, sql.NullString{String: html, Valid: true}))
		return messageID
	}
	liveConversation := makeConversation(into.ID, "!shared:example.test")
	historyConversation := makeConversation(from.ID, "!shared:example.test")
	liveURL := srv.URL + "/v1.0/chats/shared/messages/live/hostedContents/1/$value"
	liveMessage := makeMessage(into.ID, liveConversation, "live", liveURL, true)
	historyDuplicate := makeMessage(from.ID, historyConversation, "history-duplicate", liveURL, true)
	historyOnlyURL := srv.URL + "/v1.0/chats/history/messages/old/hostedContents/1/$value"
	historyOnly := makeMessage(from.ID, makeConversation(from.ID, "!history:example.test"), "history-only", historyOnlyURL, false)

	const contentHash = "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO attachments(
		message_id, storage_path, content_hash, size, source_attachment_id,
		attachment_state, attachment_role, role_source, source_part_key
	) VALUES (?, 'live-image', ?, 12, 'teams:inline:/chats/shared/messages/previous/hostedContents/1/$value',
		'stored', 'inline', 'importer_semantics', 'teams:live-image')`), liveMessage, contentHash)
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO attachments(
		message_id, storage_path, content_hash, size, source_attachment_id, filename,
		attachment_state, attachment_role, role_source, source_part_key
	) VALUES (?, 'historical-image', ?, 12, 'teams:inline:/historical-copy',
		'historical.png', 'stored', 'inline', 'importer_semantics', 'teams:historical-copy')`), historyDuplicate, contentHash)
	require.NoError(err)

	merge, err := st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{
		FromSourceID: from.ID, IntoSourceID: into.ID,
	})
	require.NoError(err)
	assert.Equal(int64(1), merge.DuplicatesHidden)
	var historyIsArchiveOnly bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT archive_only FROM source_merge_messages WHERE message_id = ?`),
		historyOnly).Scan(&historyIsArchiveOnly))
	assert.True(historyIsArchiveOnly)
	var duplicateHidden bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT deleted_at IS NOT NULL FROM messages WHERE id = ?`),
		historyDuplicate).Scan(&duplicateHidden))
	assert.True(duplicateHidden)
	var copiedAttachmentID int64
	var copiedPath string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT a.id, a.storage_path
		FROM source_merge_attachments sa JOIN attachments a ON a.id = sa.attachment_id
		WHERE a.message_id = ?`), liveMessage).Scan(&copiedAttachmentID, &copiedPath))

	client := NewClient(srv.URL+"/v1.0", func(context.Context) (string, error) { return "token", nil }, unlimited)
	imp := NewImporter(st, client)
	summary, err := imp.BackfillInlineMedia(t.Context(), ImportOptions{
		Email: into.Identifier, AttachmentsDir: t.TempDir(),
	})
	require.NoError(err)
	assert.Equal(int64(1), summary.MessagesProcessed, "only the live destination message should be refreshed")
	assert.Equal([]string{"/v1.0/chats/shared/messages/live/hostedContents/1/$value"}, requestedPaths,
		"the destination backfill must not fetch archive-only provider URLs")

	var retainedCopyPath string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT storage_path FROM attachments WHERE id = ?`),
		copiedAttachmentID).Scan(&retainedCopyPath))
	assert.Equal(copiedPath, retainedCopyPath, "refresh must preserve copied historical attachment evidence")

	requestedPaths = nil
	incomplete, err := imp.BackfillInlineMedia(t.Context(), ImportOptions{
		Email: into.Identifier, AttachmentsDir: t.TempDir(), OnlyIncomplete: true,
	})
	require.NoError(err)
	assert.Zero(incomplete.MessagesProcessed, "archive-only incomplete bodies must not reach the retry path")
	assert.Empty(requestedPaths, "incomplete backfill must not fetch archive-only provider URLs")
}

func TestBackfillInlineMediaPolicySkipsChannelWithoutFetch(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	requests := 0
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		_, _ = w.Write([]byte("must not download"))
	}))
	defer srv.Close()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("teams", "me@example.com")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(src.ID, "channel-1", "channel", "Channel")
	require.NoError(err)
	messageID, err := st.UpsertMessage(&store.Message{
		ConversationID: conversationID, SourceID: src.ID,
		SourceMessageID: "channel-message-1", MessageType: "teams",
	})
	require.NoError(err)
	bodyHTML := `<img src="` + srv.URL + `/v1.0/teams/t/channels/c/messages/m/hostedContents/1/$value">`
	require.NoError(st.UpsertMessageBody(messageID, sql.NullString{}, sql.NullString{String: bodyHTML, Valid: true}))
	client := NewClient(srv.URL+"/v1.0", func(context.Context) (string, error) { return "t", nil }, unlimited)
	imp := NewImporter(st, client)

	sum, err := imp.BackfillInlineMedia(t.Context(), ImportOptions{
		Email: "me@example.com", AttachmentsDir: t.TempDir(),
		MediaPolicy: attachmentpolicy.Policy{Scope: attachmentpolicy.ScopeDirect, MaxBytes: 100 << 20},
	})
	require.NoError(err)
	assert.EqualValues(1, sum.InlineImagesSkipped)
	assert.Zero(sum.InlineImagesCopied)
	assert.Zero(requests)

	var state, reason string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT attachment_state, attachment_skip_reason FROM attachments WHERE message_id = ?
	`), messageID).Scan(&state, &reason))
	assert.Equal(string(attachmentpolicy.StateSkipped), state)
	assert.Equal(string(attachmentpolicy.SkipPolicyScope), reason)
}

func TestBackfillInlineMediaPreservesLegacyStoredMediaUntilReplacementSucceeds(t *testing.T) {
	for _, tc := range []struct {
		name       string
		statusCode int
		policy     attachmentpolicy.Policy
	}{
		{
			name:   "policy exclusion",
			policy: attachmentpolicy.Policy{Scope: attachmentpolicy.ScopeNone},
		},
		{
			name:       "transient fetch failure",
			statusCode: http.StatusServiceUnavailable,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(tc.statusCode)
			}))
			defer srv.Close()

			st := testutil.NewTestStore(t)
			src, err := st.GetOrCreateSource("teams", "me@example.com")
			require.NoError(err)
			conversationID, err := st.EnsureConversationWithType(src.ID, "chat-legacy", "direct_chat", "Chat")
			require.NoError(err)
			messageID, err := st.UpsertMessage(&store.Message{
				ConversationID: conversationID, SourceID: src.ID,
				SourceMessageID: "message-legacy", MessageType: "teams",
			})
			require.NoError(err)
			bodyHTML := `<img src="` + srv.URL + `/v1.0/chats/c/messages/m/hostedContents/1/$value">`
			require.NoError(st.UpsertMessageBody(messageID, sql.NullString{}, sql.NullString{String: bodyHTML, Valid: true}))
			require.NoError(st.UpsertAttachment(t.Context(), messageID, "", "", "legacy/inline.png", "legacy-inline-hash", 12))

			imp := NewImporter(st, NewClient(srv.URL+"/v1.0", func(context.Context) (string, error) { return "t", nil }, unlimited))
			_, err = imp.BackfillInlineMedia(t.Context(), ImportOptions{
				Email: "me@example.com", AttachmentsDir: t.TempDir(), MediaPolicy: tc.policy,
			})
			require.NoError(err)

			var legacyCount int
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
				SELECT COUNT(*) FROM attachments
				WHERE message_id = ? AND content_hash = 'legacy-inline-hash'
			`), messageID).Scan(&legacyCount))
			assert.Equal(1, legacyCount, "legacy stored media must survive until a replacement is archived")
		})
	}
}

func TestBackfillInlineMediaRecordsStreamedOversizeForRetryPolicy(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	requests := 0
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, _ *http.Request) {
		requests++
		if flusher, ok := w.(http.Flusher); ok {
			flusher.Flush()
		}
		_, _ = w.Write([]byte("12345678901"))
	}))
	defer srv.Close()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("teams", "me@example.com")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(src.ID, "chat-1", "direct_chat", "Chat")
	require.NoError(err)
	messageID, err := st.UpsertMessage(&store.Message{
		ConversationID: conversationID, SourceID: src.ID,
		SourceMessageID: "message-1", MessageType: "teams",
	})
	require.NoError(err)
	bodyHTML := `<img src="` + srv.URL + `/v1.0/chats/c/messages/m/hostedContents/1/$value">`
	require.NoError(st.UpsertMessageBody(messageID, sql.NullString{}, sql.NullString{String: bodyHTML, Valid: true}))
	client := NewClient(srv.URL+"/v1.0", func(context.Context) (string, error) { return "t", nil }, unlimited)
	imp := NewImporter(st, client)
	opts := ImportOptions{
		Email: "me@example.com", AttachmentsDir: t.TempDir(), OnlyIncomplete: true,
		MediaPolicy: attachmentpolicy.Policy{MaxBytes: 10},
	}

	sum, err := imp.BackfillInlineMedia(t.Context(), opts)
	require.NoError(err)
	assert.EqualValues(1, sum.InlineImagesSkipped)
	assert.Zero(sum.InlineImagesCopied)
	var size int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT size FROM attachments WHERE message_id = ?
	`), messageID).Scan(&size))
	assert.Greater(size, int64(10))
	second, err := imp.BackfillInlineMedia(t.Context(), opts)
	require.NoError(err)
	assert.Zero(second.MessagesProcessed)
	assert.Equal(1, requests)
}

// TestHostedFetchPath verifies that an absolute Graph hostedContents URL is
// rewritten to a path relative to the client baseURL WITHOUT duplicating the
// API-version segment. Production baseURL carries "/v1.0"; using u.Path
// verbatim would yield "/v1.0/v1.0/..." and 404 every inline fetch.
func TestHostedFetchPath(t *testing.T) {
	assert := assert.New(t)
	const hosted = "https://graph.microsoft.com/v1.0/chats/19:x@thread.v2/messages/m1/hostedContents/abc/$value"

	// Production: baseURL includes /v1.0 — the version must not be doubled.
	got := hostedFetchPath("https://graph.microsoft.com/v1.0", hosted)
	assert.Equal("/chats/19:x@thread.v2/messages/m1/hostedContents/abc/$value", got)
	assert.NotContains(got, "/v1.0", "version segment must be stripped, not doubled")

	// httptest: baseURL has no path — keep the full path so the fake server matches.
	gotTest := hostedFetchPath("http://127.0.0.1:1234", "http://127.0.0.1:1234/v1.0/chats/19:x@thread.v2/messages/m1/hostedContents/abc/$value")
	assert.Equal("/v1.0/chats/19:x@thread.v2/messages/m1/hostedContents/abc/$value", gotTest)

	for _, path := range []string{
		"/teams/t/channels/19:c@thread.tacv2/messages/1/hostedContents/abc==/$value",
		"/teams/t/channels/19:c@thread.tacv2/messages/1/replies/2/hostedContents/abc/$value",
	} {
		assert.True(isHostedImagePath(hostedFetchPath("https://graph.microsoft.com/v1.0", "https://graph.microsoft.com/v1.0"+path)), path)
	}

	// Another person writes the text, so it must not choose what is requested.
	for _, path := range []string{
		"/me/chats?x=/hostedContents/1/$value",
		"/me%3Fx=/hostedContents/1/$value",
		"/me/hostedContents/1/$value",
		"/chats/a/messages/b/members/hostedContents/1/$value",
		"/chats/a/messages/../hostedContents/1/$value",
		"/chats/%252e%252e/messages/b/hostedContents/1/$value",
		"/chats/a/messages/b/hostedContents/1/$value?x=1",
	} {
		assert.False(isHostedImagePath(hostedFetchPath("https://graph.microsoft.com/v1.0", "https://graph.microsoft.com/v1.0"+path)), path)
	}
	assert.Empty(hostedFetchPath("https://graph.microsoft.com/v1.0", "https://graph.microsoft.com/v1.0https://attacker.example/hostedContents/1/$value"))
}

func TestInlineImagesRequestOnlyImages(t *testing.T) {
	const image = "/v1.0/chats/c/messages/m/hostedContents/1/$value"
	var requested []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requested = append(requested, r.URL.RequestURI())
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("PNGDATA"))
	}))
	defer srv.Close()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("teams", "me@example.com")
	require.NoError(t, err)
	convID, err := st.EnsureConversationWithType(src.ID, "c", "oneOnOne", "DM")
	require.NoError(t, err)
	msgID, err := st.UpsertMessage(&store.Message{ConversationID: convID, SourceID: src.ID, SourceMessageID: "m", MessageType: "teams"})
	require.NoError(t, err)
	// An earlier version stored the answer to this link.
	const stored = "/me/chats?old=/hostedContents/1/$value"
	require.NoError(t, st.ReplaceMessageInlineAttachments(t.Context(), msgID, []store.AttachmentRef{{
		StoragePath: "aa/aa", ContentHash: "aa", Size: 1, SourceAttachmentID: "teams:inline:" + stored, State: attachmentpolicy.StateStored,
	}}, false))
	body := srv.URL + "/v1.0" + stored + " " + srv.URL + `/v1.0/me/chats?x=/hostedContents/1/$value <img src="` + srv.URL + image + `">`
	client := NewClient(srv.URL+"/v1.0", func(context.Context) (string, error) { return "t", nil }, unlimited)
	sum := &ImportSummary{}
	NewImporter(st, client).downloadInlineImages(t.Context(), msgID, body, ImportOptions{AttachmentsDir: t.TempDir()}, sum)
	assert.Equal(t, []string{image}, requested)
	assert.EqualValues(t, 1, sum.InlineImagesCopied, "the real image is still stored")
	attachments, err := st.MessageTeamsInlineAttachments(t.Context(), msgID)
	require.NoError(t, err)
	assert.Len(t, attachments, 2)
	assert.Equal(t, "aa", attachments["teams:inline:"+stored].ContentHash, "an archived attachment is kept")
}

// fakeLimitChatGraph returns a fake Graph server that serves a single chat
// with 3 messages, so the --limit flag can be tested against it.
func fakeLimitChatGraph(t *testing.T) *httptest.Server {
	t.Helper()
	return httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"19:limit@thread.v2","chatType":"oneOnOne","topic":"LimitTest"}]}`))
		case strings.Contains(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"value":[
			  {"id":"lm1","createdDateTime":"2025-03-01T00:00:00Z","lastModifiedDateTime":"2025-03-01T00:00:00Z","body":{"contentType":"text","content":"msg one"}},
			  {"id":"lm2","createdDateTime":"2025-03-01T00:00:01Z","lastModifiedDateTime":"2025-03-01T00:00:01Z","body":{"contentType":"text","content":"msg two"}},
			  {"id":"lm3","createdDateTime":"2025-03-01T00:00:02Z","lastModifiedDateTime":"2025-03-01T00:00:02Z","body":{"contentType":"text","content":"msg three"}}
			]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
}

func TestImportChatsLimit(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	srv := fakeLimitChatGraph(t)
	defer srv.Close()
	st := testutil.NewTestStore(t)

	c := NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited)
	imp := NewImporter(st, c)
	sum, err := imp.Import(t.Context(), ImportOptions{
		Email:           "me@example.com",
		IncludeChannels: false,
		Limit:           2,
	})
	require.NoError(err)
	assert.EqualValues(1, sum.ChatsProcessed)
	assert.EqualValues(2, sum.MessagesAdded)

	var cnt int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE message_type='teams'`).Scan(&cnt))
	assert.Equal(2, cnt)
}

func TestLimitedChatImportDoesNotAdvanceCursor(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	srv := fakeLimitChatGraph(t)
	defer srv.Close()
	st := testutil.NewTestStore(t)

	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	_, err := imp.Import(t.Context(), ImportOptions{
		Email:           "me@example.com",
		IncludeChannels: false,
		Limit:           2,
	})
	require.NoError(err)

	src, err := st.GetOrCreateSource("teams", "me@example.com")
	require.NoError(err)
	run, err := st.GetLastSuccessfulSync(src.ID)
	require.NoError(err)
	require.True(run.CursorAfter.Valid)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(err)
	assert.Empty(state.ChatCursor("19:limit@thread.v2"))
}

func TestLimitedChatImportStopsPaging(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	serverURL := ""
	var secondPageRequests int
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"19:paged-limit@thread.v2","chatType":"oneOnOne","topic":"Paged"}]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		case r.URL.Path == "/me/chats/19:paged-limit@thread.v2/messages":
			_, _ = w.Write([]byte(`{"value":[
				{"id":"m1","createdDateTime":"2025-01-01T00:00:00Z","lastModifiedDateTime":"2025-01-01T00:00:00Z","body":{"contentType":"text","content":"one"}}
			],"@odata.nextLink":"` + serverURL + `/chat-page-2"}`))
		case r.URL.Path == "/chat-page-2":
			secondPageRequests++
			_, _ = w.Write([]byte(`{"value":[]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	serverURL = srv.URL
	defer srv.Close()
	st := testutil.NewTestStore(t)

	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	sum, err := imp.Import(t.Context(), ImportOptions{
		Email:           "me@example.com",
		IncludeChannels: false,
		Limit:           1,
	})
	require.NoError(err)
	assert.EqualValues(1, sum.MessagesAdded)
	assert.Equal(0, secondPageRequests)
}

func TestChatMemberFetchFailureDoesNotAdvanceCursor(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"19:memberfail@thread.v2","chatType":"group","topic":"Chat"}]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			http.Error(w, "members unavailable", http.StatusBadRequest)
		case strings.Contains(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"value":[{"id":"m1","createdDateTime":"2025-01-01T00:00:00Z","lastModifiedDateTime":"2025-01-01T00:00:00Z","body":{"contentType":"text","content":"hello"}}]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	st := testutil.NewTestStore(t)

	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	sum, err := imp.Import(t.Context(), ImportOptions{
		Email:           "me@example.com",
		IncludeChannels: false,
	})
	require.NoError(err)
	assert.EqualValues(1, sum.Errors)
	assert.EqualValues(1, sum.MessagesAdded)

	src, err := st.GetOrCreateSource("teams", "me@example.com")
	require.NoError(err)
	run, err := st.GetLastSuccessfulSync(src.ID)
	require.NoError(err)
	require.True(run.CursorAfter.Valid)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(err)
	assert.Empty(state.ChatCursor("19:memberfail@thread.v2"))
}

func TestRawArchiveFailureFailsImport(t *testing.T) {
	for _, tc := range []struct {
		name            string
		server          func(*testing.T, *atomic.Bool) *httptest.Server
		includeChannels bool
	}{
		{name: "chat", server: fakeChatGraph},
		{name: "channel", server: fakeChannelGraph, includeChannels: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)

			srv := tc.server(t, nil)
			defer srv.Close()
			st := testutil.NewTestStore(t)
			installFailingTeamsRawArchiveTrigger(t, st)

			imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
			sum, err := imp.Import(t.Context(), ImportOptions{
				Email:           "me@example.com",
				IncludeChannels: tc.includeChannels,
			})
			require.Error(err)
			assert.Contains(err.Error(), "archive teams message raw")
			assert.EqualValues(1, sum.MessagesAdded)

			src, err := st.GetOrCreateSource("teams", "me@example.com")
			require.NoError(err)
			_, err = st.GetLastSuccessfulSync(src.ID)
			require.ErrorIs(err, store.ErrSyncRunNotFound)

			var failedRuns int
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*)
		FROM sync_runs
		WHERE source_id = ? AND status = 'failed'
	`), src.ID).Scan(&failedRuns))
			assert.Equal(1, failedRuns)
			var added int
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT messages_added FROM sync_runs WHERE source_id = ? AND status = 'failed'`), src.ID).Scan(&added))
			assert.Equal(1, added)
		})
	}
}

func installFailingTeamsRawArchiveTrigger(t *testing.T, st *store.Store) {
	t.Helper()

	var err error
	if st.IsPostgreSQL() {
		_, err = st.DB().ExecContext(t.Context(), `
			CREATE OR REPLACE FUNCTION fail_teams_raw_archive()
			RETURNS trigger AS $$
			BEGIN
				IF NEW.raw_format = 'teams_json' THEN
					RAISE EXCEPTION 'raw archive blocked';
				END IF;
				RETURN NEW;
			END;
			$$ LANGUAGE plpgsql;

			CREATE TRIGGER fail_teams_raw_archive
			BEFORE INSERT ON message_raw
			FOR EACH ROW
			EXECUTE FUNCTION fail_teams_raw_archive();
		`)
	} else {
		_, err = st.DB().ExecContext(t.Context(), `
			CREATE TRIGGER fail_teams_raw_archive
			BEFORE INSERT ON message_raw
			WHEN NEW.raw_format = 'teams_json'
			BEGIN
				SELECT RAISE(ABORT, 'raw archive blocked');
			END
		`)
	}
	require.NoError(t, err)
}

func TestChatMessageIDsAreNamespacedByConversation(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[` +
				`{"id":"chatA","chatType":"group","topic":"A"},` +
				`{"id":"chatB","chatType":"group","topic":"B"}` +
				`]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.Contains(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"value":[{"id":"same","createdDateTime":"2025-01-01T00:00:00Z","lastModifiedDateTime":"2025-01-01T00:00:00Z","body":{"contentType":"text","content":"hello"}}]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	st := testutil.NewTestStore(t)

	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	_, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com", IncludeChannels: false})
	require.NoError(err)

	var count int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_message_id IN (?, ?)`),
		chatSourceMessageID("chatA", "same"), chatSourceMessageID("chatB", "same"),
	).Scan(&count))
	assert.Equal(2, count)
}

func TestImportChannelsEndToEnd(t *testing.T) {
	assert := assert.New(t)
	srv := fakeChannelGraph(t, nil)
	defer srv.Close()
	st := testutil.NewTestStore(t)

	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	sum, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com", IncludeChannels: true})
	require.NoError(t, err)
	assert.EqualValues(1, sum.ChannelsProcessed)
	assert.EqualValues(1, sum.MessagesAdded)

	src, _ := st.GetOrCreateSource("teams", "me@example.com")
	prev, _ := st.GetLastSuccessfulSync(src.ID)
	state, _ := LoadSyncState(prev.CursorAfter.String)
	assert.Contains(state.ChannelDelta("team1/chanA"), "token=next")
}

func TestFullSyncCountsOnlyNewMessages(t *testing.T) {
	for _, tc := range []struct {
		name            string
		server          func(*testing.T, *atomic.Bool) *httptest.Server
		includeChannels bool
	}{
		{name: "chat", server: fakeChatGraph},
		{name: "channel", server: fakeChannelGraph, includeChannels: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var addMessage atomic.Bool
			srv := tc.server(t, &addMessage)
			defer srv.Close()
			st := testutil.NewTestStore(t)
			imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
			opts := ImportOptions{Email: "me@example.com", IncludeChannels: tc.includeChannels, Full: true}
			sum, err := imp.Import(t.Context(), opts)
			require.NoError(t, err)
			assert.EqualValues(t, 1, sum.MessagesAdded)

			addMessage.Store(true)
			sum, err = imp.Import(t.Context(), opts)
			require.NoError(t, err)
			assert.EqualValues(t, 2, sum.MessagesProcessed)
			assert.EqualValues(t, 1, sum.MessagesAdded)
			src, err := st.GetOrCreateSource("teams", "me@example.com")
			require.NoError(t, err)
			last, err := st.GetLastSuccessfulSync(src.ID)
			require.NoError(t, err)
			assert.EqualValues(t, 1, last.MessagesAdded)

			sum, err = imp.Import(t.Context(), opts)
			require.NoError(t, err)
			assert.EqualValues(t, 2, sum.MessagesProcessed)
			assert.Zero(t, sum.MessagesAdded)
			last, err = st.GetLastSuccessfulSync(src.ID)
			require.NoError(t, err)
			assert.Zero(t, last.MessagesAdded)
		})
	}
}

// TestChannelMediaPolicyUsesTeamParticipantCount verifies that channel imports
// evaluate media_max_participants against the team's membership. Channels
// carried no participant count at all, so the threshold silently never applied
// to them — the largest conversations in an archive. Membership is also
// persisted, so a later backfill or purge reads the same count.
func TestChannelMediaPolicyUsesTeamParticipantCount(t *testing.T) {
	for _, tc := range []struct {
		name             string
		membersStatus    int
		maxParticipants  int
		wantState        string
		wantReason       string
		wantFetches      int
		wantParticipants int
		wantErrors       int64
	}{
		{
			name: "team over the limit skips media", maxParticipants: 2,
			wantState:  string(attachmentpolicy.StateSkipped),
			wantReason: string(attachmentpolicy.SkipParticipantThreshold),
			// The team's three members are still archived on the channel.
			wantParticipants: 3,
		},
		{
			name: "team within the limit stores media", maxParticipants: 5,
			wantState: string(attachmentpolicy.StateStored), wantFetches: 1,
			wantParticipants: 3,
		},
		{
			name: "unknown membership fails closed", membersStatus: http.StatusInternalServerError,
			maxParticipants: 2,
			wantState:       string(attachmentpolicy.StateSkipped),
			wantReason:      string(attachmentpolicy.SkipParticipantThreshold),
			wantErrors:      1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)

			hostedFetches := 0
			serverURL := ""
			srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
				if selfChatAbsent(w, r) {
					return
				}
				switch {
				case strings.Contains(r.URL.Path, "/hostedContents/") && strings.HasSuffix(r.URL.Path, "/$value"):
					hostedFetches++
					w.Header().Set("Content-Type", "image/png")
					_, _ = w.Write([]byte("PNGDATA"))
				case strings.HasSuffix(r.URL.Path, "/members"):
					if tc.membersStatus != 0 {
						w.Header().Set("Retry-After", "0")
						http.Error(w, "members unavailable", tc.membersStatus)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"value":[
						{"id":"mem1","userId":"aad-alice","email":"alice@example.com","displayName":"Alice"},
						{"id":"mem2","userId":"aad-bob","email":"bob@example.com","displayName":"Bob"},
						{"id":"mem3","userId":"aad-carol","email":"carol@example.com","displayName":"Carol"}
					]}`))
				case r.URL.Path == "/me/chats":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"value":[]}`))
				case r.URL.Path == "/me/joinedTeams":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"value":[{"id":"team1","displayName":"Acme"}]}`))
				case strings.HasSuffix(r.URL.Path, "/channels"):
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"value":[{"id":"chanA","displayName":"General","membershipType":"standard"}]}`))
				case strings.Contains(r.URL.Path, "/replies"):
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"value":[]}`))
				case strings.HasSuffix(r.URL.Path, "/messages/delta"):
					w.Header().Set("Content-Type", "application/json")
					body := `<div><img src="` + serverURL + `/teams/team1/channels/chanA/messages/c1/hostedContents/1/$value"></div>`
					_, _ = w.Write([]byte(`{"value":[{"id":"c1","createdDateTime":"2025-02-01T00:00:00Z","lastModifiedDateTime":"2025-02-01T00:00:00Z",` +
						`"body":{"contentType":"html","content":` + jsonString(t, body) + `}}],"@odata.deltaLink":"` + serverURL + `/delta?token=next"}`))
				case strings.HasSuffix(r.URL.Path, "/messages"):
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"value":[]}`))
				default:
					http.Error(w, "404", http.StatusNotFound)
				}
			}))
			serverURL = srv.URL
			defer srv.Close()
			st := testutil.NewTestStore(t)

			imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
			sum, err := imp.Import(t.Context(), ImportOptions{
				Email: "me@example.com", IncludeChannels: true, AttachmentsDir: t.TempDir(),
				MediaPolicy: attachmentpolicy.Policy{
					Scope: attachmentpolicy.ScopeAll, MaxParticipants: tc.maxParticipants,
					MaxBytes: 100 << 20,
				},
			})
			require.NoError(err)
			assert.Equal(tc.wantErrors, sum.Errors)
			assert.Equal(tc.wantFetches, hostedFetches)

			var state, reason, contentHash string
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
				SELECT COALESCE(a.attachment_state, ''), COALESCE(a.attachment_skip_reason, ''),
				       COALESCE(a.content_hash, '')
				FROM attachments a JOIN messages m ON m.id = a.message_id
				WHERE m.source_message_id = ?
			`), channelSourceMessageID("team1", "chanA", "c1")).Scan(&state, &reason, &contentHash))
			assert.Equal(tc.wantState, state)
			assert.Equal(tc.wantReason, reason)
			if tc.wantState == string(attachmentpolicy.StateStored) {
				assert.NotEmpty(contentHash)
			} else {
				assert.Empty(contentHash)
			}

			var participantCount int
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
				SELECT COALESCE(participant_count, 0) FROM conversations WHERE source_conversation_id = ?
			`), "team1/chanA").Scan(&participantCount))
			assert.Equal(tc.wantParticipants, participantCount,
				"channel membership must be archived so backfill and purge see the same count")
		})
	}
}

// privateChannelGraph is a fake Graph server for a team whose single channel is
// private: a three-member team roster, a one-member channel roster, and one
// channel message carrying inline hosted content. The channel roster is
// unreadable until channelRosterReadable is set, so a test can fail the roster
// during sync and repair it before a backfill.
type privateChannelGraph struct {
	channelRosterReadable bool
	hostedFetches         int
	teamRosterReads       int
	url                   string
}

func newPrivateChannelGraph(t *testing.T) *privateChannelGraph {
	t.Helper()

	g := &privateChannelGraph{}
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		switch {
		case strings.Contains(r.URL.Path, "/hostedContents/") && strings.HasSuffix(r.URL.Path, "/$value"):
			g.hostedFetches++
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("PNGDATA"))
		case strings.Contains(r.URL.Path, "/channels/") && strings.HasSuffix(r.URL.Path, "/members"):
			if !g.channelRosterReadable {
				w.Header().Set("Retry-After", "0")
				http.Error(w, "channel members unavailable", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"value":[
				{"id":"mem1","userId":"aad-alice","email":"alice@example.com","displayName":"Alice"}
			]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			g.teamRosterReads++
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"value":[
				{"id":"mem1","userId":"aad-alice","email":"alice@example.com","displayName":"Alice"},
				{"id":"mem2","userId":"aad-bob","email":"bob@example.com","displayName":"Bob"},
				{"id":"mem3","userId":"aad-carol","email":"carol@example.com","displayName":"Carol"}
			]}`))
		case r.URL.Path == "/me/chats":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"value":[]}`))
		case r.URL.Path == "/me/joinedTeams":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"value":[{"id":"team1","displayName":"Acme"}]}`))
		case strings.HasSuffix(r.URL.Path, "/channels"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"value":[{"id":"chanA","displayName":"Secret","membershipType":"private"}]}`))
		case strings.Contains(r.URL.Path, "/replies"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.HasSuffix(r.URL.Path, "/messages/delta"):
			w.Header().Set("Content-Type", "application/json")
			body := `<div><img src="` + g.url + `/teams/team1/channels/chanA/messages/c1/hostedContents/1/$value"></div>`
			_, _ = w.Write([]byte(`{"value":[{"id":"c1","createdDateTime":"2025-02-01T00:00:00Z","lastModifiedDateTime":"2025-02-01T00:00:00Z",` +
				`"body":{"contentType":"html","content":` + jsonString(t, body) + `}}],"@odata.deltaLink":"` + g.url + `/delta?token=next"}`))
		case strings.HasSuffix(r.URL.Path, "/messages"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"value":[]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	g.url = srv.URL
	t.Cleanup(srv.Close)
	return g
}

// channelMediaState returns the archived download outcome and participant count
// for the fixture channel message.
func channelMediaState(t *testing.T, st *store.Store) (state, reason string, participants int) {
	t.Helper()

	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COALESCE(a.attachment_state, ''), COALESCE(a.attachment_skip_reason, '')
		FROM attachments a JOIN messages m ON m.id = a.message_id
		WHERE m.source_message_id = ?
	`), channelSourceMessageID("team1", "chanA", "c1")).Scan(&state, &reason))
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COALESCE(participant_count, 0) FROM conversations WHERE source_conversation_id = ?
	`), "team1/chanA").Scan(&participants))
	return state, reason, participants
}

// TestPrivateChannelMediaPolicyUsesChannelRoster pins the roster a private
// channel is evaluated against. Private and shared channels carry membership of
// their own, so inheriting the team roster both overstates a small private
// channel (excluding media it should keep) and understates a private channel in
// a small team. The fixture is deliberately contradictory: the team is over the
// limit while the channel is under it.
func TestPrivateChannelMediaPolicyUsesChannelRoster(t *testing.T) {
	for _, tc := range []struct {
		name                  string
		channelRosterReadable bool
		wantState             string
		wantReason            string
		wantFetches           int
		wantParticipants      int
		wantErrors            int64
	}{
		{
			name: "channel roster under the limit stores media", channelRosterReadable: true,
			wantState: string(attachmentpolicy.StateStored), wantFetches: 1,
			wantParticipants: 1,
		},
		{
			name:       "unreadable channel roster fails closed",
			wantState:  string(attachmentpolicy.StateSkipped),
			wantReason: string(attachmentpolicy.SkipParticipantThreshold),
			wantErrors: 1,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)

			graph := newPrivateChannelGraph(t)
			graph.channelRosterReadable = tc.channelRosterReadable
			st := testutil.NewTestStore(t)

			imp := NewImporter(st, NewClient(graph.url, func(context.Context) (string, error) { return "t", nil }, unlimited))
			sum, err := imp.Import(t.Context(), ImportOptions{
				Email: "me@example.com", IncludeChannels: true, AttachmentsDir: t.TempDir(),
				MediaPolicy: attachmentpolicy.Policy{
					Scope: attachmentpolicy.ScopeAll, MaxParticipants: 2, MaxBytes: 100 << 20,
				},
			})
			require.NoError(err)
			assert.Equal(tc.wantErrors, sum.Errors)
			assert.Equal(tc.wantFetches, graph.hostedFetches)
			assert.Zero(graph.teamRosterReads,
				"a team of only private channels never needs its team roster resolved")

			state, reason, participants := channelMediaState(t, st)
			assert.Equal(tc.wantState, state)
			assert.Equal(tc.wantReason, reason)
			assert.Equal(tc.wantParticipants, participants,
				"the channel's own membership is what purge and later runs must read")
		})
	}
}

// TestBackfillPrivateChannelMediaRefreshesChannelRoster is the backfill half of
// TestPrivateChannelMediaPolicyUsesChannelRoster: a channel whose own roster was
// unreadable during sync must be re-resolved from the channel, not from the
// team it hangs off — the team roster here would exclude the media.
func TestBackfillPrivateChannelMediaRefreshesChannelRoster(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	graph := newPrivateChannelGraph(t)
	st := testutil.NewTestStore(t)
	attachmentsDir := t.TempDir()
	policy := attachmentpolicy.Policy{
		Scope: attachmentpolicy.ScopeAll, MaxParticipants: 2, MaxBytes: 100 << 20,
	}

	imp := NewImporter(st, NewClient(graph.url, func(context.Context) (string, error) { return "t", nil }, unlimited))
	syncSum, err := imp.Import(t.Context(), ImportOptions{
		Email: "me@example.com", IncludeChannels: true,
		AttachmentsDir: attachmentsDir, MediaPolicy: policy,
	})
	require.NoError(err)
	require.EqualValues(1, syncSum.Errors, "the unreadable channel roster is counted once")
	require.Zero(graph.hostedFetches, "sync must fail closed while membership is unknown")

	graph.channelRosterReadable = true
	sum, err := imp.BackfillInlineMedia(t.Context(), ImportOptions{
		Email: "me@example.com", AttachmentsDir: attachmentsDir, MediaPolicy: policy,
	})
	require.NoError(err)
	assert.Equal(1, graph.hostedFetches,
		"the channel's own roster is under the limit the team roster exceeds")
	assert.EqualValues(1, sum.InlineImagesCopied)
	assert.Zero(sum.Errors)

	state, reason, participants := channelMediaState(t, st)
	assert.Equal(string(attachmentpolicy.StateStored), state)
	assert.Empty(reason)
	assert.Equal(1, participants)
}

// TestBackfillChannelMediaRefreshesUnknownTeamMembership covers the durable
// half of the channel participant threshold. Sync fails closed on an unreadable
// roster using a count that only lives in memory, so the channel is archived
// with no members; the backfill then reads that archived zero. Unless it
// re-resolves the roster first, the zero reads as "small conversation" and the
// media the threshold excluded gets downloaded after all.
func TestBackfillChannelMediaRefreshesUnknownTeamMembership(t *testing.T) {
	for _, tc := range []struct {
		name             string
		rosterReadable   bool
		maxParticipants  int
		wantFetches      int
		wantCopied       int64
		wantSkipped      int64
		wantErrors       int64
		wantState        string
		wantReason       string
		wantParticipants int
	}{
		{
			name:           "refreshed roster within the limit stores media",
			rosterReadable: true, maxParticipants: 5,
			wantFetches: 1, wantCopied: 1,
			wantState:        string(attachmentpolicy.StateStored),
			wantParticipants: 3,
		},
		{
			name:            "roster still unreadable stays skipped",
			maxParticipants: 5,
			wantSkipped:     1, wantErrors: 1,
			wantState:  string(attachmentpolicy.StateSkipped),
			wantReason: string(attachmentpolicy.SkipParticipantThreshold),
		},
		{
			name:           "refreshed roster over the limit stays skipped",
			rosterReadable: true, maxParticipants: 2,
			wantSkipped: 1,
			wantState:   string(attachmentpolicy.StateSkipped),
			wantReason:  string(attachmentpolicy.SkipParticipantThreshold),
			// The roster is archived even when it excludes the media, so
			// purge and later runs evaluate the same membership.
			wantParticipants: 3,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)

			hostedFetches := 0
			rosterReadable := false
			serverURL := ""
			srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
				if selfChatAbsent(w, r) {
					return
				}
				switch {
				case strings.Contains(r.URL.Path, "/hostedContents/") && strings.HasSuffix(r.URL.Path, "/$value"):
					hostedFetches++
					w.Header().Set("Content-Type", "image/png")
					_, _ = w.Write([]byte("PNGDATA"))
				case strings.HasSuffix(r.URL.Path, "/members"):
					if !rosterReadable {
						w.Header().Set("Retry-After", "0")
						http.Error(w, "members unavailable", http.StatusInternalServerError)
						return
					}
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"value":[
						{"id":"mem1","userId":"aad-alice","email":"alice@example.com","displayName":"Alice"},
						{"id":"mem2","userId":"aad-bob","email":"bob@example.com","displayName":"Bob"},
						{"id":"mem3","userId":"aad-carol","email":"carol@example.com","displayName":"Carol"}
					]}`))
				case r.URL.Path == "/me/chats":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"value":[]}`))
				case r.URL.Path == "/me/joinedTeams":
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"value":[{"id":"team1","displayName":"Acme"}]}`))
				case strings.HasSuffix(r.URL.Path, "/channels"):
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"value":[{"id":"chanA","displayName":"General","membershipType":"standard"}]}`))
				case strings.Contains(r.URL.Path, "/replies"):
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"value":[]}`))
				case strings.HasSuffix(r.URL.Path, "/messages/delta"):
					w.Header().Set("Content-Type", "application/json")
					body := `<div><img src="` + serverURL + `/teams/team1/channels/chanA/messages/c1/hostedContents/1/$value"></div>`
					_, _ = w.Write([]byte(`{"value":[{"id":"c1","createdDateTime":"2025-02-01T00:00:00Z","lastModifiedDateTime":"2025-02-01T00:00:00Z",` +
						`"body":{"contentType":"html","content":` + jsonString(t, body) + `}}],"@odata.deltaLink":"` + serverURL + `/delta?token=next"}`))
				case strings.HasSuffix(r.URL.Path, "/messages"):
					w.Header().Set("Content-Type", "application/json")
					_, _ = w.Write([]byte(`{"value":[]}`))
				default:
					http.Error(w, "404", http.StatusNotFound)
				}
			}))
			serverURL = srv.URL
			defer srv.Close()
			st := testutil.NewTestStore(t)
			attachmentsDir := t.TempDir()

			archivedParticipants := func() int {
				var count int
				require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
					SELECT COALESCE(participant_count, 0) FROM conversations WHERE source_conversation_id = ?
				`), "team1/chanA").Scan(&count))
				return count
			}

			imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
			policy := attachmentpolicy.Policy{
				Scope: attachmentpolicy.ScopeAll, MaxParticipants: tc.maxParticipants,
				MaxBytes: 100 << 20,
			}
			syncSum, err := imp.Import(t.Context(), ImportOptions{
				Email: "me@example.com", IncludeChannels: true,
				AttachmentsDir: attachmentsDir, MediaPolicy: policy,
			})
			require.NoError(err)
			require.EqualValues(1, syncSum.Errors, "the unreadable roster is counted once")
			require.Zero(hostedFetches, "sync must fail closed while membership is unknown")
			require.Zero(archivedParticipants(), "sync could not archive the roster")

			rosterReadable = tc.rosterReadable
			sum, err := imp.BackfillInlineMedia(t.Context(), ImportOptions{
				Email: "me@example.com", AttachmentsDir: attachmentsDir, MediaPolicy: policy,
			})
			require.NoError(err)
			assert.Equal(tc.wantFetches, hostedFetches)
			assert.Equal(tc.wantCopied, sum.InlineImagesCopied)
			assert.Equal(tc.wantSkipped, sum.InlineImagesSkipped)
			assert.Equal(tc.wantErrors, sum.Errors)

			var state, reason, contentHash string
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
				SELECT COALESCE(a.attachment_state, ''), COALESCE(a.attachment_skip_reason, ''),
				       COALESCE(a.content_hash, '')
				FROM attachments a JOIN messages m ON m.id = a.message_id
				WHERE m.source_message_id = ?
			`), channelSourceMessageID("team1", "chanA", "c1")).Scan(&state, &reason, &contentHash))
			assert.Equal(tc.wantState, state)
			assert.Equal(tc.wantReason, reason)
			if tc.wantState == string(attachmentpolicy.StateStored) {
				assert.NotEmpty(contentHash)
			} else {
				assert.Empty(contentHash)
			}

			assert.Equal(tc.wantParticipants, archivedParticipants(),
				"a roster resolved during backfill must be archived for purge and later runs")
		})
	}
}

func TestLimitedChannelImportDoesNotAdvanceDelta(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	serverURL := ""
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[]}`))
		case r.URL.Path == "/me/joinedTeams":
			_, _ = w.Write([]byte(`{"value":[{"id":"team1","displayName":"Acme"}]}`))
		case strings.HasSuffix(r.URL.Path, "/channels"):
			_, _ = w.Write([]byte(`{"value":[{"id":"chanA","displayName":"General"}]}`))
		case strings.HasSuffix(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"value":[` +
				`{"id":"c1","createdDateTime":"2025-02-01T00:00:00Z","lastModifiedDateTime":"2025-02-01T00:00:00Z","body":{"contentType":"text","content":"one"}},` +
				`{"id":"c2","createdDateTime":"2025-02-01T00:00:01Z","lastModifiedDateTime":"2025-02-01T00:00:01Z","body":{"contentType":"text","content":"two"}}` +
				`]}`))
		case strings.HasSuffix(r.URL.Path, "/messages/delta"):
			_, _ = w.Write([]byte(`{"value":[],"@odata.deltaLink":"` + serverURL + `/delta?token=next"}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	serverURL = srv.URL
	defer srv.Close()
	st := testutil.NewTestStore(t)

	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	_, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com", IncludeChannels: true, Limit: 1})
	require.NoError(err)

	src, err := st.GetOrCreateSource("teams", "me@example.com")
	require.NoError(err)
	run, err := st.GetLastSuccessfulSync(src.ID)
	require.NoError(err)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(err)
	assert.Empty(state.ChannelDelta("team1/chanA"))
}

func TestLimitedChannelImportStopsPagingAndDeltaPrime(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	serverURL := ""
	var secondPageRequests int
	var deltaRequests int
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[]}`))
		case r.URL.Path == "/me/joinedTeams":
			_, _ = w.Write([]byte(`{"value":[{"id":"team1","displayName":"Acme"}]}`))
		case strings.HasSuffix(r.URL.Path, "/channels"):
			_, _ = w.Write([]byte(`{"value":[{"id":"chanA","displayName":"General"}]}`))
		case r.URL.Path == "/teams/team1/channels/chanA/messages":
			_, _ = w.Write([]byte(`{"value":[
				{"id":"c1","createdDateTime":"2025-02-01T00:00:00Z","lastModifiedDateTime":"2025-02-01T00:00:00Z","body":{"contentType":"text","content":"one"}}
			],"@odata.nextLink":"` + serverURL + `/channel-page-2"}`))
		case r.URL.Path == "/channel-page-2":
			secondPageRequests++
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.Contains(r.URL.Path, "/replies"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.HasSuffix(r.URL.Path, "/messages/delta"):
			deltaRequests++
			_, _ = w.Write([]byte(`{"value":[],"@odata.deltaLink":"` + serverURL + `/delta?token=next"}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	serverURL = srv.URL
	defer srv.Close()
	st := testutil.NewTestStore(t)

	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	sum, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com", IncludeChannels: true, Limit: 1})
	require.NoError(err)
	assert.EqualValues(1, sum.MessagesAdded)
	assert.Equal(0, secondPageRequests)
	assert.Equal(0, deltaRequests)

	src, err := st.GetOrCreateSource("teams", "me@example.com")
	require.NoError(err)
	run, err := st.GetLastSuccessfulSync(src.ID)
	require.NoError(err)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(err)
	assert.Empty(state.ChannelDelta("team1/chanA"))
}

func TestChannelReplyFetchErrorDoesNotAdvanceDelta(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	serverURL := ""
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[]}`))
		case r.URL.Path == "/me/joinedTeams":
			_, _ = w.Write([]byte(`{"value":[{"id":"team1","displayName":"Acme"}]}`))
		case strings.HasSuffix(r.URL.Path, "/channels"):
			_, _ = w.Write([]byte(`{"value":[{"id":"chanA","displayName":"General"}]}`))
		case strings.HasSuffix(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"value":[{"id":"root","createdDateTime":"2025-02-01T00:00:00Z","lastModifiedDateTime":"2025-02-01T00:00:00Z","body":{"contentType":"text","content":"root"}}]}`))
		case strings.Contains(r.URL.Path, "/replies"):
			http.Error(w, "reply failure", http.StatusBadRequest)
		case strings.HasSuffix(r.URL.Path, "/messages/delta"):
			_, _ = w.Write([]byte(`{"value":[],"@odata.deltaLink":"` + serverURL + `/delta?token=next"}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	serverURL = srv.URL
	defer srv.Close()
	st := testutil.NewTestStore(t)

	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	sum, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com", IncludeChannels: true})
	require.NoError(err)
	assert.EqualValues(1, sum.Errors)

	src, err := st.GetOrCreateSource("teams", "me@example.com")
	require.NoError(err)
	run, err := st.GetLastSuccessfulSync(src.ID)
	require.NoError(err)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(err)
	assert.Empty(state.ChannelDelta("team1/chanA"))
}

func TestChannelDeltaPrimeErrorStillPersistsBackfill(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[]}`))
		case r.URL.Path == "/me/joinedTeams":
			_, _ = w.Write([]byte(`{"value":[{"id":"team1","displayName":"Acme"}]}`))
		case strings.HasSuffix(r.URL.Path, "/channels"):
			_, _ = w.Write([]byte(`{"value":[{"id":"chanA","displayName":"General"}]}`))
		case strings.HasSuffix(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"value":[{"id":"root","createdDateTime":"2025-02-01T00:00:00Z","lastModifiedDateTime":"2025-02-01T00:00:00Z","body":{"contentType":"text","content":"root"}}]}`))
		case strings.Contains(r.URL.Path, "/replies"):
			_, _ = w.Write([]byte(`{"value":[{"id":"reply","replyToId":"root","createdDateTime":"2025-02-01T00:00:01Z","lastModifiedDateTime":"2025-02-01T00:00:01Z","body":{"contentType":"text","content":"reply"}}]}`))
		case strings.HasSuffix(r.URL.Path, "/messages/delta"):
			http.Error(w, "delta unavailable", http.StatusBadRequest)
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	st := testutil.NewTestStore(t)

	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	sum, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com", IncludeChannels: true})
	require.NoError(err)
	assert.EqualValues(1, sum.Errors)
	assert.EqualValues(2, sum.MessagesAdded)

	src, err := st.GetOrCreateSource("teams", "me@example.com")
	require.NoError(err)
	run, err := st.GetLastSuccessfulSync(src.ID)
	require.NoError(err)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(err)
	assert.Empty(state.ChannelDelta("team1/chanA"))

	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM messages
		WHERE source_id = ? AND source_message_id IN (?, ?)
	`), src.ID,
		channelSourceMessageID("team1", "chanA", "root"),
		channelSourceMessageID("team1", "chanA", "reply"),
	).Scan(&count))
	assert.Equal(2, count)
}

func TestChannelDeltaPrimeMessageReplacesBackfilledVersion(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	serverURL := ""
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[]}`))
		case r.URL.Path == "/me/joinedTeams":
			_, _ = w.Write([]byte(`{"value":[{"id":"team1","displayName":"Acme"}]}`))
		case strings.HasSuffix(r.URL.Path, "/channels"):
			_, _ = w.Write([]byte(`{"value":[{"id":"chanA","displayName":"General"}]}`))
		case strings.Contains(r.URL.Path, "/replies"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.HasSuffix(r.URL.Path, "/messages/delta"):
			_, _ = w.Write([]byte(`{"value":[{"id":"root","createdDateTime":"2025-02-01T00:00:00Z","lastModifiedDateTime":"2025-02-01T00:00:02Z","lastEditedDateTime":"2025-02-01T00:00:02Z","body":{"contentType":"text","content":"edited root"}}],"@odata.deltaLink":"` + serverURL + `/delta?token=next"}`))
		case strings.HasSuffix(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"value":[{"id":"root","createdDateTime":"2025-02-01T00:00:00Z","lastModifiedDateTime":"2025-02-01T00:00:00Z","body":{"contentType":"text","content":"original root"}}]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	serverURL = srv.URL
	defer srv.Close()
	st := testutil.NewTestStore(t)

	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	_, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com", IncludeChannels: true})
	require.NoError(err)

	var bodyText string
	var edited bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT mb.body_text, m.is_edited
		FROM message_bodies mb
		JOIN messages m ON m.id = mb.message_id
		WHERE m.source_message_id = ?
	`), channelSourceMessageID("team1", "chanA", "root")).Scan(&bodyText, &edited))
	assert.Equal("edited root", bodyText)
	assert.True(edited)
}

// TestReplyBeforeRoot verifies that channel reply threading is preserved even
// when a delta page returns a reply (c2) before its root (c1). The old
// inline-SetReplyTo approach would silently drop the link because the root
// was not yet persisted. The two-phase collect-then-link approach fixes this.
func TestReplyBeforeRoot(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	serverURL := ""
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[]}`))
		case r.URL.Path == "/me/joinedTeams":
			_, _ = w.Write([]byte(`{"value":[{"id":"team1","displayName":"Acme"}]}`))
		case strings.HasSuffix(r.URL.Path, "/channels"):
			_, _ = w.Write([]byte(`{"value":[{"id":"chanA","displayName":"General","membershipType":"standard"}]}`))
		case strings.HasSuffix(r.URL.Path, "/messages/delta"):
			// Reply (c2) arrives BEFORE its root (c1) in a single delta page.
			_, _ = w.Write([]byte(`{"value":[` +
				`{"id":"c2","replyToId":"c1","createdDateTime":"2025-02-01T00:00:01Z","lastModifiedDateTime":"2025-02-01T00:00:01Z","body":{"contentType":"text","content":"a reply"}},` +
				`{"id":"c1","createdDateTime":"2025-02-01T00:00:00Z","lastModifiedDateTime":"2025-02-01T00:00:00Z","body":{"contentType":"text","content":"the root"}}` +
				`],"@odata.deltaLink":"` + serverURL + `/delta?token=x"}`))
		case strings.HasSuffix(r.URL.Path, "/messages"):
			// Backfill roots endpoint returns empty — all messages come via delta.
			_, _ = w.Write([]byte(`{"value":[]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	serverURL = srv.URL
	defer srv.Close()
	st := testutil.NewTestStore(t)

	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	_, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com", IncludeChannels: true})
	require.NoError(err)

	// The reply (c2) must be linked to the root (c1).
	var replyTo, rootID sql.NullInt64
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT reply_to_message_id FROM messages WHERE source_message_id = ?`),
		channelSourceMessageID("team1", "chanA", "c2"),
	).Scan(&replyTo))
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT id FROM messages WHERE source_message_id = ?`),
		channelSourceMessageID("team1", "chanA", "c1"),
	).Scan(&rootID))
	require.True(replyTo.Valid, "reply_to_message_id should be set on c2")
	assert.Equal(rootID.Int64, replyTo.Int64)
}

func TestRecipientAndMentionRows(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	// Fake Graph server:
	// - /me/chats → one oneOnOne chat
	// - /chats/{id}/members → two members: alice (sender) and bob
	// - chat /messages → one message from alice @mentioning bob
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"19:chat1@thread.v2","chatType":"oneOnOne","topic":"Chat"}]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			_, _ = w.Write([]byte(`{"value":[
                {"id":"mem1","userId":"user-0","tenantId":"home","email":"alice@x.com","displayName":"Alice"},
                {"id":"mem2","userId":"aad-bob","tenantId":"home","email":"bob@x.com","displayName":"Bob"}
            ]}`))
		case strings.Contains(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"value":[{
                "id":"msg1",
                "createdDateTime":"2025-01-01T00:00:00Z",
                "lastModifiedDateTime":"2025-01-01T00:00:00Z",
                "from":{"user":{"id":"alice@x.com","displayName":"Alice","userIdentityType":"emailUser"}},
                "body":{"contentType":"text","content":"hey @Bob"},
                "mentions":[{"id":0,"mentionText":"Bob","mentioned":{"user":{"id":"aad-bob","displayName":"Bob","userIdentityType":"aadUser"}}}]
            }]}`))
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	st := testutil.NewTestStore(t)
	c := NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited)
	imp := NewImporter(st, c)

	_, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com", IncludeChannels: false})
	require.NoError(err)

	// Get the message ID
	var msgID int64
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT id FROM messages WHERE source_message_id = ?`),
		chatSourceMessageID("19:chat1@thread.v2", "msg1"),
	).Scan(&msgID))

	// Should have a "to" row for bob but NOT alice (the sender)
	var toCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
        SELECT COUNT(*) FROM message_recipients mr
        JOIN participants p ON p.id = mr.participant_id
        WHERE mr.message_id = ? AND mr.recipient_type = 'to' AND p.email_address = 'bob@x.com'
    `), msgID).Scan(&toCount))
	assert.Equal(1, toCount, "should have a 'to' row for bob")

	var aliceToCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
        SELECT COUNT(*) FROM message_recipients mr
        JOIN participants p ON p.id = mr.participant_id
        WHERE mr.message_id = ? AND mr.recipient_type = 'to' AND p.email_address = 'alice@x.com'
    `), msgID).Scan(&aliceToCount))
	assert.Equal(0, aliceToCount, "alice is the sender so should NOT appear in 'to' rows")

	var fromCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
        SELECT COUNT(*) FROM message_recipients mr
        JOIN participants p ON p.id = mr.participant_id
        WHERE mr.message_id = ? AND mr.recipient_type = 'from' AND p.email_address = 'alice@x.com'
    `), msgID).Scan(&fromCount))
	assert.Equal(1, fromCount, "should have a 'from' row for the message sender")

	// Should have a "mention" row for bob
	var mentionCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
        SELECT COUNT(*) FROM message_recipients mr
        JOIN participants p ON p.id = mr.participant_id
        WHERE mr.message_id = ? AND mr.recipient_type = 'mention' AND p.email_address = 'bob@x.com'
    `), msgID).Scan(&mentionCount))
	assert.Equal(1, mentionCount, "should have a 'mention' row for bob")
}

// TestImportProgressCallback verifies that ImportOptions.Progress is called at least
// once per conversation and that the message contains the word "messages".
func TestImportProgressCallback(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	srv := fakeChatGraph(t, nil)
	defer srv.Close()
	st := testutil.NewTestStore(t)

	var lines []string
	c := NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited)
	imp := NewImporter(st, c)
	sum, err := imp.Import(t.Context(), ImportOptions{
		Email:           "me@example.com",
		IncludeChannels: false,
		Progress:        func(msg string) { lines = append(lines, msg) },
	})
	require.NoError(err)
	assert.EqualValues(1, sum.ChatsProcessed)
	assert.NotEmpty(lines, "Progress should have been called at least once")
	// Each progress line should mention messages
	for _, l := range lines {
		assert.Contains(l, "messages", "progress line should mention messages count: %q", l)
	}
}

// TestImportChannelProgressCallback verifies progress is called for channel conversations.
func TestImportChannelProgressCallback(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	srv := fakeChannelGraph(t, nil)
	defer srv.Close()
	st := testutil.NewTestStore(t)

	var lines []string
	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	sum, err := imp.Import(t.Context(), ImportOptions{
		Email:           "me@example.com",
		IncludeChannels: true,
		Progress:        func(msg string) { lines = append(lines, msg) },
	})
	require.NoError(err)
	assert.EqualValues(1, sum.ChannelsProcessed)
	assert.NotEmpty(lines, "Progress should have been called for channel conversations")
}

// TestCheckpointFlushedAfterEachConversation verifies that after a successful Import,
// GetLatestCheckpointedSync does NOT return a stale failed checkpoint (since the run
// completed successfully), but that a checkpoint WAS written mid-run (visible via the
// completed sync_run's cursor_before column, or by checking an interrupted run).
// We test the happy path: after completion, cursor_before on the completed run is set.
func TestCheckpointFlushedAfterEachConversation(t *testing.T) {
	require := require.New(t)

	srv := fakeChatGraph(t, nil)
	defer srv.Close()
	st := testutil.NewTestStore(t)

	c := NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited)
	imp := NewImporter(st, c)
	_, err := imp.Import(t.Context(), ImportOptions{
		Email:           "me@example.com",
		IncludeChannels: false,
	})
	require.NoError(err)

	src, err := st.GetOrCreateSource("teams", "me@example.com")
	require.NoError(err)

	// After a successful run, the latest run is completed. Its cursor_before should
	// have been written by the per-conversation checkpoint flush.
	run, err := st.GetLastSuccessfulSync(src.ID)
	require.NoError(err)
	require.True(run.CursorBefore.Valid, "cursor_before should be set after per-conversation checkpoint flush")

	// The stored checkpoint must parse as a SyncState containing the synced chat cursor.
	state, err := LoadSyncState(run.CursorBefore.String)
	require.NoError(err)
	cursor := state.ChatCursor("19:x@thread.v2")
	require.NotEmpty(cursor, "SyncState in cursor_before should have a cursor for the synced chat")
}

// TestResumeFromCheckpoint verifies that after a failed sync (simulated by writing a
// checkpoint without completing), a fresh Import uses the checkpoint cursor so
// conversations already covered by the checkpoint start from their advanced cursor.
func TestResumeFromCheckpoint(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	// Server that returns one chat with one message newer than our pre-seeded cursor.
	var requestedSince string
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"19:x@thread.v2","chatType":"oneOnOne","topic":"DM"}]}`))
		case strings.Contains(r.URL.Path, "/members"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.Contains(r.URL.Path, "/messages"):
			requestedSince = r.URL.Query().Get("$filter")
			_, _ = w.Write([]byte(`{"value":[
			  {"id":"m2","createdDateTime":"2025-06-01T00:00:00Z","lastModifiedDateTime":"2025-06-01T00:00:00Z",
			   "body":{"contentType":"text","content":"second message"}}
			]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("teams", "me@example.com")
	require.NoError(err)

	// Simulate a prior interrupted sync: start a sync run, write a checkpoint with a
	// SyncState that already has a cursor for the chat, then fail the run (not complete).
	// This is what would happen if the importer checkpointed mid-run then crashed.
	checkpointState := NewSyncState()
	checkpointState.SetChatCursor("19:x@thread.v2", "2025-03-01T00:00:00.000000000Z")
	blob, _ := checkpointState.Marshal()

	syncID, err := st.StartSync(src.ID, "teams")
	require.NoError(err)
	require.NoError(st.UpdateSyncCheckpoint(syncID, &store.Checkpoint{
		PageToken:         blob,
		MessagesProcessed: 5,
	}))
	require.NoError(st.FailSync(syncID, "simulated crash"))

	// Now run a fresh import. It should pick up the checkpoint cursor.
	c := NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited)
	imp := NewImporter(st, c)
	sum, err := imp.Import(t.Context(), ImportOptions{
		Email:           "me@example.com",
		IncludeChannels: false,
	})
	require.NoError(err)
	assert.EqualValues(1, sum.ChatsProcessed)

	// The ListChatMessages request should have been made with the checkpoint cursor,
	// meaning the since parameter was non-empty (the fake server captures it).
	assert.NotEmpty(requestedSince, "import should have requested messages since the checkpoint cursor")
}

// TestFullIgnoresCursor verifies that ImportOptions.Full forces a full backfill:
// even when a prior completed sync left a cursor for the chat, the messages
// request is made with no $filter (since), so already-seen messages are
// re-fetched and re-persisted (repair path).
func TestFullIgnoresCursor(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	var requestedSince string
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"19:x@thread.v2","chatType":"oneOnOne","topic":"DM"}]}`))
		case strings.Contains(r.URL.Path, "/members"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.Contains(r.URL.Path, "/messages"):
			requestedSince = r.URL.Query().Get("$filter")
			_, _ = w.Write([]byte(`{"value":[
			  {"id":"m1","createdDateTime":"2025-01-01T00:00:00Z","lastModifiedDateTime":"2025-01-01T00:00:00Z",
			   "body":{"contentType":"text","content":"hello"}}
			]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("teams", "me@example.com")
	require.NoError(err)

	// Seed a prior completed sync whose cursor would normally skip m1.
	priorState := NewSyncState()
	priorState.SetChatCursor("19:x@thread.v2", "2025-03-01T00:00:00.000000000Z")
	blob, _ := priorState.Marshal()
	syncID, err := st.StartSync(src.ID, "teams")
	require.NoError(err)
	require.NoError(st.CompleteSync(syncID, blob))

	c := NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited)
	imp := NewImporter(st, c)
	sum, err := imp.Import(t.Context(), ImportOptions{
		Email:           "me@example.com",
		IncludeChannels: false,
		Full:            true,
	})
	require.NoError(err)
	assert.EqualValues(1, sum.ChatsProcessed)
	assert.Empty(requestedSince, "Full=true should request a full backfill with no $filter cursor")
	assert.EqualValues(1, sum.MessagesProcessed, "the previously-seen message should be re-fetched")
}

func TestImportMigratesLegacyRawMessageID(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	srv := fakeChatGraph(t, nil)
	defer srv.Close()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("teams", "me@example.com")
	require.NoError(err)
	convID, err := st.EnsureConversationWithType(src.ID, "19:x@thread.v2", "direct_chat", "DM")
	require.NoError(err)
	legacyID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "m1",
		MessageType:     "teams",
	})
	require.NoError(err)
	require.NoError(st.MarkMessageDeletedContext(t.Context(), src.ID, "m1"))

	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	_, err = imp.Import(t.Context(), ImportOptions{
		Email:           "me@example.com",
		IncludeChannels: false,
		Full:            true,
	})
	require.NoError(err)

	var rowCount int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_id = ?`),
		src.ID,
	).Scan(&rowCount))
	assert.Equal(1, rowCount)

	var gotID int64
	var deleted bool
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT id, deleted_from_source_at IS NOT NULL FROM messages WHERE source_message_id = ?`),
		chatSourceMessageID("19:x@thread.v2", "m1"),
	).Scan(&gotID, &deleted))
	assert.Equal(legacyID, gotID)
	assert.False(deleted)

	var rawCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE source_message_id = 'm1'`).Scan(&rawCount))
	assert.Equal(0, rawCount)
}

func TestImportMigratesLegacyRawMessageIDBeforeDelete(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"19:x@thread.v2","chatType":"oneOnOne","topic":"DM"}]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.Contains(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"value":[{"id":"m1","createdDateTime":"2025-01-01T00:00:00Z","lastModifiedDateTime":"2025-01-01T00:00:00Z","deletedDateTime":"2025-01-02T00:00:00Z"}]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("teams", "me@example.com")
	require.NoError(err)
	convID, err := st.EnsureConversationWithType(src.ID, "19:x@thread.v2", "direct_chat", "DM")
	require.NoError(err)
	_, err = st.UpsertMessage(&store.Message{
		ConversationID:  convID,
		SourceID:        src.ID,
		SourceMessageID: "m1",
		MessageType:     "teams",
	})
	require.NoError(err)

	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	_, err = imp.Import(t.Context(), ImportOptions{
		Email:           "me@example.com",
		IncludeChannels: false,
		Full:            true,
	})
	require.NoError(err)

	var deleted sql.NullTime
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT deleted_from_source_at FROM messages WHERE source_message_id = ?`),
		chatSourceMessageID("19:x@thread.v2", "m1"),
	).Scan(&deleted))
	assert.True(deleted.Valid)

	var rawCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE source_message_id = 'm1'`).Scan(&rawCount))
	assert.Equal(0, rawCount)
}

func TestTeamsImportEnqueuesPersistedMessages(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	srv := fakeChatGraph(t, nil)
	defer srv.Close()
	st := testutil.NewTestStore(t)
	enqueuer := &recordingEnqueuer{}

	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	_, err := imp.Import(t.Context(), ImportOptions{
		Email:           "me@example.com",
		IncludeChannels: false,
		EmbedEnqueuer:   enqueuer,
	})
	require.NoError(err)
	require.Len(enqueuer.ids, 1)

	var storedID int64
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT id FROM messages WHERE source_message_id = ?`),
		chatSourceMessageID("19:x@thread.v2", "m1"),
	).Scan(&storedID))
	assert.Equal([]int64{storedID}, enqueuer.ids)
}

func TestTeamsReimportReplacesRemovedChildCollections(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	includeChildren := true
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"19:child@thread.v2","chatType":"group","topic":"Chat"}]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			_, _ = w.Write([]byte(`{"value":[{"id":"mem1","userId":"aad-bob","email":"bob@example.com","displayName":"Bob"}]}`))
		case strings.Contains(r.URL.Path, "/messages"):
			children := ""
			if includeChildren {
				children = `,"attachments":[{"id":"a1","contentType":"reference","contentUrl":"https://sp/file.docx","name":"file.docx"}]` +
					`,"mentions":[{"id":0,"mentionText":"Bob","mentioned":{"user":{"id":"aad-bob","displayName":"Bob","userIdentityType":"aadUser"}}}]` +
					`,"reactions":[{"reactionType":"like","createdDateTime":"2025-01-01T00:00:01Z","user":{"user":{"id":"aad-bob","displayName":"Bob","userIdentityType":"aadUser"}}}]`
			}
			_, _ = w.Write([]byte(`{"value":[{"id":"msg1","createdDateTime":"2025-01-01T00:00:00Z","lastModifiedDateTime":"2025-01-01T00:00:00Z","from":{"user":{"id":"alice@example.com","displayName":"Alice","userIdentityType":"emailUser"}},"body":{"contentType":"text","content":"hello"}` + children + `}]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))

	_, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com", IncludeChannels: false, Full: true})
	require.NoError(err)
	includeChildren = false
	_, err = imp.Import(t.Context(), ImportOptions{Email: "me@example.com", IncludeChannels: false, Full: true})
	require.NoError(err)

	var msgID int64
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT id FROM messages WHERE source_message_id = ?`),
		chatSourceMessageID("19:child@thread.v2", "msg1"),
	).Scan(&msgID))
	for table, query := range map[string]string{
		"mentions":    `SELECT COUNT(*) FROM message_recipients WHERE message_id = ? AND recipient_type = 'mention'`,
		"reactions":   `SELECT COUNT(*) FROM reactions WHERE message_id = ?`,
		"attachments": `SELECT COUNT(*) FROM attachments WHERE message_id = ? AND storage_path LIKE 'https://%'`,
	} {
		var count int
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(query), msgID).Scan(&count), table)
		assert.Equal(0, count, table)
	}
}

// TestCallRecordingAndAttachmentsPersisted verifies that:
//   - a systemEventMessage's eventDetail call-recording link is stored as an attachment,
//   - a non-reference/reference attachment carrying a contentUrl is stored as an attachment,
//   - the recording URL is indexed into the message body text.
func TestCallRecordingAndAttachmentsPersisted(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"19:rec@thread.v2","chatType":"oneOnOne","topic":"DM"}]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.Contains(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"value":[
			  {"id":"m1","createdDateTime":"2025-01-01T00:00:00Z","lastModifiedDateTime":"2025-01-01T00:00:00Z",
			   "body":{"contentType":"html","content":"<p>here is the deck</p>"},
			   "attachments":[{"id":"a1","contentType":"reference","contentUrl":"https://sp/deck.pptx","name":"deck.pptx"}]},
			  {"id":"sys1","messageType":"unknownFutureValue","createdDateTime":"2025-01-02T00:00:00Z","lastModifiedDateTime":"2025-01-02T00:00:00Z",
			   "body":{"contentType":"html","content":"<systemEventMessage/>"},
			   "eventDetail":{"@odata.type":"#microsoft.graph.callRecordingEventMessageDetail","callRecordingUrl":"https://sp/rec.mp4","callRecordingDisplayName":"Dev guild"}}
			]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	st := testutil.NewTestStore(t)
	c := NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited)
	imp := NewImporter(st, c)
	_, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com", IncludeChannels: false})
	require.NoError(err)

	// Recording attachment row exists.
	var recCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `
        SELECT COUNT(*) FROM attachments a
        JOIN messages m ON m.id = a.message_id
        WHERE a.storage_path = 'https://sp/rec.mp4'`).Scan(&recCount))
	assert.Equal(1, recCount, "recording attachment row should exist")
	var recHash sql.NullString
	require.NoError(st.DB().QueryRowContext(t.Context(), `
        SELECT a.content_hash FROM attachments a
        JOIN messages m ON m.id = a.message_id
        WHERE a.storage_path = 'https://sp/rec.mp4'`).Scan(&recHash))
	assert.False(recHash.Valid && recHash.String != "", "URL-backed recording links should not look exportable by content hash")

	// Reference attachment row exists.
	var refCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), `
        SELECT COUNT(*) FROM attachments a
        JOIN messages m ON m.id = a.message_id
        WHERE a.storage_path = 'https://sp/deck.pptx'`).Scan(&refCount))
	assert.Equal(1, refCount, "reference attachment row should exist")
	var refHash sql.NullString
	require.NoError(st.DB().QueryRowContext(t.Context(), `
        SELECT a.content_hash FROM attachments a
        JOIN messages m ON m.id = a.message_id
        WHERE a.storage_path = 'https://sp/deck.pptx'`).Scan(&refHash))
	assert.False(refHash.Valid && refHash.String != "", "URL-backed reference links should not look exportable by content hash")

	// Body text for the system message contains the recording URL.
	var bodyText sql.NullString
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
        SELECT mb.body_text FROM message_bodies mb
        JOIN messages m ON m.id = mb.message_id
        WHERE m.source_message_id = ?`), chatSourceMessageID("19:rec@thread.v2", "sys1")).Scan(&bodyText))
	assert.True(bodyText.Valid)
	assert.Contains(bodyText.String, "rec.mp4")
}

func TestTeamsMixedInlineAndLinkAttachmentsRefreshMessageStats(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	serverURL := ""
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		switch {
		case strings.Contains(r.URL.Path, "/hostedContents/") && strings.HasSuffix(r.URL.Path, "/$value"):
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("PNGDATA"))
		case r.URL.Path == "/me/chats":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"value":[{"id":"19:mixed@thread.v2","chatType":"oneOnOne","topic":"DM"}]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.Contains(r.URL.Path, "/messages"):
			w.Header().Set("Content-Type", "application/json")
			body := `<div><img src="` + serverURL + `/chats/19:mixed@thread.v2/messages/m1/hostedContents/1/$value"></div>`
			_, _ = w.Write([]byte(`{"value":[{
				"id":"m1",
				"createdDateTime":"2025-01-01T00:00:00Z",
				"lastModifiedDateTime":"2025-01-01T00:00:00Z",
				"body":{"contentType":"html","content":` + jsonString(t, body) + `},
				"attachments":[
					{"id":"a1","contentType":"reference","contentUrl":"https://sp/file.docx","name":"file.docx"},
					{"id":"a2","contentType":"reference","contentUrl":"https://sp/notes.txt","name":"notes.txt"}
				]
			}]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	serverURL = srv.URL
	defer srv.Close()

	st := testutil.NewTestStore(t)
	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	_, err := imp.Import(t.Context(), ImportOptions{
		Email:           "me@example.com",
		IncludeChannels: false,
		AttachmentsDir:  t.TempDir(),
	})
	require.NoError(err)

	var hasAttachments bool
	var messageAttachmentCount int
	var actualAttachmentRows int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT m.has_attachments, m.attachment_count, COUNT(a.id)
		FROM messages m
		LEFT JOIN attachments a ON a.message_id = m.id
		WHERE m.source_message_id = ?
		GROUP BY m.id, m.has_attachments, m.attachment_count
	`), chatSourceMessageID("19:mixed@thread.v2", "m1")).Scan(&hasAttachments, &messageAttachmentCount, &actualAttachmentRows))
	assert.True(hasAttachments)
	assert.Equal(3, actualAttachmentRows)
	assert.Equal(3, messageAttachmentCount)
}

func TestDuplicateMentionDedup(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	// Message that @mentions bob twice should produce exactly one 'mention' row
	// and sum.Errors should remain 0.
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"19:chat1@thread.v2","chatType":"oneOnOne","topic":"Chat"}]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			_, _ = w.Write([]byte(`{"value":[
                {"id":"mem1","userId":"user-0","tenantId":"home","email":"alice@x.com","displayName":"Alice"},
                {"id":"mem2","userId":"aad-bob","tenantId":"home","email":"bob@x.com","displayName":"Bob"}
            ]}`))
		case strings.Contains(r.URL.Path, "/messages"):
			// Two mention entries for bob (same aad id).
			_, _ = w.Write([]byte(`{"value":[{
                "id":"msg1",
                "createdDateTime":"2025-01-01T00:00:00Z",
                "lastModifiedDateTime":"2025-01-01T00:00:00Z",
                "from":{"user":{"id":"alice@x.com","displayName":"Alice","userIdentityType":"emailUser"}},
                "body":{"contentType":"text","content":"hey @Bob @Bob"},
                "mentions":[
                    {"id":0,"mentionText":"Bob","mentioned":{"user":{"id":"aad-bob","displayName":"Bob","userIdentityType":"aadUser"}}},
                    {"id":1,"mentionText":"Bob","mentioned":{"user":{"id":"aad-bob","displayName":"Bob","userIdentityType":"aadUser"}}}
                ]
            }]}`))
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	st := testutil.NewTestStore(t)
	c := NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited)
	imp := NewImporter(st, c)

	sum, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com", IncludeChannels: false})
	require.NoError(err)
	assert.EqualValues(0, sum.Errors, "no errors expected")

	var msgID int64
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind(`SELECT id FROM messages WHERE source_message_id = ?`),
		chatSourceMessageID("19:chat1@thread.v2", "msg1"),
	).Scan(&msgID))

	var mentionCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
        SELECT COUNT(*) FROM message_recipients mr
        JOIN participants p ON p.id = mr.participant_id
        WHERE mr.message_id = ? AND mr.recipient_type = 'mention' AND p.email_address = 'bob@x.com'
    `), msgID).Scan(&mentionCount))
	assert.Equal(1, mentionCount, "duplicate @mention should produce exactly one mention row")
}

// graphMembersJSON renders a Graph member collection of the given size.
func graphMembersJSON(size int) string {
	members := make([]string, 0, size)
	for i := 1; i <= size; i++ {
		members = append(members, fmt.Sprintf(
			`{"id":"mem%d","userId":"aad-user%d","email":"user%d@example.com","displayName":"User %d"}`,
			i, i, i, i))
	}
	return `{"value":[` + strings.Join(members, ",") + `]}`
}

// chatRosterGraph is a fake Graph server for one group chat whose single
// message carries inline hosted content. The test controls the roster it
// serves: rosterFails makes the members call fail, and rosterSize sets how
// many members a successful call reports.
type chatRosterGraph struct {
	rosterFails   bool
	rosterSize    int
	hostedFetches int
	url           string
}

const rosterChatID = "19:media@thread.v2"

func newChatRosterGraph(t *testing.T, rosterSize int) *chatRosterGraph {
	t.Helper()

	g := &chatRosterGraph{rosterSize: rosterSize}
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		switch {
		case strings.Contains(r.URL.Path, "/hostedContents/") && strings.HasSuffix(r.URL.Path, "/$value"):
			g.hostedFetches++
			w.Header().Set("Content-Type", "image/png")
			_, _ = w.Write([]byte("PNGDATA"))
		case strings.HasSuffix(r.URL.Path, "/members"):
			if g.rosterFails {
				w.Header().Set("Retry-After", "0")
				http.Error(w, "members unavailable", http.StatusInternalServerError)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(graphMembersJSON(g.rosterSize)))
		case r.URL.Path == "/me/chats":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"value":[{"id":"` + rosterChatID + `","chatType":"group","topic":"Media"}]}`))
		case strings.Contains(r.URL.Path, "/messages"):
			w.Header().Set("Content-Type", "application/json")
			body := `<div><img src="` + g.url + `/chats/` + rosterChatID + `/messages/m1/hostedContents/1/$value"></div>`
			_, _ = w.Write([]byte(`{"value":[{"id":"m1","createdDateTime":"2025-01-01T00:00:00Z",` +
				`"lastModifiedDateTime":"2025-01-01T00:00:00Z","body":{"contentType":"html","content":` +
				jsonString(t, body) + `}}]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	g.url = srv.URL
	t.Cleanup(srv.Close)
	return g
}

// chatMediaState returns the archived download outcome of the fixture chat
// message's inline hosted content.
func chatMediaState(t *testing.T, st *store.Store) (state, reason string) {
	t.Helper()

	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COALESCE(a.attachment_state, ''), COALESCE(a.attachment_skip_reason, '')
		FROM attachments a JOIN messages m ON m.id = a.message_id
		WHERE m.source_message_id = ?
	`), chatSourceMessageID(rosterChatID, "m1")).Scan(&state, &reason))
	return state, reason
}

// chatMembershipRecord returns the roster the fixture chat's provider metadata
// records: the exact member count, and whether the roster is marked unreadable.
func chatMembershipRecord(t *testing.T, st *store.Store) (count int, unknown bool) {
	t.Helper()

	var metadata string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COALESCE(CAST(metadata AS TEXT), '') FROM conversations
		WHERE source_conversation_id = ?
	`), rosterChatID).Scan(&metadata))
	if metadata == "" {
		return 0, false
	}
	var record struct {
		MemberCount        int  `json:"member_count"`
		MemberCountUnknown bool `json:"member_count_unknown"`
	}
	require.NoError(t, json.Unmarshal([]byte(metadata), &record))
	return record.MemberCount, record.MemberCountUnknown
}

// TestChatMediaPolicyFailsClosedOnUnreadableRoster covers a chat whose member
// listing fails: the participant threshold cannot be evaluated, so media must
// not be downloaded as if the chat were small — and the failure must be
// archived, since a backfill reads the archive rather than the run's memory.
// Both backfill modes must still reach the message: the archived unknown
// roster decides the download, not whether the message is worth revisiting.
func TestChatMediaPolicyFailsClosedOnUnreadableRoster(t *testing.T) {
	for _, tc := range []struct {
		name           string
		onlyIncomplete bool
	}{
		{name: "full backfill"},
		{name: "incomplete-only backfill", onlyIncomplete: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)

			graph := newChatRosterGraph(t, 3)
			graph.rosterFails = true
			st := testutil.NewTestStore(t)
			attachmentsDir := t.TempDir()
			policy := attachmentpolicy.Policy{
				Scope: attachmentpolicy.ScopeAll, MaxParticipants: 5, MaxBytes: 100 << 20,
			}

			imp := NewImporter(st, NewClient(graph.url,
				func(context.Context) (string, error) { return "t", nil }, 50))
			sum, err := imp.Import(t.Context(), ImportOptions{
				Email: "me@example.com", AttachmentsDir: attachmentsDir, MediaPolicy: policy,
			})
			require.NoError(err)
			require.EqualValues(1, sum.Errors, "the unreadable roster is counted once")
			assert.Zero(graph.hostedFetches,
				"an unreadable roster must not read as a chat under the limit")

			state, reason := chatMediaState(t, st)
			assert.Equal(string(attachmentpolicy.StateSkipped), state)
			assert.Equal(string(attachmentpolicy.SkipParticipantThreshold), reason)
			count, unknown := chatMembershipRecord(t, st)
			assert.True(unknown, "an unreadable roster must be archived, not left absent")
			assert.Zero(count)

			// The backfill re-resolves what the sync could not read, and
			// archives the count purge and later runs evaluate.
			graph.rosterFails = false
			backfill, err := imp.BackfillInlineMedia(t.Context(), ImportOptions{
				Email: "me@example.com", AttachmentsDir: attachmentsDir,
				MediaPolicy: policy, OnlyIncomplete: tc.onlyIncomplete,
			})
			require.NoError(err)
			assert.EqualValues(1, backfill.InlineImagesCopied)
			assert.Zero(backfill.Errors)

			state, reason = chatMediaState(t, st)
			assert.Equal(string(attachmentpolicy.StateStored), state)
			assert.Empty(reason)
			count, unknown = chatMembershipRecord(t, st)
			assert.Equal(3, count)
			assert.False(unknown)
		})
	}
}

// TestChatMediaPolicyReresolvesRosterAfterLaterOutage covers a roster that
// was read once and then could not be read again. The archived count is kept
// for reference, but the roster is unresolved: the backfill must re-resolve it
// rather than trust the stale count, stay closed while the read keeps failing,
// and release the media once a read succeeds and shows the chat under the
// limit — without waiting for another sync to notice the shrink.
func TestChatMediaPolicyReresolvesRosterAfterLaterOutage(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	graph := newChatRosterGraph(t, 6)
	st := testutil.NewTestStore(t)
	attachmentsDir := t.TempDir()
	policy := attachmentpolicy.Policy{
		Scope: attachmentpolicy.ScopeAll, MaxParticipants: 4, MaxBytes: 100 << 20,
	}
	opts := ImportOptions{
		Email: "me@example.com", AttachmentsDir: attachmentsDir, MediaPolicy: policy,
	}
	imp := NewImporter(st, NewClient(graph.url, func(context.Context) (string, error) { return "t", nil }, unlimited))

	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	require.Zero(graph.hostedFetches)
	count, unknown := chatMembershipRecord(t, st)
	require.Equal(6, count)
	require.False(unknown)

	graph.rosterFails = true
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.EqualValues(1, sum.Errors, "the unreadable roster is counted once")
	count, unknown = chatMembershipRecord(t, st)
	assert.Equal(6, count, "the count read earlier stays for reference")
	assert.True(unknown, "a later failed read must be archived, not hidden behind the earlier count")

	// While the roster stays unreadable the backfill re-resolves it, fails
	// closed again, and downloads nothing.
	backfill, err := imp.BackfillInlineMedia(t.Context(), opts)
	require.NoError(err)
	assert.Zero(backfill.InlineImagesCopied)
	assert.Zero(graph.hostedFetches, "a stale count must not admit media while the roster is unresolved")
	state, reason := chatMediaState(t, st)
	assert.Equal(string(attachmentpolicy.StateSkipped), state)
	assert.Equal(string(attachmentpolicy.SkipParticipantThreshold), reason)
	count, unknown = chatMembershipRecord(t, st)
	assert.Equal(6, count)
	assert.True(unknown)

	// A readable roster resolves it, and the shrunken chat's media is released.
	graph.rosterFails = false
	graph.rosterSize = 3
	backfill, err = imp.BackfillInlineMedia(t.Context(), opts)
	require.NoError(err)
	assert.EqualValues(1, backfill.InlineImagesCopied)
	assert.Zero(backfill.Errors)
	state, reason = chatMediaState(t, st)
	assert.Equal(string(attachmentpolicy.StateStored), state)
	assert.Empty(reason)
	count, unknown = chatMembershipRecord(t, st)
	assert.Equal(3, count)
	assert.False(unknown)
}

// TestChatMediaPolicyFollowsRosterShrink pins the direction the archived
// membership must be able to move. Participant rows only ever accumulate, so a
// conversation whose roster drops below the threshold would stay excluded from
// media forever if policy kept reading them.
func TestChatMediaPolicyFollowsRosterShrink(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	graph := newChatRosterGraph(t, 6)
	st := testutil.NewTestStore(t)
	attachmentsDir := t.TempDir()
	policy := attachmentpolicy.Policy{
		Scope: attachmentpolicy.ScopeAll, MaxParticipants: 4, MaxBytes: 100 << 20,
	}
	opts := ImportOptions{
		Email: "me@example.com", AttachmentsDir: attachmentsDir, MediaPolicy: policy,
	}

	imp := NewImporter(st, NewClient(graph.url, func(context.Context) (string, error) { return "t", nil }, unlimited))
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	require.Zero(graph.hostedFetches)
	state, reason := chatMediaState(t, st)
	require.Equal(string(attachmentpolicy.StateSkipped), state)
	require.Equal(string(attachmentpolicy.SkipParticipantThreshold), reason)
	count, _ := chatMembershipRecord(t, st)
	require.Equal(6, count)

	graph.rosterSize = 2
	_, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.Equal(1, graph.hostedFetches)
	state, reason = chatMediaState(t, st)
	assert.Equal(string(attachmentpolicy.StateStored), state)
	assert.Empty(reason)

	count, unknown := chatMembershipRecord(t, st)
	assert.Equal(2, count, "the archived roster must follow the chat's current membership")
	assert.False(unknown)
	var accumulatedParticipants int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COALESCE(participant_count, 0) FROM conversations WHERE source_conversation_id = ?
	`), rosterChatID).Scan(&accumulatedParticipants))
	assert.Equal(6, accumulatedParticipants, "the participant rows keep every member ever seen")

	messageID := messageIDBySourceMessageID(t, st, chatSourceMessageID(rosterChatID, "m1"))
	conversation, err := st.AttachmentConversation(messageID)
	require.NoError(err)
	assert.Equal(2, conversation.ParticipantCount,
		"purge and backfill evaluate the roster, not the accumulated rows")
}

// messageIDBySourceMessageID resolves an archived message's internal ID.
func messageIDBySourceMessageID(t *testing.T, st *store.Store, sourceMessageID string) int64 {
	t.Helper()

	var messageID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT id FROM messages WHERE source_message_id = ?`), sourceMessageID).Scan(&messageID))
	return messageID
}

// A message can share the exact lastModifiedDateTime of the stored cursor.
// Graph only supports an exclusive "gt" filter on that property and its
// timestamps are millisecond-resolution, so without a backwards overlap such a
// message would be filtered out on every subsequent sync and lost permanently.
//
// Unlike a mock that merely echoes $filter back, this server applies the
// filter, so the test fails if the overlap is removed.
func TestChatSyncRecoversMessageSharingCursorTimestamp(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	const tieTS = "2026-01-01T00:00:00.123Z"
	tie, err := time.Parse(time.RFC3339Nano, tieTS)
	require.NoError(err)

	var secondSync atomic.Bool
	var filters graphFilterFake

	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"19:tie@thread.v2","chatType":"oneOnOne","topic":"Tie"}]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.Contains(r.URL.Path, "/messages"):
			// m2 lands after the first sync, sharing m1's exact timestamp.
			ids := []string{"tm1"}
			if secondSync.Load() {
				ids = append(ids, "tm2")
			}
			cutoff, ok := filters.cutoff(w, r.URL.Query().Get("$filter"))
			if !ok {
				return
			}
			var out []string
			if cutoff == nil || tie.After(*cutoff) { // exactly what Graph does for "gt"
				for _, id := range ids {
					out = append(out, `{"id":"`+id+`","createdDateTime":"`+tieTS+
						`","lastModifiedDateTime":"`+tieTS+
						`","body":{"contentType":"text","content":"`+id+`"}}`)
				}
			}
			_, _ = w.Write([]byte(`{"value":[` + strings.Join(out, ",") + `]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	st := testutil.NewTestStore(t)
	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	opts := ImportOptions{Email: "me@example.com", IncludeChannels: false}

	sum, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	require.EqualValues(1, sum.MessagesAdded, "first sync stores tm1")

	// The cursor is now exactly tieTS, the timestamp tm2 also carries.
	secondSync.Store(true)
	sum, err = imp.Import(t.Context(), opts)
	require.NoError(err)
	assert.EqualValues(2, sum.MessagesProcessed, "second sync re-reads tm1 and recovers tm2")
	assert.EqualValues(1, sum.MessagesAdded,
		"only tm2 is new; the re-read of tm1 must not be counted as added")

	filters.check(t)

	var got []string
	rows, err := st.DB().QueryContext(t.Context(), `SELECT source_message_id FROM messages WHERE message_type='teams' ORDER BY source_message_id`)
	require.NoError(err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		require.NoError(rows.Scan(&id))
		got = append(got, id)
	}
	require.NoError(rows.Err())
	assert.Len(got, 2, "both messages persisted, no duplicate from the overlap re-read")
}

// graphFilterFake applies a Graph `$filter` inside a test double the way the
// service does. A filter Graph would reject is answered 400 and recorded for
// the test body to assert on rather than failed on the spot: a require inside
// an HTTP handler aborts the server goroutine, not the test.
type graphFilterFake struct {
	mu  sync.Mutex
	err error
}

// cutoff extracts the timestamp from a "lastModifiedDateTime gt <ts>" filter,
// returning a nil cutoff when there is no filter. It rejects any other operator
// the way Graph does. The bool reports whether the handler should carry on.
func (g *graphFilterFake) cutoff(w http.ResponseWriter, filter string) (*time.Time, bool) {
	if filter == "" {
		return nil, true
	}
	const prefix = "lastModifiedDateTime gt "
	if !strings.HasPrefix(filter, prefix) {
		g.reject(w, fmt.Errorf("graph rejects any operator but gt/lt on lastModifiedDateTime; got %q", filter))
		return nil, false
	}
	ts, err := time.Parse(time.RFC3339Nano, strings.TrimPrefix(filter, prefix))
	if err != nil {
		g.reject(w, fmt.Errorf("malformed $filter timestamp in %q: %w", filter, err))
		return nil, false
	}
	return &ts, true
}

// reject records the first bad filter and answers the way Graph would.
func (g *graphFilterFake) reject(w http.ResponseWriter, err error) {
	g.mu.Lock()
	if g.err == nil {
		g.err = err
	}
	g.mu.Unlock()
	http.Error(w, err.Error(), http.StatusBadRequest)
}

// check fails the test if the fake ever saw a filter Graph would have rejected.
func (g *graphFilterFake) check(t *testing.T) {
	t.Helper()
	g.mu.Lock()
	defer g.mu.Unlock()
	require.NoError(t, g.err)
}

// roborev raised that the overlap is fetched under opts.Limit, so preexisting
// boundary messages can exhaust the cap before a newly arrived tied message is
// returned. That is real, but it is not data loss: a truncated read never
// advances the cursor (see the truncated check in syncChats), so the tie stays
// in range and any unlimited run recovers it.
//
// Tied messages have no deterministic secondary ordering, so the fake returns
// them in a fixed order to make the truncation deterministic; the assertions
// below do not depend on which tied message the cap happens to admit.
func TestLimitedChatSyncDoesNotStrandTiedMessages(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	const tieTS = "2026-01-01T00:00:00.123Z"
	const chatID = "19:tielimit@thread.v2"
	tie, err := time.Parse(time.RFC3339Nano, tieTS)
	require.NoError(err)

	var lateArrived atomic.Bool
	var filters graphFilterFake

	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"` + chatID + `","chatType":"oneOnOne","topic":"TieLimit"}]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.Contains(r.URL.Path, "/messages"):
			ids := []string{"ta1", "ta2"}
			if lateArrived.Load() {
				ids = append(ids, "tlate")
			}
			cutoff, ok := filters.cutoff(w, r.URL.Query().Get("$filter"))
			if !ok {
				return
			}
			var out []string
			if cutoff == nil || tie.After(*cutoff) {
				for _, id := range ids {
					out = append(out, `{"id":"`+id+`","createdDateTime":"`+tieTS+
						`","lastModifiedDateTime":"`+tieTS+
						`","body":{"contentType":"text","content":"`+id+`"}}`)
				}
			}
			_, _ = w.Write([]byte(`{"value":[` + strings.Join(out, ",") + `]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	st := testutil.NewTestStore(t)
	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	base := ImportOptions{Email: "me@example.com", IncludeChannels: false}

	_, err = imp.Import(t.Context(), base)
	require.NoError(err)
	require.Equal(2, teamsMessageCount(t, st), "first sync archives both tied messages")

	// A third message arrives sharing the cursor timestamp; the cap is smaller
	// than the number of tied messages now in range.
	lateArrived.Store(true)
	limited := base
	limited.Limit = 1
	for i := range 3 {
		_, lerr := imp.Import(t.Context(), limited)
		require.NoErrorf(lerr, "limited sync %d", i)
	}

	// Guard against the test going vacuous: the cap must actually be deferring
	// the late message, otherwise the assertions below prove nothing.
	require.Equal(2, teamsMessageCount(t, st),
		"the cap should still be deferring the late tied message at this point")

	// That deferral is fine. What must hold is that the cursor did not move
	// past the deferred message.
	cursor := chatCursorAfterLastSync(t, st, chatID)
	require.NotEmpty(cursor, "cursor exists after the unlimited first sync")
	parsed, perr := time.Parse(time.RFC3339Nano, cursor)
	require.NoError(perr)
	assert.False(parsed.After(tie),
		"a capped run must not advance the cursor past the tied timestamp (cursor=%s)", cursor)

	// Therefore an unlimited run still recovers it: nothing was lost.
	_, err = imp.Import(t.Context(), base)
	require.NoError(err)
	assert.Equal(3, teamsMessageCount(t, st),
		"an unlimited sync recovers the late tied message the cap had deferred")

	filters.check(t)
}

func teamsMessageCount(t *testing.T, st *store.Store) int {
	t.Helper()
	var n int
	require.NoError(t, st.DB().QueryRowContext(
		t.Context(),
		`SELECT COUNT(*) FROM messages WHERE message_type='teams'`).Scan(&n))
	return n
}

func chatCursorAfterLastSync(t *testing.T, st *store.Store, chatID string) string {
	t.Helper()
	src, err := st.GetOrCreateSource("teams", "me@example.com")
	require.NoError(t, err)
	run, err := st.GetLastSuccessfulSync(src.ID)
	require.NoError(t, err)
	require.True(t, run.CursorAfter.Valid)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(t, err)
	return state.ChatCursor(chatID)
}

// The Teams self chat is not listed by /me/chats and rejects a members read,
// but its messages endpoint works. Its messages belong in the archive, and its
// roster is the signed-in user rather than an unreadable one.
func TestSyncImportsSelfChat(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	var memberCalls atomic.Int32
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[]}`))
		case r.URL.Path == "/me/joinedTeams":
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.Contains(r.URL.Path, "48:notes") && strings.HasSuffix(r.URL.Path, "/members"):
			// Graph: "Call made for a thread which is not a ChatThread".
			memberCalls.Add(1)
			http.Error(w, `{"error":{"code":"BadRequest"}}`, http.StatusBadRequest)
		case strings.Contains(r.URL.Path, "48:notes") && strings.HasSuffix(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"value":[
				{"id":"s1","createdDateTime":"2026-01-03T00:00:00Z","lastModifiedDateTime":"2026-01-03T00:00:00Z","messageType":"systemEventMessage","from":null,"body":{"contentType":"html","content":"<systemEventMessage/>"}},
				{"id":"n1","createdDateTime":"2026-01-02T00:00:00Z","lastModifiedDateTime":"2026-01-02T00:00:00Z","messageType":"message","from":{"user":{"id":"user-0","displayName":"Me","userIdentityType":"aadUser"}},"body":{"contentType":"text","content":"note to self"}}
			]}`))
		case r.URL.Path == "/users/user-0":
			http.Error(w, "directory lookup denied", http.StatusForbidden)
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	st := testutil.NewTestStore(t)

	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	sum, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com", IncludeChannels: false})
	require.NoError(err)

	assert.EqualValues(2, sum.MessagesAdded)
	assert.EqualValues(0, sum.Errors)
	assert.EqualValues(0, memberCalls.Load())

	src, err := st.GetOrCreateSource("teams", "me@example.com")
	require.NoError(err)
	titles, err := st.ConversationTitlesBatchContext(t.Context(), src.ID, []string{SelfChatID})
	require.NoError(err)
	assert.Equal("Notes to self", titles[SelfChatID])
	sourceMessageID := chatSourceMessageID(SelfChatID, "n1")
	msgs, err := st.MessageExistsBatch(src.ID, []string{sourceMessageID})
	require.NoError(err)
	assert.Len(msgs, 1)

	// The account email identifies the sender even when directory lookups fail.
	// The roster must cache that participant under the probed user object ID.
	name, err := msginspect.DisplayName(st, sourceMessageID, "from", "me@example.com")
	require.NoError(err)
	assert.Equal("Me", name)

	// A self chat has no "to" rows: they are every member except the sender,
	// and here the only member is the sender. Pinned so a future roster change
	// cannot start addressing these messages to their own author.
	to, err := msginspect.RecipientCount(st, sourceMessageID, "to")
	require.NoError(err)
	assert.Equal(0, to)
}

func TestSelfChatWithoutUserKeepsRosterUnresolved(t *testing.T) {
	for _, tt := range []struct {
		name        string
		firstPage   string
		nextPage    string
		messageID   string
		wantErrors  int
		roster      bool
		pageStatus  int
		membersKind string
	}{
		{name: "no user", firstPage: `{"value":[{"id":"s1","createdDateTime":"2026-01-03T00:00:00Z","lastModifiedDateTime":"2026-01-03T00:00:00Z","messageType":"systemEventMessage","from":null,"body":{"contentType":"html","content":"<systemEventMessage/>"}}]}`, messageID: "s1", wantErrors: 1},
		{name: "user on continuation", firstPage: `{"value":[{"id":"s1","createdDateTime":"2026-01-03T00:00:00Z","lastModifiedDateTime":"2026-01-03T00:00:00Z","messageType":"systemEventMessage","from":null,"body":{"contentType":"html","content":"<systemEventMessage/>"}}],"@odata.nextLink":%q}`, nextPage: `{"value":[{"id":"n1","createdDateTime":"2026-01-02T00:00:00Z","lastModifiedDateTime":"2026-01-02T00:00:00Z","messageType":"message","from":{"user":{"id":"u-me","displayName":"Me"}},"body":{"contentType":"text","content":"note"}}]}`, messageID: "n1", roster: true},
		{name: "empty page then refusal", firstPage: `{"value":[],"@odata.nextLink":%q}`, wantErrors: 2},
		{name: "roster page refused", firstPage: `{"value":[{"id":"s1","createdDateTime":"2026-01-03T00:00:00Z","lastModifiedDateTime":"2026-01-03T00:00:00Z","messageType":"systemEventMessage","body":{"contentType":"text","content":"event"}}],"@odata.nextLink":%q}`, messageID: "s1", wantErrors: 2, pageStatus: http.StatusForbidden, membersKind: "teams_chat_forbidden"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			var srv *httptest.Server
			srv = httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case "/me/chats":
					_, _ = fmt.Fprint(w, `{"value":[]}`)
				case "/me/chats/48:notes/messages":
					if strings.Contains(tt.firstPage, "%q") {
						_, _ = fmt.Fprintf(w, tt.firstPage, srv.URL+"/page2")
					} else {
						_, _ = fmt.Fprint(w, tt.firstPage)
					}
				case "/page2":
					if tt.pageStatus != 0 {
						http.Error(w, "refused", tt.pageStatus)
					} else if tt.nextPage == "" {
						http.NotFound(w, r)
					} else {
						_, _ = fmt.Fprint(w, tt.nextPage)
					}
				default:
					http.NotFound(w, r)
				}
			}))
			t.Cleanup(srv.Close)
			st := testutil.NewTestStore(t)
			imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
			var progress []string
			sum, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com", Progress: func(s string) { progress = append(progress, s) }})
			require.NoError(t, err)
			assert.EqualValues(t, tt.wantErrors, sum.Errors)
			if tt.membersKind != "" {
				run, err := st.GetLastSuccessfulSync(sum.SourceID)
				require.NoError(t, err)
				items, err := st.ListSyncRunItemsContext(t.Context(), run.ID, store.SyncRunItemStatusError, 10)
				require.NoError(t, err)
				byPhase := make(map[string]store.SyncRunItem)
				for _, item := range items {
					byPhase[item.Phase] = item
				}
				members, ok := byPhase["members"]
				require.True(t, ok)
				assert.Equal(t, tt.membersKind, members.ErrorKind)
			}
			if tt.messageID == "" {
				assert.Contains(t, strings.Join(progress, "\n"), SelfChatID)
				return
			}
			ref, err := st.MessageExistsBatch(sum.SourceID, []string{chatSourceMessageID(SelfChatID, tt.messageID)})
			require.NoError(t, err)
			messageID, ok := ref[chatSourceMessageID(SelfChatID, tt.messageID)]
			require.True(t, ok)
			membership, err := st.AttachmentConversationMembership(messageID)
			require.NoError(t, err)
			assert.Equal(t, tt.roster, membership.RosterArchived)
			if !tt.roster {
				run, err := st.GetLastSuccessfulSync(sum.SourceID)
				require.NoError(t, err)
				state, err := LoadSyncState(run.CursorAfter.String)
				require.NoError(t, err)
				assert.Empty(t, state.ChatCursor(SelfChatID), "retry messages after the roster resolves")
			}
		})
	}
}

func TestRefusedChatsNamedInSources(t *testing.T) {
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		switch r.URL.Path {
		case "/me/chats":
			_, _ = fmt.Fprint(w, `{"value":[{"id":"chat-a","chatType":"group","topic":"Project"},{"id":"chat-b","chatType":"group"},{"id":"meeting-a","chatType":"meeting"}]}`)
		case "/chats/chat-a/members", "/chats/chat-b/members":
			_, _ = fmt.Fprint(w, `{"value":[{"id":"member-me","userId":"user-me","email":"me@example.com","displayName":"Me"}]}`)
		case "/chats/meeting-a/members":
			w.WriteHeader(http.StatusForbidden)
		case "/me/chats/meeting-a/messages":
			w.WriteHeader(http.StatusUnauthorized)
		case "/me/chats/chat-a/messages":
			http.Error(w, "forbidden", http.StatusForbidden)
		case "/me/chats/chat-b/messages":
			w.Header().Set("Retry-After", "0")
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	var progress []string
	sum, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com", Progress: func(s string) { progress = append(progress, s) }})
	require.NoError(t, err)
	assert.EqualValues(t, 4, sum.Errors)
	run, err := st.GetLastSuccessfulSync(sum.SourceID)
	require.NoError(t, err)
	items, err := st.ListSyncRunItemsContext(t.Context(), run.ID, store.SyncRunItemStatusError, 10)
	require.NoError(t, err)
	require.Len(t, items, 4)
	byID := make(map[string]store.SyncRunItem)
	meetingByPhase := make(map[string]store.SyncRunItem)
	for _, item := range items {
		byID[item.SourceMessageID] = item
		if item.SourceMessageID == "meeting-a" {
			meetingByPhase[item.Phase] = item
			assert.Contains(t, item.ErrorMessage, "meeting meeting-a:")
		}
		assert.Contains(t, strings.Join(progress, "\n"), item.ErrorMessage)
	}
	assert.Equal(t, "teams_chat_forbidden", byID["chat-a"].ErrorKind)
	assert.Contains(t, byID["chat-a"].ErrorMessage, "Project: MsgVault isn't allowed")
	assert.Equal(t, "teams_chat_read_error", byID["chat-b"].ErrorKind)
	assert.Contains(t, byID["chat-b"].ErrorMessage, "group chat chat-b: couldn't read this chat. The next sync retries it.")
	members, ok := meetingByPhase["members"]
	require.True(t, ok)
	assert.Equal(t, "teams_chat_forbidden", members.ErrorKind)
	assert.Contains(t, members.ErrorMessage, "msgvault add-teams me@example.com")
	assert.Contains(t, members.ErrorMessage, "this chat's member list")
	fetch, ok := meetingByPhase["fetch"]
	require.True(t, ok)
	assert.Equal(t, "teams_chat_unauthorized", fetch.ErrorKind)
}

func TestSelfChatProbeFailureReporting(t *testing.T) {
	for _, tt := range []struct {
		name       string
		status     int
		body       string
		wantErrors int
		noChats    bool
		checkLabel bool
	}{
		{name: "absent", status: http.StatusNotFound},
		{name: "empty", status: http.StatusOK, body: `{"value":[]}`},
		{name: "service failure", status: http.StatusServiceUnavailable, wantErrors: 1, checkLabel: true},
		{name: "unauthorized", status: http.StatusUnauthorized, wantErrors: 1},
		{name: "forbidden", status: http.StatusForbidden, wantErrors: 1},
		{name: "bad request", status: http.StatusBadRequest, wantErrors: 1},
		{name: "invalid response", status: http.StatusOK, body: `{`, wantErrors: 1},
		{name: "forbidden without chats", status: http.StatusForbidden, wantErrors: 1, noChats: true},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				switch r.URL.Path {
				case "/me/chats":
					if tt.noChats {
						_, _ = w.Write([]byte(`{"value":[]}`))
						return
					}
					_, _ = w.Write([]byte(`{"value":[{"id":"chat-1","chatType":"oneOnOne"}]}`))
				case "/me/chats/48:notes/messages":
					w.Header().Set("Retry-After", "0")
					w.WriteHeader(tt.status)
					_, _ = w.Write([]byte(tt.body))
				case "/chats/chat-1/members", "/me/chats/chat-1/messages":
					_, _ = w.Write([]byte(`{"value":[]}`))
				default:
					http.NotFound(w, r)
				}
			}))
			defer srv.Close()
			st := testutil.NewTestStore(t)
			imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
			sum, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com"})
			require.NoError(err)
			assert.EqualValues(tt.wantErrors, sum.Errors)
			if tt.noChats {
				assert.Zero(sum.ChatsProcessed)
			} else {
				assert.EqualValues(1, sum.ChatsProcessed, "ordinary chats must still sync")
			}
			run, err := st.GetLastSuccessfulSync(sum.SourceID)
			require.NoError(err)
			assert.EqualValues(tt.wantErrors, run.ErrorsCount, "sync history must retain probe errors")
			items, err := st.ListSyncRunItemsContext(t.Context(), run.ID, store.SyncRunItemStatusError, 10)
			require.NoError(err)
			require.Len(items, tt.wantErrors)
			if tt.checkLabel {
				assert.Contains(items[0].ErrorMessage, "direct chat 48:notes")
			}
		})
	}
}

func TestSelfChatProbeTokenRefreshInvalidGrant(t *testing.T) {
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		_, _ = fmt.Fprint(w, `{"value":[]}`)
	}))
	t.Cleanup(srv.Close)
	calls := 0
	imp := NewImporter(testutil.NewTestStore(t), NewClient(srv.URL, func(context.Context) (string, error) {
		calls++
		if calls > 2 {
			return "", fmt.Errorf("refresh: %w", &oauth2.RetrieveError{ErrorCode: "invalid_grant"})
		}
		return "t", nil
	}, 1000))
	sum, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com"})
	require.NoError(t, err)
	run, err := imp.store.GetLastSuccessfulSync(sum.SourceID)
	require.NoError(t, err)
	items, err := imp.store.ListSyncRunItemsContext(t.Context(), run.ID, store.SyncRunItemStatusError, 10)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "teams_chat_unauthorized", items[0].ErrorKind)
}

func TestSelfChatProbeErrorSurvivesLaterSyncFailure(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/me/chats":
			_, _ = w.Write([]byte(`{"value":[]}`))
		case "/me/chats/48:notes/messages", "/me/joinedTeams":
			http.Error(w, "access denied", http.StatusForbidden)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	sum, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com", IncludeChannels: true})
	require.Error(err)
	assert.EqualValues(1, sum.Errors)
	assert.Zero(sum.ChatsProcessed)
	run, err := st.GetLatestSync(sum.SourceID)
	require.NoError(err)
	assert.Equal(store.SyncStatusFailed, run.Status)
	assert.EqualValues(1, run.ErrorsCount, "failed sync history must retain earlier probe errors")
}

func TestSelfChatProbeCancellationStopsSync(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/me/chats/48:notes/messages" {
			cancel()
		}
		_, _ = w.Write([]byte(`{"value":[]}`))
	}))
	defer srv.Close()
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	sum, err := imp.Import(ctx, ImportOptions{Email: "me@example.com"})
	require.ErrorIs(t, err, context.Canceled)
	last, err := st.GetLastSuccessfulSync(sum.SourceID)
	require.ErrorIs(t, err, store.ErrSyncRunNotFound)
	assert.Nil(t, last, "a canceled probe must not complete the sync")
}

// A cancellation that lands while channel replies are being linked must leave
// the channel's delta cursor where it was. Otherwise the checkpoint records a
// delta past messages whose reply links were never written, and the resumed
// run's delta returns nothing to relink them.
func TestChannelReplyLinkCancellationRelinksOnResume(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	serverURL := ""
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[]}`))
		case r.URL.Path == "/me/joinedTeams":
			_, _ = w.Write([]byte(`{"value":[{"id":"team1","displayName":"Acme"}]}`))
		case strings.HasSuffix(r.URL.Path, "/channels"):
			_, _ = w.Write([]byte(`{"value":[{"id":"chanA","displayName":"General"}]}`))
		case strings.HasSuffix(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"value":[{"id":"root","createdDateTime":"2025-02-01T00:00:00Z","lastModifiedDateTime":"2025-02-01T00:00:00Z","body":{"contentType":"text","content":"root"}}]}`))
		case strings.Contains(r.URL.Path, "/replies"):
			_, _ = w.Write([]byte(`{"value":[{"id":"reply","replyToId":"root","createdDateTime":"2025-02-01T00:00:01Z","lastModifiedDateTime":"2025-02-01T00:00:01Z","body":{"contentType":"text","content":"reply"},
			  "reactions":[{"reactionType":"like","createdDateTime":"2025-02-01T00:00:02Z","user":{"user":{"id":"reactor","displayName":"Reactor","userIdentityType":"aadUser"}}}]}]}`))
		case strings.HasSuffix(r.URL.Path, "/messages/delta"):
			_, _ = w.Write([]byte(`{"value":[],"@odata.deltaLink":"` + serverURL + `/teams/team1/channels/chanA/messages/delta?token=next"}`))
		case r.URL.Path == "/users/reactor":
			// The reaction on the last collected message is resolved after
			// both messages are stored and before replies are linked.
			cancel()
			http.Error(w, "404", http.StatusNotFound)
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	serverURL = srv.URL
	defer srv.Close()
	st := testutil.NewTestStore(t)
	opts := ImportOptions{Email: "me@example.com", IncludeChannels: true}

	opts.Progress = func(message string) { assert.NotContains(t, message, "link reply") }
	_, err := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited)).Import(ctx, opts)
	require.ErrorIs(err, context.Canceled)

	opts.Progress = nil
	_, err = NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited)).Import(t.Context(), opts)
	require.NoError(err)

	var replyTo, rootID sql.NullInt64
	require.NoError(st.DB().QueryRowContext(t.Context(),
		st.Rebind(`SELECT reply_to_message_id FROM messages WHERE source_message_id = ?`),
		channelSourceMessageID("team1", "chanA", "reply"),
	).Scan(&replyTo))
	require.NoError(st.DB().QueryRowContext(t.Context(),
		st.Rebind(`SELECT id FROM messages WHERE source_message_id = ?`),
		channelSourceMessageID("team1", "chanA", "root"),
	).Scan(&rootID))
	assert.Equal(sql.NullInt64{Int64: rootID.Int64, Valid: true}, replyTo)
}

// A cancellation that lands while the last collected message's reactions are
// written must leave the conversation's resume position where it was. The
// failed write is only counted as an item error, so a checkpoint past it
// would leave the resumed run nothing to re-collect.
func TestAuxiliaryWriteCancellationRewritesOnResume(t *testing.T) {
	const message = `{"id":"m1","createdDateTime":"2025-02-01T00:00:00Z","lastModifiedDateTime":"2025-02-01T00:00:00Z","body":{"contentType":"text","content":"hello"},
	  "reactions":[{"reactionType":"like","createdDateTime":"2025-02-01T00:00:02Z","user":{"user":{"id":"reactor","displayName":"Reactor","userIdentityType":"aadUser"}}}]}`
	// The resumed chat query re-reads one second before the cursor, which
	// would deliver m1 again on its own. m2 is newer by more than that, so a
	// cursor saved past the failed reaction write would leave m1 out of range.
	// Graph returns m2 first, so m1 is still the last message collected.
	chatMessages := []struct {
		modified time.Time
		json     string
	}{
		{time.Date(2025, 2, 1, 0, 0, 5, 0, time.UTC), `{"id":"m2","createdDateTime":"2025-02-01T00:00:05Z","lastModifiedDateTime":"2025-02-01T00:00:05Z","body":{"contentType":"text","content":"later"}}`},
		{time.Date(2025, 2, 1, 0, 0, 0, 0, time.UTC), message},
	}
	tests := []struct {
		name            string
		includeChannels bool
		sourceMessageID string
	}{
		{name: "chat cursor", sourceMessageID: chatSourceMessageID("19:aux@thread.v2", "m1")},
		{name: "channel delta", includeChannels: true, sourceMessageID: channelSourceMessageID("team1", "chanA", "m1")},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)

			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()

			var filters graphFilterFake
			serverURL := ""
			srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
				if selfChatAbsent(w, r) {
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/me/chats" && tt.includeChannels:
					_, _ = w.Write([]byte(`{"value":[]}`))
				case r.URL.Path == "/me/chats":
					_, _ = w.Write([]byte(`{"value":[{"id":"19:aux@thread.v2","chatType":"group","topic":"Chat"}]}`))
				case strings.HasSuffix(r.URL.Path, "/members"):
					_, _ = w.Write([]byte(`{"value":[]}`))
				case strings.HasPrefix(r.URL.Path, "/me/chats/") && strings.HasSuffix(r.URL.Path, "/messages"):
					cut, ok := filters.cutoff(w, r.URL.Query().Get("$filter"))
					if !ok {
						return
					}
					var out []string
					for _, m := range chatMessages {
						if cut == nil || m.modified.After(*cut) {
							out = append(out, m.json)
						}
					}
					_, _ = w.Write([]byte(`{"value":[` + strings.Join(out, ",") + `]}`))
				case r.URL.Path == "/me/joinedTeams":
					_, _ = w.Write([]byte(`{"value":[{"id":"team1","displayName":"Acme"}]}`))
				case strings.HasSuffix(r.URL.Path, "/channels"):
					_, _ = w.Write([]byte(`{"value":[{"id":"chanA","displayName":"General"}]}`))
				case strings.HasSuffix(r.URL.Path, "/channels/chanA/messages"):
					_, _ = w.Write([]byte(`{"value":[` + message + `]}`))
				case strings.Contains(r.URL.Path, "/replies"):
					_, _ = w.Write([]byte(`{"value":[]}`))
				case strings.HasSuffix(r.URL.Path, "/messages/delta"):
					// The stored delta returns no changes, as Graph does.
					_, _ = w.Write([]byte(`{"value":[],"@odata.deltaLink":"` + serverURL + `/teams/team1/channels/chanA/messages/delta?token=next"}`))
				case r.URL.Path == "/users/reactor":
					// The reactor is resolved after every other write of the
					// last collected message, just before its reactions.
					cancel()
					http.Error(w, "404", http.StatusNotFound)
				default:
					http.Error(w, "404", http.StatusNotFound)
				}
			}))
			serverURL = srv.URL
			defer srv.Close()
			st := testutil.NewTestStore(t)
			opts := ImportOptions{Email: "me@example.com", IncludeChannels: tt.includeChannels}

			_, firstErr := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited)).Import(ctx, opts)
			_, err := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited)).Import(t.Context(), opts)
			require.NoError(err)

			var reactions int
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
				SELECT COUNT(*) FROM reactions
				WHERE message_id = (SELECT id FROM messages WHERE source_message_id = ?)`),
				tt.sourceMessageID,
			).Scan(&reactions))
			assert.Equal(1, reactions, "the resumed run must write the reaction the canceled run missed")
			require.ErrorIs(firstErr, context.Canceled)
			filters.check(t)
		})
	}
}

func TestChatRefusedLaterPageMessageWriteFails(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_teams_message BEFORE INSERT ON messages
		BEGIN SELECT RAISE(ABORT, 'message write blocked'); END`)
	require.NoError(t, err)

	var srv *httptest.Server
	srv = httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = fmt.Fprint(w, `{"value":[{"id":"chat-a","chatType":"group"}]}`)
		case strings.HasSuffix(r.URL.Path, "/members"):
			_, _ = fmt.Fprint(w, `{"value":[{"id":"member-me","userId":"user-me","email":"me@example.com","displayName":"Me"}]}`)
		case r.URL.Path == "/page2":
			http.Error(w, "forbidden", http.StatusForbidden)
		case strings.HasSuffix(r.URL.Path, "/messages"):
			_, _ = fmt.Fprintf(w, `{"value":[{"id":"m1","createdDateTime":"2025-01-01T00:00:00Z","lastModifiedDateTime":"2025-01-01T00:00:00Z","body":{"contentType":"text","content":"first"}}],"@odata.nextLink":%q}`, srv.URL+"/page2")
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	var progress []string
	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	_, err = imp.Import(t.Context(), ImportOptions{Email: "me@example.com", Progress: func(s string) { progress = append(progress, s) }})
	require.ErrorContains(t, err, "message write blocked")
	assert.NotContains(t, strings.Join(progress, "\n"), "stopped after")
}

func TestChatRefusedLaterPageKeepsEarlierPages(t *testing.T) {
	for _, initialCursor := range []string{"", "2025-01-01T00:00:00Z"} {
		t.Run("cursor="+initialCursor, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			src, err := st.GetOrCreateSource("teams", "me@example.com")
			require.NoError(t, err)
			if initialCursor != "" {
				state := NewSyncState()
				state.SetChatCursor("chat-a", initialCursor)
				blob, err := state.Marshal()
				require.NoError(t, err)
				id, err := st.StartSync(src.ID, "teams")
				require.NoError(t, err)
				require.NoError(t, st.CompleteSync(id, blob))
			}

			var recovered atomic.Bool
			var srv *httptest.Server
			srv = httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
				if selfChatAbsent(w, r) {
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/me/chats":
					_, _ = w.Write([]byte(`{"value":[{"id":"chat-a","chatType":"group","topic":"Project"},{"id":"chat-b","chatType":"group"}]}`))
				case strings.HasSuffix(r.URL.Path, "/members"):
					_, _ = w.Write([]byte(`{"value":[]}`))
				case r.URL.Path == "/page2":
					if !recovered.Load() {
						http.Error(w, "forbidden", http.StatusForbidden)
						return
					}
					_, _ = w.Write([]byte(`{"value":[{"id":"m2","createdDateTime":"2025-02-01T00:00:00Z","lastModifiedDateTime":"2025-02-01T00:00:00Z","body":{"contentType":"text","content":"second"}}]}`))
				case strings.Contains(r.URL.Path, "/chat-a/messages"):
					filter := r.URL.Query().Get("$filter")
					if initialCursor != "" && !strings.Contains(filter, "2024-12-31") {
						_, _ = w.Write([]byte(`{"value":[]}`))
						return
					}
					_, _ = fmt.Fprintf(w, `{"value":[{"id":"m1","createdDateTime":"2025-03-01T00:00:00Z","lastModifiedDateTime":"2025-03-01T00:00:00Z","body":{"contentType":"text","content":"first"}}],"@odata.nextLink":%q}`, srv.URL+"/page2")
				case strings.Contains(r.URL.Path, "/chat-b/messages"):
					_, _ = w.Write([]byte(`{"value":[{"id":"other","createdDateTime":"2025-01-01T00:00:00Z","lastModifiedDateTime":"2025-01-01T00:00:00Z","body":{"contentType":"text","content":"other"}}]}`))
				default:
					http.Error(w, "404", http.StatusNotFound)
				}
			}))
			t.Cleanup(srv.Close)
			imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
			var progress []string
			opts := ImportOptions{Email: "me@example.com", Progress: func(s string) { progress = append(progress, s) }}
			sum, err := imp.Import(t.Context(), opts)
			require.NoError(t, err)
			assert.EqualValues(t, 1, sum.Errors)
			assert.EqualValues(t, 2, sum.MessagesAdded)
			assert.Contains(t, strings.Join(progress, "\n"), "chat 1/2: stopped after 1 message,")
			var body string
			err = st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT mb.body_text FROM message_bodies mb JOIN messages m ON m.id = mb.message_id WHERE m.source_message_id = ?`), chatSourceMessageID("chat-a", "m1")).Scan(&body)
			require.NoError(t, err)
			assert.Equal(t, "first", body)
			run, err := st.GetLastSuccessfulSync(src.ID)
			require.NoError(t, err)
			assert.EqualValues(t, 1, run.ErrorsCount)
			items, err := st.ListSyncRunItemsContext(t.Context(), run.ID, store.SyncRunItemStatusError, 10)
			require.NoError(t, err)
			require.Len(t, items, 1)
			assert.Contains(t, items[0].ErrorMessage, "Its earlier message pages were saved.")
			state, err := LoadSyncState(run.CursorAfter.String)
			require.NoError(t, err)
			assert.Equal(t, initialCursor, state.ChatCursor("chat-a"))

			recovered.Store(true)
			sum, err = imp.Import(t.Context(), opts)
			require.NoError(t, err)
			assert.Zero(t, sum.Errors)
			assert.EqualValues(t, 1, sum.MessagesAdded)
			var count int
			err = st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_message_id IN (?, ?)`), chatSourceMessageID("chat-a", "m1"), chatSourceMessageID("chat-a", "m2")).Scan(&count)
			require.NoError(t, err)
			assert.Equal(t, 2, count)
			run, err = st.GetLastSuccessfulSync(src.ID)
			require.NoError(t, err)
			state, err = LoadSyncState(run.CursorAfter.String)
			require.NoError(t, err)
			assert.Equal(t, "2025-03-01T00:00:00Z", state.ChatCursor("chat-a"))
		})
	}
}
func TestSelfChatRefusedLaterPageKeepsEarlierPage(t *testing.T) {
	st := testutil.NewTestStore(t)
	var srv *httptest.Server
	srv = httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/me/chats":
			_, _ = fmt.Fprint(w, `{"value":[{"id":"other","chatType":"group"}]}`)
		case "/chats/other/members", "/me/chats/other/messages":
			_, _ = fmt.Fprint(w, `{"value":[]}`)
		case "/me/chats/48:notes/messages":
			_, _ = fmt.Fprintf(w, `{"value":[{"id":"n1","createdDateTime":"2026-01-02T00:00:00Z","lastModifiedDateTime":"2026-01-02T00:00:00Z","from":{"user":{"id":"u-me","displayName":"Me"}},"body":{"contentType":"text","content":"note"}}],"@odata.nextLink":%q}`, srv.URL+"/page2")
		case "/page2":
			http.Error(w, "forbidden", http.StatusForbidden)
		default:
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()
	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	var progress []string
	opts := ImportOptions{Email: "me@example.com", Progress: func(s string) { progress = append(progress, s) }}
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.EqualValues(t, 1, sum.Errors)
	first, err := st.MessageExistsBatch(sum.SourceID, []string{chatSourceMessageID(SelfChatID, "n1")})
	require.NoError(t, err)
	assert.Len(t, first, 1, "first page should be archived")
	assert.Contains(t, strings.Join(progress, "\n"), SelfChatID, "error should name chat")
}

func TestGraphErrorReason(t *testing.T) {
	u := "https://graph.example.com/teams/t1/channels/c1/messages?$skiptoken=SECRET"
	for _, tc := range []struct {
		err  error
		want string
	}{
		{fmt.Errorf("graph GET %s: status 401: body secret: %w", u, msgraph.ErrUnauthorized), "graph request unauthorized"},
		{fmt.Errorf("graph GET %s: status 403: body secret: %w", u, msgraph.ErrForbidden), "graph request forbidden"},
		{fmt.Errorf("graph GET %s: status 404: body secret: %w", u, msgraph.ErrNotFound), "graph resource not found"},
		{fmt.Errorf("graph GET %s: status 410: body secret: %w", u, msgraph.ErrGone), "graph delta token expired"},
		{fmt.Errorf("graph GET %s: %w", u, msgraph.ErrTooLarge), "graph response exceeds the configured size cap"},
		{fmt.Errorf("graph GET %s: status 400: body secret: %w", u, &msgraph.StatusError{StatusCode: 400}), "graph status 400"},
		{fmt.Errorf("graph GET %s: exhausted 8 retries: %w", u, &msgraph.StatusError{StatusCode: 500}), "graph status 500"},
		{fmt.Errorf("graph GET %s: exhausted 8 retries: %w", u, &msgraph.ThrottledError{RetryAfter: 3 * time.Second}), "graph throttled the request; retry after 3s"},
		{fmt.Errorf("graph GET %s: dial tcp: refused", u), "graph request failed"},
	} {
		reason := graphErrorReason(tc.err)
		require.EqualError(t, reason, tc.want)
	}
}

func TestExpiredChannelDeltaReread(t *testing.T) {
	for _, tc := range []struct {
		name        string
		refuseReply bool
		noLink      bool
		failMark    bool
		failRoot    bool
		failPrime   bool
		deltaFail   string
		deletedRoot bool
		primeOnly   bool
		twoRoots    bool
		limit       int
		wantLink    string
		deletedIDs  []string
	}{
		{name: "complete", wantLink: "/freshA", deletedIDs: []string{"c2"}},
		{name: "refused first page", deltaFail: "first", wantLink: "/deltaA?$deltatoken=SECRET"},
		{name: "refused later page", deltaFail: "later", wantLink: "/deltaA?$deltatoken=SECRET"},
		{name: "server error", deltaFail: "server", wantLink: "/deltaA?$deltatoken=SECRET"},
		{name: "nested expiry", deltaFail: "expired", wantLink: "/freshA", deletedIDs: []string{"c2"}},
		{name: "deleted root and reply refused", refuseReply: true, deletedRoot: true, wantLink: "/deltaA", deletedIDs: []string{"c1"}},
		{name: "two replies refused", refuseReply: true, twoRoots: true, wantLink: "/deltaA"},
		{name: "deleted root and truncated by limit", limit: 1, deletedRoot: true, wantLink: "/deltaA", deletedIDs: []string{"c1"}},
		{name: "root only in prime", primeOnly: true, wantLink: "/freshA", deletedIDs: []string{"c2"}},
		{name: "root only in prime and reply refused", primeOnly: true, refuseReply: true, wantLink: "/deltaA"},
		{name: "root only in prime without link", primeOnly: true, noLink: true, wantLink: "/freshA", deletedIDs: []string{"c2"}},
		{name: "deletion write fails", failMark: true, wantLink: "/deltaA"},
		{name: "root refused", failRoot: true, wantLink: "/deltaA"},
		{name: "deleted root and prime refused", failPrime: true, deletedRoot: true, wantLink: "/deltaA", deletedIDs: []string{"c1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			stage := 0
			persistentDeltaFail := tc.deltaFail != "" && tc.deltaFail != "expired"
			var replyFailures, rereadCalls, retryCalls atomic.Int32
			serverURL := ""
			srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
				if selfChatAbsent(w, r) {
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/me/chats":
					_, _ = w.Write([]byte(`{"value":[]}`))
				case r.URL.Path == "/me/joinedTeams":
					_, _ = w.Write([]byte(`{"value":[{"id":"team1","displayName":"Team"}]}`))
				case strings.HasSuffix(r.URL.Path, "/channels"):
					_, _ = w.Write([]byte(`{"value":[{"id":"chanA","displayName":"A"},{"id":"chanB","displayName":"B"}]}`))
				case r.URL.Path == "/deltaA":
					if persistentDeltaFail {
						if stage == 1 {
							if tc.deltaFail == "server" {
								w.Header().Set("Retry-After", "0")
								http.Error(w, "server refused", http.StatusInternalServerError)
							} else if tc.deltaFail == "first" {
								http.Error(w, "delta refused", http.StatusForbidden)
							} else if r.URL.Query().Get("$skiptoken") == "PAGE2" {
								http.Error(w, "page refused", http.StatusBadRequest)
							} else {
								_, _ = fmt.Fprintf(w, `{"value":[],"@odata.nextLink":%q}`, serverURL+"/deltaA?$skiptoken=PAGE2")
							}
							return
						}
						if r.URL.Query().Get("$deltatoken") == "SECRET" {
							retryCalls.Add(1)
						}
						_, _ = w.Write([]byte(`{"value":[],"@odata.deltaLink":"` + serverURL + `/deltaA"}`))
						return
					}
					if stage == 1 && tc.deltaFail == "expired" {
						w.WriteHeader(http.StatusBadRequest)
						_, _ = w.Write([]byte(`{"error":{"code":"badRequest","innerError":{"code":"syncStateNotFound"}}}`))
						return
					}
					http.Error(w, "expired", http.StatusGone)
				case r.URL.Path == "/deltaB":
					_, _ = w.Write([]byte(`{"value":[],"@odata.deltaLink":"` + serverURL + `/deltaB"}`))
				case strings.HasSuffix(r.URL.Path, "/messages/delta"):
					if stage == 1 && tc.failPrime && strings.Contains(r.URL.Path, "chanA") {
						if r.URL.Query().Get("$skiptoken") == "SECRET_SKIP" {
							http.Error(w, "prime refused", http.StatusBadRequest)
						} else {
							_, _ = fmt.Fprintf(w, `{"value":[],"@odata.nextLink":%q}`, serverURL+"/teams/team1/channels/chanA/messages/delta?$skiptoken=SECRET_SKIP")
						}
						return
					}
					channel := "A"
					if strings.Contains(r.URL.Path, "chanB") {
						channel = "B"
					}
					link := "/delta" + channel
					if stage == 0 && channel == "A" && persistentDeltaFail {
						link += "?$deltatoken=SECRET"
					}
					if stage > 0 && channel == "A" {
						link = "/freshA"
					}
					messages := ""
					if tc.primeOnly && stage == 1 && channel == "A" {
						messages = `{"id":"c1","createdDateTime":"2025-02-01T00:00:00Z","body":{"contentType":"text","content":"one"}}`
					}
					_, _ = w.Write([]byte(`{"value":[` + messages + `],"@odata.deltaLink":"` + serverURL + link + `"}`))
				case strings.HasSuffix(r.URL.Path, "/replies"):
					if stage == 1 && strings.Contains(r.URL.Path, "chanA") {
						rereadCalls.Add(1)
					}
					if stage == 0 && tc.noLink && strings.Contains(r.URL.Path, "/c2/replies") {
						http.Error(w, "reply refused", http.StatusBadRequest)
						return
					}
					if stage == 1 && tc.refuseReply && strings.Contains(r.URL.Path, "chanA") {
						if r.URL.Query().Get("$skiptoken") == "SECRET_SKIP" {
							replyFailures.Add(1)
							http.Error(w, "reply refused", http.StatusBadRequest)
						} else {
							_, _ = fmt.Fprintf(w, `{"value":[],"@odata.nextLink":%q}`, serverURL+"/teams/team1/channels/chanA/messages/c1/replies?$skiptoken=SECRET_SKIP")
						}
						return
					}
					if strings.Contains(r.URL.Path, "/c1/replies") {
						_, _ = w.Write([]byte(`{"value":[{"id":"r1","replyToId":"c1","createdDateTime":"2025-02-01T00:00:00Z","body":{"contentType":"text","content":"reply"}}]}`))
					} else {
						_, _ = w.Write([]byte(`{"value":[]}`))
					}
				case strings.HasSuffix(r.URL.Path, "/messages"):
					if stage == 1 && strings.Contains(r.URL.Path, "chanA") {
						rereadCalls.Add(1)
					}
					if stage == 1 && tc.failRoot && strings.Contains(r.URL.Path, "chanA") {
						if r.URL.Query().Get("$skiptoken") == "SECRET_SKIP" {
							http.Error(w, "root refused", http.StatusBadRequest)
						} else {
							_, _ = fmt.Fprintf(w, `{"value":[],"@odata.nextLink":%q}`, serverURL+"/teams/team1/channels/chanA/messages?$skiptoken=SECRET_SKIP")
						}
						return
					}
					message := `{"id":"c1","createdDateTime":"2025-02-01T00:00:00Z","body":{"contentType":"text","content":"one"}}`
					if stage > 0 && tc.deletedRoot && strings.Contains(r.URL.Path, "chanA") {
						message = `{"id":"c1","deletedDateTime":"2025-02-02T00:00:00Z"}`
					}
					if strings.Contains(r.URL.Path, "chanB") {
						message = `{"id":"other","createdDateTime":"2025-02-01T00:00:00Z","body":{"contentType":"text","content":"other"}}`
					} else if stage == 0 {
						message += `,{"id":"c2","createdDateTime":"2025-02-01T00:00:00Z","body":{"contentType":"text","content":"two"}}`
					} else if stage == 1 && tc.twoRoots {
						message += `,{"id":"c3","createdDateTime":"2025-02-01T00:00:00Z","body":{"contentType":"text","content":"three"}}`
					}
					if tc.primeOnly && stage == 1 && strings.Contains(r.URL.Path, "chanA") {
						message = ""
					}
					_, _ = w.Write([]byte(`{"value":[` + message + `]}`))
				case strings.HasSuffix(r.URL.Path, "/members"):
					_, _ = w.Write([]byte(`{"value":[]}`))
				default:
					http.Error(w, "missing", http.StatusNotFound)
				}
			}))
			serverURL = srv.URL
			defer srv.Close()
			st := testutil.NewTestStore(t)
			imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
			opts := ImportOptions{Email: "me@example.com", IncludeChannels: true}
			_, err := imp.Import(t.Context(), opts)
			require.NoError(t, err)
			if tc.failMark {
				installFailingTeamsDeletionTrigger(t, st)
			}
			stage = 1
			var progress []string
			opts.Progress = func(line string) { progress = append(progress, line) }
			opts.Limit = tc.limit
			sum, err := imp.Import(t.Context(), opts)
			require.NoError(t, err)
			joinedProgress := strings.Join(progress, "\n")
			wantGraphErr := ""
			switch {
			case persistentDeltaFail:
				wantGraphErr = "channel Team / A: read delta: graph request forbidden"
				switch tc.deltaFail {
				case "later":
					wantGraphErr = "channel Team / A: read delta: graph status 400"
				case "server":
					wantGraphErr = "channel Team / A: read delta: graph request failed"
				}
				assert.Zero(t, rereadCalls.Load())
				assert.EqualValues(t, 1, sum.Errors)
				assert.EqualValues(t, 1, sum.ChannelsProcessed)
			case tc.refuseReply:
				wantGraphErr = "channel Team / A: read replies: graph status 400"
			case tc.failRoot:
				wantGraphErr = "channel Team / A: read messages: graph status 400"
			case tc.failPrime:
				wantGraphErr = "channel Team / A: prime delta: graph status 400"
			}
			secrets := []string{"SECRET_SKIP", "root refused", "reply refused", "prime refused", "SECRET", "PAGE2", "deltaA", "delta refused", "page refused", "server refused", serverURL}
			if wantGraphErr != "" {
				assert.Contains(t, joinedProgress, wantGraphErr)
				for _, secret := range secrets {
					assert.NotContains(t, joinedProgress, secret)
				}
			}
			if tc.failMark {
				assert.Contains(t, joinedProgress, "channel Team / A: reconcile messages:")
				assert.Contains(t, joinedProgress, "update blocked")
				assert.EqualValues(t, 1, sum.Errors)
				assert.EqualValues(t, 2, sum.ChannelsProcessed)
			}
			for _, item := range []struct{ channel, id string }{{"chanA", "c1"}, {"chanA", "r1"}, {"chanA", "c2"}, {"chanB", "other"}} {
				var deleted sql.NullTime
				err := st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT deleted_from_source_at FROM messages WHERE source_message_id = ?`), channelSourceMessageID("team1", item.channel, item.id)).Scan(&deleted)
				require.NoError(t, err)
				assert.Equal(t, slices.Contains(tc.deletedIDs, item.id), deleted.Valid, item.id)
			}
			src, err := st.GetOrCreateSource("teams", "me@example.com")
			require.NoError(t, err)
			run, err := st.GetLastSuccessfulSync(src.ID)
			require.NoError(t, err)
			state, err := LoadSyncState(run.CursorAfter.String)
			require.NoError(t, err)
			if tc.failRoot || tc.refuseReply || tc.failPrime || tc.failMark || persistentDeltaFail {
				items, err := st.ListSyncRunItemsContext(t.Context(), run.ID, store.SyncRunItemStatusError, 10)
				require.NoError(t, err)
				require.Len(t, items, 1)
				if tc.twoRoots {
					assert.EqualValues(t, 3, replyFailures.Load(), "the activity sample and both root reply requests must fail")
					assert.EqualValues(t, 1, sum.Errors, "multiple reply failures in one channel combine into one error")
				}
				if wantGraphErr != "" {
					assert.Equal(t, wantGraphErr, items[0].ErrorMessage)
					for _, secret := range secrets {
						assert.NotContains(t, items[0].ErrorMessage, secret)
					}
				} else {
					assert.Contains(t, items[0].ErrorMessage, "channel Team / A: reconcile messages:")
					assert.Contains(t, items[0].ErrorMessage, "update blocked")
				}
			}
			assert.Equal(t, serverURL+tc.wantLink, state.ChannelDelta("team1/chanA"))
			if persistentDeltaFail {
				stage = 2
				sum, err = imp.Import(t.Context(), opts)
				require.NoError(t, err)
				assert.EqualValues(t, 1, retryCalls.Load(), "the next sync requests the same saved place")
				assert.Zero(t, sum.Errors)
			}
			if tc.failMark {
				dropFailingTeamsUpdateTrigger(t, st)
			}
			if tc.refuseReply || tc.failMark || tc.failRoot || tc.failPrime || tc.limit > 0 {
				stage = 2
				opts.Limit = 0
				_, err = imp.Import(t.Context(), opts)
				require.NoError(t, err)
				var deleted sql.NullTime
				require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT deleted_from_source_at FROM messages WHERE source_message_id = ?`), channelSourceMessageID("team1", "chanA", "c2")).Scan(&deleted))
				assert.True(t, deleted.Valid)
				if tc.deletedRoot {
					require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT deleted_from_source_at FROM messages WHERE source_message_id = ?`), channelSourceMessageID("team1", "chanA", "c1")).Scan(&deleted))
					assert.True(t, deleted.Valid, "the explicit deletion stays deleted after the complete reread")
				}
			}
		})
	}
}

func TestExpiredChannelDeltaRereadRestoresReturnedPost(t *testing.T) {
	stage := 0
	serverURL := ""
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[]}`))
		case r.URL.Path == "/me/joinedTeams":
			_, _ = w.Write([]byte(`{"value":[{"id":"team1","displayName":"Team"}]}`))
		case strings.HasSuffix(r.URL.Path, "/channels"):
			_, _ = w.Write([]byte(`{"value":[{"id":"chanA","displayName":"A"}]}`))
		case r.URL.Path == "/deltaA":
			http.Error(w, "expired", http.StatusGone)
		case r.URL.Path == "/freshA":
			_, _ = w.Write([]byte(`{"value":[{"id":"c2","createdDateTime":"2025-02-01T00:00:00Z","body":{"contentType":"text","content":"two restored"}}],"@odata.deltaLink":"` + serverURL + `/freshA2"}`))
		case strings.HasSuffix(r.URL.Path, "/messages/delta"):
			link := "/deltaA"
			if stage > 0 {
				link = "/freshA"
			}
			_, _ = w.Write([]byte(`{"value":[],"@odata.deltaLink":"` + serverURL + link + `"}`))
		case strings.HasSuffix(r.URL.Path, "/replies"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.HasSuffix(r.URL.Path, "/messages"):
			messages := `{"id":"c1","createdDateTime":"2025-02-01T00:00:00Z","body":{"contentType":"text","content":"one"}}`
			if stage == 0 {
				messages += `,{"id":"c2","createdDateTime":"2025-02-01T00:00:00Z","body":{"contentType":"text","content":"two"}}`
			}
			_, _ = w.Write([]byte(`{"value":[` + messages + `]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		default:
			http.Error(w, "missing", http.StatusNotFound)
		}
	}))
	serverURL = srv.URL
	defer srv.Close()

	st := testutil.NewTestStore(t)
	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	opts := ImportOptions{Email: "me@example.com", IncludeChannels: true}

	// Stage 0: initial full sync ingests both c1 and c2 as live posts.
	_, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)

	c2SourceID := channelSourceMessageID("team1", "chanA", "c2")
	var c2ID int64
	var deleted sql.NullTime
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id, deleted_from_source_at FROM messages WHERE source_message_id = ?`), c2SourceID).Scan(&c2ID, &deleted))
	assert.False(t, deleted.Valid, "c2 starts live")

	// Stage 1: expired delta triggers a complete reread that omits c2, marking it deleted.
	stage = 1
	_, err = imp.Import(t.Context(), opts)
	require.NoError(t, err)

	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT deleted_from_source_at FROM messages WHERE id = ?`), c2ID).Scan(&deleted))
	assert.True(t, deleted.Valid, "c2 is marked deleted when absent from a complete reread")

	var journalBaseline int64
	if !st.IsPostgreSQL() {
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COALESCE(MAX(seq), 0) FROM cache_related_change_journal`).Scan(&journalBaseline))
	}

	// Stage 2: Teams returns c2 again on the next sync, restoring it to live.
	stage = 2
	_, err = imp.Import(t.Context(), opts)
	require.NoError(t, err)

	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT deleted_from_source_at FROM messages WHERE id = ?`), c2ID).Scan(&deleted))
	assert.False(t, deleted.Valid, "c2 is marked live again when Teams returns it")

	var bodyText sql.NullString
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT body_text FROM message_bodies WHERE message_id = ?`), c2ID).Scan(&bodyText))
	assert.Equal(t, "two restored", bodyText.String)

	if !st.IsPostgreSQL() {
		var journalEntries int
		require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM cache_related_change_journal WHERE seq > ? AND dataset = 'message_facts' AND message_id = ?`, journalBaseline, c2ID).Scan(&journalEntries))
		assert.Positive(t, journalEntries, "restoring c2 invalidates message_facts cache")
	}
}

func installFailingTeamsDeletionTrigger(t *testing.T, st *store.Store, callOnly ...bool) {
	t.Helper()
	predicate := "NEW.deleted_from_source_at IS NOT NULL"
	if len(callOnly) > 0 && callOnly[0] {
		predicate += " AND NEW.source_message_id LIKE 'call:%'"
	}
	installFailingTeamsUpdateTrigger(t, st, "deleted_from_source_at", predicate)
}

func installFailingTeamsUpdateTrigger(t *testing.T, st *store.Store, column, predicate string) {
	t.Helper()
	query := `CREATE TRIGGER fail_teams_update BEFORE UPDATE OF ` + column + ` ON messages WHEN ` + predicate + ` BEGIN SELECT RAISE(FAIL, 'update blocked'); END;`
	if st.IsPostgreSQL() {
		query = `CREATE FUNCTION fail_teams_update() RETURNS trigger AS $$ BEGIN IF ` + predicate + ` THEN RAISE EXCEPTION 'update blocked'; END IF; RETURN NEW; END; $$ LANGUAGE plpgsql; CREATE TRIGGER fail_teams_update BEFORE UPDATE OF ` + column + ` ON messages FOR EACH ROW EXECUTE FUNCTION fail_teams_update();`
	}
	_, err := st.DB().ExecContext(t.Context(), query)
	require.NoError(t, err)
}

type teamsDeletionFixture struct {
	st        *store.Store
	imp       *Importer
	opts      ImportOptions
	kind      string
	sourceID  int64
	serverURL string
	phase     atomic.Int32
	filters   graphFilterFake
}

func newTeamsDeletionFixture(t *testing.T, kind string) *teamsDeletionFixture {
	t.Helper()
	f := &teamsDeletionFixture{kind: kind}
	serverURL := ""
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			switch kind {
			case "meeting":
				_, _ = w.Write([]byte(`{"value":[{"id":"chat1","chatType":"meeting"}]}`))
			case "chat":
				_, _ = w.Write([]byte(`{"value":[{"id":"chat1","chatType":"group"}]}`))
			default:
				_, _ = w.Write([]byte(`{"value":[]}`))
			}
		case r.URL.Path == "/me/joinedTeams":
			_, _ = w.Write([]byte(`{"value":[{"id":"team1","displayName":"Team"}]}`))
		case strings.HasSuffix(r.URL.Path, "/channels"):
			_, _ = w.Write([]byte(`{"value":[{"id":"chan1","displayName":"Channel","membershipType":"standard"}]}`))
		case strings.HasSuffix(r.URL.Path, "/members"), strings.HasSuffix(r.URL.Path, "/replies"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.Contains(r.URL.Path, "/messages"), r.URL.Path == "/delta":
			if kind == "channel" && strings.HasSuffix(r.URL.Path, "/messages") {
				_, _ = w.Write([]byte(`{"value":[]}`))
				return
			}
			cutoff, ok := f.filters.cutoff(w, r.URL.Query().Get("$filter"))
			if !ok {
				return
			}
			stamp := "2025-01-01T00:00:00Z"
			deleted := ""
			if f.phase.Load() > 0 {
				stamp = "2025-01-02T00:00:00Z"
				deleted = `,"deletedDateTime":"2025-01-02T00:00:00Z"`
			}
			modified, _ := time.Parse(time.RFC3339, stamp)
			var messages []string
			// A delta token describes changes since that snapshot. Token 1
			// already includes the deletion; token 0 predates it.
			if (kind != "channel" || r.URL.Query().Get("token") != "1") && (cutoff == nil || modified.After(*cutoff)) {
				call := ""
				if kind == "meeting" && f.phase.Load() == 0 {
					call = `,"eventDetail":{"@odata.type":"#microsoft.graph.callEndedEventMessageDetail","callId":"call-1","callDuration":"PT30M"}`
				}
				messages = append(messages, `{"id":"m2","createdDateTime":"2025-01-01T00:00:00Z","lastModifiedDateTime":"`+stamp+`","body":{"contentType":"text","content":"hello"}`+deleted+call+`}`)
			}
			link := ""
			if kind == "channel" {
				link = fmt.Sprintf(`,"@odata.deltaLink":"%s/delta?token=%d"`, serverURL, f.phase.Load())
			}
			_, _ = w.Write([]byte(`{"value":[` + strings.Join(messages, ",") + `]` + link + `}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	serverURL = srv.URL
	f.serverURL = srv.URL
	t.Cleanup(srv.Close)
	f.st = testutil.NewTestStore(t)
	f.imp = NewImporter(f.st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	f.opts = ImportOptions{Email: "me@example.com", IncludeChannels: kind == "channel"}
	sum, err := f.imp.Import(t.Context(), f.opts)
	require.NoError(t, err)
	f.sourceID = sum.SourceID
	t.Cleanup(func() { f.filters.check(t) })
	return f
}

func (f *teamsDeletionFixture) position(t *testing.T) string {
	t.Helper()
	run, err := f.st.GetLastSuccessfulSync(f.sourceID)
	require.NoError(t, err)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(t, err)
	if f.kind == "chat" || f.kind == "meeting" {
		return state.ChatCursor("chat1")
	}
	return state.ChannelDelta("team1/chan1")
}

func (f *teamsDeletionFixture) messageID() string {
	if f.kind == "meeting" {
		return "call:" + escapeSourceIDPart("chat1") + ":" + escapeSourceIDPart("m2")
	}
	if f.kind == "chat" {
		return chatSourceMessageID("chat1", "m2")
	}
	return channelSourceMessageID("team1", "chan1", "m2")
}

func (f *teamsDeletionFixture) deleted(t *testing.T) bool {
	t.Helper()
	return f.deletionTime(t).Valid
}

func (f *teamsDeletionFixture) deletionTime(t *testing.T) sql.NullTime {
	t.Helper()
	var deleted sql.NullTime
	err := f.st.DB().QueryRowContext(t.Context(), f.st.Rebind(`SELECT deleted_from_source_at FROM messages WHERE source_message_id = ?`), f.messageID()).Scan(&deleted)
	require.NoError(t, err)
	return deleted
}

func dropFailingTeamsUpdateTrigger(t *testing.T, st *store.Store) {
	t.Helper()
	query := `DROP TRIGGER fail_teams_update`
	if st.IsPostgreSQL() {
		query += ` ON messages`
	}
	_, err := st.DB().ExecContext(t.Context(), query)
	require.NoError(t, err)
}

func TestTeamsRetriesFailedDeletion(t *testing.T) {
	for _, tc := range []struct {
		name string
		kind string
		full bool
	}{{"chat", "chat", false}, {"meeting", "meeting", false}, {"channel", "channel", false}, {"channel full", "channel", true}} {
		t.Run(tc.name, func(t *testing.T) {
			f := newTeamsDeletionFixture(t, tc.kind)
			initial := f.position(t)
			require.NotEmpty(t, initial)
			installFailingTeamsDeletionTrigger(t, f.st, tc.kind == "meeting")
			f.phase.Store(1)
			opts := f.opts
			opts.Full = tc.full
			sum, err := f.imp.Import(t.Context(), opts)
			require.NoError(t, err)
			assert.EqualValues(t, 1, sum.Errors)
			run, err := f.st.GetLatestSync(f.sourceID)
			require.NoError(t, err)
			items, err := f.st.ListSyncRunItems(run.ID, store.SyncRunItemStatusError, 100)
			require.NoError(t, err)
			require.Len(t, items, 1)
			assert.Equal(t, f.messageID(), items[0].SourceMessageID)
			assert.Contains(t, items[0].ErrorMessage, "update blocked")
			if tc.full {
				assert.Empty(t, f.position(t))
			} else {
				assert.Equal(t, initial, f.position(t))
			}
			assert.False(t, f.deleted(t))
			dropFailingTeamsUpdateTrigger(t, f.st)
			_, err = f.imp.Import(t.Context(), f.opts)
			require.NoError(t, err)
			assert.NotEqual(t, initial, f.position(t))
			assert.True(t, f.deleted(t))
		})
	}
}

func TestDeletionFailureReportWriteFails(t *testing.T) {
	for _, kind := range []string{"chat", "channel"} {
		t.Run(kind, func(t *testing.T) {
			f := newTeamsDeletionFixture(t, kind)
			installFailingTeamsDeletionTrigger(t, f.st)
			var query string
			if f.st.IsPostgreSQL() {
				query = `CREATE FUNCTION fail_teams_item() RETURNS trigger AS $$ BEGIN RAISE EXCEPTION 'item blocked'; END; $$ LANGUAGE plpgsql; CREATE TRIGGER fail_teams_item BEFORE INSERT ON sync_run_items FOR EACH ROW EXECUTE FUNCTION fail_teams_item()`
			} else {
				query = `CREATE TRIGGER fail_teams_item BEFORE INSERT ON sync_run_items BEGIN SELECT RAISE(ABORT, 'item blocked'); END`
			}
			_, err := f.st.DB().ExecContext(t.Context(), query)
			require.NoError(t, err)
			f.phase.Store(1)
			_, err = f.imp.Import(t.Context(), f.opts)
			require.Error(t, err)
			require.ErrorContains(t, err, f.messageID())
			require.ErrorContains(t, err, "update blocked")
			require.ErrorContains(t, err, "item blocked")
			run, err := f.st.GetLatestSync(f.sourceID)
			require.NoError(t, err)
			assert.Equal(t, store.SyncStatusFailed, run.Status)
			assert.Contains(t, run.ErrorMessage.String, f.messageID())
			assert.Contains(t, run.ErrorMessage.String, "update blocked")
			assert.Contains(t, run.ErrorMessage.String, "item blocked")
		})
	}
}

func TestTeamsRetriesDeletionAfterInterruptedFullSync(t *testing.T) {
	for _, kind := range []string{"chat", "channel"} {
		t.Run(kind, func(t *testing.T) {
			f := newTeamsDeletionFixture(t, kind)
			f.phase.Store(1)
			// A previous version advanced its cursor past the failed deletion.
			// Seed that completed run, then exercise a full sync to repair it.
			baseline := NewSyncState()
			baseline.SetChatCursor("chat1", "2025-01-02T00:00:10Z")
			baseline.SetChannelDelta("team1/chan1", f.serverURL+"/delta?token=1")
			blob, err := baseline.Marshal()
			require.NoError(t, err)
			syncID, err := f.st.StartSync(f.sourceID, "teams")
			require.NoError(t, err)
			require.NoError(t, f.st.CompleteSync(syncID, blob))
			installFailingTeamsDeletionTrigger(t, f.st)
			full := f.opts
			full.Full = true
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			full.Progress = func(message string) {
				if strings.HasPrefix(message, "chat 1/") || strings.HasPrefix(message, "channel ") {
					cancel()
				}
			}
			sum, err := f.imp.Import(ctx, full)
			require.ErrorIs(t, err, context.Canceled)
			assert.GreaterOrEqual(t, sum.Errors, int64(1))
			dropFailingTeamsUpdateTrigger(t, f.st)
			_, err = f.imp.Import(t.Context(), f.opts)
			require.NoError(t, err)
			assert.True(t, f.deleted(t), "an interrupted full sync must retry the missed deletion")
		})
	}
}

func TestFullSyncCheckpointsBeforeFetchingConversations(t *testing.T) {
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource(sourceTypeTeams, "me@example.com")
	require.NoError(t, err)
	prior := NewSyncState()
	prior.SetChatCursor("chat1", "2025-01-02T00:00:10Z")
	prior.SetChannelDelta("team1/chan1", "https://example.com/delta")
	blob, err := prior.Marshal()
	require.NoError(t, err)
	syncID, err := st.StartSync(src.ID, "teams")
	require.NoError(t, err)
	require.NoError(t, st.CompleteSync(syncID, blob))

	started := make(chan struct{})
	release := make(chan struct{})
	var startOnce sync.Once
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		startOnce.Do(func() { close(started) })
		<-release
		_, _ = w.Write([]byte(`{"value":[]}`))
	}))
	t.Cleanup(srv.Close)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() {
		_, err := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited)).Import(ctx, ImportOptions{Email: "me@example.com", Full: true})
		done <- err
	}()
	<-started
	cp, cpErr := st.GetLatestCheckpointedSync(src.ID)
	cancel()
	close(release)
	<-done
	require.NoError(t, cpErr)
	require.NotNil(t, cp)
	state, err := LoadSyncState(cp.CursorBefore.String)
	require.NoError(t, err)
	assert.Empty(t, state.ChatCursor("chat1"))
	assert.Empty(t, state.ChannelDelta("team1/chan1"))
}

func TestAdaptiveCardTextIsSearchable(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)

	paragraph := `{"id":"m1","createdDateTime":"2025-01-01T00:00:00Z","lastModifiedDateTime":"2025-01-01T00:00:00Z",
		"body":{"contentType":"html","content":"<p>Northgate pickup cancelled</p>"}}`
	card := `{"id":"m2","createdDateTime":"2025-01-01T00:00:01Z","lastModifiedDateTime":"2025-01-01T00:00:01Z",
		"body":{"contentType":"html","content":"<attachment id=\"a1\"></attachment>"},
		"attachments":[{"id":"a1","contentType":"application/vnd.microsoft.card.adaptive","content":` +
		jsonString(t, northgateCard) + `}]}`
	mixed := `{"id":"m3","createdDateTime":"2025-01-01T00:00:02Z","lastModifiedDateTime":"2025-01-01T00:00:02Z",
		"body":{"contentType":"html","content":"<p>Dock note</p><attachment id=\"a2\"></attachment>"},
		"attachments":[{"id":"a2","contentType":"application/vnd.microsoft.card.adaptive","content":` +
		jsonString(t, `{"type":"AdaptiveCard","body":[{"type":"TextBlock","text":"Bay 7 & <loading>"},`+
			`{"type":"TextBlock","text":"Forklift ready"}]}`) + `}]}`
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"19:card@thread.v2","chatType":"oneOnOne","topic":"Card"}]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.Contains(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"value":[` + paragraph + `,` + card + `,` + mixed + `]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	st := testutil.NewTestStore(t)

	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	_, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com"})
	require.NoError(err)

	body := func(id string) (int64, sql.NullString, sql.NullString) {
		var messageID int64
		var text, html sql.NullString
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT m.id, mb.body_text, mb.body_html FROM message_bodies mb JOIN messages m ON m.id = mb.message_id
			WHERE m.source_message_id = ?`), chatSourceMessageID("19:card@thread.v2", id)).Scan(&messageID, &text, &html))
		return messageID, text, html
	}

	// A card-only post stores no HTML body, so viewers show the card text.
	cardID, cardText, cardHTML := body("m2")
	assert.Equal("Northgate pickup cancelled\nDriver notified\nGate 4", cardText.String)
	assert.False(cardHTML.Valid, "placeholder-only HTML body should not be stored: %q", cardHTML.String)

	// HTML with its own content keeps it and gains the escaped card text.
	mixedID, mixedText, mixedHTML := body("m3")
	assert.Equal("Dock note\nBay 7 & <loading>\nForklift ready", mixedText.String)
	assert.Equal(`<p>Dock note</p><attachment id="a2"></attachment>`+
		`<p>Bay 7 &amp; &lt;loading&gt;<br>Forklift ready</p>`, mixedHTML.String)

	// The archived provider JSON keeps the original body and card.
	for id, msg := range map[int64]string{cardID: card, mixedID: mixed} {
		raw, err := st.GetMessageRawContext(t.Context(), id)
		require.NoError(err)
		assert.JSONEq(msg, string(raw))
	}

	for query, want := range map[string]int{"Northgate": 2, "Gate": 1, "draft": 0, "Forklift": 1, "Dock": 1} {
		matches, _, err := st.SearchMessagesContext(t.Context(), query, 0, 50)
		require.NoError(err)
		assert.Len(matches, want, "search %q", query)
	}
}

func TestChannelIncrementalReplies(t *testing.T) {
	const key = "team1/chanA"
	stamp := func(day int) string { return fmt.Sprintf("2025-01-%02dT00:00:00Z", day) }
	message := func(id, parent, modified string) string {
		return fmt.Sprintf(`{"id":%q,"replyToId":%q,"createdDateTime":%q,"lastModifiedDateTime":%q,"body":{"contentType":"text","content":%q}}`, id, parent, stamp(1), modified, id)
	}
	type thread struct{ id, modified, reply string }
	a, b, c, d := thread{"a", stamp(4), ""}, thread{"b", stamp(3), ""}, thread{"c", stamp(2), ""}, thread{"d", stamp(1), ""}
	for _, scenario := range []string{"new and old threads", "limited", "retry", "page failure", "upgrade", "concurrent replies", "link failure"} {
		t.Run(scenario, func(t *testing.T) {
			st := testutil.NewTestStore(t)
			var phase atomic.Int32
			var pages atomic.Int32
			var reads atomic.Int32
			var runs [][]thread
			var deltaRoot string
			switch scenario {
			case "link failure":
				runs = [][]thread{{a, b, c, d}, {{"a", stamp(7), ""}, {"b", stamp(6), ""}, {"c", stamp(2), stamp(5)}, d}}
				deltaRoot = strings.Join([]string{message("c", "", stamp(2)), message("rc", "c", stamp(5)), message("rc2", "c", stamp(5)), message("sibling", "c", stamp(5))}, ",")
			case "new and old threads", "limited":
				runs = [][]thread{{a, b, c, d}, {{"new", stamp(5), stamp(7)}, {"d", stamp(1), stamp(6)}, a, b, c}}
				deltaRoot = strings.Replace(message("new", "", stamp(6)), `"content":"new"`, `"content":"edited"`, 1)
			case "page failure":
				runs = [][]thread{{a, b, c, d}, {{"d", stamp(1), stamp(5)}, a, b, c}}
			case "retry":
				runs = [][]thread{{a, b, c, d}, {{"b", stamp(3), stamp(6)}, {"d", stamp(1), stamp(5)}, a, c}}
			case "upgrade":
				runs = [][]thread{{a, b, c, {"d", stamp(1), stamp(1)}}}
			case "concurrent replies":
				newer := thread{"a", stamp(4), stamp(7)}
				runs = [][]thread{{a, b, c, d}, {newer, d}, {newer, {"c", stamp(2), stamp(6)}, {"b", stamp(3), stamp(5)}, d}}
			}
			srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
				if selfChatAbsent(w, r) {
					return
				}
				n := int(phase.Load())
				roots := runs[min(n, len(runs)-1)]
				base := "http://" + r.Host
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/me/joinedTeams":
					_, _ = fmt.Fprint(w, `{"value":[{"id":"team1","displayName":"Team"}]}`)
				case strings.HasSuffix(r.URL.Path, "/channels"):
					_, _ = fmt.Fprint(w, `{"value":[{"id":"chanA","displayName":"General","membershipType":"standard"}]}`)
				case strings.HasSuffix(r.URL.Path, "/messages/delta"), r.URL.Path == "/delta":
					root := ""
					if n == 1 || (scenario == "link failure" && r.URL.Query().Get("n") == "0") {
						root = deltaRoot
					}
					_, _ = io.WriteString(w, fmt.Sprintf(`{"value":[%s],"@odata.deltaLink":"%s/delta?n=%d"}`, root, base, n)) //nolint:gosec // test server writes its own fixtures
				case strings.HasSuffix(r.URL.Path, "/messages"):
					pages.Add(1)
					i := 0
					if page := r.URL.Query().Get("page"); page != "" {
						_, _ = fmt.Sscan(page, &i)
					}
					if scenario == "page failure" && n == 1 && i == 1 {
						http.Error(w, "refused", http.StatusBadRequest)
						return
					}
					root := roots[i]
					next := ""
					if i+1 < len(roots) {
						next = fmt.Sprintf(`,"@odata.nextLink":"%s%s?page=%d"`, base, r.URL.Path, i+1)
					}
					_, _ = io.WriteString(w, fmt.Sprintf(`{"value":[%s]%s}`, message(root.id, "", root.modified), next)) //nolint:gosec // test server writes its own fixtures
				case strings.HasSuffix(r.URL.Path, "/replies"):
					reads.Add(1)
					for _, root := range roots {
						if !strings.HasSuffix(r.URL.Path, "/"+root.id+"/replies") {
							continue
						}
						if scenario == "retry" && n == 1 && root.id == "b" {
							http.Error(w, "refused", http.StatusBadRequest)
							return
						}
						if scenario == "concurrent replies" && n == 1 && pages.Load() == 1 {
							// The two old threads move ahead of A after the second list request,
							// then A gets a reply before we fetch its replies.
							root.reply = ""
						}
						reply := ""
						if root.reply != "" {
							reply = message("r"+root.id, root.id, root.reply)
						}
						_, _ = fmt.Fprintf(w, `{"value":[%s]}`, reply)
						return
					}
					http.NotFound(w, r)
				default:
					_, _ = fmt.Fprint(w, `{"value":[]}`)
				}
			}))
			t.Cleanup(srv.Close)
			imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, 1000))
			src, err := st.GetOrCreateSource("teams", "me@example.com")
			require.NoError(t, err)
			run := func(n int32, wantAdded int64, wantReads int32) *SyncState {
				t.Helper()
				phase.Store(n)
				pages.Store(0)
				reads.Store(0)
				opts := ImportOptions{Email: "me@example.com", IncludeChannels: true}
				if scenario == "limited" && n == 1 {
					opts.Limit = 2
				}
				sum, err := imp.Import(t.Context(), opts)
				require.NoError(t, err)
				assert.Equal(t, wantAdded, sum.MessagesAdded)
				if opts.Limit == 0 {
					wantReads++
				}
				assert.Equal(t, wantReads, reads.Load())
				if scenario == "page failure" && n == 1 {
					assert.EqualValues(t, 3, pages.Load())
				} else {
					assert.Equal(t, wantReads, pages.Load())
				}
				last, err := st.GetLastSuccessfulSync(src.ID)
				require.NoError(t, err)
				state, err := LoadSyncState(last.CursorAfter.String)
				require.NoError(t, err)
				return state
			}
			if scenario == "upgrade" {
				id, err := st.StartSync(src.ID, "teams")
				require.NoError(t, err)
				require.NoError(t, st.CompleteSync(id, `{"channels":{"team1/chanA":"`+srv.URL+`/delta?n=old"}}`))
				state := run(0, 5, 4)
				assert.Equal(t, stamp(4), state.ChannelReplyCursor(key))
				assert.Equal(t, srv.URL+"/delta?n=0", state.ChannelDelta(key))
				return
			}
			first := run(0, 4, 4)
			assert.Equal(t, stamp(4), first.ChannelReplyCursor(key))
			parent := func(id string) sql.NullString {
				t.Helper()
				var result sql.NullString
				require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT p.source_message_id FROM messages r LEFT JOIN messages p ON r.reply_to_message_id=p.id WHERE r.source_message_id=?`), channelSourceMessageID("team1", "chanA", id)).Scan(&result))
				return result
			}
			switch scenario {
			case "link failure":
				// Once the cursor advances to day 7, the scan stops at B, before C.
				installFailingTeamsUpdateTrigger(t, st, "reply_to_message_id", "NEW.reply_to_message_id IS NOT NULL AND NEW.source_message_id IN ('channel:team1:chanA:rc', 'channel:team1:chanA:rc2')")
				want := sql.NullString{String: channelSourceMessageID("team1", "chanA", "c"), Valid: true}
				failed := run(1, 3, 4)
				assert.False(t, parent("rc").Valid)
				assert.False(t, parent("rc2").Valid)
				assert.Equal(t, want, parent("sibling"))
				assert.Equal(t, first.ChannelDelta(key), failed.ChannelDelta(key))
				assert.Equal(t, first.ChannelReplyCursor(key), failed.ChannelReplyCursor(key))
				last, err := st.GetLastSuccessfulSync(src.ID)
				require.NoError(t, err)
				items, err := st.ListSyncRunItemsContext(t.Context(), last.ID, store.SyncRunItemStatusError, 10)
				require.NoError(t, err)
				if assert.Len(t, items, 1) {
					assert.Equal(t, key, items[0].SourceMessageID)
					assert.Equal(t, "link reply", items[0].Phase)
					assert.Contains(t, items[0].ErrorMessage, "General")
					assert.Contains(t, items[0].ErrorMessage, "database could not save the link")
					assert.NotContains(t, items[0].ErrorMessage, "update blocked")
				}
				dropFailingTeamsUpdateTrigger(t, st)
				retried := run(2, 0, 4)
				assert.Equal(t, want, parent("rc"))
				assert.Equal(t, want, parent("rc2"))
				assert.Equal(t, want, parent("sibling"))
				assert.Equal(t, srv.URL+"/delta?n=2", retried.ChannelDelta(key))
				assert.Equal(t, stamp(7), retried.ChannelReplyCursor(key))
			case "limited":
				limited := run(1, 1, 0)
				assert.Equal(t, srv.URL+"/delta?n=1", limited.ChannelDelta(key))
				assert.Equal(t, first.ChannelReplyCursor(key), limited.ChannelReplyCursor(key))
				run(2, 2, 4)
			case "new and old threads":
				run(1, 3, 4)
				checkEdit := func() {
					var body string
					require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT mb.body_text FROM message_bodies mb JOIN messages m ON m.id = mb.message_id WHERE m.source_message_id = ?`), channelSourceMessageID("team1", "chanA", "new")).Scan(&body))
					assert.Equal(t, "edited", body)
				}
				checkEdit()
				assert.Equal(t, sql.NullString{String: channelSourceMessageID("team1", "chanA", "d"), Valid: true}, parent("rd"))
				run(2, 0, 2)
				checkEdit()
			case "page failure":
				failed := run(1, 1, 1)
				assert.Equal(t, first.ChannelReplyCursor(key), failed.ChannelReplyCursor(key))
				assert.Equal(t, srv.URL+"/delta?n=1", failed.ChannelDelta(key))
			case "retry":
				failed := run(1, 1, 4)
				assert.Equal(t, first.ChannelReplyCursor(key), failed.ChannelReplyCursor(key))
				assert.Equal(t, srv.URL+"/delta?n=1", failed.ChannelDelta(key))
				run(2, 1, 4)
			case "concurrent replies":
				run(1, 1, 2)
				run(2, 2, 4)
			}
		})
	}
}

func TestTeamsReplayPreservesDeletionTime(t *testing.T) {
	f := newTeamsDeletionFixture(t, "chat")
	f.phase.Store(1)
	_, err := f.imp.Import(t.Context(), f.opts)
	require.NoError(t, err)
	require.True(t, f.deleted(t))

	first := time.Date(2025, 1, 2, 10, 5, 0, 0, time.UTC)
	_, err = f.st.DB().ExecContext(t.Context(), f.st.Rebind(
		`UPDATE messages SET deleted_from_source_at = ? WHERE source_message_id = ?`), first, f.messageID())
	require.NoError(t, err)

	// Force the same tombstone past the incremental cursor.
	f.opts.Full = true
	_, err = f.imp.Import(t.Context(), f.opts)
	require.NoError(t, err)
	deleted := f.deletionTime(t)
	require.True(t, deleted.Valid)
	assert.Equal(t, first, deleted.Time.UTC())

	f.phase.Store(0)
	_, err = f.imp.Import(t.Context(), f.opts)
	require.NoError(t, err)
	assert.False(t, f.deleted(t))
}

func TestTeamsAttachmentLinkCannotNameAnArchivedFile(t *testing.T) {
	const hash = "aabbccddeeff00112233445566778899aabbccddeeff00112233445566778899"
	deleted := ""
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me":
			_, _ = io.WriteString(w, `{"id":"user-0"}`)
		case r.URL.Path == "/me/chats":
			_, _ = io.WriteString(w, `{"value":[{"id":"chat","chatType":"oneOnOne"}]}`)
		case strings.HasSuffix(r.URL.Path, "/members"):
			_, _ = io.WriteString(w, `{"value":[]}`)
		case strings.HasSuffix(r.URL.Path, "/messages"):
			_, _ = io.WriteString(w, `{"value":[
				{"id":"m1"`+deleted+`,"createdDateTime":"2025-01-01T00:00:00Z","lastModifiedDateTime":"2025-01-01T00:00:00Z","body":{"contentType":"text","content":"file"},
				 "attachments":[{"id":"a1","contentType":"reference","contentUrl":"aa/`+hash+`","name":"a.pdf"},
				                {"id":"a2","contentType":"reference","contentUrl":"HTTPS://example.com/b.pdf","name":"b.pdf"}]},
				{"id":"m2","createdDateTime":"2025-01-01T00:00:00Z","lastModifiedDateTime":"2025-01-01T00:00:00Z","body":{"contentType":"text","content":"call"},
				 "eventDetail":{"@odata.type":"#microsoft.graph.callRecordingEventMessageDetail","callRecordingUrl":"aa/`+hash+`","callRecordingDisplayName":"Call"}}]}`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	sum, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com"})
	require.NoError(t, err)
	assert.EqualValues(t, 1, sum.AttachmentsFound)
	attachments, err := query.NewEngine(st.DB(), st.IsPostgreSQL()).GetAttachmentsByHash(t.Context(), hash)
	require.NoError(t, err)
	assert.Empty(t, attachments)
	var path string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT storage_path FROM attachments`).Scan(&path))
	assert.Equal(t, "HTTPS://example.com/b.pdf", path)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT SUM(attachment_count) FROM messages`).Scan(&count))
	assert.Equal(t, 1, count)

	// Rows of an earlier version go away, also if Teams reports the message as
	// deleted and the sync does not store it again.
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE attachments SET storage_path = ?, source_attachment_id = 'teams:link:a1', source_part_key = 'teams:link:a1'`), "aa/"+hash)
	require.NoError(t, err)
	deleted = `,"deletedDateTime":"2025-01-02T00:00:00Z"`
	_, err = imp.Import(t.Context(), ImportOptions{Email: "me@example.com", Full: true})
	require.NoError(t, err)
	attachments, err = query.NewEngine(st.DB(), st.IsPostgreSQL()).GetAttachmentsByHash(t.Context(), hash)
	require.NoError(t, err)
	assert.Empty(t, attachments)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT SUM(attachment_count) FROM messages`).Scan(&count))
	assert.Zero(t, count)
}

// signedIn answers the request for the signed-in user with user-0, and leaves the rest to next.
func signedIn(next http.HandlerFunc) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/me" {
			_, _ = io.WriteString(w, `{"id":"user-0"}`)
			return
		}
		next(w, r)
	})
}

func TestImportChatsNamesAnUntitledMeetingCallByLocalDate(t *testing.T) {
	require := require.New(t)
	srv := httptest.NewServer(signedIn(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"19:meeting@thread.v2","chatType":"meeting"}]}`))
		case strings.HasSuffix(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"value":[{"id":"m1","messageType":"systemEventMessage",
				"createdDateTime":"2026-11-20T12:30:00Z","lastModifiedDateTime":"2026-11-20T12:30:00Z",
				"body":{"contentType":"html","content":"<systemEventMessage/>"},
				"eventDetail":{"@odata.type":"#microsoft.graph.callEndedEventMessageDetail","callId":"call-1","callDuration":"PT30M","callParticipants":[]}}]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited)).WithLocation(time.FixedZone("east", 14*3600))
	_, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com", Full: true})
	require.NoError(err)
	var subject string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT subject FROM messages WHERE message_type = 'meeting_transcript'`).Scan(&subject))
	assert.Equal(t, "Meeting on "+time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC).In(time.FixedZone("east", 14*3600)).Format(time.DateOnly), subject)
}
