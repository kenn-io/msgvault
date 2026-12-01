package cmd

import (
	"bytes"
	"database/sql"
	"net/http"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/discord"
	"go.kenn.io/msgvault/internal/store"
)

func TestSyncDiscordNoArgumentContinuesAfterFailureInSourceIDOrder(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := newDiscordCLIStore(t)
	tokensDir := t.TempDir()
	require.NoError(discord.NewTokenManager(tokensDir).Save(discord.NewTokenRecord(testDiscordBotID, "archive-bot", testDiscordBotToken, "")))
	first, err := st.GetOrCreateSource("discord", testDiscordGuildA)
	require.NoError(err)
	second, err := st.GetOrCreateSource("discord", testDiscordGuildB)
	require.NoError(err)
	require.Less(first.ID, second.ID)
	api := newDiscordCLIServer(t)
	api.fail["/guilds/"+testDiscordGuildA] = http.StatusForbidden

	cmd := newSyncDiscordLocalCmd(testDiscordCommandDeps(t, st, tokensDir, api.server.URL))
	var output bytes.Buffer
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	err = cmd.Execute()
	require.ErrorContains(err, testDiscordGuildA)
	assert.Contains(output.String(), testDiscordGuildA)
	assert.Contains(output.String(), testDiscordGuildB)
	assert.NotContains(output.String(), testDiscordBotToken)

	requests := api.requestURIs()
	var guildRequests []string
	for _, request := range requests {
		if request == "/guilds/"+testDiscordGuildA || request == "/guilds/"+testDiscordGuildB {
			guildRequests = append(guildRequests, request)
		}
	}
	assert.Equal([]string{"/guilds/" + testDiscordGuildA, "/guilds/" + testDiscordGuildB}, guildRequests)
}

func TestSyncDiscordNoArgumentSkipsRetiredGuilds(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := newDiscordCLIStore(t)
	tokensDir := t.TempDir()
	require.NoError(discord.NewTokenManager(tokensDir).Save(discord.NewTokenRecord(testDiscordBotID, "archive-bot", testDiscordBotToken, "")))
	retired, err := st.GetOrCreateSource("discord", testDiscordGuildA)
	require.NoError(err)
	active, err := st.GetOrCreateSource("discord", testDiscordGuildB)
	require.NoError(err)
	_, err = st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{
		FromSourceID: retired.ID,
		IntoSourceID: active.ID,
	})
	require.NoError(err)
	historical, err := resolveDiscordSources(st, "")
	require.NoError(err)
	assert.Len(historical, 2, "history-oriented selection retains both source records")
	api := newDiscordCLIServer(t)

	cmd := newSyncDiscordLocalCmd(testDiscordCommandDeps(t, st, tokensDir, api.server.URL))
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	require.NoError(cmd.Execute())

	var guildRequests []string
	for _, request := range api.requestURIs() {
		if request == "/guilds/"+testDiscordGuildA || request == "/guilds/"+testDiscordGuildB {
			guildRequests = append(guildRequests, request)
		}
	}
	assert.Equal([]string{"/guilds/" + testDiscordGuildB}, guildRequests)
}

func TestSyncDiscordExplicitRetiredGuildFailsBeforeCredentialLookup(t *testing.T) {
	require := require.New(t)
	st := newDiscordCLIStore(t)
	retired, err := st.GetOrCreateSource("discord", testDiscordGuildA)
	require.NoError(err)
	active, err := st.GetOrCreateSource("discord", testDiscordGuildB)
	require.NoError(err)
	_, err = st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{
		FromSourceID: retired.ID,
		IntoSourceID: active.ID,
	})
	require.NoError(err)
	api := newDiscordCLIServer(t)

	cmd := newSyncDiscordLocalCmd(testDiscordCommandDeps(t, st, t.TempDir(), api.server.URL))
	cmd.SetArgs([]string{testDiscordGuildA})
	err = cmd.Execute()
	require.ErrorIs(err, store.ErrSourceRetired)
	require.NotContains(err.Error(), "credential")
}

func TestSyncDiscordResolvesAliasSelector(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := newDiscordCLIStore(t)
	tokensDir := t.TempDir()
	require.NoError(discord.NewTokenManager(tokensDir).Save(discord.NewTokenRecord(testDiscordBotID, "archive-bot", testDiscordBotToken, "")))
	source, err := st.GetOrCreateSource("discord", testDiscordGuildA)
	require.NoError(err)
	alias := "Archive Guild"
	_, err = st.UpdateSourceSettingsContext(t.Context(), source.ID, store.SourceSettingsUpdate{Alias: &alias})
	require.NoError(err)
	api := newDiscordCLIServer(t)

	cmd := newSyncDiscordLocalCmd(testDiscordCommandDeps(t, st, tokensDir, api.server.URL))
	cmd.SetArgs([]string{"archive guild"})
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	require.NoError(cmd.Execute())

	var guildRequests []string
	for _, request := range api.requestURIs() {
		if request == "/guilds/"+testDiscordGuildA {
			guildRequests = append(guildRequests, request)
		}
	}
	assert.Equal([]string{"/guilds/" + testDiscordGuildA}, guildRequests)
}

func TestResolveDiscordSourcesResolvesAliasSelector(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := newDiscordCLIStore(t)
	source, err := st.GetOrCreateSource("discord", testDiscordGuildA)
	require.NoError(err)
	alias := "Archive Guild"
	_, err = st.UpdateSourceSettingsContext(t.Context(), source.ID, store.SourceSettingsUpdate{Alias: &alias})
	require.NoError(err)

	sources, err := resolveDiscordSources(st, "archive guild")
	require.NoError(err)
	require.Len(sources, 1)
	assert.Equal(source.ID, sources[0].ID)
}

func TestSyncDiscordResolvesUnambiguousDisplayNameAndForwardsBounds(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := newDiscordCLIStore(t)
	tokensDir := t.TempDir()
	require.NoError(discord.NewTokenManager(tokensDir).Save(discord.NewTokenRecord(testDiscordBotID, "archive-bot", testDiscordBotToken, "")))
	source, err := st.GetOrCreateSource("discord", testDiscordGuildA)
	require.NoError(err)
	require.NoError(st.UpdateSourceDisplayName(source.ID, "Alpha Guild"))
	require.NoError(st.UpdateSourceOAuthApp(t.Context(), source.ID, sql.NullString{}))
	runID, err := st.StartSync(source.ID, "discord")
	require.NoError(err)
	require.NoError(st.CompleteSync(runID, "not-json"), "--full must ignore malformed stored state")
	api := newDiscordCLIServer(t)
	api.messages[testDiscordChannel] = []discord.Message{{
		ID: "400000000000000001", ChannelID: testDiscordChannel, GuildID: testDiscordGuildA,
		Author:  discord.User{ID: "500000000000000001", Username: "synthetic-user"},
		Content: "older than lower bound", Timestamp: time.Date(2018, 1, 1, 0, 0, 0, 0, time.UTC),
	}}

	cmd := newSyncDiscordLocalCmd(testDiscordCommandDeps(t, st, tokensDir, api.server.URL))
	var output bytes.Buffer
	cmd.SetArgs([]string{"Alpha Guild", "--full", "--after", "2026-01-01"})
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	require.NoError(cmd.Execute())
	assert.Contains(output.String(), "Alpha Guild")
	assert.NotContains(output.String(), testDiscordBotToken)
	var messageCount int
	require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COUNT(*) FROM messages WHERE source_id = ?"), source.ID).Scan(&messageCount))
	assert.Zero(messageCount, "--after must exclude earlier Discord messages")
}

func TestSyncDiscordReportsSanitizedCatalogAndContainerAccessIssues(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := newDiscordCLIStore(t)
	tokensDir := t.TempDir()
	require.NoError(discord.NewTokenManager(tokensDir).Save(discord.NewTokenRecord(testDiscordBotID, "archive-bot", testDiscordBotToken, "")))
	_, err := st.GetOrCreateSource("discord", testDiscordGuildA)
	require.NoError(err)
	api := newDiscordCLIServer(t)
	api.fail["/channels/"+testDiscordChannel+"/users/@me/threads/archived/private"] = http.StatusForbidden
	api.fail["/channels/"+testDiscordChannel+"/messages"] = http.StatusForbidden

	cmd := newSyncDiscordLocalCmd(testDiscordCommandDeps(t, st, tokensDir, api.server.URL))
	var output bytes.Buffer
	cmd.SetArgs([]string{testDiscordGuildA})
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	require.NoError(cmd.Execute())
	assert.Contains(output.String(), "Private archived threads unavailable")
	assert.Contains(output.String(), "Container inaccessible")
	assert.Contains(output.String(), testDiscordChannel)
	assert.Contains(output.String(), "HTTP 403")
	assert.NotContains(output.String(), "synthetic failure")
	assert.NotContains(output.String(), testDiscordBotToken)
}

func TestSyncDiscordWarnsWhenGuildMembershipIsUnavailable(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := newDiscordCLIStore(t)
	tokensDir := t.TempDir()
	require.NoError(discord.NewTokenManager(tokensDir).Save(discord.NewTokenRecord(testDiscordBotID, "archive-bot", testDiscordBotToken, "")))
	_, err := st.GetOrCreateSource("discord", testDiscordGuildA)
	require.NoError(err)
	api := newDiscordCLIServer(t)
	api.guildMemberCount = 0
	deps := testDiscordCommandDeps(t, st, tokensDir, api.server.URL)
	deps.providerConfig = func() config.DiscordConfig {
		return config.DiscordConfig{MediaMaxParticipants: 8}
	}

	cmd := newSyncDiscordLocalCmd(deps)
	var output bytes.Buffer
	cmd.SetArgs([]string{testDiscordGuildA})
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	require.NoError(cmd.Execute(), "unreadable membership restricts media, it does not fail the sync")
	assert.Contains(output.String(), "Guild membership unavailable")
	assert.Contains(output.String(), testDiscordGuildA)
	assert.NotContains(output.String(), testDiscordBotToken)
}

func TestSyncDiscordRebuildsCacheAfterPartialDurableImportFailure(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := newDiscordCLIStore(t)
	tokensDir := t.TempDir()
	require.NoError(discord.NewTokenManager(tokensDir).Save(discord.NewTokenRecord(testDiscordBotID, "archive-bot", testDiscordBotToken, "")))
	source, err := st.GetOrCreateSource("discord", testDiscordGuildA)
	require.NoError(err)
	require.NoError(st.UpdateSourceDisplayName(source.ID, "Alpha Guild"))
	require.NoError(st.UpdateSourceOAuthApp(t.Context(), source.ID, sql.NullString{}))
	installFailingDiscordParticipantTrigger(t, st)
	api := newDiscordCLIServer(t)
	api.messages[testDiscordChannel] = []discord.Message{{
		ID: "400000000000000001", ChannelID: testDiscordChannel, GuildID: testDiscordGuildA,
		Author:    discord.User{ID: "500000000000000001", Username: "synthetic-user"},
		Content:   "durable before the later failure",
		Timestamp: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC),
	}}
	deps := testDiscordCommandDeps(t, st, tokensDir, api.server.URL)
	rebuilds := 0
	deps.rebuildCache = func(string) error {
		rebuilds++
		return nil
	}

	cmd := newSyncDiscordLocalCmd(deps)
	cmd.SetArgs([]string{testDiscordGuildA})
	err = cmd.Execute()
	require.ErrorContains(err, "synthetic participant persistence failure")
	var messageCount int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind("SELECT COUNT(*) FROM messages WHERE source_id = ?"), source.ID,
	).Scan(&messageCount))
	assert.Zero(messageCount, "the failed page keeps none of its messages")
	var participantCount int
	require.NoError(st.DB().QueryRowContext(
		t.Context(),
		st.Rebind("SELECT COUNT(*) FROM participant_identifiers WHERE identifier_value = ?"), "500000000000000001",
	).Scan(&participantCount))
	assert.Equal(1, participantCount, "participants commit before the page, so the failed attempt still wrote")
	assert.Equal(1, rebuilds, "a failed importer attempt with durable writes must refresh analytics")
}

func TestSyncDiscordRebuildsCacheAfterRepairBeforeSyncSetupFailure(t *testing.T) {
	for _, tt := range []struct {
		name         string
		invalidState bool
		wantError    string
		wantRepaired bool
	}{
		{"invalid saved state", true, "load last successful Discord sync state", true},
		// Another sync owns the source, so the import stops before rewriting
		// its messages.
		{"active sync", false, "acquire Discord sync execution", false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			st := newDiscordCLIStore(t)
			tokensDir := t.TempDir()
			require.NoError(discord.NewTokenManager(tokensDir).Save(discord.NewTokenRecord(testDiscordBotID, "archive-bot", testDiscordBotToken, "")))
			source, err := st.GetOrCreateSource("discord", testDiscordGuildA)
			require.NoError(err)
			conversationID, err := st.EnsureConversationWithType(source.ID, testDiscordChannel, "channel", "general")
			require.NoError(err)
			messageID, err := st.UpsertMessage(&store.Message{
				SourceID: source.ID, ConversationID: conversationID, SourceMessageID: "400000000000000001",
				MessageType: "discord",
			})
			require.NoError(err)
			require.NoError(st.UpsertMessageRawWithFormat(messageID,
				[]byte(`{"id":"400000000000000001","type":0,"flags":8192}`), "discord_json"))
			runID, err := st.StartSync(source.ID, "discord")
			require.NoError(err)
			if tt.invalidState {
				require.NoError(st.CompleteSync(runID, "not-json"))
			}
			api := newDiscordCLIServer(t)
			deps := testDiscordCommandDeps(t, st, tokensDir, api.server.URL)
			rebuilds := 0
			deps.rebuildCache = func(string) error {
				rebuilds++
				return nil
			}
			cmd := newSyncDiscordLocalCmd(deps)
			cmd.SetArgs([]string{testDiscordGuildA})
			var output bytes.Buffer
			cmd.SetOut(&output)
			cmd.SetErr(&output)

			err = cmd.Execute()
			require.ErrorContains(err, tt.wantError)
			if !tt.invalidState {
				require.ErrorIs(err, store.ErrSyncAlreadyActive)
			}
			metadata, err := st.GetMessageMetadata(messageID)
			require.NoError(err)
			if !tt.wantRepaired {
				assert.False(metadata.Valid, "an import without source ownership must not repair messages")
				assert.Zero(rebuilds, "an import that repaired nothing must not rebuild analytics")
				return
			}
			assert.JSONEq(`{"discord_message_type":0,"discord_message_flags":8192}`, metadata.String)
			assert.Equal(1, rebuilds, "repair writes must refresh analytics even if sync setup fails")
		})
	}
}

func installFailingDiscordParticipantTrigger(t *testing.T, st *store.Store) {
	t.Helper()
	var err error
	if st.IsPostgreSQL() {
		_, err = st.DB().ExecContext(t.Context(), `
			CREATE OR REPLACE FUNCTION fail_discord_conversation_participant()
			RETURNS trigger AS $$
			BEGIN
				RAISE EXCEPTION 'synthetic participant persistence failure';
				RETURN NEW;
			END;
			$$ LANGUAGE plpgsql;

			CREATE TRIGGER fail_discord_conversation_participant
			BEFORE INSERT ON conversation_participants
			FOR EACH ROW
			EXECUTE FUNCTION fail_discord_conversation_participant();
		`)
	} else {
		_, err = st.DB().ExecContext(t.Context(), `
			CREATE TRIGGER fail_discord_conversation_participant
			BEFORE INSERT ON conversation_participants
			BEGIN
				SELECT RAISE(ABORT, 'synthetic participant persistence failure');
			END
		`)
	}
	require.NoError(t, err)
}

func TestResolveDiscordSourcesRejectsAmbiguousDisplayName(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := newDiscordCLIStore(t)
	for _, guildID := range []string{testDiscordGuildA, testDiscordGuildB} {
		source, err := st.GetOrCreateSource("discord", guildID)
		require.NoError(err)
		require.NoError(st.UpdateSourceDisplayName(source.ID, "Shared Name"))
	}

	_, err := resolveDiscordSources(st, "Shared Name")
	require.ErrorContains(err, "ambiguous")

	all, err := resolveDiscordSources(st, "")
	require.NoError(err)
	assert.True(sort.SliceIsSorted(all, func(i, j int) bool { return all[i].ID < all[j].ID }))
}

func TestSyncDiscordReportsChannelAPIError(t *testing.T) {
	st := newDiscordCLIStore(t)
	tokensDir := t.TempDir()
	require.NoError(t, discord.NewTokenManager(tokensDir).Save(discord.NewTokenRecord(testDiscordBotID, "archive-bot", testDiscordBotToken, "")))
	_, err := st.GetOrCreateSource("discord", testDiscordGuildA)
	require.NoError(t, err)
	api := newDiscordCLIServer(t)
	api.fail["/channels/"+testDiscordChannel+"/messages"] = http.StatusBadRequest
	cmd := newSyncDiscordLocalCmd(testDiscordCommandDeps(t, st, tokensDir, api.server.URL))
	var output bytes.Buffer
	cmd.SetArgs([]string{testDiscordGuildA})
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	require.NoError(t, cmd.Execute())
	assert.Contains(t, output.String(), "Container sync failed")
	assert.Contains(t, output.String(), "general ("+testDiscordChannel+")")
	assert.Contains(t, output.String(), "HTTP 400")
	assert.Contains(t, output.String(), "Errors: 1")
	assert.NotContains(t, output.String(), testDiscordBotToken)
}

func TestSyncDiscordReportsArchiveAPIError(t *testing.T) {
	st := newDiscordCLIStore(t)
	tokensDir := t.TempDir()
	require.NoError(t, discord.NewTokenManager(tokensDir).Save(discord.NewTokenRecord(testDiscordBotID, "archive-bot", testDiscordBotToken, "")))
	_, err := st.GetOrCreateSource("discord", testDiscordGuildA)
	require.NoError(t, err)
	api := newDiscordCLIServer(t)
	api.fail["/channels/"+testDiscordChannel+"/threads/archived/public"] = http.StatusBadRequest
	cmd := newSyncDiscordLocalCmd(testDiscordCommandDeps(t, st, tokensDir, api.server.URL))
	var output bytes.Buffer
	cmd.SetArgs([]string{testDiscordGuildA})
	cmd.SetOut(&output)
	cmd.SetErr(&output)
	require.NoError(t, cmd.Execute())
	assert.Contains(t, output.String(), "Public archived threads unavailable")
	assert.Contains(t, output.String(), "general ("+testDiscordChannel+")")
	assert.Contains(t, output.String(), "HTTP 400")
	assert.Contains(t, output.String(), "Errors: 1")
	assert.NotContains(t, output.String(), testDiscordBotToken)
}
