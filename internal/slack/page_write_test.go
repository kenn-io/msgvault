package slack

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestFailedPageReportsOnlyCommittedMessages(t *testing.T) {
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("slack", "T01:UME")
	require.NoError(t, err)
	conv, err := st.EnsureConversation(t.Context(), source.ID, "C01", "test")
	require.NoError(t, err)
	imp := NewImporter(st, nil, "T01")
	cc := &convScope{sourceID: source.ID, convID: conv, channelID: "C01", opts: ImportOptions{NoMedia: true}}
	sum := &ImportSummary{}
	msgs := []Message{{Type: "message", TS: "100.000001", Text: "one", Raw: []byte(`{"type":"message","ts":"100.000001"}`)}, {Type: "message", TS: "101.000001", Text: "bad"}}
	require.Error(t, imp.processPage(t.Context(), cc, msgs, sum))
	ids, err := st.MessageExistsBatch(source.ID, []string{"C01:100.000001", "C01:101.000001"})
	require.NoError(t, err)
	assert.Empty(t, ids)
	assert.Zero(t, sum.MessagesAdded)
	assert.Zero(t, sum.MessagesProcessed)
}
