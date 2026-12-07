package teams

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportApplicationExcludedFromWhoKnows(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"chat","chatType":"group"}]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.Contains(r.URL.Path, "/messages"):
			_, _ = w.Write([]byte(`{"value":[{"id":"app","createdDateTime":"2025-01-01T00:00:00Z","from":{"application":{"id":"app1","displayName":"Helper"}},"body":{"contentType":"text","content":"topic"}},{"id":"human","createdDateTime":"2025-01-01T00:00:00Z","from":{"user":{"id":"human1","displayName":"Human"}},"body":{"contentType":"text","content":"topic"}}]}`))
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, 50))
	_, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com"})
	require.NoError(t, err)
	for _, tc := range []struct {
		key    string
		counts bool
	}{{"app", false}, {"human", true}} {
		var message, participant int64
		require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT id, sender_id FROM messages WHERE source_message_id = ?"), chatSourceMessageID("chat", tc.key)).Scan(&message, &participant))
		authors, err := st.TopicAuthorsContext(t.Context(), []int64{message}, nil)
		require.NoError(t, err)
		assert.Equal(t, tc.counts, authors[message].Counts, tc.key)
		person, _, err := st.CreatePersonFromParticipant(participant)
		require.NoError(t, err)
		topic := "topic"
		_, err = st.SetPersonAttributeValueContext(t.Context(), store.PersonAttributeValueInput{PersonID: person.ID, DefinitionSlug: store.AttributeSlugAskMeAbout, Ordinal: new(int64), Value: store.AttributeValue{Type: store.AttributeValueText, Text: &topic}, Source: store.ProvenanceUser})
		require.NoError(t, err)
	}
	values, _, err := st.AskMeAboutValuesContext(t.Context(), nil)
	require.NoError(t, err)
	require.Len(t, values, 1)
	assert.Equal(t, "Human", values[0].PersonName)
}

func TestSyncApplicationReusesPreUpgradeParticipant(t *testing.T) {
	upgraded := false
	var syncFilter string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if selfChatAbsent(w, r) {
			return
		}
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/me/chats":
			_, _ = w.Write([]byte(`{"value":[{"id":"chat","chatType":"group"}]}`))
		case strings.HasSuffix(r.URL.Path, "/members"):
			_, _ = w.Write([]byte(`{"value":[]}`))
		case strings.Contains(r.URL.Path, "/messages"):
			if upgraded {
				syncFilter = r.URL.Query().Get("$filter")
				_, _ = w.Write([]byte(`{"value":[{"id":"new","createdDateTime":"2025-01-02T00:00:00Z","lastModifiedDateTime":"2025-01-02T00:00:00Z","from":{"application":{"id":"app1","displayName":"Helper"}},"body":{"contentType":"text","content":"topic"}}]}`))
			} else {
				// Before the upgrade, application identities had no identity type.
				_, _ = w.Write([]byte(`{"value":[{"id":"old","createdDateTime":"2025-01-01T00:00:00Z","lastModifiedDateTime":"2025-01-01T00:00:00Z","from":{"user":{"id":"app1","displayName":"Helper"}},"body":{"contentType":"text","content":"topic"}}]}`))
			}
		default:
			http.Error(w, "404", http.StatusNotFound)
		}
	}))
	defer srv.Close()
	st := testutil.NewTestStore(t)
	imp := NewImporter(st, NewClient(srv.URL, func(context.Context) (string, error) { return "t", nil }, 50))
	_, err := imp.Import(t.Context(), ImportOptions{Email: "me@example.com"})
	require.NoError(t, err)
	var oldMessage, oldSender int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT id, sender_id FROM messages WHERE source_message_id = ?"), chatSourceMessageID("chat", "old")).Scan(&oldMessage, &oldSender))
	person, _, err := st.CreatePersonFromParticipant(oldSender)
	require.NoError(t, err)
	upgraded = true
	_, err = imp.Import(t.Context(), ImportOptions{Email: "me@example.com"})
	require.NoError(t, err)
	assert.Contains(t, syncFilter, "2024-12-31T23:59:59Z")
	var newMessage, newSender int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT id, sender_id FROM messages WHERE source_message_id = ?"), chatSourceMessageID("chat", "new")).Scan(&newMessage, &newSender))
	assert.Equal(t, oldSender, newSender)
	authors, err := st.TopicAuthorsContext(t.Context(), []int64{oldMessage, newMessage}, nil)
	require.NoError(t, err)
	assert.False(t, authors[oldMessage].Counts)
	assert.False(t, authors[newMessage].Counts)
	linked, _, err := st.CreatePersonFromParticipant(newSender)
	require.NoError(t, err)
	assert.Equal(t, person.ID, linked.ID)
}
