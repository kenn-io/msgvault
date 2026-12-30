package cmd

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/cachebuild"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestRoomAliasDetailUsesLiveMembershipBeforeCacheRebuild(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	dir := t.TempDir()
	dbPath, analyticsDir := filepath.Join(dir, "msgvault.db"), filepath.Join(dir, "analytics")
	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	f := seedRelationshipIndex(t, st)
	addRoom := func(name string) int64 {
		room, err := st.EnsureParticipant(name+"@resource.calendar.google.com", name, "resource.calendar.google.com")
		requirements.NoError(err)
		message := insertRelationshipIndexMessage(t, st, store.Message{
			SourceID: f.sourceID, ConversationID: f.conversationID, SourceMessageID: name, MessageType: "email",
			SentAt: sql.NullTime{Time: f.lastAt.Add(time.Hour), Valid: true},
		})
		requirements.NoError(st.ReplaceMessageRecipients(message, "to", []int64{room}, []string{name}))
		return room
	}
	// The cache holds one room before its link and another before its unlink.
	linkedLater, unlinkedLater := addRoom("linked-later"), addRoom("unlinked-later")
	_, err := st.LinkParticipants(unlinkedLater, f.lateID)
	requirements.NoError(err)
	_, err = cachebuild.Build(t.Context(), dbPath, analyticsDir, true)
	requirements.NoError(err)
	engine, err := analytics.Open(t.Context(), analyticsDir, "", nil)
	requirements.NoError(err)
	t.Cleanup(func() { requirements.NoError(engine.Close()) })
	scope := query.ExploreRequest{Context: query.Context{SourceIDs: []int64{f.sourceID}}}

	_, err = st.LinkParticipants(linkedLater, f.personID)
	requirements.NoError(err)
	members, err := st.ClusterMembers(linkedLater)
	requirements.NoError(err)
	detail, err := engine.GetPerson(t.Context(), linkedLater, query.Context{}, members)
	requirements.NoError(err)
	requirements.NotNil(detail)
	assertions.Equal(linkedLater, detail.ID)
	assertions.Equal(int64(3), detail.ActivityCount)
	summary, err := engine.GetPersonSummary(t.Context(), linkedLater, scope, members)
	requirements.NoError(err)
	requirements.Len(summary.Rows, 1)
	assertions.Equal(int64(3), summary.Rows[0].ActivityCount)

	_, err = st.UnlinkParticipants(unlinkedLater, f.lateID)
	requirements.NoError(err)
	members, err = st.ClusterMembers(unlinkedLater)
	requirements.NoError(err)
	detail, err = engine.GetPerson(t.Context(), unlinkedLater, query.Context{}, members)
	requirements.NoError(err)
	assertions.Nil(detail)
	summary, err = engine.GetPersonSummary(t.Context(), unlinkedLater, scope, members)
	requirements.NoError(err)
	assertions.Empty(summary.Rows)
}
