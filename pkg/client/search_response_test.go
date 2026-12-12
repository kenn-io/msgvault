package client

import (
	"encoding/json/v2"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/pkg/client/generated"
)

// A chat message has no subject and can have no snippet or sender. The search
// response is a union of the full-text and hybrid shapes, and the client picks
// the shape whose fields validate, so empty strings must not fail validation.
func TestSearchResponseDecodesChatMessages(t *testing.T) {
	const chatHit = `{"id":7,"conversation_id":3,"source_message_id":"chat-7",` +
		`"from":"","to":[],"labels":[],"sent_at":"2026-01-01T00:00:00Z",` +
		`"snippet":"","subject":"","has_attachments":false,"size_estimate":0}`

	t.Run("hybrid", func(t *testing.T) {
		assert := assert.New(t)
		require := require.New(t)
		body := `{"query":"budget","mode":"hybrid",` +
			`"generation":{"id":1,"model":"m","dimension":4,"fingerprint":"m:4","state":"active"},` +
			`"results":[` + chatHit + `],"returned":1,"has_more":false,` +
			`"pool_saturated":false,"took_ms":1,"timings":{}}`

		var resp generated.SearchMessages_Response_OneOf
		require.NoError(json.Unmarshal([]byte(body), &resp))
		require.True(resp.IsB(), "a hybrid body must decode as HybridSearchResponse")
		require.Len(resp.B.Results, 1)
		assert.Equal(int64(7), resp.B.Results[0].ID)
		assert.Empty(resp.B.Results[0].Subject)
	})

	t.Run("full_text", func(t *testing.T) {
		require := require.New(t)
		body := `{"query":"budget","messages":[` + chatHit + `],"total":1,"page":1,"page_size":20}`

		var resp generated.SearchMessages_Response_OneOf
		require.NoError(json.Unmarshal([]byte(body), &resp))
		require.True(resp.IsA(), "a full-text body must decode as SearchResult")
		require.Len(resp.A.Messages, 1)
		require.NoError(resp.A.Validate())
	})
}
