package cmd

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/testutil"
)

const (
	messengerJSONFixture = "../../../internal/fbmessenger/testdata/json_simple"
	messengerHTMLFixture = "../../../internal/fbmessenger/testdata/html_simple"
)

func TestImportMessenger_JSON_EndToEnd(t *testing.T) {
	t.Run("matching me", func(t *testing.T) {
		assert := assert.New(t)
		f := newDaemonImportFixture(t)
		out, stderr, err := f.run(t.Context(), "import-messenger", "--me=Test.User@facebook.messenger", messengerJSONFixture)
		require.NoError(t, err, stderr)
		assert.Contains(out, "Import complete")
		assert.NotContains(out, "account remove")
		assert.Equal(4, f.count(t, "messages WHERE message_type='fbmessenger'"))
		assert.Equal(1, f.count(t, "participants WHERE LOWER(email_address)='test.user@facebook.messenger'"), "self participant count")
	})

	t.Run("unmatched me warns before reimport", func(t *testing.T) {
		assert := assert.New(t)
		f := newDaemonImportFixture(t)
		out, stderr, err := f.run(t.Context(), "import-messenger", "--me=Wrong.Name@facebook.messenger", messengerJSONFixture)
		require.NoError(t, err, stderr)
		assert.Contains(out, `no messages matched --me "Wrong.Name@facebook.messenger" (slug: "wrong.name")`)
		assert.Contains(out, "'msgvault account remove --source-id <ID>' before importing")
		assert.Contains(out, "both with this import's --home, --config, or --local flags")
		assert.Contains(out, "Keep the account if --me is right")
	})
}

func TestImportMessenger_HTML_EndToEnd(t *testing.T) {
	assert := assert.New(t)
	f := newDaemonImportFixture(t)
	out, stderr, err := f.run(t.Context(), "import-messenger", "--me=test.user@facebook.messenger", messengerHTMLFixture)
	require.NoError(t, err, stderr)
	assert.Contains(out, "Import complete")
	assert.Equal(3, f.count(t, "messages WHERE message_type='fbmessenger'"))
	assert.Positive(f.count(t, "message_raw"))
	assert.Zero(f.count(t, "message_raw WHERE raw_format <> 'fbmessenger_html'"))
}

func TestImportMessenger_FailuresSuggestRetry(t *testing.T) {
	testutil.SkipIfPostgres(t, "uses SQLite triggers to inject failures")
	for _, tc := range []struct{ name, trigger string }{
		{"skipped message", `CREATE TRIGGER reject BEFORE INSERT ON message_bodies
			WHEN NEW.message_id = (SELECT MIN(id) FROM messages)
			BEGIN SELECT RAISE(ABORT, 'synthetic body failure'); END`},
		{"failed thread", `CREATE TRIGGER reject BEFORE INSERT ON conversations
			BEGIN SELECT RAISE(ABORT, 'synthetic conversation failure'); END`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			f := newDaemonImportFixture(t)
			_, err := f.store.DB().ExecContext(t.Context(), tc.trigger)
			require.NoError(err)
			run := func() string {
				out, stderr, err := f.run(t.Context(), "import-messenger", "--me=test.user@facebook.messenger", messengerJSONFixture)
				require.NoError(err, stderr)
				return out
			}
			const hint = "To retry failed threads and skipped messages, run the import again."
			require.Contains(run(), hint)
			_, err = f.store.DB().ExecContext(t.Context(), `DROP TRIGGER reject`)
			require.NoError(err)
			require.NotContains(run(), hint)
		})
	}
}

func TestImportMessengerRecordsOnlyTheMessengerHandle(t *testing.T) {
	require := require.New(t)
	f := newDaemonImportFixture(t)
	f.cfg.Identity.Addresses = []string{"legacy@example.com"}
	_, stderr, err := f.run(t.Context(), "import-messenger", "--me=test.user@facebook.messenger", messengerJSONFixture)
	require.NoError(err, stderr)
	ids, err := f.store.ListAccountIdentities(f.source(t, "facebook_messenger", "test.user@facebook.messenger").ID)
	require.NoError(err)
	require.Len(ids, 1)
	require.Equal("test.user@facebook.messenger", ids[0].Address)
}

func TestImportMessenger_MissingDir(t *testing.T) {
	f := newDaemonImportFixture(t)
	_, _, err := f.run(t.Context(), "import-messenger", "--me=test.user@facebook.messenger", filepath.Join(t.TempDir(), "does", "not", "exist"))
	require.ErrorContains(t, err, "source directory not found")
}

func TestImportMessenger_UnreadDates(t *testing.T) {
	f := newDaemonImportFixture(t)
	root := t.TempDir()
	html := "<div>Participants: Alice, Bob</div><div>Alice</div><div>hello</div><div>Jan 06, 2025 10:00:15 am</div>"
	for _, file := range []string{"message_1.html", "message_2.html"} {
		testutil.WriteFile(t, root, "messages/inbox/alice_1/"+file, []byte(html))
	}
	out, stderr, err := f.run(t.Context(), "import-messenger", "--me=bob@facebook.messenger", root)
	require.NoError(t, err, stderr)
	assert.Contains(t, out, `Unread dates:   2 messages skipped, for example "Jan 06, 2025 10:00:15 am"`)
}

// The importer's own cleanup completes the run while a panic unwinds. The run
// must be recorded as failed, and the next import must pick it up.
func TestImportMessengerResumesAfterPanic(t *testing.T) {
	require := require.New(t)
	f := newDaemonImportFixture(t)
	args := []string{"import-messenger", "--me=test.user@facebook.messenger", messengerJSONFixture}
	err := f.adapter.RunCLICommand(t.Context(), api.CLIRunRequest{
		Args: append([]string{args[0], "--log-level=debug"}, args[1:]...),
	}, func(event api.CLIRunEvent) error {
		if f.count(t, "sync_runs WHERE status = 'running' AND cursor_before <> ''") > 0 {
			panic("synthetic failure")
		}
		return nil
	})
	require.ErrorContains(err, "import stopped by an internal error: synthetic failure")
	require.Equal(1, f.count(t, "sync_runs WHERE status = 'failed'"))
	require.Zero(f.count(t, "sync_runs WHERE status = 'completed'"))

	stdout, stderr, err := f.run(t.Context(), args...)
	require.NoError(err, stderr)
	require.Contains(stdout, "Resumed from checkpoint.")
	require.Equal(1, f.count(t, "sync_runs WHERE status = 'completed'"))
}
