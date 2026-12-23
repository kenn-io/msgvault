package dedup

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
)

func TestSurvivorConversationOrder(t *testing.T) {
	copyOf := func(id int64, count int, newest int64) DuplicateMessage {
		return DuplicateMessage{ID: id, conversationID: id, conversation: conversationRank{count: count, newest: time.Unix(newest, 0)}}
	}
	engine := &Engine{}
	t.Run("complete exchange beats reply and thanks", func(t *testing.T) {
		group := DuplicateGroup{Messages: []DuplicateMessage{copyOf(2, 2, 3), copyOf(3, 3, 3)}}
		engine.selectSurvivor(&group)
		assert.Equal(t, int64(3), group.Messages[group.Survivor].ID)
	})
	t.Run("mixed conversations use dates in every order", func(t *testing.T) {
		a, b, c := copyOf(1, 1, 3), copyOf(2, 1, 1), copyOf(3, 2, 2)
		a.normalizedHash, b.normalizedHash, c.normalizedHash = "a", "b", "c"
		b.MetadataQuality = 1
		for _, messages := range [][]DuplicateMessage{{a, b, c}, {b, c, a}, {c, a, b}} {
			group := DuplicateGroup{Messages: messages}
			engine.selectSurvivor(&group)
			assert.Equal(t, a.ID, messages[group.Survivor].ID)
		}
	})
}
