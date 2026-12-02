package cmd

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/sync"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestPrintSetAside(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "user@example.com")
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceSyncCursor(source.ID, "1000"))
	mock := gmail.NewMockAPI()
	mock.Profile = &gmail.Profile{EmailAddress: "user@example.com", HistoryID: 1001}
	mock.HistoryRecords = []gmail.HistoryRecord{{MessagesAdded: []gmail.HistoryMessage{{Message: gmail.MessageID{ID: "message-1"}}}}}
	mock.GetMessageError["message-1"] = fmt.Errorf("forbidden (403): %s%w", `{"error":{"errors":[{"reason":"forbidden"}]}}`, &gmail.StatusError{StatusCode: 403})
	syncer := sync.New(mock, st, nil)
	var summary *gmail.SyncSummary
	for range 5 {
		source, err = st.GetSourceByIDContext(t.Context(), source.ID)
		require.NoError(t, err)
		summary, err = syncer.Incremental(t.Context(), source)
		require.NoError(t, err)
		mock.HistoryRecords = nil
	}
	stop := captureStdout(t)
	printSetAside(summary)
	output := stop()
	assert.Contains(t, output, "message-1")
	assert.Contains(t, output, "forbidden")
	assert.Contains(t, output, "set aside")
}
