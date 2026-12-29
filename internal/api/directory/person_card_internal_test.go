package directory

import (
	"database/sql"
	"fmt"
	"log/slog"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personcard"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestPersonCardSameNameAssignees(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	srv := &Handler{MeetingActions: st, Logger: slog.New(slog.DiscardHandler)}
	src, err := st.GetOrCreateSourceContext(ctx, "meeting_import", "owner@example.org")
	require.NoError(t, err)
	id, err := st.EnsureParticipantContext(ctx, "owner@example.org", "Owner", "example.org")
	require.NoError(t, err)
	for _, email := range []string{"east@example.org", "west@example.org"} {
		_, err = st.PersistMessage(&store.MessagePersistData{
			Message:      &store.Message{SourceID: src.ID, SourceMessageID: email, MessageType: "meeting_transcript", SenderID: sql.NullInt64{Int64: id, Valid: true}},
			Conversation: &store.ConversationPersistData{SourceConversationID: email, ConversationType: "meeting"},
			RawFormat:    "meeting_json",
			RawMIME:      []byte(fmt.Sprintf(`{"attendees":[{"name":"Alex","email":"east@example.org"},{"name":"Alex","email":"west@example.org"}],"action_items":[{"title":"Send recap","status":"pending","assignee_name":"Alex","assignee_email":%q}]}`, email)),
		})
		require.NoError(t, err)
	}
	var in personcard.Inputs
	srv.gatherPersonCardActions(ctx, &store.Person{ParticipantIDs: []int64{id}}, &in)
	card := personcard.Assemble(in, personcard.Options{})
	require.Len(t, card.Items, 2)
	var owners []string
	for _, item := range card.Items {
		owners = append(owners, item.UntrustedText.Assignee)
	}
	assert.ElementsMatch(t, []string{"Alex <east@example.org>", "Alex <west@example.org>"}, owners)
	md := personcard.RenderMarkdown(card)
	assert.Contains(t, md, "east@example.org")
	assert.Contains(t, md, "west@example.org")
}

// SetCardFactLimits adjusts pagination for the duration of a non-parallel test.
func SetCardFactLimits(t *testing.T, pageSize, maxPages int) {
	t.Helper()
	origPageSize := personCardFactDecisionPageSize
	origMaxPages := personCardFactDecisionMaxPages
	t.Cleanup(func() {
		personCardFactDecisionPageSize = origPageSize
		personCardFactDecisionMaxPages = origMaxPages
	})

	personCardFactDecisionPageSize = pageSize
	personCardFactDecisionMaxPages = maxPages
}

// CheckCardBriefEvidenceRefs checks the private decoder used by the card route.
func CheckCardBriefEvidenceRefs(t *testing.T) {
	t.Helper()
	convRef, err := peoplesweep.EncodePersonSweepEvidenceRef(peoplesweep.EvidenceRef{
		SourceLane:      peoplesweep.SourceConversationText,
		SourceID:        1,
		MessageID:       101,
		SourceMessageID: "msg-101",
		SpanStart:       0,
		SpanEnd:         10,
	})
	require.NoError(t, err)
	meetRef, err := peoplesweep.EncodePersonSweepEvidenceRef(peoplesweep.EvidenceRef{
		SourceLane:      peoplesweep.SourceMeetingText,
		SourceID:        1,
		MessageID:       202,
		SourceMessageID: "meet-202",
		SpanStart:       0,
		SpanEnd:         10,
	})
	require.NoError(t, err)
	assert.Equal(t, "message:101", personCardBriefEvidenceRef(convRef))
	assert.Equal(t, "meeting:202", personCardBriefEvidenceRef(meetRef))
	assert.Equal(t, "message:55", personCardBriefEvidenceRef("message:55"))
}
