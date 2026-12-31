package cmd

import (
	"bytes"
	"context"
	"database/sql"
	"fmt"
	"io"
	"net/http"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/discord"
	"go.kenn.io/msgvault/internal/store"
)

// cancelAfterFirstErrContext cancels on the command's second cancellation
// check. It counts only checks made by backfillDiscordSourceMedia itself,
// because database/sql also calls Err while it reads query results.
type cancelAfterFirstErrContext struct {
	context.Context

	checks int
	cancel context.CancelFunc
}

func (c *cancelAfterFirstErrContext) Err() error {
	if pc, _, _, ok := runtime.Caller(1); ok &&
		strings.HasSuffix(runtime.FuncForPC(pc).Name(), ".backfillDiscordSourceMedia") {
		c.checks++
		if c.checks > 1 {
			c.cancel()
		}
	}
	return c.Context.Err()
}

func newDiscordPendingMediaMessage(t *testing.T, st *store.Store, sourceID int64) int64 {
	t.Helper()
	conversationID, err := st.EnsureConversationWithType(sourceID, testDiscordChannel, "channel", "general")
	require.NoError(t, err)
	messageID, err := st.UpsertMessage(&store.Message{
		SourceID: sourceID, ConversationID: conversationID,
		SourceMessageID: "400000000000000001", MessageType: "discord",
	})
	require.NoError(t, err)
	require.NoError(t, st.ReplaceMessageDiscordAttachments(messageID, []store.AttachmentRef{{
		Filename: "file.bin", Size: 5, StoragePath: "discord:pending:500000000000000001",
		SourceAttachmentID: "discord:500000000000000001", MediaType: "document",
		State: attachmentpolicy.StatePending,
	}}))
	return messageID
}

func discordAttachmentOutcome(t *testing.T, st *store.Store, messageID int64) (state, reason string) {
	t.Helper()
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT attachment_state, attachment_skip_reason FROM attachments WHERE message_id = ?
	`), messageID).Scan(&state, &reason))
	return state, reason
}

func TestBackfillDiscordMediaReportsSizePolicySkipWithoutSignedURL(t *testing.T) {
	req := require.New(t)
	st := newDiscordCLIStore(t)
	tokensDir := filepath.Join(t.TempDir(), "tokens")
	req.NoError(discord.NewTokenManager(tokensDir).Save(t.Context(), discord.NewTokenRecord(testDiscordBotID, "archive-bot", testDiscordBotToken, "")))
	source, err := st.GetOrCreateSource("discord", testDiscordGuildA)
	req.NoError(err)
	req.NoError(st.UpdateSourceDisplayName(source.ID, "Alpha Guild"))
	conversationID, err := st.EnsureConversationWithType(source.ID, testDiscordChannel, "channel", "general")
	req.NoError(err)
	messageID, err := st.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: conversationID,
		SourceMessageID: "400000000000000001", MessageType: "discord",
		SentAt: sql.NullTime{Time: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC), Valid: true},
	})
	req.NoError(err)
	signedURL := "https://cdn.discordapp.com/attachments/300000000000000001/500000000000000001/file.bin?hm=secret-signature"
	req.NoError(st.ReplaceMessageDiscordAttachments(messageID, []store.AttachmentRef{{
		Filename: "file.bin", Size: 100, StoragePath: signedURL,
		SourceAttachmentID: "discord:500000000000000001", MediaType: "document",
	}}))
	completedMessageID, err := st.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: conversationID,
		SourceMessageID: "400000000000000002", MessageType: "discord",
		SentAt: sql.NullTime{Time: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC), Valid: true},
	})
	req.NoError(err)
	completedHash := strings.Repeat("ab", 32)
	req.NoError(st.ReplaceMessageDiscordAttachments(completedMessageID, []store.AttachmentRef{{
		Filename: "complete.bin", Size: 100,
		StoragePath: completedHash[:2] + "/" + completedHash, ContentHash: completedHash,
		SourceAttachmentID: "discord:500000000000000002", MediaType: "document",
	}}))

	api := newDiscordCLIServer(t)
	api.messages[testDiscordChannel] = []discord.Message{{
		ID: "400000000000000001", ChannelID: testDiscordChannel,
		Attachments: []discord.Attachment{{
			ID: "500000000000000001", Filename: "file.bin", Size: 100,
			URL: signedURL,
		}},
	}}
	runner := testDiscordRunner(t, st, tokensDir, api.server.URL, config.DiscordConfig{MaxMediaBytes: 1})
	for _, tt := range []struct {
		name          string
		args          []string
		wantProcessed string
	}{
		{name: "only incomplete", args: []string{"Alpha Guild", "--only-incomplete"}, wantProcessed: "Messages processed: 1"},
		{name: "all attachment messages", args: []string{"Alpha Guild"}, wantProcessed: "Messages processed: 2"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			cmd := testBackfillDiscordMediaCmd(runner)
			var output bytes.Buffer
			cmd.SetArgs(tt.args)
			cmd.SetOut(&output)
			cmd.SetErr(&output)
			require.NoError(cmd.Execute())
			assert.Contains(output.String(), tt.wantProcessed)
			assert.Contains(output.String(), "Skipped: 1")
			assert.Contains(output.String(), "Attachment warnings: 1")
			assert.Contains(output.String(), "Size cap exceeded: 1")
			assert.NotContains(output.String(), "hm=secret-signature")
			assert.NotContains(output.String(), testDiscordBotToken)
		})
	}
}

func TestBackfillDiscordMediaReportsSanitizedRefreshAndUnrecoverableWarnings(t *testing.T) {
	for _, tt := range []struct {
		name        string
		status      int
		discordCode int
		wantOutcome string
		wantWarning string
	}{
		{
			name: "refresh forbidden", status: http.StatusForbidden, discordCode: 50013,
			wantOutcome: "Pending: 1", wantWarning: "Refresh unavailable: 1",
		},
		{
			name: "message gone", status: http.StatusNotFound, discordCode: 10003,
			wantOutcome: "Unrecoverable: 1", wantWarning: "Attachment unrecoverable: 1",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := newDiscordCLIStore(t)
			tokensDir := filepath.Join(t.TempDir(), "tokens")
			require.NoError(discord.NewTokenManager(tokensDir).Save(t.Context(), discord.NewTokenRecord(testDiscordBotID, "archive-bot", testDiscordBotToken, "")))
			source, err := st.GetOrCreateSource("discord", testDiscordGuildA)
			require.NoError(err)
			conversationID, err := st.EnsureConversationWithType(source.ID, testDiscordChannel, "channel", "general")
			require.NoError(err)
			messageID, err := st.UpsertMessage(&store.Message{
				SourceID: source.ID, ConversationID: conversationID,
				SourceMessageID: "400000000000000001", MessageType: "discord",
			})
			require.NoError(err)
			signedURL := "https://cdn.discordapp.com/attachments/300000000000000001/500000000000000001/file.bin?hm=private-signature"
			require.NoError(st.ReplaceMessageDiscordAttachments(messageID, []store.AttachmentRef{{
				StoragePath: signedURL, SourceAttachmentID: "discord:500000000000000001",
			}}))
			api := newDiscordCLIServer(t)
			path := "/channels/" + testDiscordChannel + "/messages/400000000000000001"
			api.fail[path] = tt.status
			api.failCode[path] = tt.discordCode
			cmd := testBackfillDiscordMediaCmd(testDiscordRunner(t, st, tokensDir, api.server.URL))
			var output bytes.Buffer
			cmd.SetArgs([]string{testDiscordGuildA, "--only-incomplete"})
			cmd.SetOut(&output)
			cmd.SetErr(&output)

			require.NoError(cmd.Execute())
			assert.Contains(output.String(), tt.wantOutcome)
			assert.Contains(output.String(), "Attachment warnings: 1")
			assert.Contains(output.String(), tt.wantWarning)
			assert.NotContains(output.String(), "private-signature")
			assert.NotContains(output.String(), testDiscordBotToken)
		})
	}
}

func TestBackfillDiscordMediaUsesArchivedParticipantCount(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := newDiscordCLIStore(t)
	tokensDir := filepath.Join(t.TempDir(), "tokens")
	require.NoError(discord.NewTokenManager(tokensDir).Save(t.Context(), discord.NewTokenRecord(testDiscordBotID, "archive-bot", testDiscordBotToken, "")))
	source, err := st.GetOrCreateSource("discord", testDiscordGuildA)
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, testDiscordChannel, "channel", "general")
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE conversations SET participant_count = ? WHERE id = ?`), 20, conversationID)
	require.NoError(err)
	messageID, err := st.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: conversationID,
		SourceMessageID: "400000000000000001", MessageType: "discord",
	})
	require.NoError(err)
	require.NoError(st.ReplaceMessageDiscordAttachments(messageID, []store.AttachmentRef{{
		Filename: "file.bin", Size: 5, StoragePath: "discord:pending:500000000000000001",
		SourceAttachmentID: "discord:500000000000000001", MediaType: "document",
		State: attachmentpolicy.StatePending,
	}}))
	api := newDiscordCLIServer(t)
	api.messages[testDiscordChannel] = []discord.Message{{
		ID: "400000000000000001", ChannelID: testDiscordChannel,
		Attachments: []discord.Attachment{{ID: "500000000000000001", Filename: "file.bin", Size: 5}},
	}}
	runner := testDiscordRunner(t, st, tokensDir, api.server.URL, config.DiscordConfig{MediaMaxParticipants: 8})

	output := runDiscordMediaBackfill(t, runner, false)
	assert.Contains(output, "  Skipped: 1\n")
	var state, reason string
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`
		SELECT attachment_state, attachment_skip_reason FROM attachments WHERE message_id = ?
	`), messageID).Scan(&state, &reason))
	assert.Equal(string(attachmentpolicy.StateSkipped), state)
	assert.Equal(string(attachmentpolicy.SkipParticipantThreshold), reason)
}

func TestBackfillDiscordMediaUsesGuildMemberCountWhenArchivedCountIsUnderIt(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := newDiscordCLIStore(t)
	tokensDir := filepath.Join(t.TempDir(), "tokens")
	require.NoError(discord.NewTokenManager(tokensDir).Save(t.Context(), discord.NewTokenRecord(testDiscordBotID, "archive-bot", testDiscordBotToken, "")))
	source, err := st.GetOrCreateSource("discord", testDiscordGuildA)
	require.NoError(err)
	messageID := newDiscordPendingMediaMessage(t, st, source.ID)
	api := newDiscordCLIServer(t)
	// An ordinary guild channel archives no membership of its own, so only the
	// guild's own count can exclude its media.
	api.guildMemberCount = 12
	api.messages[testDiscordChannel] = []discord.Message{{
		ID: "400000000000000001", ChannelID: testDiscordChannel,
		Attachments: []discord.Attachment{{ID: "500000000000000001", Filename: "file.bin", Size: 5}},
	}}
	runner := testDiscordRunner(t, st, tokensDir, api.server.URL, config.DiscordConfig{MediaMaxParticipants: 8})

	output := runDiscordMediaBackfill(t, runner, false)
	assert.Contains(output, "  Skipped: 1\n")
	assert.NotContains(output, "Guild membership unavailable")
	state, reason := discordAttachmentOutcome(t, st, messageID)
	assert.Equal(string(attachmentpolicy.StateSkipped), state)
	assert.Equal(string(attachmentpolicy.SkipParticipantThreshold), reason)
}

func TestBackfillDiscordMediaFailsClosedWhenGuildMembershipIsUnreadable(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := newDiscordCLIStore(t)
	tokensDir := filepath.Join(t.TempDir(), "tokens")
	require.NoError(discord.NewTokenManager(tokensDir).Save(t.Context(), discord.NewTokenRecord(testDiscordBotID, "archive-bot", testDiscordBotToken, "")))
	source, err := st.GetOrCreateSource("discord", testDiscordGuildA)
	require.NoError(err)
	messageID := newDiscordPendingMediaMessage(t, st, source.ID)
	api := newDiscordCLIServer(t)
	api.fail["/guilds/"+testDiscordGuildA] = http.StatusForbidden
	api.failCode["/guilds/"+testDiscordGuildA] = 50001
	api.messages[testDiscordChannel] = []discord.Message{{
		ID: "400000000000000001", ChannelID: testDiscordChannel,
		Attachments: []discord.Attachment{{ID: "500000000000000001", Filename: "file.bin", Size: 5}},
	}}
	runner := testDiscordRunner(t, st, tokensDir, api.server.URL, config.DiscordConfig{MediaMaxParticipants: 8})
	cmd := testBackfillDiscordMediaCmd(runner)
	var output bytes.Buffer
	cmd.SetArgs([]string{testDiscordGuildA})
	cmd.SetOut(&output)
	cmd.SetErr(&output)

	require.NoError(cmd.Execute())
	assert.Contains(output.String(), "Skipped: 1")
	assert.Contains(output.String(), "Guild membership unavailable")
	state, reason := discordAttachmentOutcome(t, st, messageID)
	assert.Equal(string(attachmentpolicy.StateSkipped), state)
	assert.Equal(string(attachmentpolicy.SkipParticipantThreshold), reason)
}

// TestBackfillDiscordMediaArchivesGuildMembershipOutcome pins that the
// backfill's own guild lookup lands in the archive: an unreadable lookup marks
// the guild's rosters unresolved so purge retains rather than trusting a stale
// count, and a readable one clears the marker and reconciles the floor before
// the retry selection runs, so a guild that shrank releases what it excluded.
func TestBackfillDiscordMediaArchivesGuildMembershipOutcome(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := newDiscordCLIStore(t)
	tokensDir := filepath.Join(t.TempDir(), "tokens")
	require.NoError(discord.NewTokenManager(tokensDir).Save(t.Context(), discord.NewTokenRecord(testDiscordBotID, "archive-bot", testDiscordBotToken, "")))
	source, err := st.GetOrCreateSource("discord", testDiscordGuildA)
	require.NoError(err)
	messageID := newDiscordPendingMediaMessage(t, st, source.ID)
	conversationID, err := st.EnsureConversationWithType(source.ID, testDiscordChannel, "channel", "general")
	require.NoError(err)
	// A floor archived while the guild was large.
	require.NoError(st.SetConversationMetadata(conversationID, sql.NullString{
		String: `{"guild_id":"` + testDiscordGuildA + `","discord_channel_type":0,"member_count":40}`, Valid: true,
	}))
	api := newDiscordCLIServer(t)
	api.fail["/guilds/"+testDiscordGuildA] = http.StatusForbidden
	api.failCode["/guilds/"+testDiscordGuildA] = 50001
	api.messages[testDiscordChannel] = []discord.Message{{
		ID: "400000000000000001", ChannelID: testDiscordChannel,
		Attachments: []discord.Attachment{{ID: "500000000000000001", Filename: "file.bin", Size: 5}},
	}}
	runner := testDiscordRunner(t, st, tokensDir, api.server.URL, config.DiscordConfig{MediaMaxParticipants: 8})
	metadataOf := func() string {
		metadata, err := st.GetConversationMetadata(conversationID)
		require.NoError(err)
		return metadata.String
	}

	output := runDiscordMediaBackfill(t, runner, false)
	assert.Contains(output, "Guild membership unavailable")
	assert.Contains(output, "  Skipped: 1\n")
	state, reason := discordAttachmentOutcome(t, st, messageID)
	assert.Equal(string(attachmentpolicy.StateSkipped), state)
	assert.Equal(string(attachmentpolicy.SkipParticipantThreshold), reason)
	assert.JSONEq(`{"guild_id":"`+testDiscordGuildA+`","discord_channel_type":0,"member_count":40,"member_count_unknown":true}`,
		metadataOf(), "an unreadable lookup marks the roster unresolved and keeps the count for reference")
	candidates, err := st.ListAttachmentPolicyCandidates(t.Context())
	require.NoError(err)
	assert.Empty(candidates, "a skipped marker holds no stored media")

	delete(api.fail, "/guilds/"+testDiscordGuildA)
	delete(api.failCode, "/guilds/"+testDiscordGuildA)
	api.guildMemberCount = 5
	output = runDiscordMediaBackfill(t, runner, true)
	assert.NotContains(output, "Guild membership unavailable")
	assert.Contains(output, "  Messages processed: 1\n",
		"the readable lookup is archived before retry selection, so the shrunken guild's skip is revisited")
	assert.Contains(output, "  Skipped: 0\n")
	assert.JSONEq(`{"guild_id":"`+testDiscordGuildA+`","discord_channel_type":0,"member_count":5}`,
		metadataOf(), "a readable lookup clears the marker and lowers the archived floor")
}

func TestBackfillDiscordMediaReturnsCancellationAfterFinalMessage(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := newDiscordCLIStore(t)
	tokensDir := filepath.Join(t.TempDir(), "tokens")
	require.NoError(discord.NewTokenManager(tokensDir).Save(t.Context(), discord.NewTokenRecord(testDiscordBotID, "archive-bot", testDiscordBotToken, "")))
	source, err := st.GetOrCreateSource("discord", testDiscordGuildA)
	require.NoError(err)
	conversationID, err := st.EnsureConversationWithType(source.ID, testDiscordChannel, "channel", "general")
	require.NoError(err)
	messageID, err := st.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: conversationID,
		SourceMessageID: "400000000000000001", MessageType: "discord",
	})
	require.NoError(err)
	completedHash := strings.Repeat("ab", 32)
	require.NoError(st.ReplaceMessageDiscordAttachments(messageID, []store.AttachmentRef{{
		Filename: "complete.bin", Size: 100,
		StoragePath: completedHash[:2] + "/" + completedHash, ContentHash: completedHash,
		SourceAttachmentID: "discord:500000000000000001", MediaType: "document",
	}}))
	baseContext, cancel := context.WithCancel(t.Context())
	ctx := &cancelAfterFirstErrContext{Context: baseContext, cancel: cancel}
	runner := testDiscordRunner(t, st, tokensDir, newDiscordCLIServer(t).server.URL)

	var out strings.Builder
	runner.Out = &out
	err = runner.BackfillDiscordMedia(ctx, testDiscordGuildA, false)
	require.ErrorIs(err, context.Canceled)
	assert.Contains(out.String(), "  Messages processed: 1\n")
	assert.GreaterOrEqual(ctx.checks, 2, "cancellation must be checked after the final message")
}

func TestBackfillDiscordMediaAppliesChannelFilters(t *testing.T) {
	const (
		listed         = "300000000000000001"
		other          = "300000000000000002"
		listedThread   = "300000000000000003"
		otherThread    = "300000000000000004"
		overrideThread = "300000000000000005"
	)
	containers := []struct{ id, metadata string }{
		{listed, `{"discord_channel_type":0}`},
		{other, `{"discord_channel_type":0}`},
		{listedThread, `{"discord_channel_type":11,"parent_channel_id":"` + listed + `"}`},
		{otherThread, `{"discord_channel_type":11,"parent_channel_id":"` + other + `"}`},
		{overrideThread, `{"discord_channel_type":11,"parent_channel_id":"` + other + `"}`},
	}
	for _, tt := range []struct {
		name  string
		guild config.DiscordGuildConfig
		want  []string
	}{
		{
			name:  "exclude",
			guild: config.DiscordGuildConfig{Exclude: []string{other}},
			want:  []string{listed, listedThread},
		},
		{
			name:  "include",
			guild: config.DiscordGuildConfig{Include: []string{listed}},
			want:  []string{listed, listedThread},
		},
		{
			name: "thread overrides parent",
			guild: config.DiscordGuildConfig{
				Include: []string{listed, overrideThread}, Exclude: []string{other, listedThread},
			},
			want: []string{listed, overrideThread},
		},
		{
			name: "no filters",
			want: []string{listed, other, listedThread, otherThread, overrideThread},
		},
	} {
		for _, onlyIncomplete := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s/only incomplete %t", tt.name, onlyIncomplete), func(t *testing.T) {
				require := require.New(t)
				assert := assert.New(t)
				st := newDiscordCLIStore(t)
				tokensDir := filepath.Join(t.TempDir(), "tokens")
				require.NoError(discord.NewTokenManager(tokensDir).Save(t.Context(), discord.NewTokenRecord(testDiscordBotID, "archive-bot", testDiscordBotToken, "")))
				source, err := st.GetOrCreateSource("discord", testDiscordGuildA)
				require.NoError(err)
				api := newDiscordCLIServer(t)
				messageIDs := make(map[string]int64, len(containers))
				for i, container := range containers {
					sourceMessageID := fmt.Sprintf("40000000000000000%d", i+1)
					attachmentID := fmt.Sprintf("50000000000000000%d", i+1)
					conversationID, err := st.EnsureConversationWithType(source.ID, container.id, "channel", container.id)
					require.NoError(err)
					require.NoError(st.SetConversationMetadata(conversationID, sql.NullString{String: container.metadata, Valid: true}))
					messageID, err := st.UpsertMessage(&store.Message{
						SourceID: source.ID, ConversationID: conversationID,
						SourceMessageID: sourceMessageID, MessageType: "discord",
					})
					require.NoError(err)
					require.NoError(st.ReplaceMessageDiscordAttachments(messageID, []store.AttachmentRef{{
						Filename: "file.bin", Size: 5, StoragePath: "discord:pending:" + attachmentID,
						SourceAttachmentID: "discord:" + attachmentID, MediaType: "document",
						State: attachmentpolicy.StatePending,
					}}))
					messageIDs[container.id] = messageID
					api.messages[container.id] = []discord.Message{{
						ID: sourceMessageID, ChannelID: container.id,
						Attachments: []discord.Attachment{{
							ID: attachmentID, Filename: "file.bin", Size: 5,
							URL: "https://cdn.discordapp.com/attachments/" + container.id + "/" + attachmentID + "/file.bin",
						}},
					}}
				}

				var mu sync.Mutex
				var downloaded []string
				savedTransport := http.DefaultTransport
				t.Cleanup(func() { http.DefaultTransport = savedTransport })
				http.DefaultTransport = testTransport(func(req *http.Request) (*http.Response, error) {
					if req.URL.Host != "cdn.discordapp.com" {
						return savedTransport.RoundTrip(req)
					}
					mu.Lock()
					downloaded = append(downloaded, strings.Split(req.URL.Path, "/")[2])
					mu.Unlock()
					return &http.Response{
						StatusCode: http.StatusOK, Header: make(http.Header),
						Body: io.NopCloser(strings.NewReader("hello")), ContentLength: 5, Request: req,
					}, nil
				})
				runner := testDiscordRunner(t, st, tokensDir, api.server.URL, config.DiscordConfig{Guilds: map[string]config.DiscordGuildConfig{testDiscordGuildA: tt.guild}})

				output := runDiscordMediaBackfill(t, runner, onlyIncomplete)
				assert.Contains(output, fmt.Sprintf("  Messages processed: %d\n", len(tt.want)))
				assert.Contains(output, fmt.Sprintf("  Downloaded: %d\n", len(tt.want)))
				assert.ElementsMatch(tt.want, downloaded)
				requests := strings.Join(api.requestURIs(), "\n")
				for _, container := range containers {
					var state string
					require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(
						`SELECT attachment_state FROM attachments WHERE message_id = ?`,
					), messageIDs[container.id]).Scan(&state))
					if slices.Contains(tt.want, container.id) {
						assert.Equal(string(attachmentpolicy.StateStored), state, container.id)
					} else {
						assert.Equal(string(attachmentpolicy.StatePending), state, container.id)
						assert.NotContains(requests, "/channels/"+container.id+"/")
					}
				}
			})
		}
	}
}
