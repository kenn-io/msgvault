package messagetest

import (
	"fmt"
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

// Archive walks page by message ID across interleaved rows they must skip:
// other sources, other payload formats, messages without a payload, and
// other conversations.
func TestArchivedRawScansWalkMatchingRowsInOrder(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	f := storetest.New(t)
	st := f.Store
	other, err := st.GetOrCreateSource("gmail", "other@example.test")
	require.NoError(err)
	otherConv, err := st.EnsureConversation(t.Context(), other.ID, "other-thread", "Other")
	require.NoError(err)
	threadConv, err := st.EnsureConversation(t.Context(), f.Source.ID, "thread-a", "Thread A")
	require.NoError(err)

	raws := map[int64]string{}
	var mimeIDs, threadIDs, jsonIDs []int64
	add := func(source, conv int64, key, format string) int64 {
		id, err := st.UpsertMessage(&store.Message{SourceID: source, ConversationID: conv, SourceMessageID: key, MessageType: "email"})
		require.NoError(err)
		if format != "" {
			raw := fmt.Sprintf("Subject: %s\r\n\r\nbody %s", key, key)
			require.NoError(st.UpsertMessageRawWithFormatContext(t.Context(), id, []byte(raw), format))
			raws[id] = raw
		}
		return id
	}
	for i := range 4 {
		conv := f.ConvID
		if i%2 == 1 {
			conv = threadConv
		}
		id := add(f.Source.ID, conv, fmt.Sprintf("mime-%d", i), "mime")
		mimeIDs = append(mimeIDs, id)
		if conv == threadConv {
			threadIDs = append(threadIDs, id)
		}
		add(other.ID, otherConv, fmt.Sprintf("other-%d", i), "mime")
		jsonIDs = append(jsonIDs, add(f.Source.ID, f.ConvID, fmt.Sprintf("json-%d", i), "whatsapp_json"))
		add(f.Source.ID, f.ConvID, fmt.Sprintf("bare-%d", i), "")
	}

	walkEmail := func(afterID, throughID int64) []int64 {
		var ids []int64
		for {
			item, err := st.ScanArchivedEmailContext(t.Context(), f.Source.ID, afterID, throughID)
			require.NoError(err)
			if item == nil {
				return ids
			}
			require.NoError(item.RawDecodeError)
			assert.Equal(raws[item.MessageID], string(item.RawData))
			ids = append(ids, item.MessageID)
			afterID = item.MessageID
		}
	}
	assert.Equal(mimeIDs, walkEmail(0, math.MaxInt64))
	assert.Equal(mimeIDs[2:], walkEmail(mimeIDs[1], math.MaxInt64), "a walk resumes after its cursor")
	assert.Equal(mimeIDs[:2], walkEmail(0, mimeIDs[1]), "a walk stops at its inclusive upper bound")

	pages := func(scan func(afterID int64) ([]store.ArchivedRawMessage, error)) []int64 {
		var ids []int64
		for afterID := int64(0); ; {
			batch, err := scan(afterID)
			require.NoError(err)
			if len(batch) == 0 {
				return ids
			}
			for _, item := range batch {
				assert.Equal(raws[item.MessageID], string(item.RawData))
				ids = append(ids, item.MessageID)
			}
			afterID = batch[len(batch)-1].MessageID
		}
	}
	for format, want := range map[string][]int64{"mime": mimeIDs, "whatsapp_json": jsonIDs} {
		got := pages(func(afterID int64) ([]store.ArchivedRawMessage, error) {
			return st.ScanArchivedRawMessagesContext(t.Context(), f.Source.ID, format, afterID, 3)
		})
		assert.Equal(want, got, format)
	}
	got := pages(func(afterID int64) ([]store.ArchivedRawMessage, error) {
		return st.ScanArchivedRawMessagesForConversation(t.Context(), f.Source.ID, "thread-a", "mime", afterID, 1)
	})
	assert.Equal(threadIDs, got)
}
