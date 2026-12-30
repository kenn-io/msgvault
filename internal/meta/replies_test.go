package meta

import (
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// replyFixture is Meta's side of a reply: the send, then the read of the new
// comment. postStatus and getStatus pick each answer.
type replyFixture struct {
	postStatus, getStatus int
	posted, read          string
	requests              []graphWrite
}

func newReplyFixture(t *testing.T, posted, read string) (*replyFixture, *Client) {
	t.Helper()
	f := &replyFixture{postStatus: http.StatusOK, getStatus: http.StatusOK, posted: posted, read: read}
	c := fixtureClient(t, func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		assert.NoError(t, err)
		f.requests = append(f.requests, graphWrite{r.Method, r.URL.Path, string(body)})
		status, response := f.postStatus, f.posted
		if r.Method == http.MethodGet {
			status, response = f.getStatus, f.read
		}
		w.WriteHeader(status)
		_, _ = fmt.Fprint(w, response)
	})
	return f, c
}

func TestReplyToComment(t *testing.T) {
	for _, tt := range []struct {
		name, comment, replyID, posted, read string
		archive                              func(t *testing.T, st *store.Store) *store.Source
		wantRequests                         []graphWrite
	}{
		{"facebook", "100_201", "100_202", `{"id":"100_202"}`,
			`{"id":"100_202","message":"Thanks for asking","created_time":"2026-10-02T12:00:00+0000","from":{"id":"100","name":"Example Page"},"parent":{"id":"100_201"}}`,
			archiveFacebookComment, []graphWrite{
				{http.MethodPost, "/v26.0/100_201/comments", "message=Thanks+for+asking"},
				{http.MethodGet, "/v26.0/100_202", ""},
			}},
		{"instagram", "400", "600", `{"id":"600"}`,
			`{"id":"600","text":"Thanks for asking","timestamp":"2026-10-02T12:00:00+0000","parent_id":"400"}`,
			archiveInstagramComment, []graphWrite{
				{http.MethodPost, "/v26.0/400/replies", "message=Thanks+for+asking"},
				{http.MethodGet, "/v26.0/600", ""},
			}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			st := testutil.NewSQLiteTestStore(t)
			src := tt.archive(t, st)
			parent := message(t, st, src.ID, tt.comment)
			target, err := ResolveCommentTarget(t.Context(), st, parent.ID)
			require.NoError(err)
			f, client := newReplyFixture(t, tt.posted, tt.read)

			setPolicy := func(policy store.DeliveryPolicy, revision int64) {
				t.Helper()
				_, err := st.SetDeliveryPolicyContext(t.Context(), store.DeliveryPolicyWrite{
					SourceID: src.ID, Policy: policy, ExpectedRevision: revision, Actor: "owner", Reason: "fixture",
				})
				require.NoError(err)
			}
			if tt.name == "facebook" {
				setPolicy(store.DeliveryOff, 1)
				_, err = ReplyToComment(t.Context(), st, client, target, "Thanks for asking")
				require.ErrorContains(err, "account sending is off")
				assert.Empty(f.requests)
				_, err = st.LatestMetaCommentReplyContext(t.Context(), src.ID, target.CommentID, "Thanks for asking")
				require.ErrorIs(err, sql.ErrNoRows)
				setPolicy(store.DeliveryDraftOnly, 2)
				_, err = ReplyToComment(t.Context(), st, client, target, "Thanks for asking")
				require.ErrorContains(err, "set send_allowed or remove the account rule")
				assert.Empty(f.requests)
				setPolicy(store.DeliverySendAllowed, 3)
			}
			replyID, err := ReplyToComment(t.Context(), st, client, target, "Thanks for asking")
			require.NoError(err)
			assert.Equal(tt.replyID, replyID)
			assert.Equal(tt.wantRequests, f.requests)
			reply := message(t, st, src.ID, tt.replyID)
			assert.Equal(parent.ID, reply.ReplyToMessageID.Int64)
			assert.Equal(parent.ConversationID, reply.ConversationID)
			body, err := st.GetMessageBodyText(t.Context(), reply.ID)
			require.NoError(err)
			assert.Equal("Thanks for asking", body)

			_, err = ReplyToComment(t.Context(), st, client, target, "Thanks for asking")
			require.ErrorIs(err, ErrReplySent)
			assert.Len(f.requests, 2, "an identical reply is not sent twice")
			if tt.name == "facebook" {
				// The account veto takes precedence over duplicate detection.
				setPolicy(store.DeliveryOff, 4)
				_, err = ReplyToComment(t.Context(), st, client, target, "Thanks for asking")
				require.ErrorContains(err, "account sending is off")
				assert.Len(f.requests, 2)
			}
		})
	}
}

func TestReplyToCommentOutcomes(t *testing.T) {
	const posted = `{"id":"100_202"}`
	const read = `{"id":"100_202","message":"Thanks","from":{"id":"100","name":"Example Page"},"parent":{"id":"100_201"}}`
	setup := func(t *testing.T) (*store.Store, CommentTarget, *replyFixture, *Client) {
		t.Helper()
		st := testutil.NewSQLiteTestStore(t)
		src := archiveFacebookComment(t, st)
		target, err := ResolveCommentTarget(t.Context(), st, message(t, st, src.ID, "100_201").ID)
		require.NoError(t, err)
		f, client := newReplyFixture(t, posted, read)
		return st, target, f, client
	}
	posts := func(f *replyFixture) int {
		n := 0
		for _, request := range f.requests {
			if request.method == http.MethodPost {
				n++
			}
		}
		return n
	}

	t.Run("lost answer blocks a resend until cleared", func(t *testing.T) {
		assert, require := assert.New(t), require.New(t)
		st, target, f, client := setup(t)
		f.postStatus = http.StatusBadGateway
		_, err := ReplyToComment(t.Context(), st, client, target, "Thanks")
		require.ErrorIs(err, ErrReplyUnknown)
		f.postStatus = http.StatusOK
		_, err = ReplyToComment(t.Context(), st, client, target, "Thanks")
		require.ErrorIs(err, ErrReplyUnknown)
		assert.Equal(1, posts(f), "the unknown reply blocks an identical send")
		_, err = ReplyToComment(t.Context(), st, client, target, "Thanks, again")
		require.NoError(err, "a different reply is not blocked")

		require.NoError(ClearUnknownReply(t.Context(), st, target, "Thanks"))
		_, err = ReplyToComment(t.Context(), st, client, target, "Thanks")
		require.NoError(err)
		assert.Equal(3, posts(f))
		require.Error(ClearUnknownReply(t.Context(), st, target, "Thanks"), "a sent reply cannot be cleared")
	})
	t.Run("refused reply can be sent again", func(t *testing.T) {
		require := require.New(t)
		st, target, f, client := setup(t)
		f.postStatus = http.StatusBadRequest
		_, err := ReplyToComment(t.Context(), st, client, target, "Thanks")
		require.ErrorAs(err, new(*APIError))
		require.NotErrorIs(err, ErrReplyUnknown)
		f.postStatus = http.StatusOK
		_, err = ReplyToComment(t.Context(), st, client, target, "Thanks")
		require.NoError(err)
		assert.Equal(t, 2, posts(f))
	})
}

func TestReplyArchiveMatchesLaterSync(t *testing.T) {
	for _, tt := range []struct {
		name, readFrom string
		syncFrom       *Actor
	}{
		{"with author", `"from":{"id":"100","name":"Example Page"},`, &Actor{ID: "100", Name: "Example Page"}},
		{"without author", "", nil},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			st, f, imp, src := setupImport(t)
			f.comments["100_200"] = []Object{*comment("100_201", "100_200", "Example comment")}
			_, err := imp.Import(t.Context(), "9", "100", ImportOptions{})
			require.NoError(err)
			target, err := ResolveCommentTarget(t.Context(), st, message(t, st, src.ID, "100_201").ID)
			require.NoError(err)
			_, client := newReplyFixture(t, `{"id":"100_202"}`,
				`{"id":"100_202","message":"Thanks","created_time":"2026-10-02T12:00:00+0000",`+tt.readFrom+`"parent":{"id":"100_201"}}`)
			_, err = ReplyToComment(t.Context(), st, client, target, "Thanks")
			require.NoError(err)
			ownership := func(id string) (bool, bool) {
				stored, err := st.StoredMessagesContext(t.Context(), src.ID, rawFormat, []string{id})
				require.NoError(err)
				return message(t, st, src.ID, id).IsFromMe, stored[id].SourceIsFromMe.Valid && stored[id].SourceIsFromMe.Bool
			}
			isFromMe, sourceIsFromMe := ownership("100_202")
			assert.True(isFromMe, "the reply msgvault posted is the owner's")
			assert.True(sourceIsFromMe)

			f.comments["100_200"] = append(f.comments["100_200"], Object{ID: "100_203", Message: "Unrelated", CreatedTime: "2026-10-02T13:00:00+0000", Parent: &Actor{ID: "100_200"}})
			f.comments["100_201"] = []Object{{ID: "100_202", Message: "Thanks", CreatedTime: "2026-10-02T12:00:00+0000", From: tt.syncFrom, Parent: &Actor{ID: "100_201"}}}
			sum, err := imp.Import(t.Context(), "9", "100", ImportOptions{})
			require.NoError(err, "sync accepts the reply msgvault archived")
			assert.Equal(1, sum.MessagesAdded, "only the unrelated comment is new")
			isFromMe, sourceIsFromMe = ownership("100_202")
			assert.True(isFromMe, "sync keeps the reply the owner's")
			assert.True(sourceIsFromMe)
			isFromMe, sourceIsFromMe = ownership("100_203")
			assert.False(isFromMe, "a comment msgvault did not post is not proven the owner's")
			assert.False(sourceIsFromMe)
		})
	}
}
