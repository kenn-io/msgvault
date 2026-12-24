package store_test

import (
	"context"
	"database/sql"
	"fmt"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestListMessagesCountVisibility(t *testing.T) {
	req := require.New(t)
	s := testutil.NewTestStore(t)
	chat, err := s.GetOrCreateSource("slack", "synthetic:count-chat")
	req.NoError(err)
	mail, err := s.GetOrCreateSource("gmail", "synthetic:count-mail")
	req.NoError(err)
	rooms := map[string]int64{}
	for _, tier := range []string{"full", "cold"} {
		rooms[tier], err = s.EnsureConversation(t.Context(), chat.ID, tier, tier)
		req.NoError(err)
		_, err = s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE conversation_policy SET effective_tier=? WHERE conversation_id=?`), tier, rooms[tier])
		req.NoError(err)
		_, err = s.UpsertMessage(&store.Message{SourceID: chat.ID, ConversationID: rooms[tier], SourceMessageID: tier})
		req.NoError(err)
	}
	room, err := s.EnsureConversation(t.Context(), mail.ID, "mail", "mail")
	req.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), s.Rebind(`DELETE FROM conversation_policy WHERE conversation_id=?`), room)
	req.NoError(err)
	_, err = s.UpsertMessage(&store.Message{SourceID: mail.ID, ConversationID: room, SourceMessageID: "mail"})
	req.NoError(err)
	for i, column := range []string{"deleted_at", "deleted_from_source_at"} {
		id, err := s.UpsertMessage(&store.Message{SourceID: chat.ID, ConversationID: rooms["cold"], SourceMessageID: strconv.Itoa(i)})
		req.NoError(err)
		_, err = s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET `+column+`=CURRENT_TIMESTAMP WHERE id=?`), id)
		req.NoError(err)
	}
	check := func(ctx context.Context, selected []int64, where string, args ...any) {
		t.Helper()
		var expected int64
		err := s.DB().QueryRowContext(ctx, s.Rebind(`SELECT COUNT(*) FROM messages m WHERE `+store.LiveMessagesWhere("m", true)+` AND `+store.FullMessageWhere("m")+where), args...).Scan(&expected)
		req.NoError(err)
		rows, total, err := s.ListMessagesContext(ctx, 0, 100, selected)
		req.NoError(err)
		assert.Equal(t, expected, total)
		assert.Len(t, rows, int(expected))
	}
	check(t.Context(), nil, "")
	check(t.Context(), []int64{chat.ID}, " AND m.source_id=?", chat.ID)
	check(t.Context(), []int64{mail.ID}, " AND m.source_id=?", mail.ID)
	check(sourcescope.WithSourceIDs(t.Context(), []int64{mail.ID}), []int64{chat.ID, mail.ID}, " AND m.source_id=?", mail.ID)
	check(sourcescope.WithSourceIDs(t.Context(), []int64{}), nil, " AND 1=0")
	check(sourcescope.WithIncomingSenders(t.Context(), map[int64][]string{mail.ID: {"nobody@example.test"}}), nil, " AND 1=0")
	req.NoError(s.SetConversationPolicyOverride(t.Context(), mail.ID, "mail", conversationpolicy.Cold))
	check(t.Context(), nil, "")
	_, err = s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE conversation_policy SET effective_tier='full' WHERE conversation_id=?`), rooms["cold"])
	req.NoError(err)
	check(t.Context(), nil, "")
	_, total, err := s.ListMessagesContext(t.Context(), 0, 100, nil)
	req.NoError(err)
	const countShift = 7
	_, err = s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE source_message_counts SET live_count=live_count+? WHERE source_id=?`), countShift, mail.ID)
	req.NoError(err)
	_, shiftedTotal, err := s.ListMessagesContext(t.Context(), 0, 100, nil)
	req.NoError(err)
	assert.Equal(t, total+countShift, shiftedTotal)
	_, err = s.DB().ExecContext(t.Context(), `DELETE FROM source_message_counts`)
	req.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), s.Rebind(`DELETE FROM applied_migrations WHERE name=?`), "source_message_counts_v1")
	req.NoError(err)
	check(t.Context(), nil, "")
}

func TestConversationPolicySearchDefaultAndIncludeCold(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	source, err := s.GetOrCreateSource("slack", "synthetic:search")
	requirements.NoError(err)
	ids := map[string]int64{}
	for _, tier := range []string{"full", "cold", "stub", "skip", "missing"} {
		room, err := s.EnsureConversation(t.Context(), source.ID, tier, tier)
		requirements.NoError(err)
		switch tier {
		case "full", "cold":
			requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source.ID, tier, conversationpolicy.Tier(tier)))
		case "missing":
			_, err = s.DB().ExecContext(t.Context(), s.Rebind(`DELETE FROM conversation_policy WHERE conversation_id=?`), room)
			requirements.NoError(err)
		default:
			_, err = s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE conversation_policy SET effective_tier=? WHERE conversation_id=?`), tier, room)
			requirements.NoError(err)
		}
		ids[tier], err = s.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: room, SourceMessageID: tier, MessageType: "slack", Subject: sql.NullString{String: "needle", Valid: true}})
		requirements.NoError(err)
		requirements.NoError(s.UpsertMessageBody(ids[tier], sql.NullString{String: "bodyneedle", Valid: true}, sql.NullString{}))
		requirements.NoError(s.UpsertFTS(ids[tier], "needle", "bodyneedle", "", "", ""))
	}
	emailSource, err := s.GetOrCreateSource("gmail", "synthetic:email")
	requirements.NoError(err)
	emailRoom, err := s.EnsureConversation(t.Context(), emailSource.ID, "email", "Email")
	requirements.NoError(err)
	_, err = s.DB().ExecContext(t.Context(), s.Rebind(`DELETE FROM conversation_policy WHERE conversation_id=?`), emailRoom)
	requirements.NoError(err)
	ids["email"], err = s.UpsertMessage(&store.Message{SourceID: emailSource.ID, ConversationID: emailRoom, SourceMessageID: "email", MessageType: "email", Subject: sql.NullString{String: "needle", Valid: true}})
	requirements.NoError(err)
	requirements.NoError(s.UpsertFTS(ids["email"], "needle", "bodyneedle", "", "", ""))
	listed, listTotal, err := s.ListMessagesContext(t.Context(), 0, 20, nil)
	requirements.NoError(err)
	assertions.Len(listed, 2)
	assertions.Equal(int64(2), listTotal)
	summaries, err := s.GetMessagesSummariesByIDsContext(t.Context(), []int64{ids["full"], ids["cold"]})
	requirements.NoError(err)
	assertions.Len(summaries, 1)
	detail, err := s.GetMessageContext(t.Context(), ids["cold"])
	requirements.NoError(err)
	requirements.NotNil(detail)
	assertions.Equal("bodyneedle", detail.BodyText)
	// Hybrid search hydrates a returned Cold semantic hit with no lexical query;
	// it must keep its attachments.
	requirements.NoError(s.UpsertAttachment(t.Context(), ids["cold"], "cold-plan.pdf", "application/pdf", "synthetic", "", 10))
	metadata, err := s.GetSearchMetadata(t.Context(), []int64{ids["full"], ids["cold"]}, nil, false)
	requirements.NoError(err)
	requirements.Contains(metadata, ids["cold"])
	assertions.Equal([]string{"cold-plan.pdf"}, metadata[ids["cold"]].AttachmentNames)
	assertions.Contains(metadata, ids["full"])

	deniedIDs, deniedTotal, err := s.SearchMessageIDsQueryContext(sourcescope.WithSourceIDs(t.Context(), []int64{}), search.ParseOR("subject:needle | bodyneedle include:cold"), 20)
	requirements.NoError(err)
	assertions.Empty(deniedIDs)
	assertions.Zero(deniedTotal)

	for _, tc := range []struct {
		query string
		want  []int64
	}{
		{"subject:needle", []int64{ids["full"], ids["email"]}},
		{"bodyneedle", []int64{ids["full"], ids["email"]}},
		{"bodyneedle include:cold", []int64{ids["full"], ids["cold"], ids["stub"], ids["skip"], ids["email"]}},
		{"subject:needle include:cold", []int64{ids["full"], ids["cold"], ids["stub"], ids["skip"], ids["email"]}},
		{"subject:needle | subject:absent", []int64{ids["full"], ids["email"]}},
		{"subject:needle | subject:absent include:cold", []int64{ids["full"], ids["cold"], ids["stub"], ids["skip"], ids["email"]}},
	} {
		t.Run(tc.query, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)

			got, count, err := s.SearchMessageIDsQueryContext(t.Context(), search.ParseOR(tc.query), 20)
			requirements.NoError(err)
			assertions.ElementsMatch(tc.want, got)
			assertions.Equal(int64(len(tc.want)), count)
			messages, total, err := s.SearchMessagesQueryContext(t.Context(), search.ParseOR(tc.query), 0, 20)
			requirements.NoError(err)
			assertions.Len(messages, len(tc.want))
			assertions.Equal(count, total)
		})
	}
}

func TestConversationPolicySearchFiltersColdOnlyIdentityFromAddressDirections(t *testing.T) {
	for _, direction := range []string{"from", "to", "cc", "bcc"} {
		t.Run(direction, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			const address = "cold-only@example.test"
			s := testutil.NewTestStore(t)
			chatSource, err := s.GetOrCreateSource("slack", "synthetic:cold-search")
			requirements.NoError(err)
			coldRoom, err := s.EnsureConversation(t.Context(), chatSource.ID, "cold-room", "Cold room")
			requirements.NoError(err)
			requirements.NoError(s.SetConversationPolicyOverride(t.Context(), chatSource.ID, "cold-room", conversationpolicy.Cold))
			participant, err := s.EnsureParticipant(address, "Hidden Example", "example.test")
			requirements.NoError(err)
			requirements.NoError(s.EnsureConversationParticipant(coldRoom, participant, "member"))

			mailSource, err := s.GetOrCreateSource("gmail", "synthetic:full-search")
			requirements.NoError(err)
			fullRoom, err := s.EnsureConversation(t.Context(), mailSource.ID, "full-room", "Full room")
			requirements.NoError(err)
			messageID, err := s.UpsertMessage(&store.Message{
				SourceID: mailSource.ID, ConversationID: fullRoom,
				SourceMessageID: "full-message-" + direction, MessageType: "email",
				Subject: sql.NullString{String: "full message", Valid: true},
			})
			requirements.NoError(err)
			requirements.NoError(s.ReplaceMessageRecipientsContext(t.Context(), messageID,
				direction, []int64{participant}, []string{""}))

			messages, total, err := s.SearchMessagesQueryContext(t.Context(), search.Parse(direction+":"+address), 0, 10)
			requirements.NoError(err)
			assertions.Empty(messages, "address search must not use a value supported only by a cold chat room")
			assertions.Zero(total)
		})
	}
}

func TestConversationPolicySearchDeletionScopeIndependent(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	s := testutil.NewTestStore(t)
	source, err := s.GetOrCreateSource("slack", "synthetic:deleted")
	requirements.NoError(err)
	ids := map[string]int64{}
	for _, tier := range []conversationpolicy.Tier{conversationpolicy.Full, conversationpolicy.Cold} {
		room, err := s.EnsureConversation(t.Context(), source.ID, string(tier), string(tier))
		requirements.NoError(err)
		requirements.NoError(s.SetConversationPolicyOverride(t.Context(), source.ID, string(tier), tier))
		for _, deleted := range []bool{false, true} {
			key := fmt.Sprintf("%s-%t", tier, deleted)
			id, err := s.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: room, SourceMessageID: key, MessageType: "slack", Subject: sql.NullString{String: "needle", Valid: true}})
			requirements.NoError(err)
			if deleted {
				_, err = s.DB().ExecContext(t.Context(), s.Rebind(`UPDATE messages SET deleted_from_source_at=CURRENT_TIMESTAMP WHERE id=?`), id)
				requirements.NoError(err)
			}
			ids[key] = id
		}
	}
	for _, include := range []bool{false, true} {
		for _, scope := range []search.DeletionScope{search.DeletionScopeActive, search.DeletionScopeDeleted, search.DeletionScopeAny} {
			q := search.Parse("subject:needle")
			q.IncludeCold = include
			q.DeletionScope = scope
			got, _, err := s.SearchMessageIDsQueryContext(t.Context(), q, 20)
			requirements.NoError(err)
			want := []int64{}
			for _, tier := range []string{"full", "cold"} {
				if tier == "cold" && !include {
					continue
				}
				for _, deleted := range []bool{false, true} {
					if (scope == search.DeletionScopeActive && deleted) || (scope == search.DeletionScopeDeleted && !deleted) {
						continue
					}
					want = append(want, ids[fmt.Sprintf("%s-%t", tier, deleted)])
				}
			}
			assertions.ElementsMatch(want, got)
		}
	}
	source, err = s.GetOrCreateSource("custom-chat", "synthetic:unsupported")
	requirements.NoError(err)
	room, err := s.EnsureConversation(t.Context(), source.ID, "unsupported", "Unsupported")
	requirements.NoError(err)
	id, err := s.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: room, SourceMessageID: "unsupported", Subject: sql.NullString{String: "unsupported", Valid: true}})
	requirements.NoError(err)
	got, _, err := s.SearchMessageIDsQueryContext(t.Context(), search.Parse("subject:unsupported"), 20)
	requirements.NoError(err)
	assertions.Equal([]int64{id}, got)
}

func TestConversationRetentionReads(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("teams", "self@example.test")
	require.NoError(t, err)
	room, err := st.EnsureConversation(ctx, src.ID, "room", "room")
	require.NoError(t, err)
	other, err := st.EnsureConversation(ctx, src.ID, "other", "other")
	require.NoError(t, err)
	require.NoError(t, st.SetConversationPolicyOverride(ctx, src.ID, "room", conversationpolicy.Stub))
	tier, err := st.ConversationTier(ctx, room)
	require.NoError(t, err)
	assert.Equal(t, conversationpolicy.Stub, tier)
	pid, err := st.EnsureParticipantByIdentifier("teams", "self", "Self")
	require.NoError(t, err)
	for _, m := range []store.Message{
		{ConversationID: room, SourceMessageID: "native", IsFromMe: true},
		{ConversationID: room, SourceMessageID: "root", SenderID: sql.NullInt64{Valid: true, Int64: pid}},
		{ConversationID: room, SourceMessageID: "peer"},
		{ConversationID: other, SourceMessageID: "elsewhere"},
	} {
		m.SourceID = src.ID
		_, err = st.UpsertMessage(&m)
		require.NoError(t, err)
	}
	got, err := st.StoredMessageOwnership(ctx, src.ID, room, []string{"native", "root", "peer", "elsewhere", "missing"}, "teams", func(id string) bool { return id == "self" })
	require.NoError(t, err)
	assert.Equal(t, map[string]bool{"native": true, "root": true, "peer": false}, got)
}
