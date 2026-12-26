package beeper

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/beepertest"
)

// surrogateEscapes writes the JSON escapes that no Go string can hold, so the
// fake server can send text the way a JavaScript program does.
var surrogateEscapes = strings.NewReplacer("{high}", `\ud83d`, "{low}", `\ude00`, "{literal}", `\\ud83d`)

func newCutTextImporter(t *testing.T, f *beepertest.Server) (*Importer, *store.Store) {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rec := httptest.NewRecorder()
		f.Handler()(rec, r)
		w.WriteHeader(rec.Code)
		_, _ = surrogateEscapes.WriteString(w, rec.Body.String())
	}))
	t.Cleanup(srv.Close)
	st := testutil.NewTestStore(t)
	return NewImporter(st, desktop.NewClient(srv.URL, beepertest.Token, 10000)), st
}

func TestImportContinuesPastMessageWithCutEmoji(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	ch := recentChat()
	ch.Msgs[2].Text = "great news {high}"
	ch.Msgs[3].Text = "{low} first, {high}x, {high}{high}{low}, whole {high}{low}, typed {literal}"
	f.AddChat(ch)
	imp, st := newCutTextImporter(t, f)

	first, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.Zero(first.Errors)
	assert.EqualValues(5, first.MessagesAdded)

	body := func(sourceMessageID string) string {
		t.Helper()
		var text string
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT b.body_text FROM message_bodies b
			JOIN messages m ON m.id = b.message_id
			WHERE m.source_message_id = ?`), sourceMessageID).Scan(&text))
		return text
	}
	assert.Equal("great news \uFFFD", body("s2"))
	assert.Equal("\uFFFD first, \uFFFDx, \uFFFD😀, whole 😀, typed "+`\ud83d`, body("s3"))

	f.AppendMsg(ch.ID, beepertest.Message{
		ID: "s5", SortKey: 5, Timestamp: time.Now().UTC().Truncate(time.Second),
		Text: "after the cut", SenderID: "@signal_ann:beeper.local", SenderName: "Ann",
	})
	second, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.Zero(second.Errors)
	assert.EqualValues(1, second.MessagesAdded)
	assert.Zero(second.MessagesUpdated, "the archived JSON of a cut message still matches Beeper's copy")
	assert.Equal("after the cut", body("s5"))

	repaired, err := imp.RepairSource(t.Context(), first.SourceID, nil)
	require.NoError(err)
	assert.Zero(repaired.Undecodable, "the archived JSON stays readable")
}

func TestImportContinuesPastChatTitleWithCutEmoji(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)

	f := beepertest.New(t)
	cut := recentChat()
	cut.Title = "Climbing {high}"
	f.AddChat(cut)
	other := recentChat()
	other.ID, other.Title = "!other:beeper.local", "Other"
	for i := range other.Msgs {
		other.Msgs[i].ID = "o" + other.Msgs[i].ID
	}
	f.AddChat(other)
	imp, st := newCutTextImporter(t, f)

	sum, err := imp.Import(t.Context(), ImportOptions{AccountID: "signal"})
	require.NoError(err)
	assert.Zero(sum.Errors)
	assert.EqualValues(2, sum.ChatsProcessed)
	assert.EqualValues(10, sum.MessagesAdded)

	var title string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT title FROM conversations WHERE source_conversation_id = ?`), cut.ID).Scan(&title))
	assert.Equal("Climbing \uFFFD", title)
}

func TestSetDraftAcceptsChatTitleWithCutEmoji(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte(`{"id":"!c:x","title":"Climbing \ud83d","draft":{"text":"hi"}}`))
	}))
	t.Cleanup(srv.Close)

	text := "hi"
	chat, err := desktop.NewClient(srv.URL, beepertest.Token, 1000).SetDraft(t.Context(), "!c:x", &text)
	require.NoError(t, err, "Beeper saved the draft")
	assert.Equal(t, "Climbing \uFFFD", chat.Title)
}

func TestMessageRawKeepsReadableReplyAsSent(t *testing.T) {
	t.Parallel()
	sent := []byte(`{ "id": "1", "text": "caf\u00e9 \ud83d\ude00", "future": 1.50 }`)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(sent)
	}))
	t.Cleanup(srv.Close)

	message, err := desktop.NewClient(srv.URL, beepertest.Token, 1000).GetMessage(t.Context(), "!c:x", "1")
	require.NoError(t, err)
	assert.Equal(t, sent, []byte(message.Raw))
}
