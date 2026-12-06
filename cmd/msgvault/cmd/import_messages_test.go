package cmd

import (
	"bytes"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

func TestImportMessagesCommandImportsFile(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))
	cfg := lifecycleTestConfig(t.TempDir())
	ctx := withStoreResolverConfig(t, cfg)
	dir := t.TempDir()
	photo := filepath.Join(dir, "photo.jpg")
	require.NoError(os.WriteFile(photo, []byte("synthetic jpeg bytes"), 0o600))
	line := func(externalID, extra string) string {
		return `{"source": {"identifier": "chat-log", "account_email": "user@example.com"}, ` +
			`"message": {"external_id": "` + externalID + `", "message_type": "chat_line", ` +
			`"conversation": {"external_id": "room-1"}, "sender": {"name": "Example Sender"}, ` +
			`"sent_at": "2026-11-07T10:00:00Z", "body_text": "hello"}` + extra + "}\n"
	}
	path := filepath.Join(dir, "messages.jsonl")
	require.NoError(os.WriteFile(path, []byte(
		line("m-1", `, "attachments": [{"path": `+strconv.Quote(photo)+`}]`)+line("m-2", "")), 0o600))

	run := func(args ...string) (string, error) {
		cmd := newImportMessagesCmd()
		var out bytes.Buffer
		cmd.SetContext(ctx)
		cmd.SetOut(&out)
		cmd.SetErr(&out)
		cmd.SetArgs(args[1:])
		err := cmd.Execute()
		return out.String(), err
	}

	out, err := run("import-messages", path)
	require.NoError(err)
	assert.Equal("chat-log: 2 created, 0 updated, 0 unchanged\n"+
		"Messages: 2 created, 0 updated, 0 unchanged, 0 lines skipped\n"+
		"Attachments: 1 stored, 0 not stored\n", out)

	require.NoError(os.WriteFile(path, []byte(line("m-1", "")+"not json\n"+line("m-3", "")), 0o600))
	out, err = run("import-messages", path)
	require.ErrorContains(err, "1 lines were not imported")
	assert.Contains(out, "line 2: ")
	assert.Contains(out, "Messages: 1 created, 0 updated, 1 unchanged, 1 lines skipped\n")

	st, err := store.Open(cfg.DatabaseDSN())
	require.NoError(err)
	t.Cleanup(func() { require.NoError(st.Close()) })
	var attachments, messages int
	require.NoError(st.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*), COUNT(DISTINCT message_id) FROM attachments`).Scan(&attachments, &messages))
	assert.Equal(1, attachments)
	assert.Equal(1, messages)
}
