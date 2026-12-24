package discord

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"strconv"
	"testing"
	"time"
)

func coldPolicyTier(t *testing.T, st *store.Store, providerID string) conversationpolicy.Tier {
	t.Helper()
	rows, err := st.ListConversationPolicies(t.Context())
	require.NoError(t, err)
	for _, row := range rows {
		if row.ProviderID == providerID {
			return row.EffectiveTier
		}
	}
	require.FailNow(t, "missing policy", providerID)
	return ""
}

func TestImporterGuildCountForChatPolicyWithMediaDisabled(t *testing.T) {
	for _, count := range []int{20, 21, 0} {
		t.Run(strconv.Itoa(count), func(t *testing.T) {
			assertions := assert.New(t)

			st := testutil.NewTestStore(t)
			_, err := st.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
			require.NoError(t, err)
			api := newImporterFakeAPI(importerTestChannel("300", "room"))
			api.guildMembers = count
			if count == 0 {
				api.guildCountErr = errors.New("membership unavailable")
			}
			api.messages["300"] = []Message{importerTestMessage("1001", "300", "retained text")}
			sum, err := newTestImporter(st, api).Import(t.Context(), ImportOptions{GuildID: "200"})
			require.NoError(t, err)
			assertions.Equal(1, api.guildCountRequests())
			assertions.EqualValues(1, sum.MessagesAdded)
			want := conversationpolicy.Cold
			if count == 20 {
				want = conversationpolicy.Full
			}
			assertions.Equal(want, coldPolicyTier(t, st, "300"))
		})
	}
}
func TestImporterColdPolicyRetainsTextAndMediaPolicy(t *testing.T) {
	for _, tc := range []struct {
		name     string
		count    int
		disabled bool
		override conversationpolicy.Tier
		want     conversationpolicy.Tier
	}{
		{name: "twenty", count: 20, want: conversationpolicy.Full}, {name: "twenty-one", count: 21, want: conversationpolicy.Cold}, {name: "unknown", count: 0, want: conversationpolicy.Cold}, {name: "disabled", count: 21, disabled: true, want: conversationpolicy.Full}, {name: "explicit-full", count: 21, override: conversationpolicy.Full, want: conversationpolicy.Full}, {name: "explicit-cold", count: 20, override: conversationpolicy.Cold, want: conversationpolicy.Cold},
	} {
		t.Run(tc.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)

			st := testutil.NewTestStore(t)
			api := newImporterFakeAPI(importerTestChannel("300", "room"))
			api.guildMembers = tc.count
			message := importerTestMessage("1001", "300", "retained text")
			message.Attachments = []Attachment{testDiscordAttachment("https://cdn.discordapp.com/attachments/300/401/image.png", 16)}
			api.messages["300"] = []Message{message}
			settings := conversationpolicy.RecommendedSettings()
			if tc.disabled {
				settings.MaxParticipants["discord"] = 0
			}
			if tc.override != "" {
				settings.Overrides = []conversationpolicy.Override{{SourceType: "discord", SourceIdentifier: "200", ConversationID: "300", Tier: tc.override}}
			}
			_, err := st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
			requirements.NoError(err)
			sum, err := newTestImporter(st, api).Import(t.Context(), ImportOptions{GuildID: "200", AttachmentsDir: t.TempDir(), MediaPolicy: attachmentpolicy.Policy{MaxParticipants: 1}})
			requirements.NoError(err)
			assertions.EqualValues(1, sum.MessagesAdded)
			assertions.EqualValues(1, sum.MediaSkipped)
			var mediaReason string
			requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT attachment_skip_reason FROM attachments`).Scan(&mediaReason))
			assertions.Equal(string(attachmentpolicy.SkipParticipantThreshold), mediaReason)
			assertions.Zero(sum.MediaDownloaded)
			assertions.Equal(tc.want, coldPolicyTier(t, st, "300"))
			run, err := st.GetLatestSync(sum.SourceID)
			requirements.NoError(err)
			state, err := LoadSyncState(run.CursorAfter.String)
			requirements.NoError(err)
			assertions.True(state.Containers["300"].BackfillComplete)
			assertions.Equal("1001", state.Containers["300"].HighWater)
		})
	}
}
func TestImporterColdPolicySameSyncActivityPromotion(t *testing.T) {
	for _, signal := range []string{"own", "mention", "reply"} {
		t.Run(signal, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)

			st := testutil.NewTestStore(t)
			_, policyErr := st.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
			require.NoError(t, policyErr)
			api := newImporterFakeAPI(importerTestChannel("300", "room"))
			api.guildMembers = 21
			source, err := st.GetOrCreateSource("discord", "200")
			requirements.NoError(err)
			requirements.NoError(st.AddAccountIdentity(source.ID, "self-user", "manual"))
			recent := importerTestMessage("1002", "300", "recent")
			recent.Timestamp = time.Now().Add(-time.Hour)
			switch signal {
			case "own":
				recent.Author.ID = "self-user"
			case "mention":
				recent.Mentions = []User{{ID: "self-user"}}
			case "reply":
				recent.MessageReference = &MessageReference{MessageID: "1001", ChannelID: "300"}
			}
			parent := importerTestMessage("1001", "300", "old own")
			parent.Author.ID = "self-user"
			parent.Timestamp = time.Now().Add(-181 * 24 * time.Hour)
			api.messages["300"] = []Message{parent, recent}
			_, err = newTestImporter(st, api).Import(t.Context(), ImportOptions{GuildID: "200"})
			requirements.NoError(err)
			assertions.Equal(conversationpolicy.Full, coldPolicyTier(t, st, "300"))
			var count int
			requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages`).Scan(&count))
			assertions.Equal(2, count)
		})
	}
}

// An idle Discord sync must leave zero dirty hints and skip the exclusive
// policy fence. A later guild member-count change still reaches the tier: a
// guild that shrinks below the participant limit makes the quiet room Full.
func TestImporterIdleSyncSkipsExclusiveFenceAndGuildShrinkPromotesRoom(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	st := testutil.NewTestStore(t)
	_, err := st.ConfigureConversationPolicy(t.Context(), conversationpolicy.RecommendedSettings(), time.Now())
	requirements.NoError(err)
	api := newImporterFakeAPI(importerTestChannel("301", "room"))
	api.guildMembers = 50
	api.messages["301"] = []Message{importerTestMessage("1001", "301", "retained text")}
	imp := newTestImporter(st, api)

	_, err = imp.Import(t.Context(), ImportOptions{GuildID: "200"})
	requirements.NoError(err)
	requirements.Equal(conversationpolicy.Cold, coldPolicyTier(t, st, "301"))

	// Hold the shared policy fence during an idle repeat sync.
	release := testutil.HoldConversationPolicyFence(t, st, store.ConversationPolicyShared)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	sum, err := imp.Import(ctx, ImportOptions{GuildID: "200"})
	cancel()
	release()
	requirements.NoError(err)
	assertions.Zero(sum.MessagesAdded)

	var dirtyCount int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM archive_metadata WHERE key LIKE 'conversation_policy_activity_dirty:%'`).Scan(&dirtyCount))
	assertions.Zero(dirtyCount)

	api.guildMembers = 5
	_, err = imp.Import(t.Context(), ImportOptions{GuildID: "200"})
	requirements.NoError(err)
	assertions.Equal(conversationpolicy.Full, coldPolicyTier(t, st, "301"))
}

// Pinning a post is not a reply to it: the notice keeps its target in metadata
// but leaves the room's last personal activity alone.
func TestImporterPinNoticeKeepsTargetWithoutPersonalActivity(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)

	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource("discord", "200")
	requirements.NoError(err)
	requirements.NoError(st.AddAccountIdentity(source.ID, "self-user", "manual"))

	replyTime := time.Date(2026, 1, 2, 12, 0, 0, 0, time.UTC)
	pinTime := time.Date(2026, 4, 1, 12, 0, 0, 0, time.UTC)
	trailMap := importerTestMessage(importerTestSnowflake(t, time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC), 1), "300", "trail map")
	trailMap.Author.ID = "self-user"
	reply := importerTestMessage(importerTestSnowflake(t, replyTime, 2), "300", "thanks for the map")
	reply.Type = 19
	reply.MessageReference = &MessageReference{MessageID: trailMap.ID, ChannelID: "300", GuildID: "200"}
	ordinary := importerTestMessage(importerTestSnowflake(t, time.Date(2026, 3, 1, 12, 0, 0, 0, time.UTC), 3), "300", "spring plans")
	pin := importerTestMessage(importerTestSnowflake(t, pinTime, 4), "300", "")
	pin.Type = 6
	pin.MessageReference = &MessageReference{MessageID: trailMap.ID, ChannelID: "300", GuildID: "200"}

	api := newImporterFakeAPI(importerTestChannel("300", "trails"))
	api.messages["300"] = []Message{trailMap, reply, ordinary, pin}
	imp := newTestImporter(st, api)
	now := pinTime.Add(time.Hour)
	imp.now = func() time.Time { return now }
	incremental := ImportOptions{GuildID: "200", EditRescanWindow: 7 * 24 * time.Hour}

	sum, err := imp.Import(t.Context(), incremental)
	requirements.NoError(err)
	requirements.EqualValues(4, sum.MessagesAdded)

	var room int64
	requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM conversations WHERE source_conversation_id = '300'`).Scan(&room))
	assertReplyIsLatest := func(step string) {
		t.Helper()
		activity, err := st.ConversationLastActivityContext(t.Context(), room, now)
		requirements.NoError(err)
		assertions.Equal(replyTime, activity, step)
	}
	assertReplyIsLatest("first import")

	var body, metadata string
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT mb.body_text, m.metadata FROM messages m
		JOIN message_bodies mb ON mb.message_id = m.id
		WHERE m.source_message_id = ?`), pin.ID).Scan(&body, &metadata))
	assertions.Equal("user-"+pin.ID+" pinned a message. (message "+trailMap.ID+")", body)
	var decoded messageMetadata
	requirements.NoError(json.Unmarshal([]byte(metadata), &decoded))
	assertions.Equal(trailMap.ID, decoded.ReferencedMessageID)

	// The missing reply link is final, so later syncs do not rewrite the notice.
	sum, err = imp.Import(t.Context(), incremental)
	requirements.NoError(err)
	assertions.Zero(sum.MessagesUpdated)

	// Earlier versions linked the notice as a reply; importing it again drops
	// that link, on a full sync or inside the edit rescan window.
	for _, full := range []bool{false, true} {
		requirements.NoError(st.SetReplyToContext(t.Context(), source.ID, pin.ID, trailMap.ID))
		repair := incremental
		repair.Full = full
		_, err = imp.Import(t.Context(), repair)
		requirements.NoError(err)
		assertReplyIsLatest("repair with full=" + strconv.FormatBool(full))
	}
}

func TestStubRetention(t *testing.T) {
	st := testutil.NewTestStore(t)
	settings := conversationpolicy.RecommendedSettings()
	settings.Overrides = []conversationpolicy.Override{{SourceType: "discord", SourceIdentifier: "200", ConversationID: "300", Tier: conversationpolicy.Stub}}
	_, err := st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
	require.NoError(t, err)
	api := newImporterFakeAPI(importerTestChannel("300", "room"), importerTestChannel("301", "other"))
	src, err := st.GetOrCreateSource("discord", "200")
	require.NoError(t, err)
	require.NoError(t, st.AddAccountIdentity(src.ID, "me@example.test", "manual"))
	api.messages["301"] = []Message{importerTestMessage("1006", "301", "other")}
	mine := importerTestMessage("1001", "300", "mine")
	mine.Author.ID = "789"
	reply := importerTestMessage("1002", "300", "reply")
	reply.Type = 19
	reply.ReferencedMessage = &mine
	reply.MessageReference = &MessageReference{MessageID: mine.ID, ChannelID: "300"}
	forward := importerTestMessage("1005", "300", "forward")
	forward.MessageReference = reply.MessageReference
	mention := importerTestMessage("1003", "300", "mention")
	mention.Mentions = []User{{ID: "788"}}
	api.messages["300"] = []Message{mine, reply, mention, importerTestMessage("1004", "300", "noise"), forward}
	imp := newTestImporter(st, api)
	imp.pageSize = 1
	opts := ImportOptions{GuildID: "200"}
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.EqualValues(t, 1, sum.Errors)
	assert.Equal(t, []ContainerIssue{{ContainerID: "300", Name: "room", Kind: "owner_id_missing"}}, sum.ContainerIssues)
	assert.Empty(t, api.channelQueries("300"))
	assert.EqualValues(t, 1, sum.MessagesAdded)
	run, err := st.GetLastSuccessfulSync(src.ID)
	require.NoError(t, err)
	items, err := st.ListSyncRunItems(run.ID, store.SyncRunItemStatusError, 10)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "300", items[0].SourceMessageID)
	assert.Contains(t, items[0].ErrorMessage, fmt.Sprintf("msgvault identity add --source-id %d <numeric-discord-user-id>", src.ID))

	pid, err := st.EnsureParticipant("me@example.test", "Self", "example.test")
	require.NoError(t, err)
	require.NoError(t, st.SetParticipantIdentifierContext(t.Context(), pid, "discord_user_id", "788"))
	require.NoError(t, st.AddAccountIdentity(src.ID, "0789", "manual"))
	sum, err = imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Zero(t, sum.Errors)
	ids, err := st.MessageExistsBatchContext(t.Context(), src.ID, []string{"1001", "1002", "1003", "1004", "1005"})
	require.NoError(t, err)
	assert.Contains(t, ids, mine.ID)
	assert.Contains(t, ids, reply.ID)
	assert.NotContains(t, ids, forward.ID)
	assert.Len(t, ids, 3)
	assert.NotContains(t, ids, "1004")
}

func TestSkipPackageRetention(t *testing.T) {
	st := testutil.NewTestStore(t)
	settings := conversationpolicy.RecommendedSettings()
	settings.Overrides = []conversationpolicy.Override{{SourceType: "discord_package", SourceIdentifier: "100000000000000001", ConversationID: "200000000000000001", Tier: conversationpolicy.Skip}}
	_, err := st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
	require.NoError(t, err)
	root := packageFixture(t, `[{"ID":"300000000000000001","Timestamp":"2024-03-15T18:22:41-07:00","Contents":"noise"}]`)
	sum, err := ImportPackage(t.Context(), st, root)
	require.NoError(t, err)
	assert.Zero(t, sum.MessagesAdded)
	assert.Equal(t, 1, sum.Channels)
	settings.Overrides = nil
	_, err = st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
	require.NoError(t, err)
	assert.Equal(t, conversationpolicy.Full, coldPolicyTier(t, st, "200000000000000001"))
	sum, err = ImportPackage(t.Context(), st, root)
	require.NoError(t, err)
	assert.EqualValues(t, 1, sum.MessagesAdded)
}

func TestSkipRetentionRecovery(t *testing.T) {
	st := testutil.NewTestStore(t)
	api := newImporterFakeAPI(importerTestChannel("300", "room"))
	api.messages["300"] = []Message{importerTestMessage("1001", "300", "history")}
	imp := newTestImporter(st, api)
	settings := conversationpolicy.RecommendedSettings()
	settings.Overrides = []conversationpolicy.Override{{SourceType: "discord", SourceIdentifier: "200", ConversationID: "300", Tier: conversationpolicy.Skip}}
	_, err := st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
	require.NoError(t, err)
	opts := ImportOptions{GuildID: "200"}
	sum, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Zero(t, sum.MessagesAdded)
	assert.Zero(t, sum.MessagesProcessed)
	var members, messages int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM conversation_participants").Scan(&members))
	assert.Zero(t, members)
	assert.Empty(t, api.channelQueries("300"))
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&messages))
	assert.Zero(t, messages)
	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), sum.SourceID, "300", conversationpolicy.Full))
	opts.Full = true
	_, err = imp.Import(t.Context(), opts)
	require.NoError(t, err)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&messages))
	assert.Equal(t, 1, messages)

	opts.Full = false
	opts.EditRescanWindow = 7 * 24 * time.Hour
	api.messageHook = func(string, MessageQuery) ([]Message, error, bool) {
		return nil, &APIError{Operation: "list channel messages", StatusCode: 403, Code: 50001}, true
	}
	failed, err := imp.Import(t.Context(), opts)
	require.NoError(t, err)
	require.Len(t, failed.ContainerIssues, 1)
	api.messageHook = nil
	room, err := st.EnsureConversationWithType(sum.SourceID, "300", "channel", "room")
	require.NoError(t, err)
	metadata, err := st.GetConversationMetadata(room)
	require.NoError(t, err)
	require.True(t, metadataHasAccessMarkers(metadata))

	require.NoError(t, st.SetConversationPolicyOverride(t.Context(), sum.SourceID, "300", conversationpolicy.Skip))
	requests := len(api.channelQueries("300"))
	api.messages["300"] = []Message{importerTestMessage("1002", "300", "replacement")}
	_, err = imp.Import(t.Context(), opts)
	require.NoError(t, err)
	assert.Len(t, api.channelQueries("300"), requests)
	metadata, err = st.GetConversationMetadata(room)
	require.NoError(t, err)
	assert.False(t, metadataHasAccessMarkers(metadata))
	last, err := st.GetLastSuccessfulSync(sum.SourceID)
	require.NoError(t, err)
	state, err := LoadSyncState(last.CursorAfter.String)
	require.NoError(t, err)
	require.Contains(t, state.Containers, "300")
	assert.False(t, state.Containers["300"].RetryRequired)
	assert.Empty(t, state.Containers["300"].RepairLower)
	assertMessageDeletionState(t, st, sum.SourceID, "1001", false)
}
