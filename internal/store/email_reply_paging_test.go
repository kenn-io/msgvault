package store_test

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestEmailReplyResolutionResumesCommittedPages(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	f := storetest.New(t)
	st := f.Store
	st.SetEmailReplyBatchSizeForTest(2)
	var children []int64
	for i := range 3 {
		child := f.CreateMessage(fmt.Sprintf("child-%d", i))
		children = append(children, child)
		requirements.NoError(st.RecordEmailHeadersContext(t.Context(), f.Source.ID, child, "", "parent@example.test"))
	}
	var cursor int64
	err := st.ResolveEmailReplyParentsContext(t.Context(), f.Source.ID, 0, func(after int64) error {
		cursor = after
		return context.Canceled
	})
	requirements.ErrorIs(err, context.Canceled)
	assertions.Equal(children[1], cursor)
	parent := f.CreateMessage("late-parent")
	requirements.NoError(st.RecordEmailHeadersContext(t.Context(), f.Source.ID, parent, "parent@example.test", ""))
	requirements.NoError(st.ResolveEmailReplyParentsContext(t.Context(), f.Source.ID, cursor, nil))
	var linked int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE reply_to_message_id IS NOT NULL`).Scan(&linked))
	assertions.Equal(1, linked, "resume must not revisit the first committed page")
	var resumed int64
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT id FROM messages WHERE reply_to_message_id = ?`), parent).Scan(&resumed))
	assertions.Equal(children[2], resumed)
	requirements.NoError(st.ResolveEmailReplyParentsContext(t.Context(), f.Source.ID, 0, nil))
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages WHERE reply_to_message_id IS NOT NULL`).Scan(&linked))
	assertions.Equal(3, linked, "a later full pass resolves older missing parents")
}
