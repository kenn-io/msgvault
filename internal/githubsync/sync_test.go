package githubsync

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/google/go-github/v88/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/messageimport"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/testutil"
)

func testClient(t *testing.T, handler http.HandlerFunc) *Client {
	t.Helper()
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)
	base := server.URL + "/"
	api, err := github.NewClient(github.WithAuthToken("synthetic"), github.WithURLs(&base, nil))
	require.NoError(t, err)
	return &Client{api: api}
}

// fakeGitHub serves routes by path. Unrouted paths default to the account
// "author", an empty events feed, no discussions and empty timelines; the
// rest are 404.
func fakeGitHub(t *testing.T, routes map[string]http.HandlerFunc) *Client {
	defaults := map[string]http.HandlerFunc{"/user": body(`{"id":1,"login":"author"}`), "/users/author/events": body(`[]`), "/graphql": body(`{"data":{"viewer":{}}}`)}
	return testClient(t, func(w http.ResponseWriter, r *http.Request) {
		route, ok := routes[r.URL.Path]
		if !ok {
			route, ok = defaults[r.URL.Path]
		}
		switch {
		case ok:
			route(w, r)
		case strings.HasSuffix(r.URL.Path, "/timeline"):
			_, _ = fmt.Fprint(w, `[]`)
		default:
			http.NotFound(w, r)
		}
	})
}

func body(text string) http.HandlerFunc {
	return func(w http.ResponseWriter, _ *http.Request) { _, _ = fmt.Fprint(w, text) }
}

func graphQLQuery(t *testing.T, r *http.Request) string {
	var request struct {
		Query string `json:"query"`
	}
	require.NoError(t, json.NewDecoder(r.Body).Decode(&request))
	return request.Query
}

func TestSyncIssueThread(t *testing.T) {
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/user":                               body(`{"id":1,"login":"Author"}`),
		"/users/author/events":                body(`[{"type":"IssuesEvent","repo":{"id":123},"payload":{"action":"opened","issue":{"number":7}}}]`),
		"/repositories/123/issues/7":          body(`{"id":11,"number":7,"title":"Example","body":"Opening","user":{"id":1,"login":"Author"},"created_at":"2026-01-01T00:00:00Z"}`),
		"/repositories/123/issues/7/timeline": body(`[{"id":12,"event":"commented","body":"Closing","user":{"id":2,"login":"Maintainer"},"created_at":"2026-01-02T00:00:00Z"},{"id":13,"event":"closed","actor":{"id":2,"login":"Maintainer"},"created_at":"2026-01-02T00:00:01Z"}]`),
	})
	st := testutil.NewTestStore(t)
	kind, handle := mime.RelayedSender([]byte("X-GitHub-Sender: Maintainer\r\n\r\n"), []mime.Address{{Email: "notifications@github.com"}}, mime.RelayedSenderRules(nil))
	preexisting, err := st.EnsureParticipantByIdentifierContext(t.Context(), kind, handle, "Maintainer")
	require.NoError(t, err)
	syncer := NewSyncer(st, client)
	summary, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 3, summary.Added)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT message_count FROM conversations WHERE source_id = ? AND source_conversation_id = ?`, summary.SourceID, "123#7").Scan(&count))
	assert.Equal(t, 3, count)
	known, err := st.MessageExistsBatchContext(t.Context(), summary.SourceID, []string{"issue:11", "comment:12", "event:13"})
	require.NoError(t, err)
	assert.Len(t, known, 3)
	fromMe, err := st.GetMessageIsFromMe(t.Context(), known["issue:11"])
	require.NoError(t, err)
	assert.True(t, fromMe)
	participant, _, err := st.ParticipantByIdentifierContext(t.Context(), "github", "maintainer")
	require.NoError(t, err)
	assert.Equal(t, preexisting, participant)
	var sender sql.NullInt64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE id = ?`, known["comment:12"]).Scan(&sender))
	assert.Equal(t, sql.NullInt64{Int64: preexisting, Valid: true}, sender)
	person, created, err := st.CreatePersonFromParticipantContext(t.Context(), participant)
	require.NoError(t, err)
	assert.NotNil(t, person)
	assert.True(t, created)
	candidates, err := st.ListPersonSweepHistoricalCandidates(t.Context(), peoplesweep.HistoricalCandidateRequest{PersonID: person.ID, AuthoredByPerson: true, Limit: 10})
	require.NoError(t, err)
	assert.Contains(t, candidates, known["comment:12"])
}

func TestSyncLateReplyAndValidators(t *testing.T) {
	var revision int
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/users/author/events": body(`[{"type":"IssuesEvent","repo":{"id":123},"payload":{"action":"opened","issue":{"number":7}}}]`),
		"/repositories/123/issues/7": func(w http.ResponseWriter, r *http.Request) {
			tag := fmt.Sprintf(`"issue%d"`, revision)
			if r.Header.Get("If-None-Match") == tag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", tag)
			_, _ = fmt.Fprint(w, `{"id":11,"number":7,"title":"Example","body":"Opening","user":{"login":"author"},"created_at":"2020-01-01T00:00:00Z"}`)
		},
		"/repositories/123/issues/7/timeline": func(w http.ResponseWriter, r *http.Request) {
			if revision == 0 {
				_, _ = fmt.Fprint(w, `[]`)
			} else {
				_, _ = fmt.Fprint(w, `[{"id":14,"event":"commented","body":"Late reply","user":{"login":"maintainer"},"created_at":"2026-01-02T00:00:00Z"}]`)
			}
		},
	})
	st := testutil.NewTestStore(t)
	syncer := NewSyncer(st, client)
	first, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, first.Added)
	second, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Zero(t, second.Added)
	revision = 1
	third, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, third.Added)
}

func TestSyncDiscussion(t *testing.T) {
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/graphql": func(w http.ResponseWriter, r *http.Request) {
			switch query := graphQLQuery(t, r); {
			case strings.Contains(query, "repositoryDiscussionComments"):
				_, _ = fmt.Fprint(w, `{"data":{"viewer":{"activity":{"nodes":[{"discussion":{"id":"D1"}}],"pageInfo":{}}}}}`)
			case strings.Contains(query, "repositoryDiscussions"):
				_, _ = fmt.Fprint(w, `{"data":{"viewer":{}}}`)
			default:
				_, _ = fmt.Fprint(w, `{"data":{"node":{"id":"D1","number":5,"repository":{"nameWithOwner":"Example/Repo"},"title":"Hello","closed":true,"closedAt":"2026-01-04T00:00:00Z","body":"Opening","createdAt":"2026-01-01T00:00:00Z","author":{"login":"Other"},"comments":{"nodes":[{"id":"C1","body":"First","createdAt":"2026-01-02T00:00:00Z","author":{"login":"Other"},"replies":{"nodes":[{"id":"C2","body":"Reply","createdAt":"2026-01-03T00:00:00Z","author":{"login":"Author"}}],"pageInfo":{}}}],"pageInfo":{}}}}}`)
			}
		},
	})
	st := testutil.NewTestStore(t)
	summary, err := NewSyncer(st, client).Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 4, summary.Added)
	known, err := st.MessageExistsBatchContext(t.Context(), summary.SourceID, []string{"discussion:D1", "discussion_closed:D1:1767484800", "discussion_comment:C1", "discussion_comment:C2"})
	require.NoError(t, err)
	assert.Len(t, known, 4)
	fromMe, err := st.GetMessageIsFromMe(t.Context(), known["discussion_comment:C2"])
	require.NoError(t, err)
	assert.True(t, fromMe)
}

func TestSyncContinuesAfterDiscoveryAndThreadErrors(t *testing.T) {
	status := http.StatusNotFound
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/users/author/events":       body(`[{"id":"3","type":"IssuesEvent","repo":{"id":123,"name":"example/repo"},"payload":{"action":"opened","issue":{"number":7}}},{"id":"2","type":"IssuesEvent","repo":{"id":123,"name":"example/repo"},"payload":{"action":"opened","issue":{"number":8}}},{"id":"1","type":"IssueCommentEvent","repo":{"name":"bad"},"payload":{}}]`),
		"/repositories/123/issues/7": func(w http.ResponseWriter, r *http.Request) { http.Error(w, "unavailable", status) },
		"/repositories/123/issues/8": body(`{"id":8,"title":"Healthy","user":{"id":1,"login":"author"},"created_at":"2026-01-01T00:00:00Z"}`),
	})
	st := testutil.NewTestStore(t)
	summary, err := NewSyncer(st, client).Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, summary.Added)
	assert.Equal(t, 1, summary.Skipped)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT message_count FROM conversations WHERE source_id = ? AND source_conversation_id = ?`, summary.SourceID, "123#8").Scan(&count))
	assert.Equal(t, 1, count)
	threads, err := followedThreads(t.Context(), st, summary.SourceID)
	require.NoError(t, err)
	require.Len(t, threads, 2)
	for _, thread := range threads {
		assert.False(t, thread.CheckedAt.IsZero())
	}
	status = http.StatusInternalServerError
	second, err := NewSyncer(st, client).Sync(t.Context())
	require.ErrorContains(t, err, "fetch 123#7")
	assert.Equal(t, 1, second.Failed)
	assert.Zero(t, second.Added)
}

func TestArchiveRenamedAccount(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(t.Context(), SourceType, "1")
	require.NoError(t, err)
	thread := threadState{RepoID: 123, Number: 7}
	messages := []threadMessage{{key: "one", sender: &github.User{ID: github.Ptr(int64(2)), Login: github.Ptr("old")}}, {key: "two", sender: &github.User{ID: github.Ptr(int64(2)), Login: github.Ptr("new")}}, {key: "three", sender: &github.User{ID: github.Ptr(int64(3)), Login: github.Ptr("old")}}, {key: "deleted", sender: &github.User{ID: github.Ptr(int64(4))}}, {key: "bot", sender: &github.User{Login: github.Ptr("Helper[bot]"), Type: github.Ptr("Bot")}}}
	for i := range messages {
		messages[i].kind = "github_comment"
		messages[i].sent = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	_, err = archiveMessages(t.Context(), messageimport.NewWriter(st, source, messageimport.WithSenderIdentifierType("github")), thread, "Example", messages)
	require.NoError(t, err)
	old, _, err := st.ParticipantByIdentifierContext(t.Context(), "github", "old")
	require.NoError(t, err)
	newID, _, err := st.ParticipantByIdentifierContext(t.Context(), "github", "new")
	require.NoError(t, err)
	assert.NotZero(t, old)
	assert.NotZero(t, newID)
	assert.NotEqual(t, old, newID)
	known, err := st.MessageExistsBatchContext(t.Context(), source.ID, []string{"deleted", "three", "bot"})
	require.NoError(t, err)
	var sender sql.NullInt64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE id = ?`, known["deleted"]).Scan(&sender))
	ghost, _, err := st.ParticipantByIdentifierContext(t.Context(), "github", "ghost")
	require.NoError(t, err)
	assert.Equal(t, sql.NullInt64{Int64: ghost, Valid: true}, sender)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE id = ?`, known["three"]).Scan(&sender))
	assert.Equal(t, sql.NullInt64{Int64: old, Valid: true}, sender)
	bot, _, err := st.ParticipantByIdentifierContext(t.Context(), "github", "helper[bot]")
	require.NoError(t, err)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT sender_id FROM messages WHERE id = ?`, known["bot"]).Scan(&sender))
	assert.Equal(t, sql.NullInt64{Int64: bot, Valid: true}, sender)
}

func TestSyncSkipsNewerOrMalformedState(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(t.Context(), SourceType, "1")
	require.NoError(t, err)
	id, err := st.EnsureConversationWithTypeContext(t.Context(), source.ID, "123#7", "github_thread", "")
	require.NoError(t, err)
	const future = `{"github_v1":{"etag":"old"},"github_v2":{"future":true}}`
	require.NoError(t, st.SetConversationMetadataContext(t.Context(), id, sql.NullString{String: future, Valid: true}))
	bad, err := st.EnsureConversationWithTypeContext(t.Context(), source.ID, "123#9", "github_thread", "")
	require.NoError(t, err)
	require.NoError(t, st.SetConversationMetadataContext(t.Context(), bad, sql.NullString{String: `{"github_v1":{"etag":42}}`, Valid: true}))
	var fetched bool
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/users/author/events":       body(`[{"type":"IssuesEvent","repo":{"id":123},"payload":{"action":"opened","issue":{"number":8}}}]`),
		"/repositories/123/issues/7": func(w http.ResponseWriter, r *http.Request) { fetched = true },
		"/repositories/123/issues/9": func(w http.ResponseWriter, r *http.Request) { fetched = true },
		"/repositories/123/issues/8": body(`{"id":8,"title":"Healthy","user":{"login":"author"}}`),
	})
	summary, err := NewSyncer(st, client).Sync(t.Context())
	require.NoError(t, err)
	assert.False(t, fetched)
	assert.Equal(t, 2, summary.Skipped)
	assert.Equal(t, 1, summary.Added)
	metadata, err := st.GetConversationMetadataContext(t.Context(), id)
	require.NoError(t, err)
	assert.JSONEq(t, future, metadata.String)
}

func TestSyncRepositoryRenameAndNameReuse(t *testing.T) {
	var run int
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/users/author/events": func(w http.ResponseWriter, r *http.Request) {
			if run == 0 {
				_, _ = fmt.Fprint(w, `[{"type":"IssuesEvent","repo":{"id":123,"name":"old/repo"},"payload":{"action":"opened","issue":{"number":7}}}]`)
			} else {
				_, _ = fmt.Fprint(w, `[{"type":"IssueCommentEvent","repo":{"id":123,"name":"new/repo"},"payload":{"issue":{"number":7}}},{"type":"IssuesEvent","repo":{"id":456,"name":"old/repo"},"payload":{"action":"opened","issue":{"number":7}}}]`)
			}
		},
		"/repositories/123/issues/7": body(`{"id":11,"title":"First","repository_url":"https://api.github.com/repos/new/repo","user":{"login":"author"},"created_at":"2026-01-01T00:00:00Z"}`),
		"/repositories/456/issues/7": body(`{"id":12,"title":"Second","repository_url":"https://api.github.com/repos/old/repo","user":{"login":"author"},"created_at":"2026-01-01T00:00:00Z"}`),
	})
	st := testutil.NewTestStore(t)
	syncer := NewSyncer(st, client)
	first, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, first.Added)
	run++
	second, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, second.Added)
	ids, err := st.ListSourceConversationIDsContext(t.Context(), first.SourceID)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"123#7", "456#7"}, ids)
}

func TestSyncGoneDiscussionIsSkipped(t *testing.T) {
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/graphql": func(w http.ResponseWriter, r *http.Request) {
			switch query := graphQLQuery(t, r); {
			case strings.Contains(query, "repositoryDiscussions("):
				_, _ = fmt.Fprint(w, `{"data":{"viewer":{"activity":{"nodes":[{"id":"D1"}],"pageInfo":{}}}}}`)
			default:
				_, _ = fmt.Fprint(w, `{"data":{"viewer":{},"node":null}}`)
			}
		},
	})
	st := testutil.NewTestStore(t)
	summary, err := NewSyncer(st, client).Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, summary.Skipped)
	threads, err := followedThreads(t.Context(), st, summary.SourceID)
	require.NoError(t, err)
	require.Len(t, threads, 1)
	assert.Equal(t, "D1", threads[0].key())
}

func TestSyncRetryRepairsConversationStats(t *testing.T) {
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/users/author/events":       body(`[{"type":"IssuesEvent","repo":{"id":123},"payload":{"action":"opened","issue":{"number":7}}}]`),
		"/repositories/123/issues/7": body(`{"id":11,"number":7,"title":"Example","body":"Opening","user":{"login":"author"},"created_at":"2026-01-01T00:00:00Z"}`),
	})
	st := testutil.NewTestStore(t)
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER fail_stats BEFORE UPDATE OF message_count ON conversations BEGIN SELECT RAISE(FAIL, 'stats unavailable'); END`)
	require.NoError(t, err)
	syncer := NewSyncer(st, client)
	first, err := syncer.Sync(t.Context())
	require.ErrorContains(t, err, "stats unavailable")
	known, err := st.MessageExistsBatchContext(t.Context(), first.SourceID, []string{"issue:11"})
	require.NoError(t, err)
	require.Len(t, known, 1)
	_, err = st.DB().ExecContext(t.Context(), `DROP TRIGGER fail_stats`)
	require.NoError(t, err)
	second, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Zero(t, second.Added)
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT message_count FROM conversations WHERE source_id = ? AND source_conversation_id = ?`, first.SourceID, "123#7").Scan(&count))
	assert.Equal(t, 1, count)
}

func TestSyncRetriesNewThreadAfterFeedExpires(t *testing.T) {
	first := true
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/users/author/events": func(w http.ResponseWriter, r *http.Request) {
			if first {
				_, _ = fmt.Fprint(w, `[{"type":"IssuesEvent","repo":{"id":123},"payload":{"action":"opened","issue":{"number":7}}}]`)
			} else {
				_, _ = fmt.Fprint(w, `[]`)
			}
		},
		"/repositories/123/issues/7": func(w http.ResponseWriter, r *http.Request) {
			if first {
				http.Error(w, "temporary", http.StatusInternalServerError)
			} else {
				_, _ = fmt.Fprint(w, `{"id":7,"body":"Opening","user":{"login":"author"},"created_at":"2026-01-01T00:00:00Z"}`)
			}
		},
	})
	syncer := NewSyncer(testutil.NewTestStore(t), client)
	_, err := syncer.Sync(t.Context())
	require.Error(t, err)
	first = false
	summary, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, summary.Added)
}
