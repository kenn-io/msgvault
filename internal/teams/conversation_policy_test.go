package teams

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"
)

func coldPolicyTier(t *testing.T, st *store.Store, providerID string) conversationpolicy.Tier {
	t.Helper()
	rows, err := st.ListConversationPolicies(t.Context())
	require.NoError(t, err)
	for _, row := range rows {
		if row.ProviderID == providerID {
			return row.EffectiveTier
		}
	}
	require.FailNow(t, "missing policy", providerID)
	return ""
}

func coldPolicyGraph(t *testing.T, count int, signal string) *httptest.Server {
	t.Helper()
	// Fixed per server so a repeat sync sees unchanged messages, as it would
	// from the real service.
	now := time.Now()
	if signal == "stub" {
		now = time.Date(2026, 11, 20, 16, 30, 0, 0, time.UTC)
	}
	var serverURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me":
			_, _ = w.Write([]byte(`{"id":"user-0"}`))
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"cold-chat","chatType":"group"}]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			if count < 0 {
				http.Error(w, "unavailable", http.StatusBadRequest)
				return
			}
			members := []map[string]any{}
			for i := range count {
				members = append(members, map[string]any{"id": strconv.Itoa(i), "userId": fmt.Sprintf("user-%d", i), "email": fmt.Sprintf("user-%d@example.test", i)})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"value": members})
		case strings.Contains(r.URL.Path, "/messages"):
			msg := map[string]any{"id": "recent", "createdDateTime": now.Add(-time.Hour).Format(time.RFC3339), "lastModifiedDateTime": now.Add(-time.Hour).Format(time.RFC3339), "from": map[string]any{"user": map[string]any{"id": "user-1@example.test", "userIdentityType": "emailUser"}}, "body": map[string]any{"contentType": "html", "content": `retained text<img src="` + serverURL + `/chats/cold-chat/messages/recent/hostedContents/image/$value">`}}
			if signal == "own" {
				msg["from"] = map[string]any{"user": map[string]any{"id": "user-0@example.test", "userIdentityType": "emailUser"}}
			}
			if signal == "mention" {
				msg["mentions"] = []any{map[string]any{"id": 0, "mentionText": "self", "mentioned": map[string]any{"user": map[string]any{"id": "user-0", "userIdentityType": "aadUser"}}}}
			}
			msgs := []any{msg}
			if signal == "stub" || signal == "reply" {
				if signal == "stub" {
					msgs = append(msgs, map[string]any{"id": "quote", "from": msg["from"], "attachments": []any{map[string]any{"contentType": "messageReference", "content": `{"messageId":"absent","messageSender":{"user":{"id":"user-0"}}}`}}}, map[string]any{"id": "mention", "from": msg["from"], "mentions": []any{map[string]any{"mentioned": map[string]any{"user": map[string]any{"id": "user-0", "userIdentityType": "aadUser"}}}}})
				} else {
					msg["replyToId"] = "parent"
				}
				owner := "user-0@example.test"
				if signal == "stub" {
					owner = "user-0"
				}
				msgs = append(msgs, map[string]any{"id": "parent", "createdDateTime": now.Add(-181 * 24 * time.Hour).Format(time.RFC3339), "lastModifiedDateTime": now.Add(-181 * 24 * time.Hour).Format(time.RFC3339), "from": map[string]any{"user": map[string]any{"id": owner, "userIdentityType": "emailUser"}}, "body": map[string]any{"contentType": "text", "content": "old own"}})
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"value": msgs})
		default:
			http.Error(w, "absent", http.StatusNotFound)
		}
	}))
	serverURL = srv.URL
	return srv
}
func TestImporterColdPolicyRetainsTextAndMediaPolicy(t *testing.T) {
	for _, tc := range []struct {
		name     string
		count    int
		disabled bool
		override conversationpolicy.Tier
		want     conversationpolicy.Tier
	}{
		{name: "twenty", count: 20, want: conversationpolicy.Full}, {name: "twenty-one", count: 21, want: conversationpolicy.Cold}, {name: "unknown", count: -1, want: conversationpolicy.Cold}, {name: "disabled", count: 21, disabled: true, want: conversationpolicy.Full}, {name: "explicit-full", count: 21, override: conversationpolicy.Full, want: conversationpolicy.Full}, {name: "explicit-cold", count: 20, override: conversationpolicy.Cold, want: conversationpolicy.Cold},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)

			srv := coldPolicyGraph(t, tc.count, "")
			defer srv.Close()
			st := testutil.NewTestStore(t)
			settings := conversationpolicy.RecommendedSettings()
			if tc.disabled {
				settings.MaxParticipants["teams"] = 0
			}
			if tc.override != "" {
				settings.Overrides = []conversationpolicy.Override{{SourceType: "teams", SourceIdentifier: "user-0@example.test", ConversationID: "cold-chat", Tier: tc.override}}
			}
			_, err := st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
			requirements.NoError(err)
			imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
			sum, err := imp.Import(t.Context(), ImportOptions{Email: "user-0@example.test", AttachmentsDir: t.TempDir(), MediaPolicy: attachmentpolicy.Policy{MaxParticipants: 1}})
			requirements.NoError(err)
			assertions.EqualValues(1, sum.MessagesAdded)
			assertions.Equal(tc.want, coldPolicyTier(t, st, "cold-chat"))
			assertions.Zero(sum.InlineImagesCopied)
			assertions.EqualValues(1, sum.InlineImagesSkipped)
			var mediaReason string
			requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT attachment_skip_reason FROM attachments`).Scan(&mediaReason))
			assertions.Equal(string(attachmentpolicy.SkipParticipantThreshold), mediaReason)
			run, err := st.GetLatestSync(sum.SourceID)
			requirements.NoError(err)
			state, err := LoadSyncState(run.CursorAfter.String)
			requirements.NoError(err)
			if tc.count < 0 {
				assertions.Empty(state.ChatCursor("cold-chat"))
			} else {
				assertions.NotEmpty(state.ChatCursor("cold-chat"))
			}
		})
	}
}
func TestImporterColdPolicySameSyncActivityPromotion(t *testing.T) {
	for _, signal := range []string{"own", "mention", "reply"} {
		t.Run(signal, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)

			srv := coldPolicyGraph(t, 21, signal)
			defer srv.Close()
			st := testutil.NewTestStore(t)
			_, policyErr := st.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
			require.NoError(t, policyErr)
			source, err := st.GetOrCreateSource("teams", "user-0@example.test")
			requirements.NoError(err)
			requirements.NoError(st.AddAccountIdentity(source.ID, "user-0@example.test", "manual"))
			sum, importErr := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited)).Import(t.Context(), ImportOptions{Email: "user-0@example.test"})
			requirements.NoError(importErr)
			wantMessages := 1
			if signal == "reply" {
				wantMessages = 2
			}
			assertions.EqualValues(wantMessages, sum.MessagesProcessed)
			assertions.Equal(conversationpolicy.Full, coldPolicyTier(t, st, "cold-chat"))
			var rich int
			requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM participants WHERE email_address='user-20@example.test'`).Scan(&rich))
			assertions.Equal(1, rich)
		})
	}
}

func TestImporterColdPolicyChatStandardPrivateChannels(t *testing.T) {
	for _, signal := range []string{"quiet", "mention", "reply", "unreadable"} {
		t.Run(signal, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)

			st := testutil.NewTestStore(t)
			settings := conversationpolicy.RecommendedSettings()
			if signal == "unreadable" {
				settings.Overrides = []conversationpolicy.Override{{SourceType: "teams", SourceIdentifier: "user-0@example.test", ConversationID: "team/standard", Tier: conversationpolicy.Stub}}
			}
			_, err := st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
			requirements.NoError(err)
			source, err := st.GetOrCreateSource("teams", "user-0@example.test")
			requirements.NoError(err)
			requirements.NoError(st.AddAccountIdentity(source.ID, "user-0@example.test", "manual"))
			serverURL := ""
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if selfChatAbsent(w, r) {
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/me":
					_, _ = w.Write([]byte(`{"id":"user-0"}`))
				case r.URL.Path == "/me/chats":
					_, _ = w.Write([]byte(`{"value":[]}`))
				case r.URL.Path == "/me/joinedTeams":
					_, _ = w.Write([]byte(`{"value":[{"id":"team","displayName":"Synthetic team"}]}`))
				case r.URL.Path == "/teams/team/channels":
					_, _ = w.Write([]byte(`{"value":[{"id":"standard","membershipType":"standard"},{"id":"private","membershipType":"private"}]}`))
				case strings.HasSuffix(r.URL.Path, "/members"):
					if signal == "unreadable" {
						http.Error(w, "forbidden", http.StatusForbidden)
						return
					}
					count := 21
					if strings.Contains(r.URL.Path, "/private/") {
						count = 20
					}
					members := []any{}
					for i := range count {
						members = append(members, map[string]any{"id": strconv.Itoa(i), "userId": fmt.Sprintf("user-%d", i), "email": fmt.Sprintf("user-%d@example.test", i)})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"value": members})
				case strings.HasSuffix(r.URL.Path, "/replies"):
					// Graph serves channel replies only through the parent's
					// replies collection, never through /messages.
					replies := []any{}
					if signal == "reply" && strings.HasSuffix(r.URL.Path, "/messages/parent/replies") {
						now := time.Now().Add(-time.Hour).Format(time.RFC3339)
						replies = append(replies, map[string]any{"id": "recent", "replyToId": "parent", "createdDateTime": now, "lastModifiedDateTime": now, "from": map[string]any{"user": map[string]any{"id": "user-1@example.test", "userIdentityType": "emailUser"}}, "body": map[string]any{"contentType": "text", "content": "retained text"}})
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"value": replies})
				case strings.HasSuffix(r.URL.Path, "/delta"):
					_ = json.NewEncoder(w).Encode(map[string]any{"value": []any{}, "@odata.deltaLink": serverURL + "/delta"})
				case strings.HasSuffix(r.URL.Path, "/messages"):
					now := time.Now().Add(-time.Hour).Format(time.RFC3339)
					old := time.Now().Add(-181 * 24 * time.Hour).Format(time.RFC3339)
					msg := map[string]any{"id": "recent", "createdDateTime": now, "lastModifiedDateTime": now, "from": map[string]any{"user": map[string]any{"id": "user-1@example.test", "userIdentityType": "emailUser"}}, "body": map[string]any{"contentType": "text", "content": "retained text"}}
					if signal == "unreadable" {
						msg["from"] = map[string]any{"user": map[string]any{"id": "user-0", "userIdentityType": "aadUser"}}
					}
					msgs := []any{msg}
					if signal == "unreadable" && strings.Contains(r.URL.Path, "/standard/") {
						msgs = append(msgs, map[string]any{"id": "noise", "from": map[string]any{"user": map[string]any{"id": "peer"}}})
					}
					if signal == "mention" {
						msg["mentions"] = []any{map[string]any{"id": 0, "mentioned": map[string]any{"user": map[string]any{"id": "user-0", "userIdentityType": "aadUser"}}}}
					}
					if signal == "reply" {
						// Only the old own parent is a top-level post; the recent
						// reply arrives through its replies collection.
						msgs = []any{map[string]any{"id": "parent", "createdDateTime": old, "lastModifiedDateTime": old, "from": map[string]any{"user": map[string]any{"id": "user-0@example.test", "userIdentityType": "emailUser"}}, "body": map[string]any{"contentType": "text", "content": "old own"}}}
					}
					_ = json.NewEncoder(w).Encode(map[string]any{"value": msgs})
				default:
					http.Error(w, "absent", http.StatusNotFound)
				}
			}))
			defer srv.Close()
			serverURL = srv.URL
			sum, err := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited)).Import(t.Context(), ImportOptions{Email: "user-0@example.test", IncludeChannels: true})
			requirements.NoError(err)
			assertions.EqualValues(2, sum.ChannelsProcessed)
			if signal == "unreadable" {
				assertions.EqualValues(2, sum.MessagesAdded)
				return
			}
			want := conversationpolicy.Cold
			if signal != "quiet" {
				want = conversationpolicy.Full
			}
			assertions.Equal(want, coldPolicyTier(t, st, "team/standard"))
			if signal != "quiet" {
				var rich int
				requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM participants WHERE email_address='user-20@example.test'`).Scan(&rich))
				assertions.Equal(1, rich)
			}
			assertions.Equal(conversationpolicy.Full, coldPolicyTier(t, st, "team/private"))
		})
	}
}

// A roster the archive failed to record must not feed the policy refresh: the
// refresh would classify the room from stale membership.
func TestImporterStopsWhenRosterCannotBeRecorded(t *testing.T) {
	requirements := require.New(t)
	srv := coldPolicyGraph(t, 21, "")
	defer srv.Close()
	st := testutil.NewSQLiteTestStore(t)
	_, err := st.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
	requirements.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_roster_write BEFORE UPDATE OF metadata ON conversations
		BEGIN SELECT RAISE(ABORT, 'synthetic roster write failure'); END`)
	requirements.NoError(err)
	sum, err := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited)).Import(t.Context(), ImportOptions{Email: "user-0@example.test"})
	requirements.ErrorContains(err, "synthetic roster write failure")
	assert.Zero(t, sum.MessagesProcessed, "messages are not imported against unrecorded membership")
}

// A quiet repeat Teams sync with unchanged roster and no new messages must
// leave zero dirty hints and skip the exclusive policy fence.
func TestImporterIdleSyncSkipsExclusivePolicyFence(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	srv := coldPolicyGraph(t, 25, "")
	defer srv.Close()
	st := testutil.NewSQLiteTestStore(t)
	_, err := st.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
	requirements.NoError(err)
	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))

	_, err = imp.Import(t.Context(), ImportOptions{Email: "user-0@example.test"})
	requirements.NoError(err)
	requirements.Equal(conversationpolicy.Cold, coldPolicyTier(t, st, "cold-chat"))

	release, err := st.AcquireSQLiteConversationPolicyFence(t.Context(), store.ConversationPolicyShared)
	requirements.NoError(err)
	defer release()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = imp.Import(ctx, ImportOptions{Email: "user-0@example.test"})
	requirements.NoError(err)

	var dirtyCount int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM archive_metadata WHERE key LIKE 'conversation_policy_activity_dirty:%'`).Scan(&dirtyCount))
	assertions.Zero(dirtyCount)
}

func TestImportMeetingCallNoteIsPolicyEligibleImmediately(t *testing.T) {
	const callMsg = `{"id":"m1","messageType":"systemEventMessage",
		"createdDateTime":"2026-11-20T15:30:00Z","lastModifiedDateTime":"2026-11-20T15:30:00Z",
		"body":{"contentType":"html","content":"<systemEventMessage/>"},
		"eventDetail":{"@odata.type":"#microsoft.graph.callEndedEventMessageDetail","callId":"call-1","callDuration":"PT30M",
			"initiator":{"user":{"id":"u1","displayName":"Alice","userIdentityType":"aadUser"}},
			"callParticipants":[
				{"participant":{"user":{"id":"u1","displayName":"Alice","userIdentityType":"aadUser"}}},
				{"participant":{"user":{"id":"u2","displayName":"Bob","userIdentityType":"aadUser"}}}]}}`

	for _, tc := range []struct {
		name      string
		configure bool
		settings  conversationpolicy.Settings
	}{
		{name: "unconfigured"},
		{name: "default", configure: true, settings: conversationpolicy.DefaultSettings()},
		{name: "recommended", configure: true, settings: conversationpolicy.RecommendedSettings()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if selfChatAbsent(w, r) {
					return
				}
				w.Header().Set("Content-Type", "application/json")
				switch {
				case r.URL.Path == "/me/chats":
					_, _ = w.Write([]byte(`{"value":[{"id":"19:meeting@thread.v2","chatType":"meeting","topic":"Review"}]}`))
				case r.URL.Path == "/users/u1":
					_, _ = w.Write([]byte(`{"id":"u1","mail":"alice@example.com"}`))
				case r.URL.Path == "/users/u2":
					_, _ = w.Write([]byte(`{"id":"u2","mail":"bob@example.com"}`))
				case strings.HasSuffix(r.URL.Path, "/messages"):
					_, _ = w.Write([]byte(`{"value":[` + callMsg + `]}`))
				case strings.HasSuffix(r.URL.Path, "/members"):
					_, _ = w.Write([]byte(`{"value":[]}`))
				default:
					http.Error(w, "404", http.StatusNotFound)
				}
			}))
			defer srv.Close()

			st := testutil.NewTestStore(t)
			if tc.configure {
				_, err := st.ConfigureConversationPolicy(t.Context(), tc.settings, time.Now())
				requirements.NoError(err)
			}
			imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
			sum, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com"})
			requirements.NoError(err)

			noteProviderID := "call:" + escapeSourceIDPart("19:meeting@thread.v2") + ":" + escapeSourceIDPart("m1")
			policies, err := st.ListConversationPolicies(t.Context())
			requirements.NoError(err)
			var notePolicy *store.ConversationPolicy
			for i := range policies {
				if policies[i].ProviderID == noteProviderID {
					notePolicy = &policies[i]
					break
				}
			}
			requirements.NotNil(notePolicy, "meeting note conversation must have a policy row")
			assertions.Equal(conversationpolicy.Full, notePolicy.EffectiveTier)
			assertions.True(notePolicy.KnownSize)
			assertions.Equal(2, notePolicy.Participants)

			msgs, _, err := st.ListMessagesContext(t.Context(), 0, 50, []int64{sum.SourceID})
			requirements.NoError(err)
			var foundNote bool
			for _, m := range msgs {
				if m.MessageType == "meeting_transcript" && m.Subject == "Review" {
					foundNote = true
					break
				}
			}
			assertions.True(foundNote, "meeting note must be visible through policy-gated ListMessagesContext")

			if tc.configure {
				due, err := st.ConversationPolicyRefreshDue(t.Context(), tc.settings, time.Now())
				requirements.NoError(err)
				assertions.False(due, "import must leave no pending archive-wide policy refresh")
			}
		})
	}
}

func TestImportMeetingCallRepeatSyncSkipsExclusivePolicyFence(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	const callMsg = `{"id":"m1","messageType":"systemEventMessage",
		"createdDateTime":"2026-11-20T15:30:00Z","lastModifiedDateTime":"2026-11-20T15:30:00Z",
		"body":{"contentType":"html","content":"<systemEventMessage/>"},
		"eventDetail":{"@odata.type":"#microsoft.graph.callEndedEventMessageDetail","callId":"call-1","callDuration":"PT30M",
			"initiator":{"user":{"id":"u1","displayName":"Alice","userIdentityType":"aadUser"}},
			"callParticipants":[
				{"participant":{"user":{"id":"u1","displayName":"Alice","userIdentityType":"aadUser"}}},
				{"participant":{"user":{"id":"u2","displayName":"Bob","userIdentityType":"aadUser"}}}]}}`

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"19:meeting@thread.v2","chatType":"meeting","topic":"Review"}]}`))
		case r.URL.Path == "/users/u1":
			_, _ = w.Write([]byte(`{"id":"u1","mail":"alice@example.com"}`))
		case r.URL.Path == "/users/u2":
			_, _ = w.Write([]byte(`{"id":"u2","mail":"bob@example.com"}`))
		case strings.HasSuffix(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"value":[` + callMsg + `]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	st := testutil.NewSQLiteTestStore(t)
	_, err := st.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
	requirements.NoError(err)
	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))

	_, err = imp.Import(t.Context(), ImportOptions{Email: "me@example.com", Full: true})
	requirements.NoError(err)

	release, err := st.AcquireSQLiteConversationPolicyFence(t.Context(), store.ConversationPolicyShared)
	requirements.NoError(err)
	defer release()

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	_, err = imp.Import(ctx, ImportOptions{Email: "me@example.com", Full: true})
	requirements.NoError(err)

	var dirtyCount int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM archive_metadata WHERE key LIKE 'conversation_policy_activity_dirty:%'`).Scan(&dirtyCount))
	assertions.Zero(dirtyCount)
}

func TestImportMeetingCallNoteInheritsParentChatOverride(t *testing.T) {
	const chatID = "19:meeting@thread.v2"
	const callMsg = `{"id":"m1","messageType":"systemEventMessage",
		"createdDateTime":"2026-11-20T15:30:00Z","lastModifiedDateTime":"2026-11-20T15:30:00Z",
		"body":{"contentType":"html","content":"<systemEventMessage/>"},
		"eventDetail":{"@odata.type":"#microsoft.graph.callEndedEventMessageDetail","callId":"call-1","callDuration":"PT30M",
			"initiator":{"user":{"id":"u1","displayName":"Alice","userIdentityType":"aadUser"}},
			"callParticipants":[
				{"participant":{"user":{"id":"u1","displayName":"Alice","userIdentityType":"aadUser"}}},
				{"participant":{"user":{"id":"u2","displayName":"Bob","userIdentityType":"aadUser"}}}]}}`

	noteProviderID := "call:" + escapeSourceIDPart(chatID) + ":" + escapeSourceIDPart("m1")
	newServer := func(t *testing.T, chatMemberCount int) *httptest.Server {
		t.Helper()
		return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if selfChatAbsent(w, r) {
				return
			}
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/me/chats":
				_, _ = w.Write([]byte(`{"value":[{"id":"` + chatID + `","chatType":"meeting","topic":"Review"}]}`))
			case r.URL.Path == "/users/u1":
				_, _ = w.Write([]byte(`{"id":"u1","mail":"alice@example.com"}`))
			case r.URL.Path == "/users/u2":
				_, _ = w.Write([]byte(`{"id":"u2","mail":"bob@example.com"}`))
			case strings.HasSuffix(r.URL.Path, "/messages"):
				_, _ = w.Write([]byte(`{"value":[` + callMsg + `]}`))
			case strings.HasSuffix(r.URL.Path, "/members"):
				members := make([]map[string]any, 0, chatMemberCount)
				for i := range chatMemberCount {
					members = append(members, map[string]any{
						"id":     strconv.Itoa(i),
						"userId": fmt.Sprintf("member-%d", i),
						"email":  fmt.Sprintf("member-%d@example.com", i),
					})
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"value": members})
			default:
				http.Error(w, "404", http.StatusNotFound)
			}
		}))
	}
	hasVisibleNote := func(t *testing.T, st *store.Store, sourceID int64) bool {
		t.Helper()
		msgs, _, err := st.ListMessagesContext(t.Context(), 0, 50, []int64{sourceID})
		require.NoError(t, err)
		for _, m := range msgs {
			if m.MessageType == "meeting_transcript" && m.Subject == "Review" {
				return true
			}
		}
		return false
	}

	t.Run("config override on parent chat applies on import", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)

		srv := newServer(t, 2)
		defer srv.Close()
		st := testutil.NewTestStore(t)
		settings := conversationpolicy.RecommendedSettings()
		settings.Overrides = []conversationpolicy.Override{{
			SourceType: "teams", SourceIdentifier: "me@example.com", ConversationID: chatID, Tier: conversationpolicy.Cold,
		}}
		_, err := st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
		requirements.NoError(err)

		imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
		sum, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com"})
		requirements.NoError(err)

		assertions.Equal(conversationpolicy.Cold, coldPolicyTier(t, st, chatID))
		assertions.Equal(conversationpolicy.Cold, coldPolicyTier(t, st, noteProviderID))
		assertions.False(hasVisibleNote(t, st, sum.SourceID))

		matches, _, err := st.SearchMessagesContext(t.Context(), "bob@example.com", 0, 50)
		requirements.NoError(err)
		for _, m := range matches {
			assertions.NotEqual("meeting_transcript", m.MessageType)
		}

		due, err := st.ConversationPolicyRefreshDue(t.Context(), settings, time.Now())
		requirements.NoError(err)
		assertions.False(due)
	})

	t.Run("later parent CLI override cascades and reset restores roster tier", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)

		srv := newServer(t, 2)
		defer srv.Close()
		st := testutil.NewTestStore(t)
		_, err := st.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
		requirements.NoError(err)

		imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
		sum, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com"})
		requirements.NoError(err)

		assertions.Equal(conversationpolicy.Full, coldPolicyTier(t, st, noteProviderID))
		assertions.True(hasVisibleNote(t, st, sum.SourceID))

		requirements.NoError(st.SetConversationPolicyOverride(t.Context(), sum.SourceID, chatID, conversationpolicy.Cold))
		assertions.Equal(conversationpolicy.Cold, coldPolicyTier(t, st, chatID))
		assertions.Equal(conversationpolicy.Cold, coldPolicyTier(t, st, noteProviderID))
		assertions.False(hasVisibleNote(t, st, sum.SourceID))

		// A direct override on the note itself still wins over the parent chat's.
		requirements.NoError(st.SetConversationPolicyOverride(t.Context(), sum.SourceID, noteProviderID, conversationpolicy.Full))
		assertions.Equal(conversationpolicy.Full, coldPolicyTier(t, st, noteProviderID))
		assertions.True(hasVisibleNote(t, st, sum.SourceID))

		// Clearing the direct override returns the note to the parent's override.
		requirements.NoError(st.SetConversationPolicyOverride(t.Context(), sum.SourceID, noteProviderID, ""))
		assertions.Equal(conversationpolicy.Cold, coldPolicyTier(t, st, noteProviderID))
		assertions.False(hasVisibleNote(t, st, sum.SourceID))

		// Resetting the parent override restores the note's participant-count tier.
		requirements.NoError(st.SetConversationPolicyOverride(t.Context(), sum.SourceID, chatID, ""))
		assertions.Equal(conversationpolicy.Full, coldPolicyTier(t, st, chatID))
		assertions.Equal(conversationpolicy.Full, coldPolicyTier(t, st, noteProviderID))
		assertions.True(hasVisibleNote(t, st, sum.SourceID))
	})

	t.Run("automatic cold parent chat without override keeps small call full", func(t *testing.T) {
		requirements := require.New(t)
		assertions := assert.New(t)

		srv := newServer(t, 25)
		defer srv.Close()
		st := testutil.NewTestStore(t)
		_, err := st.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
		requirements.NoError(err)

		imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
		sum, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com"})
		requirements.NoError(err)

		assertions.Equal(conversationpolicy.Cold, coldPolicyTier(t, st, chatID))
		assertions.Equal(conversationpolicy.Full, coldPolicyTier(t, st, noteProviderID))
		assertions.True(hasVisibleNote(t, st, sum.SourceID))
	})
}

// A chat's roster is read once, before its messages. If the room becomes Full
// in between, resolving a sender can merge the bare roster participant into
// the participant that owns the sender's email. The roster's stale ID must not
// reach the message's recipients.
func TestImporterRecipientsFollowSenderMergeAfterRosterRead(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	const chatID = "19:merge-chat@thread.v2"
	owner, err := st.EnsureParticipant("bob@example.test", "Bob", "example.test")
	require.NoError(err)
	setTier := func(tier conversationpolicy.Tier) {
		var sourceID int64
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
			`SELECT source_id FROM conversations WHERE source_conversation_id = ?`), chatID).Scan(&sourceID))
		require.NoError(st.SetConversationPolicyOverride(t.Context(), sourceID, chatID, tier))
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"` + chatID + `","chatType":"group","topic":"Chat"}]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			setTier(conversationpolicy.Cold)
			_, _ = w.Write([]byte(`{"value":[
				{"id":"mem1","userId":"aad-alice","email":"alice@example.test","displayName":"Alice"},
				{"id":"mem2","userId":"aad-bob","email":"bob@example.test","displayName":"Bob"}
			]}`))
		case strings.Contains(r.URL.Path, "/messages"):
			setTier(conversationpolicy.Full)
			_, _ = w.Write([]byte(`{"value":[{
				"id":"msg1",
				"createdDateTime":"2025-01-01T00:00:00Z",
				"lastModifiedDateTime":"2025-01-01T00:00:00Z",
				"from":{"user":{"id":"aad-bob","displayName":"Bob","userIdentityType":"aadUser"}},
				"body":{"contentType":"text","content":"hello"}
			}]}`))
		default:
			http.Error(w, "not found", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	summary, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com"})
	require.NoError(err)
	assert.Zero(summary.Errors)

	recipients := func(kind string) []string {
		rows, err := st.DB().QueryContext(t.Context(), st.Rebind(`SELECT COALESCE(p.email_address, p.display_name, '')
			FROM message_recipients mr JOIN messages m ON m.id = mr.message_id JOIN participants p ON p.id = mr.participant_id
			WHERE m.source_message_id = ? AND mr.recipient_type = ? ORDER BY 1`), chatSourceMessageID(chatID, "msg1"), kind)
		require.NoError(err)
		defer func() { require.NoError(rows.Close()) }()
		var out []string
		for rows.Next() {
			var value string
			require.NoError(rows.Scan(&value))
			out = append(out, value)
		}
		require.NoError(rows.Err())
		return out
	}
	var sender int64
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT sender_id FROM messages WHERE source_message_id = ?`),
		chatSourceMessageID(chatID, "msg1")).Scan(&sender))
	assert.Equal(owner, sender, "the sender resolves to the participant that owns the email")
	assert.Equal([]string{"bob@example.test"}, recipients("from"))
	assert.NotContains(recipients("to"), "bob@example.test", "the sender is not also a recipient")
	assert.Len(recipients("to"), 1, "the other member is the one recipient")
}

func TestStubRetention(t *testing.T) {
	srv := coldPolicyGraph(t, 21, "stub")
	defer srv.Close()
	st := testutil.NewTestStore(t)
	settings := conversationpolicy.RecommendedSettings()
	settings.Overrides = []conversationpolicy.Override{{SourceType: "teams", SourceIdentifier: "user-0@example.test", ConversationID: "cold-chat", Tier: conversationpolicy.Stub}}
	_, err := st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
	require.NoError(t, err)
	source, err := st.GetOrCreateSource("teams", "user-0@example.test")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(source.ID, "user-0@example.test", "manual"))
	sum, err := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, 50)).Import(t.Context(), ImportOptions{Email: "user-0@example.test", Limit: 10, AttachmentsDir: t.TempDir()})
	require.NoError(t, err)
	run, err := st.GetLatestSync(source.ID)
	require.NoError(t, err)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(t, err)
	assert.Equal(t, "2026-11-20T15:30:00Z", state.ChatCursor("cold-chat"))
	assert.EqualValues(t, 3, sum.MessagesAdded)
	assert.Zero(t, sum.InlineImagesCopied)
	ids, err := st.MessageExistsBatchContext(t.Context(), source.ID, []string{chatSourceMessageID("cold-chat", "quote")})
	require.NoError(t, err)
	assert.Len(t, ids, 1)
}

func TestSkipRetentionRecovery(t *testing.T) {
	srv := coldPolicyGraph(t, 2, "")
	defer srv.Close()
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, 50))
	settings := conversationpolicy.RecommendedSettings()
	settings.Overrides = []conversationpolicy.Override{{SourceType: "teams", SourceIdentifier: "user-0@example.test", ConversationID: "cold-chat", Tier: conversationpolicy.Skip}}
	_, err := st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
	require.NoError(t, err)
	opts := ImportOptions{Email: "user-0@example.test", MediaPolicy: attachmentpolicy.Policy{MaxParticipants: 1}}
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	var members, messages int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM conversation_participants").Scan(&members))
	assert.Positive(t, members)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&messages))
	assert.Zero(t, messages)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), sum.SourceID, "cold-chat", conversationpolicy.Full))
	opts.Full = true
	_, err = imp.Import(t.Context(), opts)
	require.NoError(t, err)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&messages))
	assert.Equal(t, 1, messages)
}

func TestStubRetentionStoredChannelParentAndLegacyEdit(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("teams", "self@example.test")
	require.NoError(t, err)
	room, err := st.EnsureConversation(ctx, src.ID, "team/standard", "channel")
	require.NoError(t, err)
	srv := coldPolicyGraph(t, 2, "")
	t.Cleanup(srv.Close)
	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, 50))
	key := func(id string) string { return channelSourceMessageID("team", "standard", id) }
	opts := ImportOptions{AttachmentsDir: t.TempDir()}
	sum := &ImportSummary{}
	root := ChatMessage{ID: "root", From: &IdentitySet{User: &Identity{ID: "user-0"}}}
	_, _, err = imp.persistMessage(ctx, room, src.ID, key(root.ID), &root, opts, sum, nil)
	require.NoError(t, err)
	_, err = st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: room, SourceMessageID: "legacy"})
	require.NoError(t, err)
	batch := []ChatMessage{{ID: "reply", ReplyToID: "root"}, {ID: "legacy", Body: MessageBody{Content: "updated"}}, {ID: "noise"}}
	drop, err := imp.droppedMessages(ctx, conversationpolicy.Stub, src.ID, room, batch, key)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"noise": true}, drop)
}

func TestStubConfirmedIdentities(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("teams", "self@example.test")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(src.ID, "alias@example.test", "manual"))
	pid, err := st.EnsureParticipant("alias@example.test", "Self", "example.test")
	require.NoError(t, err)
	require.NoError(t, st.SetParticipantIdentifierContext(t.Context(), pid, "teams", "aad-alias"))
	room, err := st.EnsureConversation(ctx, src.ID, "team/standard", "channel")
	require.NoError(t, err)
	imp := NewImporter(st, nil)
	imp.ownerID = "user-0"
	key := func(id string) string { return channelSourceMessageID("team", "standard", id) }
	email := &IdentitySet{User: &Identity{ID: "Alias@example.test", UserIdentityType: "emailUser"}}
	root := ChatMessage{ID: "stored", From: email}
	_, _, err = imp.persistMessage(ctx, room, src.ID, key(root.ID), &root, ImportOptions{AttachmentsDir: t.TempDir()}, &ImportSummary{}, nil)
	require.NoError(t, err)
	batch := []ChatMessage{
		{ID: "reply", ReplyToID: "mine"},
		{ID: "mine", From: email},
		{ID: "alias", From: &IdentitySet{User: &Identity{ID: "aad-alias"}}},
		{ID: "later", ReplyToID: "stored"},
		{ID: "mention", Mentions: []Mention{{Mentioned: email}}},
		{ID: "quote", Attachments: []Attachment{{ContentType: "messageReference", Content: []byte(`{"messageSender":{"user":{"id":"alias@example.test"}}}`)}}},
		{ID: "other", From: &IdentitySet{User: &Identity{ID: "other@example.test", UserIdentityType: "emailUser"}}},
	}
	drop, err := imp.droppedMessages(ctx, conversationpolicy.Stub, src.ID, room, batch, key)
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"other": true}, drop)
}

func TestStubOwnerFailureKeepsCursorAndSyncsNextChat(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"stub-chat","chatType":"group"},{"id":"full-chat","chatType":"group"}]}`))
		case r.URL.Path == "/me":
			http.Error(w, "profile unavailable", http.StatusForbidden)
		case strings.HasSuffix(r.URL.Path, "/members"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.HasSuffix(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"value":[{"id":"m1","createdDateTime":"2025-01-01T00:00:00Z","lastModifiedDateTime":"2025-01-01T00:00:00Z","body":{"contentType":"text","content":"hello"}}]}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	st := testutil.NewTestStore(t)
	settings := conversationpolicy.RecommendedSettings()
	settings.Overrides = []conversationpolicy.Override{{SourceType: "teams", SourceIdentifier: "me@example.test", ConversationID: "stub-chat", Tier: conversationpolicy.Stub}}
	_, err := st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
	require.NoError(t, err)
	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, unlimited))
	sum, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.test"})
	require.NoError(t, err)
	assert.EqualValues(t, 1, sum.Errors)
	assert.EqualValues(t, 1, sum.MessagesAdded)
	run, err := st.GetLastSuccessfulSync(sum.SourceID)
	require.NoError(t, err)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(t, err)
	assert.Empty(t, state.ChatCursor("stub-chat"))
	assert.Equal(t, "2025-01-01T00:00:00Z", state.ChatCursor("full-chat"))
}
