package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/config"
)

// The daemon-only CLI model means a command missing from the run allowlist
// fails end-to-end with no compile-time signal, while internal workers and
// direct-API commands (like person brief/track) must stay rejected.
func TestCLIRunCommandAllowlist(t *testing.T) {
	t.Parallel()

	allowed := [][]string{
		{"activity", "build"},
		{"import-discord-package", "--no-default-identity", "/package"},
		{"embeddings", "optimize"},
		{"source", "feeds", "add", "https://example.com/feed.xml"},
		{"source", "feeds", "add", "--opml", "/subscriptions.opml"},
		{"source", "feeds", "list", "--all", "--json"},
		{"source", "feeds", "remove", "https://example.com/feed.xml"},
		{"source", "feeds", "sync", "--full"},
		{"source", "github", "sync"},
		{"source", "caldav", "add", "work"},
		{"source", "caldav", "sync"},
		{"source", "caldav", "sync", "work"},
		{"source", "parcel", "sync"},
		{"import-imazing-csv", "/archive", "--me", "+15550000001", "--timezone", "UTC"},
		{"add-omi", "work"},
		{"sync-omi", "work", "--full"},
		{"add-slack"},
		{"sync-slack"},
		{"sync-slack", "T0123456789", "--full"},
		{"backfill-slack-media"},
		{"import-slackdump", "--me=U0123456789", "/tmp/slackdump.zip"},
		{"add-notion-meetings"},
		{"add-notion-meetings", "notion-personal"},
		{"sync-notion-meetings"},
		{"sync-notion-meetings", "notion-personal", "--full"},
		{"add-muesli"},
		{"add-muesli", "mac"},
		{"sync-muesli"},
		{"sync-muesli", "mac", "--full"},
		{"import-telegram", "--me", "482111", "/export"},
		{"import-reddit", "--me", "fictional_owner", "/export"},
		{"import", "signal-export", "--phone", "+12025550123", "/export"},
		{"import", "weechat", "--me", "alex", "--timezone", "UTC", "/logs"},
		{"import", "instagram", "--account", "orbit.example", "--self-name", "Nova Example", "/export"},
		{"import", "google-chat", "--me", "owner@example.com", "/part-a", "/part-b"},
		{"add-twenty", "work"},
		{"sync-twenty", "work", "--full"},
		{"import-x", "--me", "100001", "/export"},
		{"add-pocket", "personal"},
		{"sync-pocket", "personal", "--limit", "1"},
		{"add-plaud", "work"},
		{"sync-plaud", "work", "--limit", "5"},
		{"sync-plaud", "--probe"},
		{"add-twilio"},
		{"add-twilio", "account"},
		{"sync-twilio"},
		{"sync-twilio", "account", "--full"},
		{"add-bland", "work"},
		{"sync-bland", "work", "--full"},
	}
	for _, args := range allowed {
		assert.True(t, cliRunCommandAllowed(args), "command must be runnable via daemon: %v", args)
	}

	rejected := [][]string{
		{"embeddings", "__optimize-worker", "/tmp/other.db", "1", "1"},
		{"slack-not-a-command"},
		{"source", "parcel", "add"},
		// Person brief/track subcommands talk to /api/v1/people/{id}/brief* over
		// the generated client and must not be proxied through the CLI runner.
		{"person", "brief"},
		{"person", "brief", "show", "7"},
		{"person", "brief", "history", "7"},
		{"person", "brief", "generate", "7"},
		{"person", "brief", "reject", "7", "--reason", "wrong thread"},
		{"person", "brief", "enroll", "7", "--track"},
		{"person", "brief", "unenroll", "7"},
		{"person", "track", "7"},
		{"person", "untrack", "7"},
	}
	for _, args := range rejected {
		assert.False(t, cliRunCommandAllowed(args), "command must be rejected by daemon CLI runner: %v", args)
	}
}

func TestParcelSyncCannotOverrideDaemonKey(t *testing.T) {
	t.Parallel()
	srv := newCLIHandlerTestServer(&mockStore{})
	srv.cfg.Parcel.APIKeyEnv = clirun.EnvDiscordToken
	assert.True(t, srv.cliRunEnvAllowed(clirun.EnvDiscordToken))
	args := []string{"source", "parcel", "sync"}
	assert.False(t, srv.cliRunEnvAllowedForCommand(args, clirun.EnvDiscordToken))
	assert.False(t, srv.cliRunEnvAllowedForCommand(args, config.DefaultParcelAPIKeyEnv))
}
