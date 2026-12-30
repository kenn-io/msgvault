package beeper

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/beepertest"
)

// ImportMergedIMessageCloudUser imports a synthetic room and moves it to
// another account. The CardDAV test runs externally because CardDAV depends on Beeper.
func ImportMergedIMessageCloudUser(t *testing.T) (*store.Store, int64) {
	t.Helper()
	ctx := t.Context()
	require := require.New(t)
	const user = "@_alex_imessagecloud_+12025550100:beeper.com"
	chat := observationChat("imessage-origin", "iMessage", user,
		map[string]any{"id": "@me:beeper.local", "isSelf": true},
		map[string]any{"id": user, "fullName": "Alex Example"},
	)
	f := beepertest.New(t)
	f.AddChat(chat)
	imp, st, closeServer := newTestImporter(t, f)
	t.Cleanup(closeServer)
	summary, err := imp.Import(ctx, ImportOptions{AccountID: chat.AccountID, NoMedia: true})
	require.NoError(err)
	ghost := participantForBeeperUser(t, st, user)

	// The room moves to another account, but the observation and identifier
	// still name the original account.
	destination := newBeeperTestSource(t, st, "imessage-destination")
	_, err = st.EnsureConversation(ctx, destination, chat.ID, chat.Title)
	require.NoError(err)
	require.NoError(st.SetConversationPolicyOverride(ctx, summary.SourceID, chat.ID, conversationpolicy.Full))
	require.NoError(st.SetConversationPolicyOverride(ctx, destination, chat.ID, conversationpolicy.Full))
	_, err = st.MergeSourcesContext(ctx, store.MergeSourcesRequest{FromSourceID: summary.SourceID, IntoSourceID: destination})
	require.NoError(err)
	return st, ghost
}
