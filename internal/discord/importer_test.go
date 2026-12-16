package discord

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImporterSchedulerYieldResumesWithoutFailure(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	api.messages["300"] = []Message{importerTestMessage("101", "300", "saved after resume")}
	ctx, cancel := context.WithCancelCause(t.Context())
	defer cancel(nil)
	api.guildHook = func() { cancel(jobctx.ErrYieldedToWaiter) }
	opts := ImportOptions{GuildID: "200", AttachmentsDir: t.TempDir()}
	summary, err := newTestImporter(st, api).Import(ctx, opts)
	require.ErrorIs(err, context.Canceled)
	run, err := st.GetLatestSync(summary.SourceID)
	require.NoError(err)
	assert.Equal("cancelled", run.Status)
	assert.Empty(run.ErrorMessage.String)
	checkpoint, err := st.GetLatestCheckpointedSync(summary.SourceID)
	require.NoError(err)
	assert.Equal(run.ID, checkpoint.ID)
	api.guildHook = nil
	_, err = newTestImporter(st, api).Import(t.Context(), opts)
	require.NoError(err)
	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&count))
	assert.Equal(1, count)
}

type importerFakeAPI struct {
	mu sync.Mutex

	me      User
	meErr   error
	meCalls int

	guild         Guild
	guildMembers  int
	guildCountErr error
	guildCounts   int

	channels    []Channel
	active      []Channel
	messages    map[string][]Message
	queries     map[string][]MessageQuery
	failBefore  map[string]map[string]error
	injectAfter map[string][]Message
	catalogErr  error
	guildHook   func()
	archiveHook func(string, bool, ArchiveCursor) (ThreadPage, error)
	messageHook func(string, MessageQuery) ([]Message, error, bool)
}

func newImporterFakeAPI(channels ...Channel) *importerFakeAPI {
	return &importerFakeAPI{
		me:    User{ID: "700", Username: "archive-bot", Bot: true},
		guild: Guild{ID: "200", Name: "Test Guild"},
		// A guild holding only the archiving bot keeps the guild-wide floor out
		// of the way of tests that exercise container or observed membership.
		guildMembers: 1,
		channels:     channels,
		messages:     map[string][]Message{},
		queries:      map[string][]MessageQuery{},
		failBefore:   map[string]map[string]error{},
		injectAfter:  map[string][]Message{},
	}
}

func (f *importerFakeAPI) Me(ctx context.Context) (User, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.meCalls++
	if err := ctx.Err(); err != nil {
		return User{}, err
	}
	return f.me, f.meErr
}

func (f *importerFakeAPI) Guilds(context.Context) ([]Guild, error) {
	return []Guild{f.guild}, nil
}
func (f *importerFakeAPI) Guild(_ context.Context, _ string) (Guild, error) {
	if f.guildHook != nil {
		f.guildHook()
	}
	return f.guild, nil
}
func (f *importerFakeAPI) GuildWithCounts(_ context.Context, _ string) (Guild, error) {
	f.mu.Lock()
	f.guildCounts++
	countErr := f.guildCountErr
	members := f.guildMembers
	f.mu.Unlock()
	if countErr != nil {
		return Guild{}, countErr
	}
	guild := f.guild
	guild.ApproximateMemberCount = members
	return guild, nil
}

func (f *importerFakeAPI) guildCountRequests() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.guildCounts
}

func (f *importerFakeAPI) GuildChannels(_ context.Context, _ string) ([]Channel, error) {
	if f.catalogErr != nil {
		return nil, f.catalogErr
	}
	return slices.Clone(f.channels), nil
}
func (f *importerFakeAPI) ActiveThreads(context.Context, string) ([]Channel, error) {
	return slices.Clone(f.active), nil
}

func (f *importerFakeAPI) ArchivedThreads(_ context.Context, channelID string, private bool, before ArchiveCursor) (ThreadPage, error) {
	if f.archiveHook != nil {
		return f.archiveHook(channelID, private, before)
	}
	return ThreadPage{}, nil
}
func (f *importerFakeAPI) Message(context.Context, string, string) (Message, error) {
	return Message{}, errors.New("not implemented")
}

func (f *importerFakeAPI) Messages(_ context.Context, channelID string, query MessageQuery) ([]Message, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.queries[channelID] = append(f.queries[channelID], query)
	if f.messageHook != nil {
		if page, err, handled := f.messageHook(channelID, query); handled {
			return slices.Clone(page), err
		}
	}
	if byCursor := f.failBefore[channelID]; byCursor != nil && query.Before != "" {
		if err := byCursor[query.Before]; err != nil {
			delete(byCursor, query.Before)
			return nil, err
		}
	}
	if query.Before != "" && len(f.injectAfter[channelID]) != 0 {
		f.messages[channelID] = append(f.messages[channelID], f.injectAfter[channelID]...)
		delete(f.injectAfter, channelID)
	}

	items := slices.Clone(f.messages[channelID])
	slices.SortFunc(items, func(left, right Message) int {
		lv, _ := ParseSnowflake(left.ID)
		rv, _ := ParseSnowflake(right.ID)
		switch {
		case lv < rv:
			return -1
		case lv > rv:
			return 1
		default:
			return 0
		}
	})
	var filtered []Message
	for _, message := range items {
		value, err := ParseSnowflake(message.ID)
		if err != nil {
			filtered = append(filtered, message)
			continue
		}
		if query.Before != "" {
			before, _ := ParseSnowflake(query.Before)
			if value >= before {
				continue
			}
		}
		if query.After != "" {
			after, _ := ParseSnowflake(query.After)
			if value <= after {
				continue
			}
		}
		filtered = append(filtered, message)
	}
	if query.After == "" {
		slices.Reverse(filtered)
	}
	if query.Limit > 0 && len(filtered) > query.Limit {
		filtered = filtered[:query.Limit]
	}
	return filtered, nil
}

func (f *importerFakeAPI) channelQueries(channelID string) []MessageQuery {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.queries[channelID])
}

func importerTestChannel(id, name string) Channel {
	return Channel{ID: id, GuildID: "200", Type: channelTypeGuildText, Name: name}
}

func importerTestMessage(id, channelID, content string) Message {
	timestamp, _ := TimestampFromSnowflake(id)
	return Message{
		ID: id, ChannelID: channelID, GuildID: "200", Content: content,
		Timestamp: timestamp, Type: 0,
		Author: User{ID: "user-" + id, Username: "user-" + id},
	}
}

func newTestImporter(st *store.Store, api API) *Importer {
	importer := NewImporter(st, api)
	importer.pageSize = 2
	return importer
}

func TestImporterContinuesWhenGuildNameConflictsWithAccountSelector(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	selectorSource, err := st.GetOrCreateSource("gmail", "owner@example.test")
	require.NoError(err)
	alias := "Test Guild"
	_, err = st.UpdateSourceSettingsContext(t.Context(), selectorSource.ID, store.SourceSettingsUpdate{Alias: &alias})
	require.NoError(err)

	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	api.messages["300"] = []Message{importerTestMessage("501", "300", "archived despite display-name conflict")}
	summary, err := newTestImporter(st, api).Import(t.Context(), ImportOptions{GuildID: "200"})
	require.NoError(err, "a selector collision must not prevent the guild archive from syncing")
	assert.Equal(int64(1), summary.MessagesAdded)

	source, err := st.GetSourceByTypeAndIdentifier(t.Context(), sourceTypeDiscord, "200")
	require.NoError(err)
	latest, err := st.GetLatestSync(source.ID)
	require.NoError(err)
	assert.Equal("completed", latest.Status)
	ids, err := st.MessageExistsBatch(source.ID, []string{"501"})
	require.NoError(err)
	assert.NotZero(ids["501"])
}

func TestImporterArchivesDiscordVoiceMetadata(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	voice := importerTestMessage("501", "300", "voice one")
	voice.Flags = discordVoiceMessageFlag
	voice.Attachments = []Attachment{{
		ID: "attachment-one", Filename: "one.ogg", ContentType: "audio/ogg", Size: 12,
		Duration: 5.940000057220459, Waveform: "%%%",
	}}
	second := importerTestMessage("502", "300", "voice two")
	second.Flags = discordVoiceMessageFlag
	second.Attachments = []Attachment{{
		ID: "attachment-two", Filename: "two.ogg", ContentType: "audio/ogg", Size: 18,
		Duration: 1.25, Waveform: "exact waveform",
	}}
	api.messages["300"] = []Message{voice, second}

	_, err := newTestImporter(st, api).Import(t.Context(), ImportOptions{GuildID: "200"})
	require.NoError(err)
	source, err := st.GetOrCreateSource(sourceTypeDiscord, "200")
	require.NoError(err)
	for _, want := range []struct {
		messageID, attachmentID, waveform string
		duration                          int64
	}{
		{messageID: "501", attachmentID: "attachment-one", waveform: "%%%", duration: 5940},
		{messageID: "502", attachmentID: "attachment-two", waveform: "exact waveform", duration: 1250},
	} {
		var id int64
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
			`SELECT id FROM messages WHERE source_id = ? AND source_message_id = ?`,
		), source.ID, want.messageID).Scan(&id))
		metadata, err := st.GetMessageMetadata(id)
		require.NoError(err)
		assert.JSONEq(`{"discord_message_type":0,"discord_message_flags":8192,"author_kind":"user","author_display_name":"user-`+want.messageID+`"}`, metadata.String)
		attachments, err := st.MessageDiscordAttachments(id)
		require.NoError(err)
		ref, ok := attachments["discord:"+want.attachmentID]
		require.True(ok)
		assert.Equal(`{"discord":{"waveform":"`+want.waveform+`"}}`, ref.Metadata)
		assert.Equal("audio/ogg", ref.MimeType)
		assert.Equal("audio", ref.MediaType)
		assert.Equal(want.duration, ref.DurationMS)
	}
}

func TestImporterReportsAutomaticDiscordMetadataRepair(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource(sourceTypeDiscord, "200")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "300", "channel", "general")
	require.NoError(err)
	messageID, err := st.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: conversationID, SourceMessageID: "501",
		MessageType: discordMessageType,
	})
	require.NoError(err)
	require.NoError(st.UpsertMessageRawWithFormat(messageID, []byte(`{"id":"501","channel_id":"300","type":0,"flags":8192,"attachments":[{"id":"401","filename":"voice.ogg","content_type":"audio/ogg","waveform":"%%%"}]}`), discordRawFormat))
	require.NoError(st.ReplaceMessageDiscordAttachments(messageID, []store.AttachmentRef{
		{SourceAttachmentID: "discord:401", StoragePath: "discord:pending:401"},
	}))

	summary, err := newTestImporter(st, newImporterFakeAPI(importerTestChannel("300", "general"))).Import(
		t.Context(), ImportOptions{GuildID: "200", Full: true},
	)
	require.NoError(err)
	assert.Equal(int64(1), summary.MessageMetadataRepaired)
	assert.Equal(int64(1), summary.AttachmentsRetagged)
	assert.Zero(summary.RepairUndecodable)
	assert.Zero(summary.RepairErrors)
}

func TestImporterDefersAutomaticRepairForBoundedSync(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource(sourceTypeDiscord, "200")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "300", "channel", "general")
	require.NoError(err)
	messageID, err := st.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: conversationID, SourceMessageID: "501",
		MessageType: discordMessageType,
	})
	require.NoError(err)
	require.NoError(st.UpsertMessageRawWithFormat(messageID, []byte(`{"id":"501","channel_id":"300","type":0,"flags":8192,"attachments":[]}`), discordRawFormat))

	summary, err := newTestImporter(st, newImporterFakeAPI(importerTestChannel("300", "general"))).Import(
		t.Context(), ImportOptions{GuildID: "200", After: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)},
	)
	require.NoError(err)
	assert.False(summary.RepairRan)
	assert.Zero(summary.MessageMetadataRepaired)
	assert.Zero(summary.AttachmentsRetagged)
	metadata, err := st.GetMessageMetadata(messageID)
	require.NoError(err)
	assert.False(metadata.Valid)
}

func TestImporterReportsPreSyncRepairCancellation(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource(sourceTypeDiscord, "200")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "300", "channel", "general")
	require.NoError(err)
	for i := 1; i <= discordRepairBatchSize+1; i++ {
		sourceMessageID := strconv.Itoa(i)
		messageID, err := st.UpsertMessage(&store.Message{
			SourceID: source.ID, ConversationID: conversationID, SourceMessageID: sourceMessageID,
			MessageType: discordMessageType,
		})
		require.NoError(err)
		raw := []byte(`{"id":"` + sourceMessageID + `","channel_id":"300","type":0,"flags":0,"attachments":[]}`)
		require.NoError(st.UpsertMessageRawWithFormat(messageID, raw, discordRawFormat))
	}

	ctx, cancel := context.WithCancel(t.Context())
	summary, err := newTestImporter(st, newImporterFakeAPI()).Import(ctx, ImportOptions{
		GuildID: "200", Progress: func(string) { cancel() },
	})
	require.ErrorIs(err, context.Canceled)
	assert.Zero(summary.SyncRunID)
	assert.True(summary.RepairRan)
	assert.Equal(int64(discordRepairBatchSize), summary.MessageMetadataRepaired)
	assert.Positive(summary.Duration)
}

func importerTestSnowflake(t *testing.T, at time.Time, sequence uint64) string {
	t.Helper()
	lower, err := SnowflakeFromTimestamp(at)
	require.NoError(t, err)
	value, err := ParseSnowflake(lower)
	require.NoError(t, err)
	return strconv.FormatUint(value+sequence, 10)
}

func TestImporterPinsBackfillPagesBackwardThenCollectsForwardPerContainer(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	api := newImporterFakeAPI(importerTestChannel("300", "general"), importerTestChannel("400", "random"))
	for id := 101; id <= 105; id++ {
		api.messages["300"] = append(api.messages["300"], importerTestMessage(strconv.Itoa(id), "300", "message "+strconv.Itoa(id)))
	}
	api.messages["300"][4].MessageReference = &MessageReference{MessageID: "101", ChannelID: "300", GuildID: "200"}
	api.messages["300"][4].Mentions = []User{{ID: "mentioned", Username: "Mentioned User"}}
	api.messages["300"][4].Attachments = []Attachment{{ID: "attachment-1", Filename: "note.txt", Size: 12}}
	api.messages["300"][3].WebhookID = "webhook-1"
	api.messages["300"][3].Author = User{Username: "Per-message webhook name"}
	api.injectAfter["300"] = []Message{
		importerTestMessage("106", "300", "arrived during backfill"),
		importerTestMessage("107", "300", "arrived during backfill 2"),
	}
	api.messages["400"] = []Message{
		importerTestMessage("201", "400", "other one"),
		importerTestMessage("202", "400", "other two"),
	}

	summary, err := newTestImporter(st, api).Import(t.Context(), ImportOptions{
		GuildID: "200", AttachmentsDir: t.TempDir(),
	})
	require.NoError(err)
	assert.Equal(int64(9), summary.MessagesProcessed)
	assert.Equal(int64(9), summary.MessagesAdded)
	assert.Equal(int64(1), summary.MediaPending)

	source, err := st.GetSourceByIdentifier(t.Context(), "200")
	require.NoError(err)
	run, err := st.GetLastSuccessfulSync(source.ID)
	require.NoError(err)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(err)
	assert.Equal(ContainerState{
		HighWater: "107", BackfillBefore: "101", BackfillUpper: "105", BackfillComplete: true,
	}, state.Containers["300"])
	assert.Equal(ContainerState{
		HighWater: "202", BackfillBefore: "201", BackfillUpper: "202", BackfillComplete: true,
	}, state.Containers["400"])

	queries := api.channelQueries("300")
	require.GreaterOrEqual(len(queries), 6)
	require.NotEmpty(api.channelQueries("400"))
	assert.Equal(MessageQuery{Limit: 1}, queries[0])
	assert.Equal("106", queries[1].Before, "history starts immediately above the pinned head")
	assert.Equal("104", queries[2].Before)
	assert.Equal("102", queries[3].Before)
	assert.Equal("105", queries[4].After, "forward scan begins above the pinned head")
	assert.Equal("107", queries[5].After)

	var messageCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_id = ?`), source.ID).Scan(&messageCount))
	assert.Equal(9, messageCount)
	var replyTo string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT parent.source_message_id
		FROM messages child JOIN messages parent ON parent.id = child.reply_to_message_id
		WHERE child.source_id = ? AND child.source_message_id = '105'`), source.ID).Scan(&replyTo))
	assert.Equal("101", replyTo, "reply deferred until the older parent exists")

	var webhookLabel string
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT p.display_name FROM participants p
		JOIN participant_identifiers pi ON pi.participant_id = p.id
		WHERE pi.identifier_type = 'discord_webhook_id' AND pi.identifier_value = 'webhook-1'
	`).Scan(&webhookLabel))
	assert.Equal("Discord webhook webhook-1", webhookLabel)

	var rawFormat, body, metadata string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT mr.raw_format, mb.body_text, m.metadata
		FROM messages m JOIN message_raw mr ON mr.message_id = m.id
		JOIN message_bodies mb ON mb.message_id = m.id
		WHERE m.source_id = ? AND m.source_message_id = '105'`), source.ID).Scan(&rawFormat, &body, &metadata))
	assert.Equal("discord_json", rawFormat)
	assert.Equal("message 105", body)
	assert.Contains(metadata, `"referenced_message_id":"101"`)

	var mentionCount, attachmentCount, conversationCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM message_recipients mr JOIN messages m ON m.id = mr.message_id
		WHERE m.source_id = ? AND m.source_message_id = '105' AND mr.recipient_type = 'mention'`), source.ID).Scan(&mentionCount))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM attachments a JOIN messages m ON m.id = a.message_id
		WHERE m.source_id = ? AND m.source_message_id = '105'`), source.ID).Scan(&attachmentCount))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT message_count FROM conversations WHERE source_id = ? AND source_conversation_id = '300'`), source.ID).Scan(&conversationCount))
	assert.Equal(1, mentionCount)
	assert.Equal(1, attachmentCount)
	assert.Equal(7, conversationCount)
}

func TestImporterUsesContainerParticipantCountForMediaPolicy(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	channel := importerTestChannel("300", "general")
	channel.MemberCount = 20
	api := newImporterFakeAPI(channel)
	message := importerTestMessage("101", "300", "attachment")
	message.Attachments = []Attachment{{ID: "401", Filename: "private.bin", Size: 5}}
	api.messages["300"] = []Message{message}

	summary, err := newTestImporter(st, api).Import(t.Context(), ImportOptions{
		GuildID: "200", AttachmentsDir: t.TempDir(),
		MediaPolicy: attachmentpolicy.Policy{MaxParticipants: 8},
	})
	require.NoError(err)
	assert.Equal(int64(1), summary.MediaSkipped)
	assert.Zero(summary.MediaPending)
	var state, reason string
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT attachment_state, attachment_skip_reason FROM attachments
	`).Scan(&state, &reason))
	assert.Equal(string(attachmentpolicy.StateSkipped), state)
	assert.Equal(string(attachmentpolicy.SkipParticipantThreshold), reason)

	source, err := st.GetSourceByIdentifier(t.Context(), "200")
	require.NoError(err)
	retryable, err := st.ListDiscordRetryableAttachmentMessages(t.Context(), source.ID, attachmentpolicy.Policy{MaxParticipants: 8})
	require.NoError(err)
	assert.Empty(retryable, "the archived catalog count must keep the unchanged exclusion out of backfill")
	messageID := messageIDBySource(t, st, source.ID, "101")
	contentHash := strings.Repeat("ab", 32)
	require.NoError(st.ReplaceMessageDiscordAttachments(messageID, []store.AttachmentRef{{
		StoragePath: contentHash[:2] + "/" + contentHash, ContentHash: contentHash,
		SourceAttachmentID: "discord:401", State: attachmentpolicy.StateStored,
	}}))
	candidates, err := st.ListAttachmentPolicyCandidates(t.Context())
	require.NoError(err)
	require.Len(candidates, 1)
	assert.Equal(20, candidates[0].ParticipantCount, "purge sees catalog membership")
	conversation, err := st.AttachmentConversation(messageID)
	require.NoError(err)
	assert.Equal(20, conversation.ParticipantCount, "catalog membership survives stat recomputation")
	metadata, err := st.ConversationMetadataBatch(source.ID, []string{"300"})
	require.NoError(err)
	assert.JSONEq(
		`{"guild_id":"200","discord_channel_type":0,"member_count":20,"container_member_count":20}`,
		metadata["300"].String,
		"the container's own count is archived beside the resolved one so a later run can reconcile it",
	)
}

func TestImporterArchivesGuildParticipantFloorWithoutMedia(t *testing.T) {
	for _, unknown := range []bool{false, true} {
		t.Run(strconv.FormatBool(unknown), func(t *testing.T) {
			assertions, requirements := assert.New(t), require.New(t)
			st := testutil.NewTestStore(t)
			api := newImporterFakeAPI(importerTestChannel("300", "general"))
			api.guildMembers = 12
			if unknown {
				api.guildCountErr = ErrGuildMembershipUnknown
			}
			api.messages["300"] = []Message{importerTestMessage("101", "300", "hello")}
			imp := newTestImporter(st, api)
			opts := ImportOptions{GuildID: "200", MediaPolicy: attachmentpolicy.Policy{MaxParticipants: 8}}
			summary, err := imp.Import(t.Context(), opts)
			requirements.NoError(err)
			assertions.EqualValues(1, summary.MessagesAdded, "membership lookup must not prevent text archiving")
			assertions.Equal(1, api.guildCountRequests())
			var messageID int64
			requirements.NoError(st.DB().QueryRowContext(t.Context(), `SELECT id FROM messages LIMIT 1`).Scan(&messageID))
			membership, err := st.AttachmentConversationMembershipContext(t.Context(), messageID)
			requirements.NoError(err)
			assertions.Equal(!unknown, membership.RosterArchived)
			if !unknown {
				assertions.Equal(12, membership.Conversation.ParticipantCount)
			}
			api.guildCountErr = nil
			api.guildMembers = 3
			_, err = imp.Import(t.Context(), opts)
			requirements.NoError(err)
			membership, err = st.AttachmentConversationMembershipContext(t.Context(), messageID)
			requirements.NoError(err)
			assertions.True(membership.RosterArchived)
			assertions.Equal(3, membership.Conversation.ParticipantCount)
		})
	}
}

func TestImporterUsesGuildMemberCountForOrdinaryChannelMediaPolicy(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	// Discord reports member_count for threads only, so an ordinary guild
	// channel arrives with no membership of its own.
	api := newImporterFakeAPI(importerTestChannel("300", "general"), importerTestChannel("400", "random"))
	api.guildMembers = 12
	message := importerTestMessage("101", "300", "attachment")
	message.Attachments = []Attachment{{ID: "401", Filename: "private.bin", Size: 5}}
	api.messages["300"] = []Message{message}

	summary, err := newTestImporter(st, api).Import(t.Context(), ImportOptions{
		GuildID: "200", AttachmentsDir: t.TempDir(),
		MediaPolicy: attachmentpolicy.Policy{MaxParticipants: 8},
	})
	require.NoError(err)
	assert.Equal(int64(1), summary.MediaSkipped)
	assert.Zero(summary.MediaPending)
	assert.Empty(summary.CatalogIssues)
	assert.Equal(1, api.guildCountRequests(), "guild membership is fetched once per sync, not per container")
	var state, reason string
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT attachment_state, attachment_skip_reason FROM attachments
	`).Scan(&state, &reason))
	assert.Equal(string(attachmentpolicy.StateSkipped), state)
	assert.Equal(string(attachmentpolicy.SkipParticipantThreshold), reason)
}

func TestImporterAdmitsMediaWhenGuildMemberCountIsUnderTheLimit(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	api.guildMembers = 3
	message := importerTestMessage("101", "300", "attachment")
	message.Attachments = []Attachment{{ID: "401", Filename: "private.bin", Size: 5}}
	api.messages["300"] = []Message{message}

	summary, err := newTestImporter(st, api).Import(t.Context(), ImportOptions{
		GuildID: "200", AttachmentsDir: t.TempDir(),
		MediaPolicy: attachmentpolicy.Policy{MaxParticipants: 8},
	})
	require.NoError(err)
	assert.Zero(summary.MediaSkipped)
	var state, reason string
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT attachment_state, attachment_skip_reason FROM attachments
	`).Scan(&state, &reason))
	// The download itself cannot succeed against a fixture URL; reaching it at
	// all proves policy admitted the attachment.
	assert.Equal(string(attachmentpolicy.StateFailed), state)
	assert.Equal(string(attachmentpolicy.SkipFetchFailure), reason)
}

func TestImporterFailsClosedWhenGuildMemberCountIsUnreadable(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	api.guildCountErr = &APIError{
		Operation: "guild member counts", StatusCode: http.StatusForbidden, Code: 50001,
	}
	message := importerTestMessage("101", "300", "attachment")
	message.Attachments = []Attachment{{ID: "401", Filename: "private.bin", Size: 5}}
	api.messages["300"] = []Message{message}

	summary, err := newTestImporter(st, api).Import(t.Context(), ImportOptions{
		GuildID: "200", AttachmentsDir: t.TempDir(),
		MediaPolicy: attachmentpolicy.Policy{MaxParticipants: 8},
	})
	require.NoError(err, "unreadable membership restricts media, it does not fail the guild import")
	assert.Equal(int64(1), summary.MediaSkipped)
	var state, reason string
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT attachment_state, attachment_skip_reason FROM attachments
	`).Scan(&state, &reason))
	assert.Equal(string(attachmentpolicy.StateSkipped), state)
	assert.Equal(string(attachmentpolicy.SkipParticipantThreshold), reason)
	require.Len(summary.CatalogIssues, 1)
	issue := summary.CatalogIssues[0]
	assert.Equal(CatalogScopeGuildMembers, issue.Scope)
	assert.Equal(CatalogIssueForbidden, issue.Kind)
	assert.Equal("200", issue.GuildID)
	assert.False(issue.Fatal)
}

func TestImporterSkipsGuildMemberCountWithoutParticipantLimit(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	settings := conversationpolicy.RecommendedSettings()
	settings.MaxParticipants["discord"] = 0
	_, err := st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
	require.NoError(err)
	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	api.guildCountErr = errors.New("guild membership must not be requested")
	message := importerTestMessage("101", "300", "attachment")
	message.Attachments = []Attachment{{ID: "401", Filename: "private.bin", Size: 5}}
	api.messages["300"] = []Message{message}

	summary, err := newTestImporter(st, api).Import(t.Context(), ImportOptions{
		GuildID: "200", AttachmentsDir: t.TempDir(),
	})
	require.NoError(err)
	assert.Zero(api.guildCountRequests(), "no participant limit needs no membership lookup")
	assert.Empty(summary.CatalogIssues)
}

func TestImporterArchivesGuildParticipantFloorForOrdinaryChannels(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	api.guildMembers = 12
	message := importerTestMessage("101", "300", "attachment")
	message.Attachments = []Attachment{{ID: "401", Filename: "private.bin", Size: 5}}
	api.messages["300"] = []Message{message}
	policy := attachmentpolicy.Policy{MaxParticipants: 8}

	summary, err := newTestImporter(st, api).Import(t.Context(), ImportOptions{
		GuildID: "200", AttachmentsDir: t.TempDir(), MediaPolicy: policy,
	})
	require.NoError(err)
	assert.Equal(int64(1), summary.MediaSkipped)

	source, err := st.GetSourceByIdentifier(t.Context(), "200")
	require.NoError(err)
	metadata, err := st.ConversationMetadataBatch(source.ID, []string{"300"})
	require.NoError(err)
	assert.JSONEq(
		`{"guild_id":"200","discord_channel_type":0,"member_count":12}`, metadata["300"].String,
		"the membership sync evaluated must outlive the run that read it",
	)
	retryable, err := st.ListDiscordRetryableAttachmentMessages(t.Context(), source.ID, policy)
	require.NoError(err)
	assert.Empty(retryable, "backfill selection must not re-admit what the guild floor excluded")

	messageID := messageIDBySource(t, st, source.ID, "101")
	contentHash := strings.Repeat("cd", 32)
	require.NoError(st.ReplaceMessageDiscordAttachments(messageID, []store.AttachmentRef{{
		StoragePath: contentHash[:2] + "/" + contentHash, ContentHash: contentHash,
		SourceAttachmentID: "discord:401", State: attachmentpolicy.StateStored,
	}}))
	candidates, err := st.ListAttachmentPolicyCandidates(t.Context())
	require.NoError(err)
	require.Len(candidates, 1)
	assert.Equal(12, candidates[0].ParticipantCount, "purge sees the guild floor")
}

func TestImporterArchivesGuildParticipantFloorWhenMediaIsAdmitted(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	api.guildMembers = 3
	message := importerTestMessage("101", "300", "attachment")
	message.Attachments = []Attachment{{ID: "401", Filename: "private.bin", Size: 5}}
	api.messages["300"] = []Message{message}

	summary, err := newTestImporter(st, api).Import(t.Context(), ImportOptions{
		GuildID: "200", AttachmentsDir: t.TempDir(),
		MediaPolicy: attachmentpolicy.Policy{MaxParticipants: 8},
	})
	require.NoError(err)
	assert.Zero(summary.MediaSkipped)
	source, err := st.GetSourceByIdentifier(t.Context(), "200")
	require.NoError(err)
	metadata, err := st.ConversationMetadataBatch(source.ID, []string{"300"})
	require.NoError(err)
	assert.JSONEq(
		`{"guild_id":"200","discord_channel_type":0,"member_count":3}`, metadata["300"].String,
		"an admitting floor is archived too, so a later purge weighs the same membership",
	)
}

func TestImporterMarksMembershipUnknownWhenGuildMembershipIsUnreadable(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	api.guildMembers = 12
	message := importerTestMessage("101", "300", "attachment")
	message.Attachments = []Attachment{{ID: "401", Filename: "private.bin", Size: 5}}
	api.messages["300"] = []Message{message}
	opts := ImportOptions{
		GuildID: "200", AttachmentsDir: t.TempDir(),
		MediaPolicy: attachmentpolicy.Policy{MaxParticipants: 8},
	}
	importer := newTestImporter(st, api)

	_, err := importer.Import(t.Context(), opts)
	require.NoError(err)
	api.guildCountErr = &APIError{
		Operation: "guild member counts", StatusCode: http.StatusForbidden, Code: 50001,
	}
	summary, err := importer.Import(t.Context(), opts)
	require.NoError(err)
	require.Len(summary.CatalogIssues, 1)

	source, err := st.GetSourceByIdentifier(t.Context(), "200")
	require.NoError(err)
	metadata, err := st.ConversationMetadataBatch(source.ID, []string{"300"})
	require.NoError(err)
	assert.JSONEq(
		`{"guild_id":"200","discord_channel_type":0,"member_count":12,"member_count_unknown":true}`,
		metadata["300"].String,
		"an unreadable count keeps the membership an earlier run established for reference, "+
			"but archives that the roster is unresolved",
	)
	messageID := messageIDBySource(t, st, source.ID, "101")
	contentHash := strings.Repeat("cd", 32)
	require.NoError(st.ReplaceMessageDiscordAttachments(messageID, []store.AttachmentRef{{
		StoragePath: contentHash[:2] + "/" + contentHash, ContentHash: contentHash,
		SourceAttachmentID: "discord:401", State: attachmentpolicy.StateStored,
	}}))
	candidates, err := st.ListAttachmentPolicyCandidates(t.Context())
	require.NoError(err)
	require.Len(candidates, 1)
	assert.True(candidates[0].RosterUnresolved,
		"purge must see the unresolved roster rather than trust the stale count")

	// A readable count resolves the roster again and replaces the stale floor.
	api.guildCountErr = nil
	api.guildMembers = 5
	_, err = importer.Import(t.Context(), opts)
	require.NoError(err)
	metadata, err = st.ConversationMetadataBatch(source.ID, []string{"300"})
	require.NoError(err)
	assert.JSONEq(
		`{"guild_id":"200","discord_channel_type":0,"member_count":5}`, metadata["300"].String,
		"a successful lookup clears the marker and lowers the archived floor",
	)
	candidates, err = st.ListAttachmentPolicyCandidates(t.Context())
	require.NoError(err)
	require.Len(candidates, 1)
	assert.False(candidates[0].RosterUnresolved)
	assert.Equal(5, candidates[0].ParticipantCount)
}

// TestImporterArchiveGuildMembershipCoversEveryConversation pins the helper
// sync and the media backfill share: the guild floor is guild-wide, so a
// lookup outcome lands on every conversation of the source — including ones
// this run did not catalog. An unreadable lookup marks each roster unresolved
// and keeps the counts for reference; a readable one reconciles each floor
// against the container's own archived count and clears the marker.
func TestImporterArchiveGuildMembershipCoversEveryConversation(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("discord", "200")
	require.NoError(err)
	archive := func(containerID, metadata string) int64 {
		conversationID, err := st.EnsureConversationWithType(source.ID, containerID, discordConversationType, containerID)
		require.NoError(err)
		require.NoError(st.SetConversationMetadata(conversationID, sql.NullString{String: metadata, Valid: true}))
		return conversationID
	}
	channelID := archive("300", `{"guild_id":"200","discord_channel_type":0,"member_count":40}`)
	threadID := archive("301", `{"guild_id":"200","discord_channel_type":11,"member_count":40,"container_member_count":20}`)
	metadataOf := func(conversationID int64) string {
		metadata, err := st.GetConversationMetadata(conversationID)
		require.NoError(err)
		return metadata.String
	}
	importer := newTestImporter(st, newImporterFakeAPI())

	require.NoError(importer.ArchiveGuildMembership(t.Context(), source.ID, 9, errors.New("members unavailable")))
	assert.JSONEq(`{"guild_id":"200","discord_channel_type":0,"member_count":40,"member_count_unknown":true}`,
		metadataOf(channelID))
	assert.JSONEq(`{"guild_id":"200","discord_channel_type":11,"member_count":40,"container_member_count":20,`+
		`"member_count_unknown":true}`, metadataOf(threadID))

	require.NoError(importer.ArchiveGuildMembership(t.Context(), source.ID, 5, nil))
	assert.JSONEq(`{"guild_id":"200","discord_channel_type":0,"member_count":5}`, metadataOf(channelID))
	assert.JSONEq(`{"guild_id":"200","discord_channel_type":11,"member_count":20,"container_member_count":20}`,
		metadataOf(threadID), "the container's own count outlives a floor that no longer exceeds it")

	// Without a participant limit no lookup is made, and nothing is rewritten.
	require.NoError(importer.ArchiveGuildMembership(t.Context(), source.ID, 0, nil))
	assert.JSONEq(`{"guild_id":"200","discord_channel_type":0,"member_count":5}`, metadataOf(channelID))
}

func TestImporterArchivesGuildParticipantFloorForPreservedContainerMetadata(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("discord", "200")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(
		source.ID, "300", discordConversationType, "Archived thread",
	)
	require.NoError(err)
	archived := `{"guild_id":"200","parent_channel_id":"250","discord_channel_type":11,"thread":{"archived":true}}`
	require.NoError(st.SetConversationMetadata(conversationID, sql.NullString{String: archived, Valid: true}))
	now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
	highWater := importerTestSnowflake(t, now.Add(-time.Hour), 1)
	baseline := NewSyncState()
	baseline.Containers["300"] = ContainerState{
		HighWater: highWater, BackfillUpper: highWater, BackfillBefore: "1", BackfillComplete: true,
	}
	blob, err := baseline.Marshal()
	require.NoError(err)
	runID, err := st.StartSync(source.ID, "discord")
	require.NoError(err)
	require.NoError(st.CompleteSync(runID, blob))
	api := newImporterFakeAPI()
	api.guildMembers = 12

	importer := newTestImporter(st, api)
	importer.now = func() time.Time { return now }
	_, err = importer.Import(t.Context(), ImportOptions{
		GuildID: "200", AttachmentsDir: t.TempDir(),
		MediaPolicy: attachmentpolicy.Policy{MaxParticipants: 8},
	})
	require.NoError(err)
	metadata, err := st.GetConversationMetadata(conversationID)
	require.NoError(err)
	assert.JSONEq(
		`{"guild_id":"200","parent_channel_id":"250","discord_channel_type":11,`+
			`"thread":{"archived":true},"member_count":12}`, metadata.String,
		"a container whose media the floor governs records it without losing archived keys",
	)
}

// TestImporterReconcilesPreservedContainerFloorWhenGuildShrinks pins the
// preserved-container half of the floor contract: a container this run does
// not re-catalog still evaluates media against the guild membership Discord
// answers with today, so a guild that shrank below the limit relaxes its
// exclusions instead of keeping a count nobody can lower. A container-specific
// count the catalog once reported outlives the floor that used to exceed it.
func TestImporterReconcilesPreservedContainerFloorWhenGuildShrinks(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("discord", "200")
	require.NoError(err)
	now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
	highWater := importerTestSnowflake(t, now.Add(-time.Hour), 1)
	baseline := NewSyncState()
	archiveThread := func(containerID, metadata string) int64 {
		conversationID, err := st.EnsureConversationWithType(
			source.ID, containerID, discordConversationType, "Archived thread "+containerID,
		)
		require.NoError(err)
		require.NoError(st.SetConversationMetadata(conversationID, sql.NullString{String: metadata, Valid: true}))
		baseline.Containers[containerID] = ContainerState{
			HighWater: highWater, BackfillUpper: highWater, BackfillBefore: "1", BackfillComplete: true,
		}
		return conversationID
	}
	// A floor of 40 was archived while the guild was large; 300 reported no
	// membership of its own, 301 is a thread the catalog once counted at 20.
	guildOnlyID := archiveThread("300", `{"guild_id":"200","parent_channel_id":"250",`+
		`"discord_channel_type":11,"thread":{"archived":true},"member_count":40}`)
	threadOwnID := archiveThread("301", `{"guild_id":"200","parent_channel_id":"250",`+
		`"discord_channel_type":11,"thread":{"archived":true},"member_count":40,"container_member_count":20}`)
	blob, err := baseline.Marshal()
	require.NoError(err)
	runID, err := st.StartSync(source.ID, "discord")
	require.NoError(err)
	require.NoError(st.CompleteSync(runID, blob))
	skippedMessage := func(conversationID int64, sourceMessageID, attachmentID string) int64 {
		messageID, err := st.UpsertMessage(&store.Message{
			SourceID: source.ID, ConversationID: conversationID,
			SourceMessageID: sourceMessageID, MessageType: "discord",
		})
		require.NoError(err)
		require.NoError(st.ReplaceMessageDiscordAttachments(messageID, []store.AttachmentRef{{
			SourceAttachmentID: "discord:" + attachmentID, Size: 5,
			State: attachmentpolicy.StateSkipped, SkipReason: attachmentpolicy.SkipParticipantThreshold,
		}}))
		return messageID
	}
	guildOnlyMessageID := skippedMessage(guildOnlyID, "101", "401")
	skippedMessage(threadOwnID, "102", "402")
	policy := attachmentpolicy.Policy{MaxParticipants: 8}
	api := newImporterFakeAPI()
	api.guildMembers = 5
	// New media in each container is weighed live against the same membership
	// the reconciled metadata records.
	freshMessage := func(containerID, attachmentID string, sequence uint64) Message {
		message := importerTestMessage(importerTestSnowflake(t, now, sequence), containerID, "attachment")
		message.Attachments = []Attachment{{ID: attachmentID, Filename: "private.bin", Size: 5}}
		return message
	}
	api.messages["300"] = []Message{freshMessage("300", "403", 2)}
	api.messages["301"] = []Message{freshMessage("301", "404", 3)}

	importer := newTestImporter(st, api)
	importer.now = func() time.Time { return now }
	summary, err := importer.Import(t.Context(), ImportOptions{
		GuildID: "200", AttachmentsDir: t.TempDir(), MediaPolicy: policy,
	})
	require.NoError(err)
	assert.Equal(int64(1), summary.MediaSkipped, "only the thread's own count still exceeds the limit")
	attachmentOutcome := func(sourceAttachmentID string) (string, string) {
		var state, reason sql.NullString
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT attachment_state, attachment_skip_reason FROM attachments WHERE source_attachment_id = ?
		`), sourceAttachmentID).Scan(&state, &reason))
		return state.String, reason.String
	}
	state, reason := attachmentOutcome("discord:403")
	assert.Equal(string(attachmentpolicy.StateFailed), state, "the shrunken guild admits new media")
	assert.Equal(string(attachmentpolicy.SkipFetchFailure), reason)
	state, reason = attachmentOutcome("discord:404")
	assert.Equal(string(attachmentpolicy.StateSkipped), state)
	assert.Equal(string(attachmentpolicy.SkipParticipantThreshold), reason,
		"a preserved container's own archived count governs its live media policy")

	metadata, err := st.GetConversationMetadata(guildOnlyID)
	require.NoError(err)
	assert.JSONEq(
		`{"guild_id":"200","parent_channel_id":"250","discord_channel_type":11,`+
			`"thread":{"archived":true},"member_count":5}`, metadata.String,
		"a shrinking guild lowers the archived floor of a preserved container",
	)
	metadata, err = st.GetConversationMetadata(threadOwnID)
	require.NoError(err)
	assert.JSONEq(
		`{"guild_id":"200","parent_channel_id":"250","discord_channel_type":11,`+
			`"thread":{"archived":true},"member_count":20,"container_member_count":20}`, metadata.String,
		"the container's own membership outlives a floor that no longer exceeds it",
	)
	retryable, err := st.ListDiscordRetryableAttachmentMessages(t.Context(), source.ID, policy)
	require.NoError(err)
	retryableIDs := make([]int64, 0, len(retryable))
	for _, item := range retryable {
		retryableIDs = append(retryableIDs, item.MessageID)
		assert.Equal("300", item.ChatID, "only the container the guild floor alone governed becomes retryable")
		assert.Equal(5, item.ParticipantCount)
	}
	assert.Contains(retryableIDs, guildOnlyMessageID,
		"the exclusion the earlier floor produced is retryable once the guild shrinks")
}

func TestImporterUsesObservedParticipantCountForMediaPolicy(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	message := importerTestMessage("101", "300", "attachment")
	message.Mentions = []User{{ID: "mentioned", Username: "Mentioned User"}}
	message.Attachments = []Attachment{{ID: "401", Filename: "private.bin", Size: 5}}
	api.messages["300"] = []Message{message}

	summary, err := newTestImporter(st, api).Import(t.Context(), ImportOptions{
		GuildID: "200", AttachmentsDir: t.TempDir(),
		MediaPolicy: attachmentpolicy.Policy{MaxParticipants: 1},
	})
	require.NoError(err)
	assert.Equal(int64(1), summary.MediaSkipped)
	assert.Zero(summary.MediaPending)
	var state, reason string
	require.NoError(st.DB().QueryRowContext(t.Context(), `
		SELECT attachment_state, attachment_skip_reason FROM attachments
	`).Scan(&state, &reason))
	assert.Equal(string(attachmentpolicy.StateSkipped), state)
	assert.Equal(string(attachmentpolicy.SkipParticipantThreshold), reason)
}

func TestImporterResumesFromNewestCheckpointMergedOverSuccessfulBaseline(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("discord", "200")
	require.NoError(err)

	baseline := NewSyncState()
	baseline.Containers["300"] = ContainerState{HighWater: "105", BackfillUpper: "105", BackfillBefore: "103"}
	baselineBlob, err := baseline.Marshal()
	require.NoError(err)
	baselineRun, err := st.StartSync(source.ID, "discord")
	require.NoError(err)
	require.NoError(st.CompleteSync(baselineRun, baselineBlob))

	checkpoint := NewSyncState()
	checkpoint.Containers["300"] = ContainerState{HighWater: "107", BackfillUpper: "105", BackfillBefore: "101"}
	checkpointBlob, err := checkpoint.Marshal()
	require.NoError(err)
	failedRun, err := st.StartSync(source.ID, "discord")
	require.NoError(err)
	require.NoError(st.UpdateSyncCheckpoint(failedRun, &store.Checkpoint{PageToken: checkpointBlob}))
	require.NoError(st.FailSync(failedRun, "synthetic crash"))

	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	for id := 99; id <= 108; id++ {
		api.messages["300"] = append(api.messages["300"], importerTestMessage(strconv.Itoa(id), "300", "message"))
	}
	_, err = newTestImporter(st, api).Import(t.Context(), ImportOptions{GuildID: "200", AttachmentsDir: t.TempDir()})
	require.NoError(err)
	queries := api.channelQueries("300")
	require.NotEmpty(queries)
	assert.Equal("101", queries[0].Before, "newer failed checkpoint supplies the opaque backfill cursor")
	assert.NotEqual("106", queries[0].Before, "resume does not repin the channel head")

	completed, err := st.GetLastSuccessfulSync(source.ID)
	require.NoError(err)
	state, err := LoadSyncState(completed.CursorAfter.String)
	require.NoError(err)
	assert.Equal("108", state.Containers["300"].HighWater)
	assert.True(state.Containers["300"].BackfillComplete)
}

func TestImporterCheckpointsInheritedRetryBeforeGuildDiscovery(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("discord", "200")
	require.NoError(err)
	baseline := NewSyncState()
	baseline.Containers["300"] = ContainerState{
		HighWater: "100", BackfillUpper: "100", BackfillBefore: "1", BackfillComplete: true,
	}
	baselineBlob, err := baseline.Marshal()
	require.NoError(err)
	completedID, err := st.StartSync(source.ID, "discord")
	require.NoError(err)
	require.NoError(st.CompleteSync(completedID, baselineBlob))
	checkpoint := NewSyncState()
	checkpoint.Containers["300"] = ContainerState{
		HighWater: "100", BackfillUpper: "100", BackfillBefore: "1", BackfillComplete: true,
		RetryRequired: true, RepairLower: "50",
	}
	checkpointBlob, err := checkpoint.Marshal()
	require.NoError(err)
	failedID, err := st.StartSync(source.ID, "discord")
	require.NoError(err)
	require.NoError(st.UpdateSyncCheckpoint(failedID, &store.Checkpoint{PageToken: checkpointBlob}))
	require.NoError(st.FailSync(failedID, "synthetic interrupted repair"))

	api := newImporterFakeAPI()
	api.catalogErr = errors.New("synthetic discovery failure")
	var observed *SyncState
	var observeErr error
	api.guildHook = func() {
		latest, err := st.GetLatestCheckpointedSync(source.ID)
		if err != nil {
			observeErr = err
			return
		}
		observed, observeErr = LoadSyncState(latest.CursorBefore.String)
	}
	_, err = newTestImporter(st, api).Import(t.Context(), ImportOptions{GuildID: "200"})
	require.ErrorContains(err, "synthetic discovery failure")
	require.NoError(observeErr, "the new running sync must inherit its predecessor before discovery")
	require.NotNil(observed)
	assert.True(observed.Containers["300"].RetryRequired)
	assert.Equal("50", observed.Containers["300"].RepairLower)
}

func TestImporterInitialStateResumesOnlyCompatibleRunShape(t *testing.T) {
	tests := []struct {
		name            string
		checkpointFull  bool
		checkpointLower string
		requestedFull   bool
		requestedLower  string
		wantCheckpoint  bool
	}{
		{name: "matching incremental", wantCheckpoint: true},
		{name: "matching full", checkpointFull: true, requestedFull: true, wantCheckpoint: true},
		{name: "full checkpoint ignored by incremental", checkpointFull: true},
		{name: "incremental checkpoint ignored by full", requestedFull: true},
		{name: "changed exact lower bound", checkpointLower: "42", requestedLower: "43"},
		{name: "matching exact lower bound", checkpointLower: "42", requestedLower: "42", wantCheckpoint: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewSQLiteTestStore(t)
			source, err := st.GetOrCreateSource("discord", "200")
			require.NoError(err)
			baseline := NewSyncState()
			baseline.Containers["300"] = ContainerState{
				HighWater: "900", BackfillBefore: "800", BackfillUpper: "900", BackfillComplete: true,
			}
			baselineBlob, err := baseline.Marshal()
			require.NoError(err)
			completedID, err := st.StartSync(source.ID, "discord")
			require.NoError(err)
			require.NoError(st.CompleteSync(completedID, baselineBlob))

			checkpoint := NewSyncState()
			checkpoint.Full = tt.checkpointFull
			checkpoint.LowerBound = tt.checkpointLower
			checkpoint.Containers["300"] = ContainerState{
				HighWater: "700", BackfillBefore: "600", BackfillUpper: "700",
			}
			checkpointBlob, err := checkpoint.Marshal()
			require.NoError(err)
			failedID, err := st.StartSync(source.ID, "discord")
			require.NoError(err)
			require.NoError(st.UpdateSyncCheckpoint(failedID, &store.Checkpoint{PageToken: checkpointBlob}))
			require.NoError(st.FailSync(failedID, "interrupted"))

			state, hadBaseline, err := newTestImporter(st, newImporterFakeAPI()).initialState(t.Context(),
				source.ID, tt.requestedFull, tt.requestedLower,
			)
			require.NoError(err)
			assert.Equal(tt.requestedFull, state.Full)
			assert.Equal(tt.requestedLower, state.LowerBound)
			if tt.wantCheckpoint {
				assert.Equal("600", state.Containers["300"].BackfillBefore)
			} else if tt.requestedFull {
				assert.Empty(state.Containers)
			} else {
				assert.Equal("800", state.Containers["300"].BackfillBefore)
			}
			assert.Equal(!tt.requestedFull, hadBaseline)
		})
	}
}

func TestImporterFailureCheckpointsDurablePagesAndResumeDoesNotReplayThem(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	for id := 101; id <= 105; id++ {
		api.messages["300"] = append(api.messages["300"], importerTestMessage(strconv.Itoa(id), "300", "message"))
	}
	api.messages["300"][4].MessageReference = &MessageReference{MessageID: "101", ChannelID: "300"}
	api.failBefore["300"] = map[string]error{"104": errors.New("page transport failed")}

	_, err := newTestImporter(st, api).Import(t.Context(), ImportOptions{GuildID: "200", AttachmentsDir: t.TempDir()})
	require.Error(err)
	source, err := st.GetSourceByIdentifier(t.Context(), "200")
	require.NoError(err)
	failed, err := st.GetLatestCheckpointedSync(source.ID)
	require.NoError(err)
	checkpoint, err := LoadSyncState(failed.CursorBefore.String)
	require.NoError(err)
	assert.Equal("104", checkpoint.Containers["300"].BackfillBefore)
	assert.Equal(int64(2), failed.MessagesProcessed)

	firstCallCount := len(api.channelQueries("300"))
	_, err = newTestImporter(st, api).Import(t.Context(), ImportOptions{GuildID: "200", AttachmentsDir: t.TempDir()})
	require.NoError(err)
	resumed := api.channelQueries("300")[firstCallCount:]
	require.NotEmpty(resumed)
	assert.Equal("104", resumed[0].Before)
	for _, query := range resumed {
		assert.NotEqual("106", query.Before, "the already checkpointed first page is not replayed")
	}

	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_id = ?`), source.ID).Scan(&count))
	assert.Equal(5, count, "replayed or resumed pages remain idempotent")
	var replyTo string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT parent.source_message_id
		FROM messages child JOIN messages parent ON parent.id = child.reply_to_message_id
		WHERE child.source_id = ? AND child.source_message_id = '105'`), source.ID).Scan(&replyTo))
	assert.Equal("101", replyTo, "deferred reply survives a crash between child and parent pages")
}

// failMessageInsert makes the database reject inserting one Discord message,
// so a page fails partway through its writes. The returned func removes it.
func failMessageInsert(t *testing.T, st *store.Store, sourceMessageID string) func() {
	t.Helper()
	db := st.DB()
	statements := []string{`CREATE TRIGGER fail_message_insert BEFORE INSERT ON messages
		WHEN NEW.source_message_id = '` + sourceMessageID + `'
		BEGIN SELECT RAISE(ABORT, 'synthetic message insert failure'); END`}
	drop := []string{`DROP TRIGGER fail_message_insert`}
	if st.IsPostgreSQL() {
		statements = []string{
			`CREATE FUNCTION fail_message_insert() RETURNS trigger LANGUAGE plpgsql AS $$
			BEGIN
				IF NEW.source_message_id = '` + sourceMessageID + `' THEN
					RAISE EXCEPTION 'synthetic message insert failure';
				END IF;
				RETURN NEW;
			END $$`,
			`CREATE TRIGGER fail_message_insert BEFORE INSERT ON messages
			FOR EACH ROW EXECUTE FUNCTION fail_message_insert()`,
		}
		drop = []string{`DROP TRIGGER fail_message_insert ON messages`, `DROP FUNCTION fail_message_insert()`}
	}
	for _, statement := range statements {
		_, err := db.ExecContext(t.Context(), statement)
		require.NoError(t, err)
	}
	return func() {
		for _, statement := range drop {
			_, err := db.ExecContext(t.Context(), statement)
			require.NoError(t, err)
		}
	}
}

func TestImporterPageFailureWritesNoneOfThePageAndResumes(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	for id := 101; id <= 105; id++ {
		api.messages["300"] = append(api.messages["300"], importerTestMessage(strconv.Itoa(id), "300", "message"))
	}
	// Pages run newest first: [105 104], [103 102], [101]. Message 103 is
	// written before 102 fails, and carries every per-message write.
	api.messages["300"][2].Reactions = []Reaction{{Me: true, Emoji: Emoji{Name: "👍"}}}
	api.messages["300"][2].Attachments = []Attachment{{ID: "401", Filename: "page.bin", Size: 1}}
	api.messages["300"][2].MessageReference = &MessageReference{MessageID: "101", ChannelID: "300"}
	api.messages["300"][2].EditedTimestamp = &api.messages["300"][2].Timestamp
	api.messages["300"][4].MessageReference = &MessageReference{MessageID: "101", ChannelID: "300"}
	restore := failMessageInsert(t, st, "102")

	_, err := newTestImporter(st, api).Import(t.Context(), ImportOptions{GuildID: "200"})
	require.ErrorContains(err, "persist Discord message 102")
	source, err := st.GetSourceByIdentifier(t.Context(), "200")
	require.NoError(err)
	failed, err := st.GetLatestCheckpointedSync(source.ID)
	require.NoError(err)
	checkpoint, err := LoadSyncState(failed.CursorBefore.String)
	require.NoError(err)
	assert.Equal("104", checkpoint.Containers["300"].BackfillBefore)
	assert.Equal(int64(2), failed.MessagesProcessed)

	countRows := func(query string) int {
		t.Helper()
		var count int
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(query), source.ID).Scan(&count))
		return count
	}
	assert.Equal(2, countRows(`SELECT COUNT(*) FROM messages WHERE source_id = ?`))
	assert.Zero(countRows(`SELECT COUNT(*) FROM messages WHERE source_id = ? AND source_message_id = '103'`))
	assert.Zero(countRows(`SELECT COUNT(*) FROM reactions r JOIN messages m ON m.id = r.message_id WHERE m.source_id = ?`))
	assert.Zero(countRows(`SELECT COUNT(*) FROM attachments a JOIN messages m ON m.id = a.message_id WHERE m.source_id = ?`))
	assert.Zero(countRows(`SELECT COUNT(*) FROM conversation_participants cp
		JOIN conversations c ON c.id = cp.conversation_id
		JOIN participant_identifiers pi ON pi.participant_id = cp.participant_id
		WHERE c.source_id = ? AND pi.identifier_value = 'user-103'`))

	restore()
	summary, err := newTestImporter(st, api).Import(t.Context(), ImportOptions{GuildID: "200"})
	require.NoError(err)
	assert.Equal(int64(3), summary.MessagesAdded)
	assert.Equal(int64(1), summary.MediaPending)
	assert.Equal(5, countRows(`SELECT COUNT(*) FROM messages WHERE source_id = ?`))
	assert.Equal(1, countRows(`SELECT COUNT(*) FROM reactions r JOIN messages m ON m.id = r.message_id WHERE m.source_id = ?`))
	assert.Equal(1, countRows(`SELECT COUNT(*) FROM attachments a JOIN messages m ON m.id = a.message_id WHERE m.source_id = ?`))
	assert.Equal(1, countRows(`SELECT COUNT(*) FROM messages WHERE source_id = ? AND source_message_id = '103' AND is_edited`))
	assert.Equal(5, countRows(`SELECT COUNT(*) FROM conversation_participants cp
		JOIN conversations c ON c.id = cp.conversation_id WHERE c.source_id = ?`))
	assert.Equal(2, countRows(`SELECT COUNT(*) FROM messages child
		JOIN messages parent ON parent.id = child.reply_to_message_id
		WHERE child.source_id = ? AND parent.source_message_id = '101'`))
}

func TestImporterBotReactions(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	ctx := t.Context()
	api := newImporterFakeAPI(importerTestChannel("300", "general"), importerTestChannel("301", "updates"))
	const raw = `{"id":"101","channel_id":"300","author":{"id":"800","username":"example"},
		"timestamp":"2026-07-19T12:00:00Z","future":true,"reactions":[
		{"count":3,"me":true,"emoji":{"name":"👍"}},
		{"count":5,"me":false,"emoji":{"name":"🎉"}},
		{"count":1,"me_burst":true,"emoji":{"name":"🔥"}},
		{"count":2,"me":true,"emoji":{"name":"party","id":"401"}},
		{"count":1,"me":true,"emoji":{"name":"party","id":"402"}}]}`
	var message Message
	require.NoError(json.Unmarshal([]byte(raw), &message))
	api.messages["300"] = []Message{message}
	authored := importerTestMessage("102", "301", "status")
	authored.Author = api.me
	api.messages["301"] = []Message{authored}
	summary, err := newTestImporter(st, api).Import(ctx, ImportOptions{GuildID: "200"})
	require.NoError(err)
	assert.Equal(1, api.meCalls)
	bot, _, err := st.ParticipantByIdentifierContext(ctx, discordUserIdentifier, api.me.ID)
	require.NoError(err)
	require.NotZero(bot)
	var sender int64
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT sender_id FROM messages WHERE source_message_id = '102'`).Scan(&sender))
	assert.Equal(sender, bot)
	var memberships int
	require.NoError(st.DB().QueryRowContext(ctx, `SELECT COUNT(*) FROM conversation_participants WHERE participant_id = ?`, bot).Scan(&memberships))
	assert.Equal(1, memberships, "only the channel where the bot wrote a message")

	id := messageIDBySource(t, st, summary.SourceID, message.ID)
	rows, err := st.DB().QueryContext(ctx, `SELECT message_id, participant_id, reaction_type, reaction_value, created_at FROM reactions`)
	require.NoError(err)
	defer rows.Close()
	var values []string
	for rows.Next() {
		var messageID, participantID int64
		var kind, value string
		var created sql.NullTime
		require.NoError(rows.Scan(&messageID, &participantID, &kind, &value, &created))
		assert.Equal(id, messageID)
		assert.Equal(bot, participantID)
		assert.Equal("emoji", kind)
		assert.False(created.Valid)
		values = append(values, value)
	}
	require.NoError(rows.Err())
	assert.ElementsMatch([]string{"👍", "party:401", "party:402"}, values)
	assert.Equal(raw, string(mustRaw(t, st, id)))
	metadata, err := st.GetMessageMetadataContext(ctx, id)
	require.NoError(err)
	assert.JSONEq(`{"discord_message_type":0,"author_kind":"user","author_display_name":"example",
		"reaction_summaries":[{"emoji":"👍","count":3},{"emoji":"🎉","count":5},{"emoji":"🔥","count":1},
		{"emoji":"party","emoji_id":"401","animated":false,"count":2},
		{"emoji":"party","emoji_id":"402","animated":false,"count":1}]}`, metadata.String)
}

func TestImporterBotReactionsReconcileAcrossCredentials(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	ctx := t.Context()
	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	imp := newTestImporter(st, api)
	now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
	imp.now = func() time.Time { return now }
	first := importerTestMessage(importerTestSnowflake(t, now.Add(-time.Hour), 1), "300", "shared")
	second := importerTestMessage(importerTestSnowflake(t, now.Add(-time.Hour), 2), "300", "removed")
	api.messages["300"] = []Message{first, second}
	thumb := Reaction{Count: 2, Me: true, Emoji: Emoji{Name: "👍"}}
	api.messages["300"][0].Reactions = []Reaction{thumb, thumb} // Duplicates must not cause repeated updates.
	api.messages["300"][1].Reactions = []Reaction{thumb}
	syncAs := func(user User) *ImportSummary {
		t.Helper()
		api.me = user
		summary, err := imp.Import(ctx, ImportOptions{GuildID: "200", EditRescanWindow: 7 * 24 * time.Hour})
		require.NoError(err)
		return summary
	}
	botA, botB := api.me, User{ID: "701", Bot: true}
	sourceID := syncAs(botA).SourceID
	// Simulate an older archive with the raw payloads but no reaction rows.
	for _, message := range api.messages["300"] {
		require.NoError(st.ReplaceReactionsContext(ctx, messageIDBySource(t, st, sourceID, message.ID), nil))
	}
	_, err := imp.RepairSource(ctx, sourceID, nil)
	require.NoError(err)
	var count int
	require.NoError(st.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM reactions").Scan(&count))
	assert.Zero(count)
	assert.Equal(int64(2), syncAs(botA).MessagesUpdated, "backfill identical payloads")
	assert.Zero(syncAs(botA).MessagesProcessed)
	other, err := st.EnsureParticipantByIdentifierContext(ctx, discordUserIdentifier, "702", "")
	require.NoError(err)
	require.NoError(st.UpsertReaction(ctx, messageIDBySource(t, st, sourceID, second.ID), other, "emoji", "🎉", now))
	values := func(userID string) map[string][]string {
		t.Helper()
		id, _, err := st.ParticipantByIdentifierContext(ctx, discordUserIdentifier, userID)
		require.NoError(err)
		require.NotZero(id)
		got, err := st.ParticipantReactionValuesContext(ctx, sourceID, id, []string{first.ID, second.ID})
		require.NoError(err)
		return got
	}
	// Both bots see identical JSON on the first message. Only A reacted to the second.
	api.messages["300"][1].Reactions[0].Me = false
	assert.Equal(int64(2), syncAs(botB).MessagesUpdated)
	assert.Equal(map[string][]string{first.ID: {"👍"}, second.ID: {"👍"}}, values(botA.ID))
	assert.Equal(map[string][]string{first.ID: {"👍"}}, values(botB.ID))
	// A has removed its second reaction. Its view now matches B's archived JSON.
	assert.Equal(int64(1), syncAs(botA).MessagesUpdated)
	assert.Equal(map[string][]string{first.ID: {"👍"}}, values(botA.ID))
	assert.Equal(map[string][]string{first.ID: {"👍"}}, values(botB.ID))
	assert.Equal(map[string][]string{second.ID: {"🎉"}}, values("702"))
	assert.Zero(syncAs(botA).MessagesProcessed)
}

func TestImporterBotReactionsRemoval(t *testing.T) {
	for _, tc := range []struct{ name, field string }{{"omitted", ""}, {"empty", `,"reactions":[]`}} {
		t.Run(tc.name, func(t *testing.T) {
			assert, require := assert.New(t), require.New(t)
			st := testutil.NewSQLiteTestStore(t)
			api := newImporterFakeAPI(importerTestChannel("300", "general"))
			imp := newTestImporter(st, api)
			now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
			imp.now = func() time.Time { return now }
			id := importerTestSnowflake(t, now.Add(-time.Hour), 1)
			syncWith := func(field string, want int) {
				t.Helper()
				var message Message
				raw := fmt.Sprintf(`{"id":"%s","channel_id":"300","author":{"id":"800"},
					"timestamp":"2026-07-19T11:00:00Z"%s}`, id, field)
				require.NoError(json.Unmarshal([]byte(raw), &message))
				api.messages["300"] = []Message{message}
				_, err := imp.Import(t.Context(), ImportOptions{GuildID: "200", EditRescanWindow: 7 * 24 * time.Hour})
				require.NoError(err)
				var count int
				require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM reactions").Scan(&count))
				assert.Equal(want, count)
			}
			syncWith(tc.field, 0)
			bot, _, err := st.ParticipantByIdentifierContext(t.Context(), discordUserIdentifier, api.me.ID)
			require.NoError(err)
			assert.Zero(bot, "a bot that has never reacted needs no participant")
			syncWith(`,"reactions":[{"count":1,"me":true,"emoji":{"name":"👍"}}]`, 1)
			syncWith(tc.field, 0)
		})
	}
}

func TestImporterBotReactionsFullResyncReadsOncePerPage(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	authored := importerTestMessage("501", "300", "status")
	authored.Author = api.me // The bot has a participant but no reactions.
	api.messages["300"] = []Message{authored, importerTestMessage("502", "300", "reply")}
	imp := newTestImporter(st, api)
	_, err := imp.Import(t.Context(), ImportOptions{GuildID: "200"})
	require.NoError(t, err)

	previous := slog.Default()
	var logs bytes.Buffer
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	store.ConfigureSQLLogging(store.SQLLogOptions{FullTrace: true})
	t.Cleanup(func() {
		store.ConfigureSQLLogging(store.SQLLogOptions{})
		slog.SetDefault(previous)
	})
	summary, err := imp.Import(t.Context(), ImportOptions{GuildID: "200", Full: true})
	require.NoError(t, err)
	assert.Equal(t, int64(2), summary.MessagesUpdated)
	assert.Equal(t, 2, strings.Count(logs.String(), "JOIN reactions r ON r.message_id = m.id"),
		"one page each for backfill and reconciliation")
	assert.Zero(t, strings.Count(logs.String(), "FROM reactions WHERE message_id = ?"))
}

func TestImporterBotReactionsDuplicateIDClearsEarlierReaction(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("discord", "200")
	require.NoError(err)
	room, err := st.EnsureConversationWithType(source.ID, "300", "channel", "general")
	require.NoError(err)
	imp := newTestImporter(st, newImporterFakeAPI())
	imp.botID = "700"
	cleared := importerTestMessage("101", "300", "example")
	reacted := cleared
	reacted.Reactions = []Reaction{{Me: true, Emoji: Emoji{Name: "👍"}}}
	summary := &ImportSummary{processedMessageIDs: map[string]struct{}{}}
	require.NoError(imp.persistPage(t.Context(), source.ID, room, []Message{reacted, cleared}, summary, nil))
	assert.Equal(int64(1), summary.MessagesAdded)
	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM reactions").Scan(&count))
	assert.Zero(count)
}

func TestImporterBotReactionsRequireIdentity(t *testing.T) {
	assert, require := assert.New(t), require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	message := importerTestMessage("101", "300", "example")
	message.Reactions = []Reaction{{Me: true, Emoji: Emoji{Name: "👍"}}}
	api.messages["300"] = []Message{message}
	imp := newTestImporter(st, api)
	opts := ImportOptions{GuildID: "200", Full: true}
	_, err := imp.Import(t.Context(), opts)
	require.NoError(err)
	api.messages["300"][0].Reactions = []Reaction{{Me: true, Emoji: Emoji{Name: "🎉"}}}
	queries := api.channelQueries("300")
	for _, user := range []User{{}, {Bot: true}, {ID: "700"}, {Bot: true, ID: "0"}, {Bot: true, ID: "invalid"}} {
		api.me = user
		_, err := imp.Import(t.Context(), opts)
		require.ErrorContains(err, "identify Discord bot")
	}
	for _, failure := range []error{errors.New("identity unavailable"), context.Canceled} {
		api.meErr = failure
		_, err := imp.Import(t.Context(), opts)
		require.ErrorIs(err, failure)
	}
	assert.Equal(queries, api.channelQueries("300"), "failed identity checks must stop before fetching messages")
	var value string
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT GROUP_CONCAT(reaction_value) FROM reactions`).Scan(&value))
	assert.Equal("👍", value)
}

func TestImporterRepeatedIDsRefreshContentRawMetadataRecipientsAndAttachments(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	first := importerTestMessage("101", "300", "original")
	first.Mentions = []User{{ID: "old-mention", Username: "Old Mention"}}
	first.Attachments = []Attachment{{ID: "old-attachment", Filename: "old.txt", Size: 1}}
	api.messages["300"] = []Message{first}
	importer := newTestImporter(st, api)

	firstSummary, err := importer.Import(t.Context(), ImportOptions{GuildID: "200"})
	require.NoError(err)
	assert.Equal(int64(1), firstSummary.MessagesAdded)

	editedAt := time.Now().UTC()
	edited := importerTestMessage("101", "300", "edited")
	edited.EditedTimestamp = &editedAt
	edited.Mentions = []User{{ID: "new-mention", Username: "New Mention"}}
	edited.Attachments = []Attachment{{ID: "new-attachment", Filename: "new.txt", Size: 2}}
	edited.Reactions = []Reaction{{Count: 3, Emoji: Emoji{Name: "thumbsup"}}}
	edited.Raw = []byte(`{"id":"101","channel_id":"300","content":"edited","future":"retained"}`)
	api.messages["300"] = []Message{edited}

	secondSummary, err := importer.Import(t.Context(), ImportOptions{GuildID: "200", Full: true})
	require.NoError(err)
	assert.Equal(int64(0), secondSummary.MessagesAdded)
	assert.Equal(int64(1), secondSummary.MessagesUpdated)
	source, err := st.GetSourceByIdentifier(t.Context(), "200")
	require.NoError(err)

	var count, editedFlag, oldMention, newMention, oldAttachment, newAttachment int
	var body, metadata string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*), MAX(CASE WHEN is_edited THEN 1 ELSE 0 END)
		FROM messages WHERE source_id = ? AND source_message_id = '101'`), source.ID).Scan(&count, &editedFlag))
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT mb.body_text, m.metadata FROM messages m JOIN message_bodies mb ON mb.message_id = m.id
		WHERE m.source_id = ? AND m.source_message_id = '101'`), source.ID).Scan(&body, &metadata))
	for _, check := range []struct {
		participant string
		count       *int
	}{{"old-mention", &oldMention}, {"new-mention", &newMention}} {
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT COUNT(*) FROM message_recipients mr
			JOIN messages m ON m.id = mr.message_id
			JOIN participant_identifiers pi ON pi.participant_id = mr.participant_id
			WHERE m.source_id = ? AND m.source_message_id = '101'
			  AND mr.recipient_type = 'mention' AND pi.identifier_value = ?`), source.ID, check.participant).Scan(check.count))
	}
	for _, check := range []struct {
		attachment string
		count      *int
	}{{"discord:old-attachment", &oldAttachment}, {"discord:new-attachment", &newAttachment}} {
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
			SELECT COUNT(*) FROM attachments a JOIN messages m ON m.id = a.message_id
			WHERE m.source_id = ? AND m.source_message_id = '101' AND a.source_attachment_id = ?`), source.ID, check.attachment).Scan(check.count))
	}
	assert.Equal(1, count)
	assert.Equal(1, editedFlag)
	assert.Equal("edited", body)
	assert.Contains(metadata, `"count":3`)
	assert.Equal(0, oldMention)
	assert.Equal(1, newMention)
	assert.Equal(0, oldAttachment)
	assert.Equal(1, newAttachment)
	raw, err := st.GetMessageRaw(messageIDBySource(t, st, source.ID, "101"))
	require.NoError(err)
	assert.JSONEq(`{"id":"101","channel_id":"300","content":"edited","future":"retained"}`, string(raw))
}

func TestImporterCountsEachAttachmentOnceAcrossHistoryAndRepair(t *testing.T) {
	for _, withArchiver := range []bool{false, true} {
		t.Run(strconv.FormatBool(withArchiver), func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewSQLiteTestStore(t)
			now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
			messageID := importerTestSnowflake(t, now.Add(-time.Hour), 1)
			message := importerTestMessage(messageID, "300", "recent attachment")
			message.Attachments = []Attachment{{ID: "401", Filename: "pending.bin", Size: 42}}
			api := newImporterFakeAPI(importerTestChannel("300", "general"))
			api.messages["300"] = []Message{message}
			importer := newTestImporter(st, api)
			importer.now = func() time.Time { return now }
			opts := ImportOptions{GuildID: "200", EditRescanWindow: 7 * 24 * time.Hour}
			if withArchiver {
				opts.AttachmentsDir = t.TempDir()
			}

			summary, err := importer.Import(t.Context(), opts)
			require.NoError(err)
			assert.Equal(int64(1), summary.MediaPending)
			assert.Zero(summary.MediaDownloaded)
		})
	}
}

func TestImporterRepeatedPayloadRefreshesMetadataAndCountsOnlyNewAttachments(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("discord", "200")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "300", "channel", "general")
	require.NoError(err)
	importer := newTestImporter(st, newImporterFakeAPI())
	summary := &ImportSummary{processedMessageIDs: map[string]struct{}{}}
	message := importerTestMessage("501", "300", "attachments")
	message.Attachments = []Attachment{{ID: "401", Filename: "old.bin", Size: 1}}
	require.NoError(importer.persistPage(t.Context(), source.ID, conversationID, []Message{message}, summary, nil))

	message.Attachments = []Attachment{
		{ID: "401", Filename: "renamed.bin", Size: 2},
		{ID: "402", Filename: "new.bin", Size: 3},
	}
	require.NoError(importer.persistPage(t.Context(), source.ID, conversationID, []Message{message}, summary, nil))
	messageID := messageIDBySource(t, st, source.ID, "501")
	refs, err := st.MessageDiscordAttachments(messageID)
	require.NoError(err)
	require.Len(refs, 2)
	assert.Equal("renamed.bin", refs["discord:401"].Filename)
	assert.Equal("new.bin", refs["discord:402"].Filename)
	assert.Equal(int64(2), summary.MediaPending)
}

func messageIDBySource(t *testing.T, st *store.Store, sourceID int64, sourceMessageID string) int64 {
	t.Helper()
	var messageID int64
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT id FROM messages WHERE source_id = ? AND source_message_id = ?
	`), sourceID, sourceMessageID).Scan(&messageID))
	return messageID
}

func TestImporterAfterUsesExactSnowflakeLowerBoundAndFullStartsFresh(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("discord", "200")
	require.NoError(err)
	old := NewSyncState()
	old.Containers["300"] = ContainerState{HighWater: "999999999999999999", BackfillComplete: true}
	blob, err := old.Marshal()
	require.NoError(err)
	runID, err := st.StartSync(source.ID, "discord")
	require.NoError(err)
	require.NoError(st.CompleteSync(runID, blob))

	after := time.Date(2026, 7, 1, 0, 0, 0, 0, time.UTC)
	lowerString, err := SnowflakeFromTimestamp(after)
	require.NoError(err)
	lower, err := ParseSnowflake(lowerString)
	require.NoError(err)
	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	api.messages["300"] = []Message{
		importerTestMessage(strconv.FormatUint(lower-1, 10), "300", "before bound"),
		importerTestMessage(lowerString, "300", "at bound"),
		importerTestMessage(strconv.FormatUint(lower+1, 10), "300", "after bound"),
		importerTestMessage(strconv.FormatUint(lower+2, 10), "300", "after bound 2"),
	}

	_, err = newTestImporter(st, api).Import(t.Context(), ImportOptions{
		GuildID: "200", Full: true, After: after, AttachmentsDir: t.TempDir(),
	})
	require.NoError(err)
	queries := api.channelQueries("300")
	require.NotEmpty(queries)
	assert.Empty(queries[0].After, "full import ignores the completed high-water cursor")
	var ids []string
	rows, err := st.DB().QueryContext(t.Context(), st.Rebind(`SELECT source_message_id FROM messages WHERE source_id = ? ORDER BY source_message_id`), source.ID)
	require.NoError(err)
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id string
		require.NoError(rows.Scan(&id))
		ids = append(ids, id)
	}
	require.NoError(rows.Err())
	assert.Equal([]string{strconv.FormatUint(lower+1, 10), strconv.FormatUint(lower+2, 10)}, ids)
}

func TestImporterMalformedStateFailsRunWithoutCallingDiscord(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("discord", "200")
	require.NoError(err)
	runID, err := st.StartSync(source.ID, "discord")
	require.NoError(err)
	require.NoError(st.CompleteSync(runID, `{"version":1,"containers":{"300":{"high_water":"bad"}}}`))
	api := newImporterFakeAPI(importerTestChannel("300", "general"))

	_, err = newTestImporter(st, api).Import(t.Context(), ImportOptions{GuildID: "200", AttachmentsDir: t.TempDir()})
	require.Error(err)
	assert.Contains(err.Error(), "load last successful Discord sync state")
	assert.Empty(api.channelQueries("300"))
	latest, err := st.GetLatestSync(source.ID)
	require.NoError(err)
	assert.Equal(runID, latest.ID, "state-load failure must not supersede malformed progress")
	assert.Equal(store.SyncStatusCompleted, latest.Status)
}

func TestImporterFullIgnoresMalformedLatestCheckpointButIncrementalDoesNotSupersedeIt(t *testing.T) {
	for _, full := range []bool{false, true} {
		t.Run(strconv.FormatBool(full), func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewSQLiteTestStore(t)
			source, err := st.GetOrCreateSource("discord", "200")
			require.NoError(err)
			baseline, err := NewSyncState().Marshal()
			require.NoError(err)
			completedID, err := st.StartSync(source.ID, "discord")
			require.NoError(err)
			require.NoError(st.CompleteSync(completedID, baseline))
			malformedID, err := st.StartSync(source.ID, "discord")
			require.NoError(err)
			require.NoError(st.UpdateSyncCheckpoint(malformedID, &store.Checkpoint{
				PageToken: `{"version":1,"containers":{"300":{"high_water":"bad"}}}`,
			}))
			require.NoError(st.FailSync(malformedID, "interrupted"))
			api := newImporterFakeAPI(importerTestChannel("300", "general"))
			api.messages["300"] = []Message{importerTestMessage("501", "300", "history")}

			_, err = newTestImporter(st, api).Import(t.Context(), ImportOptions{GuildID: "200", Full: full})
			latest, latestErr := st.GetLatestSync(source.ID)
			require.NoError(latestErr)
			if full {
				require.NoError(err)
				assert.Equal(store.SyncStatusCompleted, latest.Status)
				assert.Greater(latest.ID, malformedID)
				assert.NotEmpty(api.channelQueries("300"))
			} else {
				require.ErrorContains(err, "load latest Discord checkpoint")
				assert.Equal(malformedID, latest.ID)
				assert.Equal(store.SyncStatusFailed, latest.Status)
				assert.Empty(api.channelQueries("300"))
			}
		})
	}
}

func TestImporterCatalogFailurePreservesSafeCheckpointAndFailsRun(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("discord", "200")
	require.NoError(err)
	baseline := NewSyncState()
	baseline.ThreadCatalog["300"] = ThreadCatalogState{
		PublicArchiveWatermark: "2026-07-01T00:00:00Z",
	}
	blob, err := baseline.Marshal()
	require.NoError(err)
	runID, err := st.StartSync(source.ID, "discord")
	require.NoError(err)
	require.NoError(st.CompleteSync(runID, blob))
	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	api.catalogErr = errors.New("catalog unavailable")

	summary, err := newTestImporter(st, api).Import(t.Context(), ImportOptions{GuildID: "200"})
	require.Error(err)
	require.NotEmpty(summary.CatalogIssues)
	assert.True(summary.CatalogIssues[0].Fatal)
	failed, err := st.GetLatestCheckpointedSync(source.ID)
	require.NoError(err)
	checkpoint, err := LoadSyncState(failed.CursorBefore.String)
	require.NoError(err)
	assert.Equal(baseline.ThreadCatalog, checkpoint.ThreadCatalog)
	assert.Equal(store.SyncStatusFailed, failed.Status)
}

func TestImporterStagesCompleteCatalogBeforePublishingArchiveWatermark(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	archiveTime := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
	api.archiveHook = func(channelID string, private bool, before ArchiveCursor) (ThreadPage, error) {
		assert.Equal("300", channelID)
		assert.Empty(before)
		if private {
			return ThreadPage{}, nil
		}
		return ThreadPage{Threads: []Channel{
			{
				ID: "400", GuildID: "200", ParentID: "300", Type: 11, Name: "first thread",
				ThreadMetadata: &ThreadMetadata{Archived: true, ArchiveTimestamp: archiveTime},
			},
			{
				ID: "500", GuildID: "200", ParentID: "300", Type: 11, Name: "second thread",
				ThreadMetadata: &ThreadMetadata{Archived: true, ArchiveTimestamp: archiveTime.Add(-time.Hour)},
			},
		}}, nil
	}
	api.messageHook = func(channelID string, _ MessageQuery) ([]Message, error, bool) {
		if channelID == "300" {
			return nil, errors.New("synthetic import failure after catalog discovery"), true
		}
		return nil, nil, false
	}

	_, err := newTestImporter(st, api).Import(t.Context(), ImportOptions{GuildID: "200"})
	require.ErrorContains(err, "synthetic import failure after catalog discovery")
	source, err := st.GetSourceByIdentifier(t.Context(), "200")
	require.NoError(err)
	failed, err := st.GetLatestCheckpointedSync(source.ID)
	require.NoError(err)
	checkpoint, err := LoadSyncState(failed.CursorBefore.String)
	require.NoError(err)
	assert.Equal(archiveTime.Format(time.RFC3339Nano), checkpoint.ThreadCatalog["300"].PublicArchiveWatermark)
	assert.Contains(checkpoint.Containers, "300")
	assert.Contains(checkpoint.Containers, "400")
	assert.Contains(checkpoint.Containers, "500")
	metadata, err := st.ConversationMetadataBatch(source.ID, []string{"300", "400", "500"})
	require.NoError(err)
	assert.Len(metadata, 3, "all catalog containers are durable before the watermark advances")
}

func TestImporterKeepsPreviouslyStoredAbsentContainerAndItsMetadata(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("discord", "200")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "300", "channel", "Archived thread")
	require.NoError(err)
	wantMetadata := `{"guild_id":"200","parent_channel_id":"250","discord_channel_type":11,"thread":{"archived":true}}`
	require.NoError(st.SetConversationMetadata(conversationID, sql.NullString{String: wantMetadata, Valid: true}))
	now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
	highWater := importerTestSnowflake(t, now.Add(-time.Hour), 1)
	newMessageID := importerTestSnowflake(t, now.Add(-30*time.Minute), 1)
	baseline := NewSyncState()
	baseline.Containers["300"] = ContainerState{
		HighWater: highWater, BackfillUpper: highWater, BackfillBefore: "1", BackfillComplete: true,
	}
	blob, err := baseline.Marshal()
	require.NoError(err)
	runID, err := st.StartSync(source.ID, "discord")
	require.NoError(err)
	require.NoError(st.CompleteSync(runID, blob))
	api := newImporterFakeAPI()
	api.messages["300"] = []Message{importerTestMessage(newMessageID, "300", "still accessible")}

	importer := newTestImporter(st, api)
	importer.now = func() time.Time { return now }
	_, err = importer.Import(t.Context(), ImportOptions{GuildID: "200"})
	require.NoError(err)
	queries := api.channelQueries("300")
	require.NotEmpty(queries)
	assert.Equal(highWater, queries[0].After)
	metadata, err := st.GetConversationMetadata(conversationID)
	require.NoError(err)
	assert.JSONEq(`{"guild_id":"200","parent_channel_id":"250","discord_channel_type":11,"thread":{"archived":true}}`, metadata.String)
}

func TestImporterSkipsCompletedAbsentThreadOutsideRepairWindow(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("discord", "200")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "300", "channel", "Archived thread")
	require.NoError(err)
	require.NoError(st.SetConversationMetadata(conversationID, sql.NullString{
		String: `{"guild_id":"200","parent_channel_id":"250","discord_channel_type":11,"thread":{"archived":true}}`,
		Valid:  true,
	}))
	now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
	highWater := importerTestSnowflake(t, now.Add(-30*24*time.Hour), 1)
	baseline := NewSyncState()
	baseline.Containers["300"] = ContainerState{
		HighWater: highWater, BackfillUpper: highWater, BackfillBefore: "1", BackfillComplete: true,
	}
	blob, err := baseline.Marshal()
	require.NoError(err)
	runID, err := st.StartSync(source.ID, "discord")
	require.NoError(err)
	require.NoError(st.CompleteSync(runID, blob))
	api := newImporterFakeAPI()
	importer := newTestImporter(st, api)
	importer.now = func() time.Time { return now }

	_, err = importer.Import(t.Context(), ImportOptions{GuildID: "200", EditRescanWindow: 7 * 24 * time.Hour})
	require.NoError(err)
	assert.Empty(api.channelQueries("300"))
	metadata, err := st.GetConversationMetadata(conversationID)
	require.NoError(err)
	assert.Contains(metadata.String, `"discord_channel_type":11`)
}

func TestImporterRetriesAbsentThreadAfterTransientProbeFailureAgesPastWindow(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("discord", "200")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "300", "channel", "Archived thread")
	require.NoError(err)
	require.NoError(st.SetConversationMetadata(conversationID, sql.NullString{
		String: `{"guild_id":"200","parent_channel_id":"250","discord_channel_type":11,"thread":{"archived":true}}`,
		Valid:  true,
	}))
	now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
	highWater := importerTestSnowflake(t, now.Add(-time.Hour), 1)
	baseline := NewSyncState()
	baseline.Containers["300"] = ContainerState{
		HighWater: highWater, BackfillUpper: highWater, BackfillBefore: "1", BackfillComplete: true,
	}
	blob, err := baseline.Marshal()
	require.NoError(err)
	runID, err := st.StartSync(source.ID, "discord")
	require.NoError(err)
	require.NoError(st.CompleteSync(runID, blob))
	api := newImporterFakeAPI()
	api.messageHook = func(channelID string, _ MessageQuery) ([]Message, error, bool) {
		return nil, errors.New("synthetic transient message failure"), channelID == "300"
	}
	importer := newTestImporter(st, api)
	importer.now = func() time.Time { return now }

	_, err = importer.Import(t.Context(), ImportOptions{GuildID: "200", EditRescanWindow: 7 * 24 * time.Hour})
	require.ErrorContains(err, "synthetic transient message failure")
	failedRun, err := st.GetLatestCheckpointedSync(source.ID)
	require.NoError(err)
	failedState, err := LoadSyncState(failedRun.CursorBefore.String)
	require.NoError(err)
	assert.True(failedState.Containers["300"].RetryRequired)

	now = now.Add(30 * 24 * time.Hour)
	newMessageID := importerTestSnowflake(t, now.Add(-29*24*time.Hour), 2)
	api.messageHook = nil
	api.messages["300"] = []Message{importerTestMessage(newMessageID, "300", "eventually imported")}
	api.queries["300"] = nil
	_, err = importer.Import(t.Context(), ImportOptions{GuildID: "200", EditRescanWindow: 7 * 24 * time.Hour})
	require.NoError(err)
	assert.NotEmpty(api.channelQueries("300"), "failed probes remain retryable outside the repair window")
	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT COUNT(*) FROM messages WHERE source_id = ? AND source_message_id = ?
	`), source.ID, newMessageID).Scan(&count))
	assert.Equal(1, count)
	completedRun, err := st.GetLastSuccessfulSync(source.ID)
	require.NoError(err)
	completedState, err := LoadSyncState(completedRun.CursorAfter.String)
	require.NoError(err)
	assert.False(completedState.Containers["300"].RetryRequired)
}

func TestImporterRetriesFailedRepairWithOriginalIntervalAfterWindowAdvances(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
	deletedID := importerTestSnowflake(t, now.Add(-3*24*time.Hour), 1)
	changedID := importerTestSnowflake(t, now.Add(-2*24*time.Hour), 2)
	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	api.messages["300"] = []Message{
		importerTestMessage(deletedID, "300", "will disappear"),
		importerTestMessage(changedID, "300", "before edit"),
	}
	importer := newTestImporter(st, api)
	importer.now = func() time.Time { return now }
	window := 7 * 24 * time.Hour
	_, err := importer.Import(t.Context(), ImportOptions{GuildID: "200", EditRescanWindow: window})
	require.NoError(err)
	source, err := st.GetSourceByIdentifier(t.Context(), "200")
	require.NoError(err)

	changed := importerTestMessage(changedID, "300", "after edit")
	editedAt := now.Add(-time.Hour)
	changed.EditedTimestamp = &editedAt
	api.messages["300"] = []Message{changed}
	failRepairHead := true
	api.messageHook = func(channelID string, query MessageQuery) ([]Message, error, bool) {
		if channelID == "300" && query.Limit == 1 && failRepairHead {
			failRepairHead = false
			return nil, errors.New("synthetic repair-head failure"), true
		}
		return nil, nil, false
	}
	originalLower, err := SnowflakeFromTimestamp(now.Add(-window))
	require.NoError(err)
	_, err = importer.Import(t.Context(), ImportOptions{GuildID: "200", EditRescanWindow: window})
	require.ErrorContains(err, "synthetic repair-head failure")
	failedRun, err := st.GetLatestCheckpointedSync(source.ID)
	require.NoError(err)
	failedState, err := LoadSyncState(failedRun.CursorBefore.String)
	require.NoError(err)
	assert.Equal(originalLower, failedState.Containers["300"].RepairLower)

	now = now.Add(30 * 24 * time.Hour)
	api.messageHook = nil
	_, err = importer.Import(t.Context(), ImportOptions{GuildID: "200", EditRescanWindow: window})
	require.NoError(err)
	var body string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT mb.body_text FROM messages m
		JOIN message_bodies mb ON mb.message_id = m.id
		WHERE m.source_id = ? AND m.source_message_id = ?
	`), source.ID, changedID).Scan(&body))
	assert.Equal("after edit", body)
	assertMessageDeletionState(t, st, source.ID, deletedID, true)
	completedRun, err := st.GetLastSuccessfulSync(source.ID)
	require.NoError(err)
	completedState, err := LoadSyncState(completedRun.CursorAfter.String)
	require.NoError(err)
	assert.Empty(completedState.Containers["300"].RepairLower)
	assert.False(completedState.Containers["300"].RetryRequired)
}

func TestImporterPreviouslyStoredContainerFiltersUseArchivedParentMetadata(t *testing.T) {
	topLevelMetadata := `{"guild_id":"200","discord_channel_type":0}`
	threadMetadata := `{"guild_id":"200","parent_channel_id":"250","discord_channel_type":11,"thread":{"archived":true}}`
	malformedMetadata := `{not-json`
	tests := []struct {
		name         string
		metadata     *string
		guildConfig  config.DiscordGuildConfig
		wantImported bool
	}{
		{
			name: "changed include list omits stored top-level channel", metadata: &topLevelMetadata,
			guildConfig: config.DiscordGuildConfig{Include: []string{"400"}},
		},
		{
			name: "stored thread inherits new parent exclusion", metadata: &threadMetadata,
			guildConfig: config.DiscordGuildConfig{Exclude: []string{"250"}},
		},
		{
			name: "explicit stored thread inclusion overrides parent exclusion", metadata: &threadMetadata,
			guildConfig:  config.DiscordGuildConfig{Include: []string{"300"}, Exclude: []string{"250"}},
			wantImported: true,
		},
		{
			name: "explicit stored thread exclusion wins", metadata: &threadMetadata,
			guildConfig: config.DiscordGuildConfig{Include: []string{"300"}, Exclude: []string{"300", "250"}},
		},
		{
			name:        "missing metadata is skipped conservatively when filters need a parent",
			guildConfig: config.DiscordGuildConfig{Exclude: []string{"250"}},
		},
		{
			name: "malformed metadata is skipped conservatively when filters need a parent", metadata: &malformedMetadata,
			guildConfig: config.DiscordGuildConfig{Exclude: []string{"250"}},
		},
		{
			name: "missing metadata remains eligible without filters", wantImported: true,
		},
		{
			name: "explicit inclusion is safe with malformed metadata", metadata: &malformedMetadata,
			guildConfig:  config.DiscordGuildConfig{Include: []string{"300"}},
			wantImported: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewSQLiteTestStore(t)
			source, err := st.GetOrCreateSource("discord", "200")
			require.NoError(err)
			conversationID, err := st.EnsureConversationWithType(source.ID, "300", "channel", "Stored container")
			require.NoError(err)
			if tt.metadata != nil {
				require.NoError(st.SetConversationMetadata(conversationID, sql.NullString{
					String: *tt.metadata, Valid: true,
				}))
			}
			baseline := NewSyncState()
			baseline.Containers["300"] = ContainerState{
				HighWater: "100", BackfillUpper: "100", BackfillBefore: "1", BackfillComplete: true,
			}
			blob, err := baseline.Marshal()
			require.NoError(err)
			runID, err := st.StartSync(source.ID, "discord")
			require.NoError(err)
			require.NoError(st.CompleteSync(runID, blob))
			api := newImporterFakeAPI()

			_, err = newTestImporter(st, api).Import(t.Context(), ImportOptions{
				GuildID: "200", GuildConfig: tt.guildConfig,
			})
			require.NoError(err)
			assert.Equal(tt.wantImported, len(api.channelQueries("300")) != 0)
		})
	}
}

func TestImporterEmptyContainerKeepsAForwardCursorForFutureMessages(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	var mu sync.Mutex
	available := false
	var afterCursors []string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, request *http.Request) {
		switch request.URL.Path {
		case "/users/@me":
			writeDiscordJSON(w, http.StatusOK, User{ID: "700", Bot: true})
		case "/guilds/200":
			writeDiscordJSON(w, http.StatusOK, map[string]any{"id": "200", "name": "Test Guild"})
		case "/guilds/200/channels":
			writeDiscordJSON(w, http.StatusOK, []map[string]any{{
				"id": "300", "guild_id": "200", "type": 0, "name": "general",
			}})
		case "/guilds/200/threads/active":
			writeDiscordJSON(w, http.StatusOK, map[string]any{"threads": []any{}})
		case "/channels/300/threads/archived/public",
			"/channels/300/users/@me/threads/archived/private":
			writeDiscordJSON(w, http.StatusOK, map[string]any{"threads": []any{}, "has_more": false})
		case "/channels/300/messages":
			mu.Lock()
			after := request.URL.Query().Get("after")
			if after != "" {
				afterCursors = append(afterCursors, after)
			}
			hasMessage := available
			mu.Unlock()
			if !hasMessage {
				writeDiscordJSON(w, http.StatusOK, []any{})
				return
			}
			writeDiscordJSON(w, http.StatusOK, []map[string]any{{
				"id": "501", "channel_id": "300", "guild_id": "200",
				"author":  map[string]any{"id": "101", "username": "alice"},
				"content": "created later", "timestamp": "2026-07-19T00:00:00Z", "type": 0,
			}})
		default:
			writeDiscordJSON(w, http.StatusNotFound, map[string]any{"code": 0, "message": "not found"})
		}
	}))
	t.Cleanup(server.Close)
	client, err := NewClient(server.URL, "test-token")
	require.NoError(err)
	importer := newTestImporter(st, client)

	_, err = importer.Import(t.Context(), ImportOptions{GuildID: "200"})
	require.NoError(err)
	source, err := st.GetSourceByIdentifier(t.Context(), "200")
	require.NoError(err)
	first, err := st.GetLastSuccessfulSync(source.ID)
	require.NoError(err)
	firstState, err := LoadSyncState(first.CursorAfter.String)
	require.NoError(err)
	assert.NotEqual("0", firstState.Containers["300"].HighWater)
	cursor, err := ParseSnowflake(firstState.Containers["300"].HighWater)
	require.NoError(err)
	assert.NotZero(cursor)
	assert.True(firstState.Containers["300"].BackfillComplete)
	legacyState := NewSyncState()
	legacyState.Containers["300"] = firstState.Containers["300"]
	legacyContainer := legacyState.Containers["300"]
	legacyContainer.HighWater = "0"
	legacyState.Containers["300"] = legacyContainer
	legacyBlob, err := legacyState.Marshal()
	require.NoError(err)
	legacyRun, err := st.StartSync(source.ID, "discord")
	require.NoError(err)
	require.NoError(st.CompleteSync(legacyRun, legacyBlob))

	mu.Lock()
	available = true
	mu.Unlock()
	_, err = importer.Import(t.Context(), ImportOptions{GuildID: "200"})
	require.NoError(err)
	mu.Lock()
	cursors := slices.Clone(afterCursors)
	mu.Unlock()
	require.NotEmpty(cursors)
	for _, after := range cursors {
		assert.NotEqual("0", after)
	}
	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT COUNT(*) FROM messages WHERE source_id = ?`), source.ID).Scan(&count))
	assert.Equal(1, count)
}

func TestImporterDisappearingPinnedHeadStillBecomesForwardCursor(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	returnedPinnedHead := false
	api.messageHook = func(channelID string, query MessageQuery) ([]Message, error, bool) {
		if channelID == "300" && query.Limit == 1 && !returnedPinnedHead {
			returnedPinnedHead = true
			return []Message{importerTestMessage("500", "300", "deleted during scan")}, nil, true
		}
		return nil, nil, false
	}
	importer := newTestImporter(st, api)

	_, err := importer.Import(t.Context(), ImportOptions{GuildID: "200"})
	require.NoError(err)
	source, err := st.GetSourceByIdentifier(t.Context(), "200")
	require.NoError(err)
	run, err := st.GetLastSuccessfulSync(source.ID)
	require.NoError(err)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(err)
	assert.Equal("500", state.Containers["300"].HighWater)

	api.messageHook = nil
	api.messages["300"] = []Message{importerTestMessage("501", "300", "created later")}
	api.queries["300"] = nil
	_, err = importer.Import(t.Context(), ImportOptions{GuildID: "200"})
	require.NoError(err)
	require.NotEmpty(api.channelQueries("300"))
	assert.Equal("500", api.channelQueries("300")[0].After)
	var count int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages WHERE source_id = ? AND source_message_id = '501'`,
	), source.ID).Scan(&count))
	assert.Equal(1, count)
}

func TestImporterIncrementalRepairUsesPinnedIntervalAndRefreshesMessages(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
	lower, err := SnowflakeFromTimestamp(now.Add(-7 * 24 * time.Hour))
	require.NoError(err)
	changedID := importerTestSnowflake(t, now.Add(-2*time.Hour), 1)
	deletedID := importerTestSnowflake(t, now.Add(-3*time.Hour), 2)
	abovePinnedHeadID := importerTestSnowflake(t, now.Add(-time.Hour), 3)

	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	api.messages["300"] = []Message{
		importerTestMessage(deletedID, "300", "will disappear"),
		importerTestMessage(changedID, "300", "before edit"),
	}
	importer := newTestImporter(st, api)
	importer.now = func() time.Time { return now }
	_, err = importer.Import(t.Context(), ImportOptions{GuildID: "200", EditRescanWindow: 7 * 24 * time.Hour})
	require.NoError(err)
	source, err := st.GetSourceByIdentifier(t.Context(), "200")
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, "300", "channel", "general")
	require.NoError(err)

	editedAt := now.Add(-30 * time.Minute)
	changed := importerTestMessage(changedID, "300", "after edit")
	changed.EditedTimestamp = &editedAt
	changed.Reactions = []Reaction{{Emoji: Emoji{Name: "thumbsup"}, Count: 12}}
	// The pinned repair head is changedID. A concurrently archived message
	// above it must not enter the local comparison.
	api.messages["300"] = []Message{changed}
	api.queries["300"] = nil
	injected := false
	api.messageHook = func(_ string, query MessageQuery) ([]Message, error, bool) {
		if injected || query.Before == "" {
			return nil, nil, false
		}
		injected = true
		_, insertErr := st.UpsertMessage(&store.Message{
			SourceID: source.ID, ConversationID: conversationID,
			SourceMessageID: abovePinnedHeadID, MessageType: "discord",
			SentAt: sql.NullTime{Time: now.Add(-time.Hour), Valid: true},
		})
		require.NoError(insertErr)
		return nil, nil, false
	}
	_, err = importer.Import(t.Context(), ImportOptions{GuildID: "200", EditRescanWindow: 7 * 24 * time.Hour})
	require.NoError(err)

	var body, metadata string
	var edited bool
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT mb.body_text, m.metadata, m.is_edited
		FROM messages m JOIN message_bodies mb ON mb.message_id = m.id
		WHERE m.source_id = ? AND m.source_message_id = ?`), source.ID, changedID).Scan(&body, &metadata, &edited))
	assert.Equal("after edit", body)
	assert.True(edited)
	assert.Contains(metadata, `"reaction_summaries":[{"emoji":"thumbsup","count":12}]`)
	assertMessageDeletionState(t, st, source.ID, deletedID, true)
	assertMessageDeletionState(t, st, source.ID, abovePinnedHeadID, false)

	queries := api.channelQueries("300")
	assert.Contains(queries, MessageQuery{Limit: 1})
	repairBefore, err := snowflakeSuccessor(changedID)
	require.NoError(err)
	assert.Contains(queries, MessageQuery{Before: repairBefore, Limit: 2})
	assert.NotEmpty(lower)
}

func TestImporterRepairClearsTombstoneWhenMessageReappears(t *testing.T) {
	require := require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
	messageID := importerTestSnowflake(t, now.Add(-time.Hour), 1)
	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	api.messages["300"] = []Message{importerTestMessage(messageID, "300", "present")}
	importer := newTestImporter(st, api)
	importer.now = func() time.Time { return now }
	_, err := importer.Import(t.Context(), ImportOptions{GuildID: "200", EditRescanWindow: 7 * 24 * time.Hour})
	require.NoError(err)
	source, err := st.GetSourceByIdentifier(t.Context(), "200")
	require.NoError(err)
	require.NoError(st.MarkMessageDeleted(source.ID, messageID))

	_, err = importer.Import(t.Context(), ImportOptions{GuildID: "200", EditRescanWindow: 7 * 24 * time.Hour})
	require.NoError(err)
	assertMessageDeletionState(t, st, source.ID, messageID, false)
}

func TestImporterAccessFailuresRecordMarkersAndPreserveContainerProgress(t *testing.T) {
	for _, tt := range []struct {
		name        string
		statusCode  int
		discordCode int
		marker      string
		reason      bool
		kind        ContainerIssueKind
	}{
		{
			name: "forbidden", statusCode: http.StatusForbidden, discordCode: 50013,
			marker: "container_inaccessible_since", kind: ContainerIssueForbidden,
		},
		{
			name: "unknown channel", statusCode: http.StatusNotFound, discordCode: 10003,
			marker: "container_missing_since", reason: true, kind: ContainerIssueUnknownChannel,
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewSQLiteTestStore(t)
			now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
			messageID := importerTestSnowflake(t, now.Add(-time.Hour), 1)
			api := newImporterFakeAPI(importerTestChannel("300", "general"))
			api.messages["300"] = []Message{importerTestMessage(messageID, "300", "archived")}
			importer := newTestImporter(st, api)
			importer.now = func() time.Time { return now }
			_, err := importer.Import(t.Context(), ImportOptions{GuildID: "200", EditRescanWindow: 7 * 24 * time.Hour})
			require.NoError(err)
			source, err := st.GetSourceByIdentifier(t.Context(), "200")
			require.NoError(err)
			before, err := st.GetLastSuccessfulSync(source.ID)
			require.NoError(err)
			beforeState, err := LoadSyncState(before.CursorAfter.String)
			require.NoError(err)

			failed := false
			api.messageHook = func(_ string, _ MessageQuery) ([]Message, error, bool) {
				if failed {
					return nil, nil, false
				}
				failed = true
				return nil, &APIError{
					Operation: "list channel messages", StatusCode: tt.statusCode, Code: tt.discordCode,
				}, true
			}
			summary, err := importer.Import(t.Context(), ImportOptions{GuildID: "200", EditRescanWindow: 7 * 24 * time.Hour})
			require.NoError(err)
			require.Len(summary.ContainerIssues, 1)
			assert.Equal(ContainerIssue{
				ContainerID: "300", Kind: tt.kind,
				StatusCode: tt.statusCode, DiscordCode: tt.discordCode,
			}, summary.ContainerIssues[0])
			after, err := st.GetLastSuccessfulSync(source.ID)
			require.NoError(err)
			afterState, err := LoadSyncState(after.CursorAfter.String)
			require.NoError(err)
			afterContainer := afterState.Containers["300"]
			assert.True(afterContainer.RetryRequired)
			assert.NotEmpty(afterContainer.RepairLower)
			afterContainer.RetryRequired = false
			afterContainer.RepairLower = ""
			afterState.Containers["300"] = afterContainer
			assert.Equal(beforeState, afterState, "access failures preserve progress while recording a retry")
			assertMessageDeletionState(t, st, source.ID, messageID, false)
			conversationID, err := st.EnsureConversationWithType(source.ID, "300", "channel", "general")
			require.NoError(err)
			metadata, err := st.GetConversationMetadata(conversationID)
			require.NoError(err)
			assert.Contains(metadata.String, `"discord_channel_type":0`)
			assert.Contains(metadata.String, `"`+tt.marker+`":"2026-07-19T12:00:00Z"`)
			if tt.reason {
				assert.Contains(metadata.String, `"container_missing_reason":"unknown_channel"`)
			}

			now = now.Add(6 * time.Hour)
			failed = false
			_, err = importer.Import(t.Context(), ImportOptions{GuildID: "200", EditRescanWindow: 7 * 24 * time.Hour})
			require.NoError(err)
			metadata, err = st.GetConversationMetadata(conversationID)
			require.NoError(err)
			assert.Contains(metadata.String, `"`+tt.marker+`":"2026-07-19T12:00:00Z"`,
				"repeated failures preserve when the inaccessible period began")

			api.messageHook = nil
			_, err = importer.Import(t.Context(), ImportOptions{GuildID: "200", EditRescanWindow: 7 * 24 * time.Hour})
			require.NoError(err)
			metadata, err = st.GetConversationMetadata(conversationID)
			require.NoError(err)
			assert.NotContains(metadata.String, "container_inaccessible_since")
			assert.NotContains(metadata.String, "container_missing_since")
			assert.NotContains(metadata.String, "container_missing_reason")
		})
	}
}

func TestImporterFirstSeenDeniedContainerRemainsRetryableWhenCatalogDropsIt(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
	}{
		{name: "forbidden", err: &APIError{StatusCode: http.StatusForbidden, Code: 50013}},
		{name: "unknown channel", err: &APIError{StatusCode: http.StatusNotFound, Code: 10003}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := testutil.NewSQLiteTestStore(t)
			api := newImporterFakeAPI(importerTestChannel("250", "parent"))
			api.active = []Channel{{
				ID: "300", GuildID: "200", ParentID: "250", Type: 11, Name: "archived thread",
				ThreadMetadata: &ThreadMetadata{ArchiveTimestamp: time.Date(2026, 7, 19, 0, 0, 0, 0, time.UTC)},
			}}
			api.messageHook = func(channelID string, _ MessageQuery) ([]Message, error, bool) {
				return nil, tt.err, channelID == "300"
			}
			importer := newTestImporter(st, api)

			_, err := importer.Import(t.Context(), ImportOptions{GuildID: "200"})
			require.NoError(err)
			source, err := st.GetSourceByIdentifier(t.Context(), "200")
			require.NoError(err)
			run, err := st.GetLastSuccessfulSync(source.ID)
			require.NoError(err)
			state, err := LoadSyncState(run.CursorAfter.String)
			require.NoError(err)
			assert.Contains(state.Containers, "300")

			api.active = nil
			api.messageHook = nil
			api.messages["300"] = []Message{importerTestMessage("501", "300", "retry")}
			api.queries["300"] = nil
			_, err = importer.Import(t.Context(), ImportOptions{GuildID: "200"})
			require.NoError(err)
			assert.NotEmpty(api.channelQueries("300"))
			var count int
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
				`SELECT COUNT(*) FROM messages WHERE source_id = ? AND source_message_id = '501'`,
			), source.ID).Scan(&count))
			assert.Equal(1, count)
		})
	}
}

func TestImporterDenialRetainsSafeForwardPageCheckpoint(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	api.messages["300"] = []Message{importerTestMessage("500", "300", "initial")}
	importer := newTestImporter(st, api)
	_, err := importer.Import(t.Context(), ImportOptions{GuildID: "200"})
	require.NoError(err)

	api.messages["300"] = append(api.messages["300"], importerTestMessage("501", "300", "new"))
	api.messageHook = func(_ string, query MessageQuery) ([]Message, error, bool) {
		if query.After == "501" {
			return nil, &APIError{StatusCode: http.StatusForbidden, Code: 50013}, true
		}
		return nil, nil, false
	}
	_, err = importer.Import(t.Context(), ImportOptions{GuildID: "200"})
	require.NoError(err)
	source, err := st.GetSourceByIdentifier(t.Context(), "200")
	require.NoError(err)
	run, err := st.GetLastSuccessfulSync(source.ID)
	require.NoError(err)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(err)
	assert.Equal("501", state.Containers["300"].HighWater)
}

func TestImporterCodeZero404FailsWithoutMissingMarkerOrCursorChange(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
	messageID := importerTestSnowflake(t, now.Add(-time.Hour), 1)
	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	api.messages["300"] = []Message{importerTestMessage(messageID, "300", "archived")}
	importer := newTestImporter(st, api)
	importer.now = func() time.Time { return now }
	_, err := importer.Import(t.Context(), ImportOptions{GuildID: "200"})
	require.NoError(err)
	source, err := st.GetSourceByIdentifier(t.Context(), "200")
	require.NoError(err)
	before, err := st.GetLastSuccessfulSync(source.ID)
	require.NoError(err)
	beforeState, err := LoadSyncState(before.CursorAfter.String)
	require.NoError(err)

	api.messageHook = func(_ string, _ MessageQuery) ([]Message, error, bool) {
		return nil, &APIError{
			Operation: "list channel messages", StatusCode: http.StatusNotFound,
		}, true
	}
	_, err = importer.Import(t.Context(), ImportOptions{GuildID: "200"})
	require.Error(err)
	var apiErr *APIError
	require.ErrorAs(err, &apiErr)
	assert.Zero(apiErr.Code)
	checkpoint, err := st.GetLatestCheckpointedSync(source.ID)
	require.NoError(err)
	checkpointState, err := LoadSyncState(checkpoint.CursorBefore.String)
	require.NoError(err)
	checkpointContainer := checkpointState.Containers["300"]
	assert.True(checkpointContainer.RetryRequired)
	assert.NotEmpty(checkpointContainer.RepairLower)
	checkpointContainer.RetryRequired = false
	checkpointContainer.RepairLower = ""
	checkpointState.Containers["300"] = checkpointContainer
	assert.Equal(beforeState, checkpointState, "unclassified failures preserve progress while recording a retry")
	assertMessageDeletionState(t, st, source.ID, messageID, false)
	conversationID, err := st.EnsureConversationWithType(source.ID, "300", "channel", "general")
	require.NoError(err)
	metadata, err := st.GetConversationMetadata(conversationID)
	require.NoError(err)
	assert.NotContains(metadata.String, "container_missing_since")
	assert.NotContains(metadata.String, "container_missing_reason")
}

func TestImporterIncompleteRepairNeverMarksDeletions(t *testing.T) {
	for _, tt := range []struct {
		name string
		err  error
	}{
		{name: "page failure", err: errors.New("temporary Discord failure")},
		{name: "cancellation", err: context.Canceled},
		{name: "malformed response", err: ErrDecodeResponse},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			st := testutil.NewSQLiteTestStore(t)
			now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
			ids := []string{
				importerTestSnowflake(t, now.Add(-4*time.Hour), 1),
				importerTestSnowflake(t, now.Add(-3*time.Hour), 2),
				importerTestSnowflake(t, now.Add(-2*time.Hour), 3),
				importerTestSnowflake(t, now.Add(-time.Hour), 4),
			}
			api := newImporterFakeAPI(importerTestChannel("300", "general"))
			for _, id := range ids {
				api.messages["300"] = append(api.messages["300"], importerTestMessage(id, "300", id))
			}
			importer := newTestImporter(st, api)
			importer.now = func() time.Time { return now }
			_, err := importer.Import(t.Context(), ImportOptions{GuildID: "200", EditRescanWindow: 7 * 24 * time.Hour})
			require.NoError(err)
			source, err := st.GetSourceByIdentifier(t.Context(), "200")
			require.NoError(err)

			api.messages["300"] = []Message{
				importerTestMessage(ids[1], "300", ids[1]),
				importerTestMessage(ids[2], "300", ids[2]),
				importerTestMessage(ids[3], "300", ids[3]),
			}
			api.failBefore["300"] = map[string]error{ids[2]: tt.err}
			_, err = importer.Import(t.Context(), ImportOptions{GuildID: "200", EditRescanWindow: 7 * 24 * time.Hour})
			require.Error(err)
			assertMessageDeletionState(t, st, source.ID, ids[0], false)
		})
	}

	t.Run("out of order partial page", func(t *testing.T) {
		require := require.New(t)
		st := testutil.NewSQLiteTestStore(t)
		now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
		ids := []string{
			importerTestSnowflake(t, now.Add(-4*time.Hour), 1),
			importerTestSnowflake(t, now.Add(-3*time.Hour), 2),
			importerTestSnowflake(t, now.Add(-2*time.Hour), 3),
			importerTestSnowflake(t, now.Add(-time.Hour), 4),
		}
		api := newImporterFakeAPI(importerTestChannel("300", "general"))
		for _, id := range ids {
			api.messages["300"] = append(api.messages["300"], importerTestMessage(id, "300", id))
		}
		importer := newTestImporter(st, api)
		importer.now = func() time.Time { return now }
		_, err := importer.Import(t.Context(), ImportOptions{GuildID: "200"})
		require.NoError(err)
		source, err := st.GetSourceByIdentifier(t.Context(), "200")
		require.NoError(err)
		api.messages["300"] = []Message{
			importerTestMessage(ids[1], "300", ids[1]),
			importerTestMessage(ids[2], "300", ids[2]),
			importerTestMessage(ids[3], "300", ids[3]),
		}
		api.messageHook = func(channelID string, query MessageQuery) ([]Message, error, bool) {
			if channelID == "300" && query.Before == ids[2] {
				return []Message{
					importerTestMessage(ids[1], "300", ids[1]),
					importerTestMessage(ids[2], "300", ids[2]),
				}, nil, true
			}
			return nil, nil, false
		}
		_, err = importer.Import(t.Context(), ImportOptions{GuildID: "200"})
		require.ErrorContains(err, "not strictly below prior cursor")
		assertMessageDeletionState(t, st, source.ID, ids[0], false)
	})
}

func TestImporterReconcilesSuccessfulContainerWhenAnotherContainerFails(t *testing.T) {
	require := require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
	deletedInSuccessful := importerTestSnowflake(t, now.Add(-3*time.Hour), 1)
	keptInSuccessful := importerTestSnowflake(t, now.Add(-2*time.Hour), 2)
	wouldDeleteInFailed := importerTestSnowflake(t, now.Add(-3*time.Hour), 3)
	keptInFailed := importerTestSnowflake(t, now.Add(-2*time.Hour), 4)
	api := newImporterFakeAPI(
		importerTestChannel("300", "general"), importerTestChannel("400", "random"),
	)
	api.messages["300"] = []Message{
		importerTestMessage(deletedInSuccessful, "300", "deleted"),
		importerTestMessage(keptInSuccessful, "300", "kept"),
	}
	api.messages["400"] = []Message{
		importerTestMessage(wouldDeleteInFailed, "400", "not safely deleted"),
		importerTestMessage(keptInFailed, "400", "kept"),
	}
	importer := newTestImporter(st, api)
	importer.now = func() time.Time { return now }
	_, err := importer.Import(t.Context(), ImportOptions{GuildID: "200"})
	require.NoError(err)
	source, err := st.GetSourceByIdentifier(t.Context(), "200")
	require.NoError(err)
	api.messages["300"] = []Message{importerTestMessage(keptInSuccessful, "300", "kept")}
	api.messages["400"] = []Message{importerTestMessage(keptInFailed, "400", "kept")}
	api.messageHook = func(channelID string, _ MessageQuery) ([]Message, error, bool) {
		if channelID == "400" {
			return nil, errors.New("container failed"), true
		}
		return nil, nil, false
	}
	_, err = importer.Import(t.Context(), ImportOptions{GuildID: "200"})
	require.Error(err)
	assertMessageDeletionState(t, st, source.ID, deletedInSuccessful, true)
	assertMessageDeletionState(t, st, source.ID, wouldDeleteInFailed, false)
}

func TestImporterFullRepairRespectsAfterAndUnboundedEmptyRemote(t *testing.T) {
	t.Run("after leaves older rows untouched", func(t *testing.T) {
		require := require.New(t)
		st := testutil.NewSQLiteTestStore(t)
		now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
		oldID := importerTestSnowflake(t, now.Add(-30*24*time.Hour), 1)
		recentMissingID := importerTestSnowflake(t, now.Add(-2*time.Hour), 2)
		survivorID := importerTestSnowflake(t, now.Add(-time.Hour), 3)
		api := newImporterFakeAPI(importerTestChannel("300", "general"))
		api.messages["300"] = []Message{
			importerTestMessage(oldID, "300", "old"),
			importerTestMessage(recentMissingID, "300", "recent"),
			importerTestMessage(survivorID, "300", "survivor"),
		}
		importer := newTestImporter(st, api)
		importer.now = func() time.Time { return now }
		_, err := importer.Import(t.Context(), ImportOptions{GuildID: "200"})
		require.NoError(err)
		source, err := st.GetSourceByIdentifier(t.Context(), "200")
		require.NoError(err)
		api.messages["300"] = []Message{importerTestMessage(survivorID, "300", "survivor")}
		_, err = importer.Import(t.Context(), ImportOptions{GuildID: "200", Full: true, After: now.Add(-7 * 24 * time.Hour)})
		require.NoError(err)
		assertMessageDeletionState(t, st, source.ID, oldID, false)
		assertMessageDeletionState(t, st, source.ID, recentMissingID, true)
	})

	t.Run("deleted newest archived message is inside pinned local upper", func(t *testing.T) {
		require := require.New(t)
		st := testutil.NewSQLiteTestStore(t)
		now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
		remoteOlderID := importerTestSnowflake(t, now.Add(-3*time.Hour), 1)
		deletedNewestID := importerTestSnowflake(t, now.Add(-time.Hour), 2)
		api := newImporterFakeAPI(importerTestChannel("300", "general"))
		api.messages["300"] = []Message{
			importerTestMessage(remoteOlderID, "300", "older"),
			importerTestMessage(deletedNewestID, "300", "newest"),
		}
		importer := newTestImporter(st, api)
		importer.now = func() time.Time { return now }
		_, err := importer.Import(t.Context(), ImportOptions{GuildID: "200"})
		require.NoError(err)
		source, err := st.GetSourceByIdentifier(t.Context(), "200")
		require.NoError(err)
		api.messages["300"] = []Message{importerTestMessage(remoteOlderID, "300", "older")}
		_, err = importer.Import(t.Context(), ImportOptions{GuildID: "200", Full: true})
		require.NoError(err)
		assertMessageDeletionState(t, st, source.ID, deletedNewestID, true)
	})

	t.Run("unbounded empty remote detects historical deletions", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		st := testutil.NewSQLiteTestStore(t)
		now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
		messageID := importerTestSnowflake(t, now.Add(-30*24*time.Hour), 1)
		api := newImporterFakeAPI(importerTestChannel("300", "general"))
		api.messages["300"] = []Message{importerTestMessage(messageID, "300", "historical")}
		importer := newTestImporter(st, api)
		importer.now = func() time.Time { return now }
		_, err := importer.Import(t.Context(), ImportOptions{GuildID: "200"})
		require.NoError(err)
		source, err := st.GetSourceByIdentifier(t.Context(), "200")
		require.NoError(err)
		api.messages["300"] = nil
		api.queries["300"] = nil
		_, err = importer.Import(t.Context(), ImportOptions{GuildID: "200", Full: true})
		require.NoError(err)
		assertMessageDeletionState(t, st, source.ID, messageID, true)
		for _, query := range api.channelQueries("300") {
			assert.NotEqual("0", query.After)
			assert.NotEqual("0", query.Before)
		}
	})
}

func assertMessageDeletionState(
	t *testing.T, st *store.Store, sourceID int64, sourceMessageID string, wantDeleted bool,
) {
	t.Helper()
	var deletedAt sql.NullTime
	err := st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT deleted_from_source_at FROM messages
		WHERE source_id = ? AND source_message_id = ?`), sourceID, sourceMessageID).Scan(&deletedAt)
	require.NoError(t, err)
	assert.Equal(t, wantDeleted, deletedAt.Valid)
}

func TestImporterIncrementalReconcileSkipsUnchangedMessagesAndRefreshesChanges(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	ctx := t.Context()

	now := time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)
	unchangedID := importerTestSnowflake(t, now.Add(-3*time.Hour), 1)
	editedID := importerTestSnowflake(t, now.Add(-2*time.Hour), 2)
	reappearedID := importerTestSnowflake(t, now.Add(-time.Hour), 3)
	replyID := importerTestSnowflake(t, now.Add(-30*time.Minute), 4)
	parentID := importerTestSnowflake(t, now.Add(-4*time.Hour), 5)

	unchangedMsg := importerTestMessage(unchangedID, "300", "unchanged text")
	editedMsg := importerTestMessage(editedID, "300", "original text")
	reappearedMsg := importerTestMessage(reappearedID, "300", "reappeared text")
	replyMsg := importerTestMessage(replyID, "300", "reply text")
	replyMsg.MessageReference = &MessageReference{MessageID: parentID, ChannelID: "300", GuildID: "200"}

	api := newImporterFakeAPI(importerTestChannel("300", "general"), importerTestChannel("301", "quiet"))
	api.messages["300"] = []Message{unchangedMsg, editedMsg, reappearedMsg, replyMsg}
	api.messages["301"] = nil
	importer := newTestImporter(st, api)
	importer.now = func() time.Time { return now }

	first, err := importer.Import(ctx, ImportOptions{GuildID: "200", EditRescanWindow: 7 * 24 * time.Hour})
	require.NoError(err)
	assert.Equal(int64(4), first.MessagesAdded)
	assert.Zero(first.MessagesUpdated)

	source, err := st.GetSourceByIdentifier(ctx, "200")
	require.NoError(err)
	// Mark one message tombstoned to verify incremental reconcile still clears
	// its tombstone even when its raw JSON matches.
	require.NoError(st.MarkMessageDeletedContext(ctx, source.ID, reappearedID))

	// Edit one message, keep unchangedMsg identical, and deliver parentID so
	// replyMsg's previously unresolved reply link resolves on reconcile.
	editedAt := now.Add(-10 * time.Minute)
	editedNext := importerTestMessage(editedID, "300", "edited text")
	editedNext.EditedTimestamp = &editedAt
	parentMsg := importerTestMessage(parentID, "300", "late parent")
	api.messages["300"] = []Message{parentMsg, unchangedMsg, editedNext, reappearedMsg, replyMsg}

	second, err := importer.Import(ctx, ImportOptions{GuildID: "200", EditRescanWindow: 7 * 24 * time.Hour})
	require.NoError(err)
	assert.Equal(int64(1), second.MessagesAdded, "late parent is added")
	assert.Equal(int64(3), second.MessagesUpdated, "edited, tombstoned, and unlinked-reply messages are updated; unchanged message is skipped")

	assertMessageDeletionState(t, st, source.ID, unchangedID, false)
	assertMessageDeletionState(t, st, source.ID, reappearedID, false)
	var body string
	require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`
		SELECT mb.body_text FROM messages m
		JOIN message_bodies mb ON mb.message_id = m.id
		WHERE m.source_id = ? AND m.source_message_id = ?`), source.ID, editedID).Scan(&body))
	assert.Equal("edited text", body)

	var linkedParent sql.NullInt64
	require.NoError(st.DB().QueryRowContext(ctx, st.Rebind(`
		SELECT reply_to_message_id FROM messages
		WHERE source_id = ? AND source_message_id = ?`), source.ID, replyID).Scan(&linkedParent))
	assert.True(linkedParent.Valid, "previously unlinked reply must resolve when parent appears")

	// A third steady-state incremental sync with zero changes must update nothing.
	third, err := importer.Import(ctx, ImportOptions{GuildID: "200", EditRescanWindow: 7 * 24 * time.Hour})
	require.NoError(err)
	assert.Zero(third.MessagesAdded)
	assert.Zero(third.MessagesUpdated)
	assert.Zero(third.MessagesProcessed)
}

func TestImporterContinuesAfterPartialChannelPageFailure(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	api := newImporterFakeAPI(importerTestChannel("300", "failed"), importerTestChannel("301", "readable"))
	for id := 101; id <= 105; id++ {
		api.messages["300"] = append(api.messages["300"], importerTestMessage(strconv.Itoa(id), "300", "message"))
	}
	api.messages["301"] = []Message{importerTestMessage("201", "301", "later channel")}
	api.failBefore["300"] = map[string]error{"104": &APIError{Operation: "channel messages", StatusCode: http.StatusInternalServerError}}
	importer := newTestImporter(st, api)
	first, err := importer.Import(t.Context(), ImportOptions{GuildID: "200"})
	require.NoError(t, err)
	assert.EqualValues(t, 1, first.Errors)
	assert.EqualValues(t, 3, first.MessagesAdded)
	assert.EqualValues(t, 1, first.ContainersProcessed)
	run, err := st.GetLastSuccessfulSync(first.SourceID)
	require.NoError(t, err)
	state, err := LoadSyncState(run.CursorAfter.String)
	require.NoError(t, err)
	assert.Equal(t, "104", state.Containers["300"].BackfillBefore)
}

func TestImporterContinuesAfterChannelAPIError(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusInternalServerError} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			st := testutil.NewSQLiteTestStore(t)
			api := newImporterFakeAPI(importerTestChannel("300", "first"), importerTestChannel("301", "failed"), importerTestChannel("302", "last"))
			for i, channel := range []string{"300", "301", "302"} {
				id := importerTestSnowflake(t, time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC), uint64(i+1))
				api.messages[channel] = []Message{importerTestMessage(id, channel, "message")}
			}
			api.messageHook = func(channel string, _ MessageQuery) ([]Message, error, bool) {
				if channel == "301" {
					return nil, &APIError{Operation: "channel messages", StatusCode: status, Code: 50035}, true
				}
				return nil, nil, false
			}
			importer := newTestImporter(st, api)
			summary, err := importer.Import(t.Context(), ImportOptions{GuildID: "200"})
			require.NoError(t, err)
			assert.Equal(t, int64(1), summary.Errors)
			assert.Equal(t, int64(2), summary.ContainersProcessed)
			assert.Equal(t, []ContainerIssue{{ContainerID: "301", Name: "failed", Kind: ContainerIssueAPI, StatusCode: status, DiscordCode: 50035}}, summary.ContainerIssues)
			var count int
			require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&count))
			assert.Equal(t, 2, count)
			run, err := st.GetLastSuccessfulSync(summary.SourceID)
			require.NoError(t, err)
			assert.Equal(t, int64(1), run.ErrorsCount)
			items, err := st.ListSyncRunItems(run.ID, store.SyncRunItemStatusError, 10)
			require.NoError(t, err)
			require.Len(t, items, 1)
			assert.Equal(t, "301", items[0].SourceMessageID)
			assert.Contains(t, items[0].ErrorMessage, "Discord channel failed (301):")
			assert.Contains(t, items[0].ErrorMessage, fmt.Sprintf("HTTP %d", status))
			api.messageHook = nil
			summary, err = importer.Import(t.Context(), ImportOptions{GuildID: "200"})
			require.NoError(t, err)
			assert.Zero(t, summary.Errors)
			require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&count))
			assert.Equal(t, 3, count)
		})
	}
	t.Run("stored thread name", func(t *testing.T) {
		st := testutil.NewSQLiteTestStore(t)
		api := newImporterFakeAPI(importerTestChannel("301", "parent"))
		fail := false
		api.archiveHook = func(_ string, private bool, _ ArchiveCursor) (ThreadPage, error) {
			if private {
				return ThreadPage{}, nil
			}
			if fail {
				return ThreadPage{}, &APIError{Operation: "public archived threads", StatusCode: http.StatusBadRequest}
			}
			return ThreadPage{Threads: []Channel{{ID: "400", ParentID: "301", Type: channelTypePublicThread, Name: "thread", ThreadMetadata: &ThreadMetadata{Archived: true, ArchiveTimestamp: time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)}}}}, nil
		}
		api.messageHook = func(channel string, _ MessageQuery) ([]Message, error, bool) {
			if channel == "400" {
				return nil, &APIError{Operation: "channel messages", StatusCode: http.StatusBadRequest}, true
			}
			return nil, nil, false
		}
		importer := newTestImporter(st, api)
		_, err := importer.Import(t.Context(), ImportOptions{GuildID: "200"})
		require.NoError(t, err)
		fail = true
		summary, err := importer.Import(t.Context(), ImportOptions{GuildID: "200"})
		require.NoError(t, err)
		assert.Equal(t, []ContainerIssue{{ContainerID: "400", Name: "thread", Kind: ContainerIssueAPI, StatusCode: http.StatusBadRequest}}, summary.ContainerIssues)
	})
}

func TestImporterStopsAfterFatalChannelAPIError(t *testing.T) {
	for _, status := range []int{http.StatusTooManyRequests} {
		t.Run(strconv.Itoa(status), func(t *testing.T) {
			st := testutil.NewSQLiteTestStore(t)
			api := newImporterFakeAPI(importerTestChannel("301", "failed"), importerTestChannel("302", "last"))
			api.messageHook = func(channel string, _ MessageQuery) ([]Message, error, bool) {
				if channel == "301" {
					return nil, &APIError{Operation: "channel messages", StatusCode: status}, true
				}
				return nil, nil, false
			}
			_, err := newTestImporter(st, api).Import(t.Context(), ImportOptions{GuildID: "200"})
			var apiErr *APIError
			require.ErrorAs(t, err, &apiErr)
			assert.Equal(t, status, apiErr.StatusCode)
			assert.Empty(t, api.queries["302"])
		})
	}
}

func TestImporterIgnoresUnselectedArchiveFailures(t *testing.T) {
	for _, tc := range []struct {
		name         string
		config       config.DiscordGuildConfig
		threadParent string
		stored       bool
	}{
		{name: "excluded parent", config: config.DiscordGuildConfig{Exclude: []string{"301"}}},
		{name: "parent known from storage", config: config.DiscordGuildConfig{Include: []string{"400"}}, threadParent: "300", stored: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			st := testutil.NewSQLiteTestStore(t)
			api := newImporterFakeAPI(importerTestChannel("300", "selected"), importerTestChannel("301", "failed"))
			firstRun := tc.stored
			api.archiveHook = func(channel string, private bool, _ ArchiveCursor) (ThreadPage, error) {
				if channel == "301" && !private && !firstRun {
					return ThreadPage{}, &APIError{Operation: "public archived threads", StatusCode: http.StatusBadRequest}
				}
				if channel == tc.threadParent && private && (firstRun || !tc.stored) {
					return ThreadPage{Threads: []Channel{{ID: "400", ParentID: channel, Type: channelTypePrivateThread, ThreadMetadata: &ThreadMetadata{Archived: true, ArchiveTimestamp: time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC)}}}}, nil
				}
				return ThreadPage{}, nil
			}
			importer := newTestImporter(st, api)
			if firstRun {
				_, err := importer.Import(t.Context(), ImportOptions{GuildID: "200"})
				require.NoError(t, err)
				firstRun = false
			}
			summary, err := importer.Import(t.Context(), ImportOptions{GuildID: "200", GuildConfig: tc.config})
			require.NoError(t, err)
			assert.Zero(t, summary.Errors)
		})
	}
}

func TestImporterCountsOneFailurePerChannel(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	api := newImporterFakeAPI(importerTestChannel("300", "failed"), importerTestChannel("301", "readable"))
	api.archiveHook = func(channel string, _ bool, _ ArchiveCursor) (ThreadPage, error) {
		if channel == "300" {
			return ThreadPage{}, &APIError{Operation: "public archived threads", StatusCode: http.StatusBadRequest}
		}
		return ThreadPage{}, nil
	}
	id := importerTestSnowflake(t, time.Date(2026, 7, 19, 12, 0, 0, 0, time.UTC), 1)
	api.messages["300"] = []Message{importerTestMessage(id, "300", "message")}
	importer := newTestImporter(st, api)
	summary, err := importer.Import(t.Context(), ImportOptions{GuildID: "200"})
	require.NoError(t, err)
	assert.EqualValues(t, 1, summary.Errors)
	assert.EqualValues(t, 1, summary.MessagesAdded)
	assert.EqualValues(t, 2, summary.ContainersProcessed)
	api.messageHook = func(channel string, _ MessageQuery) ([]Message, error, bool) {
		if channel == "300" {
			return nil, &APIError{Operation: "channel messages", StatusCode: http.StatusInternalServerError}, true
		}
		return nil, nil, false
	}
	summary, err = importer.Import(t.Context(), ImportOptions{GuildID: "200"})
	require.NoError(t, err)
	assert.Equal(t, int64(1), summary.Errors)
	run, err := st.GetLastSuccessfulSync(summary.SourceID)
	require.NoError(t, err)
	items, err := st.ListSyncRunItems(run.ID, store.SyncRunItemStatusError, 10)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "300", items[0].SourceMessageID)
}

func TestImporterRecordsArchiveFailureBeforeFatalCatalogError(t *testing.T) {
	st := testutil.NewSQLiteTestStore(t)
	api := newImporterFakeAPI(importerTestChannel("300", "failed"), importerTestChannel("301", "fatal"))
	api.archiveHook = func(channel string, private bool, _ ArchiveCursor) (ThreadPage, error) {
		if !private && channel == "300" {
			return ThreadPage{}, &APIError{Operation: "public archived threads", StatusCode: http.StatusBadRequest}
		}
		if !private && channel == "301" {
			return ThreadPage{}, &APIError{Operation: "public archived threads", StatusCode: http.StatusUnauthorized}
		}
		return ThreadPage{}, nil
	}
	summary, err := newTestImporter(st, api).Import(t.Context(), ImportOptions{GuildID: "200"})
	require.Error(t, err)
	assert.Equal(t, int64(1), summary.Errors)
	run, err := st.GetLatestCheckpointedSync(summary.SourceID)
	require.NoError(t, err)
	assert.Equal(t, int64(1), run.ErrorsCount)
	items, err := st.ListSyncRunItems(run.ID, store.SyncRunItemStatusError, 10)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Contains(t, items[0].ErrorMessage, "Discord channel failed (300):")
}
