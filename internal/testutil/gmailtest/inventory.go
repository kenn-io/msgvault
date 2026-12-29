// Package gmailtest supplies synthetic mailbox records and Gmail responses.
package gmailtest

import (
	"context"
	"encoding/json/v2"
	"io"
	"net/http"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/store"
	"golang.org/x/oauth2"
)

type transport func(*http.Request) (*http.Response, error)

func (f transport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

// Message records an email in a synthetic conversation.
func Message(t *testing.T, st *store.Store, sourceID int64, id string) int64 {
	t.Helper()
	conversation, err := st.EnsureConversation(t.Context(), sourceID, "synthetic-thread", "Synthetic inventory")
	require.NoError(t, err)
	message, err := st.UpsertMessage(&store.Message{SourceID: sourceID, ConversationID: conversation, SourceMessageID: id, MessageType: store.MessageTypeEmail})
	require.NoError(t, err)
	return message
}

// Provider replaces only the external HTTP boundary. Pagination,
// query scope, decoding, deadlines and the Gmail client are production code.
// Tests using this helper remain serial because DefaultTransport is global.
func Provider(t *testing.T, reply func(*http.Request) (string, error)) func(context.Context, *store.Source) (gmail.API, error) {
	t.Helper()
	previous := http.DefaultTransport
	t.Cleanup(func() { http.DefaultTransport = previous })
	http.DefaultTransport = transport(func(req *http.Request) (*http.Response, error) {
		require.Equal(t, http.MethodGet, req.Method, "observation must never send a provider write")
		require.Equal(t, "gmail.googleapis.com", req.URL.Host)
		body, err := reply(req)
		if err != nil {
			if req.Context().Err() != nil {
				return nil, err
			}
			return &http.Response{StatusCode: http.StatusBadRequest, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(`{"error":{"code":400,"message":"synthetic provider unavailable"}}`)), Request: req}, nil
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body)), Request: req}, nil
	})
	return func(context.Context, *store.Source) (gmail.API, error) {
		return gmail.NewClient(oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "synthetic-inventory-token"}), gmail.WithRateLimiter(gmail.NewRateLimiter(100000))), nil
	}
}

// Page encodes one listing page in the Gmail wire format.
func Page(ids []string, next string) (string, error) {
	messages := make([]map[string]string, 0, len(ids))
	for _, id := range ids {
		messages = append(messages, map[string]string{"id": id})
	}
	// Use the provider's wire spelling, not the client's Go response fields.
	data, err := json.Marshal(map[string]any{"messages": messages, "nextPageToken": next, "resultSizeEstimate": 3})
	return string(data), err
}

// Profile encodes the synthetic mailbox history marker.
func Profile(history string) string {
	return `{"emailAddress":"inventory@example.test","historyId":"` + history + `"}`
}
