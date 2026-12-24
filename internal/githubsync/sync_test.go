package githubsync

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/google/go-github/v88/github"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/messageimport"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/store"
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
	t.Helper()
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
	t.Helper()
	var request struct {
		Query string `json:"query"`
	}
	if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&request)) {
		return ""
	}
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
	known, err := st.MessageExistsBatchContext(t.Context(), summary.SourceID, []string{"issue:11", "comment:12", "event:13"})
	require.NoError(t, err)
	assert.Len(t, known, 3)
	participant, _, err := st.ParticipantByIdentifierContext(t.Context(), "github", "maintainer")
	require.NoError(t, err)
	assert.Equal(t, preexisting, participant)
	var sender sql.NullInt64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT sender_id FROM messages WHERE id = ?`), known["comment:12"]).Scan(&sender))
	assert.Equal(t, sql.NullInt64{Int64: preexisting, Valid: true}, sender)
}

func TestSyncInlineReviewCommentsSearchableByFile(t *testing.T) {
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/users/author/events":       body(`[{"type":"PullRequestEvent","repo":{"id":123},"payload":{"action":"opened","number":8}}]`),
		"/repositories/123/issues/8": body(`{"id":20,"number":8,"title":"Guide edits","body":"Opening","user":{"login":"author"},"pull_request":{"url":"https://example.test/pulls/8"},"created_at":"2026-01-01T00:00:00Z"}`),
		"/repositories/123/pulls/8":  body(`{}`),
		"/repositories/123/pulls/8/comments": body(`[
			{"id":31,"path":"guide/woodbridge.md","line":15,"body":"Update timetable here","user":{"login":"reviewer"},"created_at":"2026-01-02T00:00:00Z"},
			{"id":32,"path":"guide/lakeside.md","line":39,"body":"Update timetable here","user":{"login":"reviewer"},"created_at":"2026-01-02T00:00:01Z"},
			{"id":33,"path":"guide/harbor.md","subject_type":"file","body":"Rename this file","user":{"login":"reviewer"},"created_at":"2026-01-02T00:00:02Z"},
			{"id":34,"path":"guide/outdated.md","original_line":22,"body":"Fix ferry schedule","user":{"login":"reviewer"},"created_at":"2026-01-02T00:00:03Z"}]`),
	})
	st := testutil.NewTestStore(t)
	_, err := NewSyncer(st, client).Sync(t.Context())
	require.NoError(t, err)

	for query, want := range map[string][]string{
		"woodbridge": {"review_comment:31"},
		"lakeside":   {"review_comment:32"},
		"harbor":     {"review_comment:33"},
		"outdated":   {"review_comment:34"},
		"timetable":  {"review_comment:31", "review_comment:32"},
	} {
		found, _, err := st.SearchMessagesContext(t.Context(), query, 0, 10)
		require.NoError(t, err, query)
		var got []string
		for _, message := range found {
			got = append(got, message.SourceMessageID)
		}
		slices.Sort(got)
		assert.Equal(t, want, got, query)
	}

	bodies := map[string]string{}
	for _, key := range []string{"review_comment:31", "review_comment:32", "review_comment:33", "review_comment:34"} {
		var text string
		require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT body_text FROM message_bodies WHERE message_id = (SELECT id FROM messages WHERE source_message_id = ?)`), key).Scan(&text))
		bodies[key] = strings.TrimSpace(text)
	}
	assert.Equal(t, map[string]string{
		"review_comment:31": "guide/woodbridge.md:15\n\nUpdate timetable here",
		"review_comment:32": "guide/lakeside.md:39\n\nUpdate timetable here",
		"review_comment:33": "guide/harbor.md\n\nRename this file",
		"review_comment:34": "guide/outdated.md:22\n\nFix ferry schedule",
	}, bodies)
}

func TestSyncClearedReviewSummaryLeavesSearch(t *testing.T) {
	var summary, note, etag string
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/users/author/events": body(`[{"type":"PullRequestEvent","repo":{"id":123},"payload":{"action":"opened","number":8}}]`),
		"/repositories/123/issues/8": func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("If-None-Match") == etag {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", etag)
			_, _ = fmt.Fprint(w, `{"id":20,"number":8,"title":"Guide edits","body":"Opening","user":{"login":"author"},"pull_request":{"url":"https://example.test/pulls/8"},"created_at":"2026-01-01T00:00:00Z"}`)
		},
		"/repositories/123/pulls/8": body(`{}`),
		"/repositories/123/issues/8/timeline": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, `[
				{"id":30,"event":"reviewed","state":"commented","body":%q,"user":{"login":"reviewer"},"submitted_at":"2026-01-02T00:00:00Z"},
				{"id":31,"event":"reviewed","state":"commented","body":"","user":{"login":"reviewer"},"submitted_at":"2026-01-02T00:00:01Z"}]`, summary)
		},
		"/repositories/123/pulls/8/comments": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = fmt.Fprintf(w, `[{"id":40,"path":"guide/route.md","line":15,"body":%q,"user":{"login":"reviewer"},"created_at":"2026-01-02T00:00:00Z"}]`, note)
		},
	})
	st := testutil.NewTestStore(t)
	syncer := NewSyncer(st, client)

	inline, review := []string{"review_comment:40"}, []string{"review:30"}
	for i, step := range []struct {
		name, summary, note string
		hits                map[string][]string
		archived            []string
	}{
		{"empty", "", "Mention ferries", map[string][]string{"ferries": inline}, []string{"issue:20", "review_comment:40"}},
		{"added", "Use Westgate", "Mention ferries", map[string][]string{"Westgate": review, "ferries": inline}, []string{"issue:20", "review:30", "review_comment:40"}},
		{"replaced", "Use Northgate", "Mention ferries", map[string][]string{"Westgate": nil, "Northgate": review, "ferries": inline}, []string{"issue:20", "review:30", "review_comment:40"}},
		{"cleared", "", "Mention trams", map[string][]string{"Westgate": nil, "Northgate": nil, "ferries": nil, "trams": inline}, []string{"issue:20", "review:30", "review_comment:40"}},
		{"restored", "Use Eastgate", "Mention trams", map[string][]string{"Northgate": nil, "Eastgate": review, "trams": inline}, []string{"issue:20", "review:30", "review_comment:40"}},
	} {
		summary, note, etag = step.summary, step.note, fmt.Sprintf(`"v%d"`, i)
		result, err := syncer.Sync(t.Context())
		require.NoError(t, err, step.name)
		for query, want := range step.hits {
			found, _, err := st.SearchMessagesContext(t.Context(), query, 0, 10)
			require.NoError(t, err, "%s: %s", step.name, query)
			var got []string
			for _, message := range found {
				got = append(got, message.SourceMessageID)
			}
			assert.Equal(t, want, got, "%s: %s", step.name, query)
		}
		known, err := st.MessageExistsBatchContext(t.Context(), result.SourceID, []string{"issue:20", "review:30", "review:31", "review_comment:40"})
		require.NoError(t, err, step.name)
		assert.ElementsMatch(t, step.archived, slices.Collect(maps.Keys(known)), step.name)
		if step.name == "cleared" {
			var text, snippet string
			require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT b.body_text, m.snippet FROM messages m JOIN message_bodies b ON b.message_id = m.id WHERE m.id = ?`), known["review:30"]).Scan(&text, &snippet))
			assert.Equal(t, "commented", strings.TrimSpace(text))
			assert.Equal(t, "commented", snippet)
		}
	}
}

func TestSyncPreservesIdentityChoices(t *testing.T) {
	for _, keepOther := range []bool{false, true} {
		t.Run(fmt.Sprintf("keepOther=%t", keepOther), func(t *testing.T) {
			st := testutil.NewTestStore(t)
			syncer := NewSyncer(st, fakeGitHub(t, nil))
			first, err := syncer.Sync(t.Context())
			require.NoError(t, err)
			if keepOther {
				require.NoError(t, st.AddAccountIdentityContext(t.Context(), first.SourceID, "other", "manual"))
			}
			_, err = identityops.Remove(t.Context(), st, identityops.RemoveRequest{
				SourceID: first.SourceID, Identifier: "author",
			})
			require.NoError(t, err)
			_, err = syncer.Sync(t.Context())
			require.NoError(t, err)
			identities, err := st.ListAccountIdentitiesContext(t.Context(), first.SourceID)
			require.NoError(t, err)
			if keepOther {
				require.Len(t, identities, 1)
				assert.Equal(t, "other", identities[0].Address)
			} else {
				assert.Empty(t, identities)
			}
		})
	}
}

func TestSyncConfirmsOwnerBeforeWritingMessages(t *testing.T) {
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/users/author/events":       body(`[{"type":"IssuesEvent","repo":{"id":123},"payload":{"action":"opened","issue":{"number":7}}}]`),
		"/repositories/123/issues/7": body(`{"id":11,"number":7,"title":"Example","body":"Opening","user":{"login":"author"},"created_at":"2026-01-01T00:00:00Z"}`),
	})
	st := testutil.NewTestStore(t)
	summary, err := NewSyncer(st, client).Sync(t.Context())
	require.NoError(t, err)
	known, err := st.MessageExistsBatchContext(t.Context(), summary.SourceID, []string{"issue:11"})
	require.NoError(t, err)
	require.Contains(t, known, "issue:11")
	var fromMe bool
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT is_from_me FROM messages WHERE id = ?`), known["issue:11"]).Scan(&fromMe))
	assert.True(t, fromMe)
}

func TestSyncLateReplyAndValidators(t *testing.T) {
	var revision int
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/users/author/events": func(w http.ResponseWriter, _ *http.Request) {
			if revision > 0 {
				_, _ = fmt.Fprint(w, `[]`)
				return
			}
			_, _ = fmt.Fprint(w, `[{"type":"IssuesEvent","repo":{"id":123},"payload":{"action":"opened","issue":{"number":7}}}]`)
		},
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
}

func TestSyncGoneAndThreadErrors(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusGone} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			eventTime := "2026-01-01T00:00:00Z"
			var requests int
			client := fakeGitHub(t, map[string]http.HandlerFunc{
				"/users/author/events": func(w http.ResponseWriter, _ *http.Request) {
					_, _ = fmt.Fprintf(w, `[{"type":"IssueCommentEvent","created_at":%q,"repo":{"id":123},"payload":{"issue":{"number":7}}},{"type":"IssuesEvent","repo":{"id":123},"payload":{"action":"opened","issue":{"number":8}}}]`, eventTime)
				},
				"/repositories/123/issues/7": func(w http.ResponseWriter, _ *http.Request) {
					requests++
					http.Error(w, "unavailable", status)
				},
				"/repositories/123/issues/8": body(`{"id":8,"title":"Healthy","user":{"login":"author"},"created_at":"2026-01-01T00:00:00Z"}`),
			})
			st := testutil.NewTestStore(t)
			syncer := NewSyncer(st, client)
			first, err := syncer.Sync(t.Context())
			require.NoError(t, err)
			assert.Equal(t, 1, first.Added)
			assert.Equal(t, 1, first.Skipped)
			threads, err := followedThreads(t.Context(), st, first.SourceID)
			require.NoError(t, err)
			require.Len(t, threads, 2)
			assert.True(t, threads[slices.IndexFunc(threads, func(t threadState) bool { return t.Number == 7 })].Unfollowed)
			_, err = syncer.Sync(t.Context())
			require.NoError(t, err)
			assert.Equal(t, 1, requests, "a gone thread is not polled again")
			eventTime = "2026-01-02T00:00:00Z"
			_, err = syncer.Sync(t.Context())
			require.NoError(t, err)
			assert.Equal(t, 2, requests, "newer activity follows the thread again")
		})
	}
	t.Run("server error keeps following", func(t *testing.T) {
		var requests int
		client := fakeGitHub(t, map[string]http.HandlerFunc{
			"/users/author/events": body(`[{"type":"IssuesEvent","repo":{"id":123},"payload":{"action":"opened","issue":{"number":7}}}]`),
			"/repositories/123/issues/7": func(w http.ResponseWriter, _ *http.Request) {
				requests++
				http.Error(w, "unavailable", http.StatusInternalServerError)
			},
		})
		st := testutil.NewTestStore(t)
		syncer := NewSyncer(st, client)
		summary, err := syncer.Sync(t.Context())
		require.ErrorContains(t, err, "fetch 123#7")
		assert.Equal(t, 1, summary.Failed)
		_, err = syncer.Sync(t.Context())
		require.Error(t, err)
		assert.Equal(t, 2, requests)
	})
	t.Run("discussion", func(t *testing.T) {
		var fetches int
		client := fakeGitHub(t, map[string]http.HandlerFunc{
			"/graphql": func(w http.ResponseWriter, r *http.Request) {
				switch query := graphQLQuery(t, r); {
				case strings.Contains(query, "repositoryDiscussions("):
					_, _ = fmt.Fprint(w, `{"data":{"viewer":{"activity":{"nodes":[{"id":"D1","updatedAt":"2026-01-01T00:00:00Z"}],"pageInfo":{}}}}}`)
				case strings.Contains(query, "repositoryDiscussionComments("):
					_, _ = fmt.Fprint(w, `{"data":{"viewer":{}}}`)
				default:
					fetches++
					_, _ = fmt.Fprint(w, `{"data":{"node":null},"errors":[{"type":"NOT_FOUND","path":["node"],"message":"Could not resolve to a node with the global id of 'D1'"}]}`)
				}
			},
		})
		st := testutil.NewTestStore(t)
		syncer := NewSyncer(st, client)
		summary, err := syncer.Sync(t.Context())
		require.NoError(t, err)
		assert.Equal(t, 1, summary.Skipped)
		threads, err := followedThreads(t.Context(), st, summary.SourceID)
		require.NoError(t, err)
		require.Len(t, threads, 1)
		assert.Equal(t, "D1", threads[0].key())
		assert.True(t, threads[0].Unfollowed)
		_, err = syncer.Sync(t.Context())
		require.NoError(t, err)
		assert.Equal(t, 1, fetches)
	})
}

func TestSyncDiscussionRefetchesOnlyWhenUpdated(t *testing.T) {
	updatedAt, comments := "2026-01-01T00:00:00Z", ""
	var fetches int
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/graphql": func(w http.ResponseWriter, r *http.Request) {
			switch query := graphQLQuery(t, r); {
			case strings.Contains(query, "repositoryDiscussionComments("):
				discussion := `{"id":"D1"}`
				if strings.Contains(query, "discussion { id updatedAt }") {
					discussion = fmt.Sprintf(`{"id":"D1","updatedAt":%q}`, updatedAt)
				}
				_, _ = fmt.Fprintf(w, `{"data":{"viewer":{"activity":{"nodes":[{"discussion":%s}],"pageInfo":{}}}}}`, discussion)
			case strings.Contains(query, "repositoryDiscussions("):
				_, _ = fmt.Fprint(w, `{"data":{"viewer":{}}}`)
			default:
				fetches++
				_, _ = fmt.Fprintf(w, `{"data":{"node":{"id":"D1","title":"Hello","body":"Opening","createdAt":"2026-01-01T00:00:00Z","author":{"login":"Other"},"comments":{"nodes":[%s],"pageInfo":{}}}}}`, comments)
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
	assert.Equal(t, 1, fetches, "an unchanged discussion is not refetched")
	updatedAt, comments = "2026-01-02T00:00:00Z", `{"id":"C1","body":"Late","createdAt":"2026-01-02T00:00:00Z","author":{"login":"Other"},"replies":{"pageInfo":{}}}`
	third, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, third.Added)
	assert.Equal(t, 2, fetches)
}

func TestSyncDiscussionMissingFromDiscovery(t *testing.T) {
	listed, updatedAt, comments := true, "2026-01-01T00:00:00Z", ""
	var fetches int
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/graphql": func(w http.ResponseWriter, r *http.Request) {
			switch query := graphQLQuery(t, r); {
			case strings.Contains(query, "repositoryDiscussionComments("):
				nodes := ""
				if listed {
					nodes = fmt.Sprintf(`{"discussion":{"id":"D1","updatedAt":%q}}`, updatedAt)
				}
				_, _ = fmt.Fprintf(w, `{"data":{"viewer":{"activity":{"nodes":[%s],"pageInfo":{}}}}}`, nodes)
			case strings.Contains(query, "repositoryDiscussions("):
				_, _ = fmt.Fprint(w, `{"data":{"viewer":{}}}`)
			case strings.Contains(query, "nodes(ids:"):
				_, _ = fmt.Fprintf(w, `{"data":{"nodes":[{"id":"D1","updatedAt":%q}]}}`, updatedAt)
			default:
				fetches++
				_, _ = fmt.Fprintf(w, `{"data":{"node":{"id":"D1","title":"Hello","body":"Opening","createdAt":"2026-01-01T00:00:00Z","author":{"login":"Other"},"comments":{"nodes":[%s],"pageInfo":{}}}}}`, comments)
			}
		},
	})
	st := testutil.NewTestStore(t)
	syncer := NewSyncer(st, client)
	_, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	// The account's only comment was deleted, so discovery stops listing D1.
	listed = false
	_, err = syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, fetches, "an unchanged discussion is not refetched")
	updatedAt, comments = "2026-01-02T00:00:00Z", `{"id":"C1","body":"Late","createdAt":"2026-01-02T00:00:00Z","author":{"login":"Other"},"replies":{"pageInfo":{}}}`
	summary, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, summary.Added)
	assert.Equal(t, 2, fetches)
}

func TestSyncUnfollowsDiscussionMissingFromLookup(t *testing.T) {
	listed, lookup := true, "unavailable"
	updatedAt := "2026-01-01T00:00:00Z"
	var lookups, fetches int
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/graphql": func(w http.ResponseWriter, r *http.Request) {
			switch query := graphQLQuery(t, r); {
			case strings.Contains(query, "repositoryDiscussionComments("):
				nodes := ""
				if listed {
					nodes = fmt.Sprintf(`{"discussion":{"id":"D1","updatedAt":%q}}`, updatedAt)
				}
				_, _ = fmt.Fprintf(w, `{"data":{"viewer":{"activity":{"nodes":[%s],"pageInfo":{}}}}}`, nodes)
			case strings.Contains(query, "repositoryDiscussions("):
				_, _ = fmt.Fprint(w, `{"data":{"viewer":{}}}`)
			case strings.Contains(query, "nodes(ids:"):
				lookups++
				if lookup == "unavailable" {
					http.Error(w, "unavailable", http.StatusBadGateway)
					return
				}
				_, _ = fmt.Fprint(w, `{"data":{"nodes":[null]},"errors":[{"type":"NOT_FOUND","path":["nodes",0],"message":"Could not resolve to a node with the global id of 'D1'"}]}`)
			default:
				fetches++
				_, _ = fmt.Fprint(w, `{"data":{"node":{"id":"D1","title":"Hello","body":"Opening","createdAt":"2026-01-01T00:00:00Z","author":{"login":"Other"},"comments":{"pageInfo":{}}}}}`)
			}
		},
	})
	st := testutil.NewTestStore(t)
	syncer := NewSyncer(st, client)
	first, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	listed = false
	_, err = syncer.Sync(t.Context())
	require.Error(t, err, "a failed lookup is reported and retried")
	lookup = "missing"
	second, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, second.Skipped)
	threads, err := followedThreads(t.Context(), st, first.SourceID)
	require.NoError(t, err)
	require.Len(t, threads, 1)
	assert.True(t, threads[0].Unfollowed)
	_, err = syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, lookups, "an unfollowed discussion is not looked up again")
	assert.Equal(t, 1, fetches)
	listed, updatedAt = true, "2026-01-02T00:00:00Z"
	_, err = syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, fetches, "newer activity follows the discussion again")
}

func TestSyncStopsFollowingLongClosedThreads(t *testing.T) {
	requests := map[int]int{}
	recent := time.Now().Add(-24 * time.Hour).UTC().Format(time.RFC3339)
	issue := func(number int, closedAt string) http.HandlerFunc {
		return func(w http.ResponseWriter, _ *http.Request) {
			requests[number]++
			_, _ = fmt.Fprintf(w, `{"id":%d,"state":"closed","closed_at":%q,"title":"Closed","user":{"login":"author"},"created_at":"2020-01-01T00:00:00Z"}`, number, closedAt)
		}
	}
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/users/author/events":       body(`[{"type":"IssuesEvent","created_at":"2020-01-01T00:00:00Z","repo":{"id":123},"payload":{"action":"opened","issue":{"number":7}}},{"type":"IssuesEvent","created_at":"2020-01-01T00:00:00Z","repo":{"id":123},"payload":{"action":"opened","issue":{"number":8}}}]`),
		"/repositories/123/issues/7": issue(7, "2020-02-01T00:00:00Z"),
		"/repositories/123/issues/8": issue(8, recent),
	})
	st := testutil.NewTestStore(t)
	syncer := NewSyncer(st, client)
	for range 3 {
		_, err := syncer.Sync(t.Context())
		require.NoError(t, err)
	}
	assert.Equal(t, map[int]int{7: 1, 8: 3}, requests)
}

func TestArchiveSenderLogins(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(t.Context(), SourceType, "1")
	require.NoError(t, err)
	thread := threadState{RepoID: 123, Number: 7}
	messages := []threadMessage{{key: "one", sender: &github.User{Login: new("old")}}, {key: "two", sender: &github.User{Login: new("new")}}, {key: "three", sender: &github.User{Login: new("old")}}, {key: "deleted"}}
	for i := range messages {
		messages[i].kind = "github_comment"
		messages[i].sent = time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	}
	_, err = archiveMessages(t.Context(), st, source.ID, messageimport.NewWriter(st, source, messageimport.WithSenderIdentifierType("github")), thread, "Example", messages)
	require.NoError(t, err)
	old, _, err := st.ParticipantByIdentifierContext(t.Context(), "github", "old")
	require.NoError(t, err)
	newID, _, err := st.ParticipantByIdentifierContext(t.Context(), "github", "new")
	require.NoError(t, err)
	assert.NotZero(t, old)
	assert.NotZero(t, newID)
	assert.NotEqual(t, old, newID)
	known, err := st.MessageExistsBatchContext(t.Context(), source.ID, []string{"deleted", "three"})
	require.NoError(t, err)
	var sender sql.NullInt64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT sender_id FROM messages WHERE id = ?`), known["deleted"]).Scan(&sender))
	ghost, _, err := st.ParticipantByIdentifierContext(t.Context(), "github", "ghost")
	require.NoError(t, err)
	assert.Equal(t, sql.NullInt64{Int64: ghost, Valid: true}, sender)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT sender_id FROM messages WHERE id = ?`), known["three"]).Scan(&sender))
	assert.Equal(t, sql.NullInt64{Int64: old, Valid: true}, sender)
}

func TestSyncSkipsMalformedState(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(t.Context(), SourceType, "1")
	require.NoError(t, err)
	bad, err := st.EnsureConversationWithTypeContext(t.Context(), source.ID, "123#9", "github_thread", "")
	require.NoError(t, err)
	const malformed = `{"github_v1":{"etag":42}}`
	require.NoError(t, st.SetConversationMetadataContext(t.Context(), bad, sql.NullString{String: malformed, Valid: true}))
	var fetched bool
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/users/author/events":       body(`[{"type":"IssuesEvent","repo":{"id":123},"payload":{"action":"opened","issue":{"number":8}}}]`),
		"/repositories/123/issues/9": func(w http.ResponseWriter, r *http.Request) { fetched = true },
		"/repositories/123/issues/8": body(`{"id":8,"title":"Healthy","user":{"login":"author"},"created_at":"2026-01-01T00:00:00Z"}`),
	})
	summary, err := NewSyncer(st, client).Sync(t.Context())
	require.NoError(t, err)
	assert.False(t, fetched)
	assert.Equal(t, 1, summary.Skipped)
	assert.Equal(t, 1, summary.Added)
	metadata, err := st.GetConversationMetadataContext(t.Context(), bad)
	require.NoError(t, err)
	assert.JSONEq(t, malformed, metadata.String)
}

func TestSyncRepositoryRenameAndNameReuse(t *testing.T) {
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/users/author/events":       body(`[{"type":"IssuesEvent","repo":{"id":123,"name":"old/repo"},"payload":{"action":"opened","issue":{"number":7}}},{"type":"IssueCommentEvent","repo":{"id":123,"name":"new/repo"},"payload":{"issue":{"number":7}}},{"type":"IssuesEvent","repo":{"id":456,"name":"old/repo"},"payload":{"action":"opened","issue":{"number":7}}}]`),
		"/repositories/123/issues/7": body(`{"id":11,"title":"First","user":{"login":"author"},"created_at":"2026-01-01T00:00:00Z"}`),
		"/repositories/456/issues/7": body(`{"id":12,"title":"Second","user":{"login":"author"},"created_at":"2026-01-01T00:00:00Z"}`),
	})
	st := testutil.NewTestStore(t)
	syncer := NewSyncer(st, client)
	first, err := syncer.Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 2, first.Added)
	ids, err := st.ListSourceConversationIDsContext(t.Context(), first.SourceID)
	require.NoError(t, err)
	assert.ElementsMatch(t, []string{"123#7", "456#7"}, ids)
}

func TestSyncRetryRepairsConversationStats(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite trigger syntax")
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/users/author/events": body(`[{"type":"IssuesEvent","repo":{"id":123},"payload":{"action":"opened","issue":{"number":7}}}]`),
		"/repositories/123/issues/7": func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("If-None-Match") == `"stable"` {
				w.WriteHeader(http.StatusNotModified)
				return
			}
			w.Header().Set("ETag", `"stable"`)
			_, _ = fmt.Fprint(w, `{"id":11,"number":7,"title":"Example","body":"Opening","user":{"login":"author"},"created_at":"2026-01-01T00:00:00Z"}`)
		},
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
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT message_count FROM conversations WHERE source_id = ? AND source_conversation_id = ?`), first.SourceID, "123#7").Scan(&count))
	assert.Equal(t, 1, count)
}

func TestSyncPreemptionStopsCleanly(t *testing.T) {
	client := testClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/user" {
			_, _ = fmt.Fprint(w, `{"id":1,"login":"author"}`)
			return
		}
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	})
	st := testutil.NewTestStore(t)
	ctx, request := jobctx.WithPreemption(t.Context())
	request()
	summary, err := NewSyncer(st, client).Sync(ctx)
	require.NoError(t, err)
	run, err := st.GetLatestSyncContext(t.Context(), summary.SourceID, 0)
	require.NoError(t, err)
	assert.Equal(t, store.SyncStatusCompleted, run.Status)
}

func TestSyncRateLimitRetriesUncheckedThread(t *testing.T) {
	failed := true
	var order []string
	issue := func(w http.ResponseWriter, r *http.Request) {
		order = append(order, r.URL.Path)
		if strings.HasSuffix(r.URL.Path, "/8") && failed {
			w.Header().Set("X-Ratelimit-Remaining", "0")
			http.Error(w, "rate limited", http.StatusForbidden)
			return
		}
		id := 7
		if strings.HasSuffix(r.URL.Path, "/8") {
			id = 8
		}
		_, _ = fmt.Fprintf(w, `{"id":%d,"user":{"login":"author"},"created_at":"2026-01-01T00:00:00Z"}`, id)
	}
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/users/author/events": func(w http.ResponseWriter, r *http.Request) {
			if !failed {
				_, _ = fmt.Fprint(w, `[]`)
				return
			}
			_, _ = fmt.Fprint(w, `[{"id":"11","type":"IssuesEvent","repo":{"id":123,"name":"example/repo"},"payload":{"action":"opened","issue":{"number":7}}},{"id":"10","type":"IssuesEvent","repo":{"id":123,"name":"example/repo"},"payload":{"action":"opened","issue":{"number":8}}}]`)
		},
		"/repositories/123/issues/7": issue,
		"/repositories/123/issues/8": issue,
	})
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSourceContext(t.Context(), SourceType, "1")
	require.NoError(t, err)
	summary, err := NewSyncer(st, client).Sync(t.Context())
	require.Error(t, err)
	assert.Equal(t, 1, summary.Added)
	run, err := st.GetLatestSyncContext(t.Context(), source.ID, 0)
	require.NoError(t, err)
	assert.Equal(t, store.SyncStatusFailed, run.Status)
	failed = false
	order = nil
	summary, err = NewSyncer(st, client).Sync(t.Context())
	require.NoError(t, err)
	assert.Equal(t, 1, summary.Added)
	require.NotEmpty(t, order)
	assert.Equal(t, "/repositories/123/issues/8", order[0])
}

func TestRateLimitDoesNotBlockOtherAPI(t *testing.T) {
	t.Run("graphql", func(t *testing.T) {
		client := fakeGitHub(t, map[string]http.HandlerFunc{
			"/users/author/events":       body(`[{"type":"IssuesEvent","repo":{"id":123,"name":"example/repo"},"payload":{"action":"opened","issue":{"number":7}}}]`),
			"/graphql":                   body(`{"errors":[{"type":"RATE_LIMITED","message":"limited"}]}`),
			"/repositories/123/issues/7": body(`{"id":7,"title":"Issue","user":{"id":1,"login":"author"},"created_at":"2026-01-01T00:00:00Z"}`),
		})
		st := testutil.NewTestStore(t)
		summary, err := NewSyncer(st, client).Sync(t.Context())
		require.ErrorIs(t, err, errGraphQLRateLimit)
		assert.Equal(t, 1, summary.Added)
	})
	t.Run("rest", func(t *testing.T) {
		client := fakeGitHub(t, map[string]http.HandlerFunc{
			"/users/author/events": func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("X-Ratelimit-Remaining", "0")
				http.Error(w, "limited", http.StatusForbidden)
			},
			"/graphql": func(w http.ResponseWriter, r *http.Request) {
				switch query := graphQLQuery(t, r); {
				case strings.Contains(query, "repositoryDiscussions("):
					_, _ = fmt.Fprint(w, `{"data":{"viewer":{"activity":{"nodes":[{"id":"D1"}],"pageInfo":{}}}}}`)
				default:
					_, _ = fmt.Fprint(w, `{"data":{"viewer":{},"node":{"id":"D1","number":5,"repository":{"nameWithOwner":"Example/Repo"},"title":"Discussion","body":"Hello","createdAt":"2026-01-01T00:00:00Z","author":{"login":"author"},"comments":{"nodes":[],"pageInfo":{}}}}}`)
				}
			},
		})
		st := testutil.NewTestStore(t)
		summary, err := NewSyncer(st, client).Sync(t.Context())
		var rate *github.RateLimitError
		require.ErrorAs(t, err, &rate, "expected REST rate limit")
		assert.Equal(t, 1, summary.Added)
	})
}

func TestSyncArchivesDiscussionsBesideForbiddenOnes(t *testing.T) {
	const forbidden = `{"type":"FORBIDDEN","path":%s,"message":"Resource protected by organization SAML enforcement"}`
	listed := true
	client := fakeGitHub(t, map[string]http.HandlerFunc{
		"/graphql": func(w http.ResponseWriter, r *http.Request) {
			switch query := graphQLQuery(t, r); {
			case strings.Contains(query, "repositoryDiscussions(") && listed:
				_, _ = fmt.Fprintf(w, `{"data":{"viewer":{"activity":{"nodes":[null,{"id":"D1","updatedAt":"2026-01-01T00:00:00Z"}],"pageInfo":{}}}},"errors":[`+forbidden+`]}`, `["viewer","activity","nodes",0]`)
			case strings.Contains(query, "repositoryDiscussionComments(") && listed:
				_, _ = fmt.Fprint(w, `{"data":{"viewer":{"activity":{"nodes":[{"discussion":{"id":"D2","updatedAt":"2026-01-01T00:00:00Z"}}],"pageInfo":{}}}}}`)
			case strings.Contains(query, "viewer"):
				_, _ = fmt.Fprint(w, `{"data":{"viewer":{}}}`)
			case strings.Contains(query, "nodes(ids:"):
				_, _ = fmt.Fprintf(w, `{"data":{"nodes":[null,null]},"errors":[{"type":"NOT_FOUND","path":["nodes",1],"message":"gone"},`+forbidden+`]}`, `["nodes",0]`)
			default:
				_, _ = fmt.Fprint(w, `{"data":{"node":{"id":"D","number":5,"repository":{"nameWithOwner":"Example/Repo"},"title":"Hello","body":"Opening","createdAt":"2026-01-01T00:00:00Z","author":{"login":"Other"},"comments":{"pageInfo":{}}}}}`)
			}
		},
	})
	st := testutil.NewTestStore(t)
	syncer := NewSyncer(st, client)
	first, err := syncer.Sync(t.Context())
	require.NoError(t, err)

	listed = false
	_, err = syncer.Sync(t.Context())
	require.NoError(t, err)
	threads, err := followedThreads(t.Context(), st, first.SourceID)
	require.NoError(t, err)
	unfollowed := map[string]bool{}
	for _, thread := range threads {
		unfollowed[thread.NodeID] = thread.Unfollowed
	}
	assert.Equal(t, map[string]bool{"D1": false, "D2": true}, unfollowed,
		"a refused discussion stays followed, and a deleted one does not")
}
