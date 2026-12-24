package analytics

import (
	"fmt"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/query/parquettest"
)

func TestExploreProviderMailboxState(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	b := parquettest.NewBuilder(t).WithRelationshipIndex()
	source := b.AddSourceWithType("owner@example.test", "gmail")
	id := b.AddMessage(parquettest.MessageOpt{SourceID: source, Subject: "Waiting", SentAt: time.Now()})
	offline := b.AddSourceWithType("import@example.test", "mbox")
	unknown := b.AddMessage(parquettest.MessageOpt{SourceID: offline, Subject: "Unknown", SentAt: time.Now().Add(-time.Hour)})
	alice := b.AddParticipant("alice@example.test", "example.test", "Alice Fixture")
	bob := b.AddParticipant("bob@example.test", "example.test", "Bob Fixture")
	b.AddFrom(id, alice, "Alice Fixture")
	b.AddFrom(unknown, bob, "Bob Fixture")
	b.MailboxStates = []string{fmt.Sprintf("(%d::BIGINT,'inbox','unread')", id)}
	engine := buildEngine(b)
	for _, search := range []query.SearchSpec{{}, {Mode: query.SearchFullText, Query: "Waiting", CandidateMessageIDs: []int64{id}, LexicalIndexRevision: "fixture"}} {
		page, err := engine.Explore(t.Context(), query.ExploreRequest{Context: query.Context{InboxStates: []string{"inbox"}, ReadStates: []string{"unread"}}, Search: search})
		requirements.NoError(err)
		requirements.Len(page.Rows, 1)
		requirements.NotNil(page.Rows[0].AnchorMessageID)
		assertions.Equal(id, *page.Rows[0].AnchorMessageID)
		assertions.Equal("inbox", page.Rows[0].InboxState)
		assertions.Equal("unread", page.Rows[0].ReadState)
		assertions.Equal("owner@example.test", page.Rows[0].SourceIdentifier)
	}
	page, err := engine.Explore(t.Context(), query.ExploreRequest{Context: query.Context{InboxStates: []string{"unknown"}}})
	requirements.NoError(err)
	requirements.Len(page.Rows, 1)
	requirements.NotNil(page.Rows[0].AnchorMessageID)
	assertions.Equal(unknown, *page.Rows[0].AnchorMessageID)
	assertions.Equal("unknown", page.Rows[0].ReadState)
	groups, err := engine.ExploreGroups(t.Context(), query.ExploreGroupRequest{Explore: query.ExploreRequest{Context: query.Context{InboxStates: []string{"inbox"}, ReadStates: []string{"unread"}}}, Dimension: "participant"})
	requirements.NoError(err)
	requirements.Len(groups.Rows, 1)
	assertions.Equal(strconv.FormatInt(alice, 10), groups.Rows[0].Key)

	people, err := engine.SearchPeople(t.Context(), query.PersonSearchRequest{Explore: query.ExploreRequest{Context: query.Context{InboxStates: []string{"inbox"}, ReadStates: []string{"unread"}}}})
	requirements.NoError(err)
	requirements.Len(people.Rows, 1)
	assertions.Equal(alice, people.Rows[0].ID)
}
