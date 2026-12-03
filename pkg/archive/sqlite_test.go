//go:build cgo

package archive_test

import (
	"database/sql"
	"fmt"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/pkg/archive"
)

func TestSQLiteArchiveReadsExistingMail(t *testing.T) {
	require := require.New(t)
	path := filepath.Join(t.TempDir(), "archive.db")
	require.NoError(archive.SetupSQLite(t.Context(), path))
	st, err := store.Open(path)
	require.NoError(err)
	source, err := st.GetOrCreateSource("gmail", "reader@example.com")
	require.NoError(err)
	conversation, err := st.EnsureConversation(t.Context(), source.ID, "mail-thread", "Observatory")
	require.NoError(err)
	id, err := st.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: conversation, SourceMessageID: "mail-1", MessageType: "email",
		Subject: sql.NullString{String: "Observatory", Valid: true},
	})
	require.NoError(err)
	require.NoError(st.UpsertMessageBody(id, sql.NullString{String: "The telescope is ready.", Valid: true}, sql.NullString{}))
	require.NoError(st.UpsertFTS(id, "Observatory", "The telescope is ready.", "", "", ""))
	require.NoError(st.Close())
	runtime, err := archive.OpenSQLite(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(runtime.Close()) })
	searchIDs(t, runtime, "telescope", 1)
	require.NoError(runtime.PurgeSource(t.Context(), source.ID))
	require.NoError(runtime.PurgeSource(t.Context(), source.ID), "retry after successful purge")
	searchIDs(t, runtime, "telescope", 0)
}

func TestOpenSQLiteRequiresExistingArchive(t *testing.T) {
	require := require.New(t)
	dir := filepath.Join(t.TempDir(), "missing")
	_, err := archive.OpenSQLite(t.Context(), filepath.Join(dir, "archive.db"))
	require.ErrorIs(err, fs.ErrNotExist)
	_, err = os.Stat(dir)
	require.ErrorIs(err, fs.ErrNotExist, "opening must not create the archive directory")
	_, err = archive.OpenSQLite(t.Context(), "postgres://archive.invalid/msgvault")
	require.ErrorContains(err, "use Open for PostgreSQL")
	require.ErrorContains(archive.SetupSQLite(t.Context(), "postgres://archive.invalid/msgvault"), "use Setup for PostgreSQL")
}

func TestSQLiteArchiveRequiresSourceLifecycleSetup(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	path := filepath.Join(t.TempDir(), "archive.db")
	require.NoError(archive.SetupSQLite(t.Context(), path))
	st, err := store.Open(path)
	require.NoError(err)
	t.Cleanup(func() { assert.NoError(st.Close()) })
	source, err := st.GetOrCreateSource("mbox", "history@example.com")
	require.NoError(err)
	// Version 8 predates source lifecycle tables. Keep that historical marker
	// literal so omitting the version bump makes runtime opening fail this test.
	_, err = st.DB().ExecContext(t.Context(), "UPDATE archive_metadata SET value = '8' WHERE key = 'schema_version'")
	require.NoError(err)
	_, err = st.DB().ExecContext(t.Context(), "DROP TABLE source_settings")
	require.NoError(err)

	runtime, err := archive.OpenSQLite(t.Context(), path)
	if runtime != nil {
		t.Cleanup(func() { assert.NoError(runtime.Close()) })
	}
	require.ErrorContains(err, "run setup")
	var version string
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT value FROM archive_metadata WHERE key = 'schema_version'").Scan(&version))
	assert.Equal("8", version, "runtime opening must not certify an upgrade")
	var tables int
	require.NoError(st.DB().QueryRowContext(t.Context(), "SELECT count(*) FROM sqlite_master WHERE name = 'source_settings'").Scan(&tables))
	assert.Zero(tables, "runtime opening must not create the missing table")

	require.NoError(archive.SetupSQLite(t.Context(), path))
	runtime, err = archive.OpenSQLite(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { assert.NoError(runtime.Close()) })
	sources, err := runtime.Store().ListSources("")
	require.NoError(err)
	require.Len(sources, 1)
	assert.Equal(source.ID, sources[0].ID)
	assert.Equal("history@example.com", sources[0].Identifier)
}

func TestSlackCallerSelectsPrivateConversation(t *testing.T) {
	require := require.New(t)
	path := filepath.Join(t.TempDir(), "archive.db")
	require.NoError(archive.SetupSQLite(t.Context(), path))
	runtime, err := archive.OpenSQLite(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(runtime.Close()) })
	peer := &slackPeer{rootTS: fmt.Sprintf("%d.000001", time.Now().Add(-time.Hour).Unix())}
	server := httptest.NewServer(http.HandlerFunc(peer.serve))
	defer server.Close()
	credential := archive.SlackCredential{Token: "broad", BaseURL: server.URL}
	channels, err := archive.SlackChannels(t.Context(), credential, "TPUBLIC")
	require.NoError(err)
	require.Contains(channels, archive.Channel{ID: "CPRIVATE", Name: "private", IsPrivate: true})
	opts := archive.SlackSync{Credential: credential, Options: archive.SlackOptions{
		ChannelIDs: []string{"CPRIVATE"}, NoThreads: true, NoMedia: true, ExcludePrivateChannels: true,
	}}
	summary, err := runtime.SyncSlack(t.Context(), opts)
	require.NoError(err)
	require.Zero(summary.MessagesAdded)
	opts.Options.ExcludePrivateChannels = false
	summary, err = runtime.SyncSlack(t.Context(), opts)
	require.NoError(err)
	require.Equal(1, summary.MessagesAdded)
	searchIDs(t, runtime, "telescope", 1)
}

func TestSQLiteRuntimeCollectsAcrossCredentialReplacement(t *testing.T) {
	require := require.New(t)
	path := filepath.Join(t.TempDir(), "archive.db")
	require.NoError(archive.SetupSQLite(t.Context(), path))
	st, err := store.Open(path)
	require.NoError(err)
	source, err := st.GetOrCreateSource("slack", "TEXAMPLE:UEXAMPLE")
	require.NoError(err)
	conversation, err := st.EnsureConversation(t.Context(), source.ID, "CEXAMPLE", "Announcements")
	require.NoError(err)
	id, err := st.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: conversation, SourceMessageID: "1704110400.000001", MessageType: "slack",
		Subject: sql.NullString{String: "Launch", Valid: true},
	})
	require.NoError(err)
	require.NoError(st.UpsertMessageBody(id, sql.NullString{String: "The observatory opens tomorrow.", Valid: true}, sql.NullString{}))
	require.NoError(st.UpsertFTS(id, "Launch", "The observatory opens tomorrow.", "", "", ""))
	require.NoError(st.Close())
	runtime, err := archive.OpenSQLite(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(runtime.Close()) })
	exerciseSlackReplacement(t, runtime)
	exerciseDiscordCollection(t, runtime)
}

// An archive set up before chat discovery has no chat member index. Runtime
// opens must refuse it until setup runs the migration that builds the index.
func TestOpenSQLiteRequiresSetupForChatMembers(t *testing.T) {
	require := require.New(t)
	path := filepath.Join(t.TempDir(), "archive.db")
	require.NoError(archive.SetupSQLite(t.Context(), path))
	st, err := store.Open(path)
	require.NoError(err)
	source, err := st.GetOrCreateSource("beeper", "upgrade-account")
	require.NoError(err)
	chat, err := st.EnsureConversationWithType(source.ID, "upgrade-room", "direct_chat", "")
	require.NoError(err)
	sender, err := st.EnsureParticipant("sender@example.com", "Upgrade Sender", "example.com")
	require.NoError(err)
	_, err = st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: chat, SourceMessageID: "before",
		MessageType: "beeper", SenderID: sql.NullInt64{Int64: sender, Valid: true}})
	require.NoError(err)
	for _, statement := range []string{
		"DROP TRIGGER trg_chat_members_messages_update", "DROP TRIGGER trg_chat_members_messages_delete",
		"DROP TRIGGER trg_chat_members_recipients_update", "DROP TRIGGER trg_chat_members_recipients_delete",
		"DROP TRIGGER trg_chat_members_conversation_type", "DROP INDEX idx_messages_source_owner",
		"DROP TABLE chat_members", "DROP TABLE chat_members_dirty", "DROP TABLE chat_anchors",
		"DELETE FROM applied_migrations WHERE name = 'chat_members_v1'",
		// Schema version 11 is the last one without the chat member index.
		"UPDATE archive_metadata SET value = '11' WHERE key = 'schema_version'",
	} {
		_, err = st.DB().ExecContext(t.Context(), statement)
		require.NoError(err, statement)
	}
	require.NoError(st.Close())

	_, err = archive.OpenSQLite(t.Context(), path)
	require.ErrorContains(err, "run setup")
	require.NoError(archive.SetupSQLite(t.Context(), path))
	runtime, err := archive.OpenSQLite(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(runtime.Close()) })
	page, err := runtime.Store().SearchChatsContext(t.Context(), store.ChatDiscoveryQuery{Query: "Upgrade Sender"})
	require.NoError(err)
	require.Len(page.Results, 1)
	require.Equal(chat, page.Results[0].ConversationID)
	_, err = runtime.Store().UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: chat,
		SourceMessageID: "after", MessageType: "beeper"})
	require.NoError(err)
}

// An archive upgraded from before room policy has chat rooms without policy
// rows, which default search hides. Setup must give them their rows.
func TestSetupSQLiteInitializesPolicyForUpgradedChatRooms(t *testing.T) {
	require := require.New(t)
	path := filepath.Join(t.TempDir(), "archive.db")
	require.NoError(archive.SetupSQLite(t.Context(), path))
	st, err := store.Open(path)
	require.NoError(err)
	source, err := st.GetOrCreateSource("slack", "T0SYNTHETIC")
	require.NoError(err)
	conversation, err := st.EnsureConversation(t.Context(), source.ID, "general", "General")
	require.NoError(err)
	id, err := st.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: conversation, SourceMessageID: "chat-1", MessageType: "slack",
		Subject: sql.NullString{String: "Observatory", Valid: true},
	})
	require.NoError(err)
	require.NoError(st.UpsertFTS(id, "Observatory", "The telescope is ready.", "", "", ""))
	// Simulate rows written before the conversation policy table existed.
	_, err = st.DB().ExecContext(t.Context(), `DELETE FROM conversation_policy`)
	require.NoError(err)
	require.NoError(st.Close())

	require.NoError(archive.SetupSQLite(t.Context(), path))
	runtime, err := archive.OpenSQLite(t.Context(), path)
	require.NoError(err)
	t.Cleanup(func() { require.NoError(runtime.Close()) })
	searchIDs(t, runtime, "telescope", 1)
}

func TestSQLitePolicySetupReadiness(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archive.db")
	setup := func() error { return archive.SetupSQLite(t.Context(), path) }
	require.NoError(t, setup())
	st, err := store.Open(path)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, st.Close()) })
	exercisePolicySetup(t, st, setup, func() (*archive.Archive, error) {
		return archive.OpenSQLite(t.Context(), path)
	})
}

// Activity can age out of its window while nothing runs. Setup must expire
// such a room, as CLI startup does, rather than keep it full.
func TestSetupSQLiteExpiresActivityThatAgedOut(t *testing.T) {
	require := require.New(t)
	path := filepath.Join(t.TempDir(), "archive.db")
	require.NoError(archive.SetupSQLite(t.Context(), path))
	st, err := store.Open(path)
	require.NoError(err)
	source, err := st.GetOrCreateSource("slack", "T0SYNTHETIC")
	require.NoError(err)
	room, err := st.EnsureConversation(t.Context(), source.ID, "large", "Large room")
	require.NoError(err)
	require.NoError(st.SetConversationMemberCount(room, 25))
	now := time.Now().UTC()
	_, err = st.UpsertMessage(&store.Message{
		SourceID: source.ID, ConversationID: room, SourceMessageID: "own", MessageType: "slack",
		IsFromMe: true, SentAt: sql.NullTime{Time: now.Add(-36 * time.Hour), Valid: true},
	})
	require.NoError(err)
	settings := conversationpolicy.RecommendedSettings()
	settings.ActivityWindowDays = 1
	// Classified two days ago, when the own message was recent.
	_, err = st.ConfigureConversationPolicy(t.Context(), settings, now.Add(-30*time.Hour))
	require.NoError(err)
	require.Equal(conversationpolicy.Full, policyTier(t, st, room))
	require.NoError(st.Close())

	require.NoError(archive.SetupSQLite(t.Context(), path))
	st, err = store.Open(path)
	require.NoError(err)
	defer func() { _ = st.Close() }()
	require.Equal(conversationpolicy.Cold, policyTier(t, st, room), "the own message is now outside the activity window")
}

func policyTier(t *testing.T, st *store.Store, room int64) conversationpolicy.Tier {
	t.Helper()
	rows, err := st.ListConversationPolicies(t.Context())
	require.NoError(t, err)
	for _, row := range rows {
		if row.ConversationID == room {
			return row.EffectiveTier
		}
	}
	require.FailNow(t, "missing policy row")
	return ""
}

func TestProgressKeepsSlackStateAfterClockRollback(t *testing.T) {
	path := filepath.Join(t.TempDir(), "archive.db")
	require.NoError(t, archive.SetupSQLite(t.Context(), path))
	runtime, err := archive.OpenSQLite(t.Context(), path)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, runtime.Close()) })
	st := runtime.Store()
	source, err := st.GetOrCreateSource("slack", "workspace")
	require.NoError(t, err)
	first, err := st.StartSyncContext(t.Context(), source.ID, "slack")
	require.NoError(t, err)
	require.NoError(t, st.CompleteSyncContext(t.Context(), first, `{"principal_id":"first"}`))
	_, err = st.DB().ExecContext(t.Context(), st.Rebind(`UPDATE sync_runs SET started_at = ? WHERE id = ?`), time.Now().UTC().Add(time.Hour), first)
	require.NoError(t, err)
	second, err := st.StartSyncContext(t.Context(), source.ID, "slack")
	require.NoError(t, err)
	before, err := runtime.Progress(t.Context(), source.ID)
	require.NoError(t, err)
	require.NotNil(t, before.Slack)
	assert.Equal(t, "first", before.Slack.PrincipalID)
	require.NoError(t, st.CompleteSyncContext(t.Context(), second, `{"principal_id":"second"}`))
	after, err := runtime.Progress(t.Context(), source.ID)
	require.NoError(t, err)
	assert.Equal(t, before, after)
}
