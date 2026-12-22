package discord

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImporterNamesChannelMentionsFromGuildChannelList(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewSQLiteTestStore(t)
	general := importerTestChannel("300", "general")
	api := newImporterFakeAPI(general)
	api.messages["300"] = []Message{
		importerTestMessage("104", "300", "see <#999> about `<#1512437565557309442>`"),
		importerTestMessage("103", "300", "please ask in <#1512437565557309442> first"),
	}
	importer := newTestImporter(st, api)
	bodyOf := func(sourceID int64, id string) string {
		t.Helper()
		message, err := st.GetMessageContext(t.Context(), messageIDBySource(t, st, sourceID, id))
		require.NoError(err)
		return message.Body
	}

	// The first run cannot name the channel, like an archive written before
	// mentions were looked up in the guild's channel list.
	summary, err := importer.Import(t.Context(), ImportOptions{GuildID: "200"})
	require.NoError(err)
	assert.Equal("please ask in <#1512437565557309442> first", bodyOf(summary.SourceID, "103"))

	api.channels = []Channel{general, importerTestChannel("1512437565557309442", "ops-alerts")}
	_, err = importer.Import(t.Context(), ImportOptions{GuildID: "200", Full: true})
	require.NoError(err)

	assert.Equal("please ask in #ops-alerts first", bodyOf(summary.SourceID, "103"))
	assert.Equal("see <#999> about `<#1512437565557309442>`", bodyOf(summary.SourceID, "104"))
	matches, total, err := st.SearchMessagesContext(t.Context(), "ops-alerts", 0, 10)
	require.NoError(err)
	assert.Equal(int64(1), total)
	require.Len(matches, 1)
	assert.Equal("please ask in #ops-alerts first", matches[0].Snippet)
}

func TestImporterPrefersMessageChannelNames(t *testing.T) {
	require := require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	api := newImporterFakeAPI(importerTestChannel("300", "general"))
	message := importerTestMessage("103", "300", "from <#300> and <#500>")
	message.MentionChannels = []ChannelMention{{ID: "300", Name: "announcements"}, {ID: "500", Name: "releases"}}
	api.messages["300"] = []Message{message}

	summary, err := newTestImporter(st, api).Import(t.Context(), ImportOptions{GuildID: "200"})
	require.NoError(err)
	got, err := st.GetMessageContext(t.Context(), messageIDBySource(t, st, summary.SourceID, "103"))
	require.NoError(err)
	assert.Equal(t, "from #announcements and #releases", got.Body)
}

func TestPublicChannelImportNamesOnlySelectedChannels(t *testing.T) {
	require := require.New(t)
	st := testutil.NewSQLiteTestStore(t)
	api := newImporterFakeAPI(importerTestChannel("300", "general"), importerTestChannel("301", "private-plans"))
	api.messages["300"] = []Message{importerTestMessage("103", "300", "from <#300> to <#301>")}

	summary, err := newTestImporter(st, api).Import(t.Context(), ImportOptions{
		GuildID: "200", PublicChannels: []string{"300"},
	})
	require.NoError(err)
	got, err := st.GetMessageContext(t.Context(), messageIDBySource(t, st, summary.SourceID, "103"))
	require.NoError(err)
	assert.Equal(t, "from #general to <#301>", got.Body)
}
