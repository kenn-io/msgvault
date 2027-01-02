package messageimport

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// batchLine is one import-messages line for source, with extra top-level
// members appended verbatim.
func batchLine(source, externalID, body, extra string) string {
	return fmt.Sprintf(`{"source": {"identifier": %q, "account_email": "user@example.com"}, `+
		`"message": {"external_id": %q, "message_type": "chat_line", `+
		`"conversation": {"external_id": "room-1", "title": "Example room"}, `+
		`"sender": {"name": "Example Sender", "id": "sender-1"}, `+
		`"sent_at": "2026-11-07T10:00:00Z", "body_text": %q}%s}`, source, externalID, body, extra)
}

type skippedLine struct {
	line int
	err  error
}

func importLines(t *testing.T, st *store.Store, lines ...string) (BatchResult, []skippedLine, error) {
	t.Helper()
	var skipped []skippedLine
	result, err := NewImporter(st, Hooks{}).ImportFile(t.Context(), strings.NewReader(strings.Join(lines, "\n")+"\n"), FileOptions{
		Skipped: func(line int, err error) { skipped = append(skipped, skippedLine{line, err}) },
	})
	return result, skipped, err
}

func countRows(t *testing.T, st *store.Store, query string, args ...any) int {
	t.Helper()
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(query), args...).Scan(&count))
	return count
}

func TestImportFileGroupsSourcesAndSkipsUnchangedOnRerun(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	lines := []string{
		batchLine("chat-a", "a-1", "first line", ""),
		batchLine("chat-b", "b-1", "other source", ""),
		"",
		batchLine("chat-a", "a-2", "second line", ""),
	}

	var done []string
	result, err := NewImporter(st, Hooks{}).ImportFile(t.Context(), strings.NewReader(strings.Join(lines, "\n")), FileOptions{
		SourceDone: func(source MessageImportSource, r BatchResult) {
			done = append(done, fmt.Sprintf("%s:%d", source.Identifier, r.Created))
		},
	})
	require.NoError(err)
	assert.Equal(BatchResult{Created: 3}, result)
	assert.Equal([]string{"chat-a:2", "chat-b:1"}, done)
	assert.Equal(2, countRows(t, st, `SELECT COUNT(*) FROM sources WHERE source_type = ?`, SourceType))
	assert.Equal(2, countRows(t, st, `SELECT COUNT(*) FROM sync_runs WHERE status = ?`, store.SyncStatusCompleted),
		"one sync run per source")
	assert.Equal(2, countRows(t, st, `
		SELECT c.message_count FROM conversations c JOIN sources s ON s.id = c.source_id WHERE s.identifier = ?`, "chat-a"))
	assert.Equal(2, countRows(t, st, `
		SELECT messages_added FROM sync_runs r JOIN sources s ON s.id = r.source_id WHERE s.identifier = ?`, "chat-a"))

	result, skipped, err := importLines(t, st, lines...)
	require.NoError(err)
	assert.Empty(skipped)
	assert.Equal(BatchResult{Unchanged: 3}, result)

	lines[3] = batchLine("chat-a", "a-2", "second line, edited", "")
	result, _, err = importLines(t, st, lines...)
	require.NoError(err)
	assert.Equal(BatchResult{Updated: 1, Unchanged: 2}, result)
	assert.Equal(3, countRows(t, st, `SELECT COUNT(*) FROM messages`))
}

func TestImportFileStoresWhatTheAPIStores(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, Hooks{})
	_, err := importer.Import(t.Context(), validRequest(t))
	require.NoError(err)

	// The same request as one line: metadata numbers and trimming must
	// produce the evidence the API stored.
	var compact map[string]json.RawMessage
	require.NoError(json.Unmarshal([]byte(validRequestJSON), &compact))
	line, err := json.Marshal(compact)
	require.NoError(err)
	result, err := importer.ImportFile(t.Context(), strings.NewReader(string(line)), FileOptions{})
	require.NoError(err)
	assert.Equal(t, BatchResult{Unchanged: 1}, result)
}

func TestImportFileSkipsBadLinesAndImportsTheRest(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)

	result, skipped, err := importLines(t, st,
		"\xef\xbb\xbf"+batchLine("chat-a", "a-1", "good, after a byte order mark", ""),
		`{"source": `,
		batchLine("chat-a", "a-2", "unknown member", `, "extra": 1`),
		batchLine("", "a-3", "no source identifier", ""),
		strings.Replace(batchLine("chat-a", "a-4", "bad type", ""), "chat_line", "Chat-Line", 1),
		batchLine("chat-a", "a-5", "also good", ""),
	)
	require.NoError(err)
	assert.Equal(BatchResult{Created: 2, Invalid: 4}, result)
	require.Len(skipped, 4)
	assert.Equal([]int{2, 3, 4, 5}, []int{skipped[0].line, skipped[1].line, skipped[2].line, skipped[3].line})
	require.ErrorIs(skipped[0].err, ErrMalformedRequest)
	require.ErrorIs(skipped[1].err, ErrMalformedRequest)
	require.ErrorIs(skipped[2].err, ErrValidation)
	require.ErrorIs(skipped[3].err, ErrValidation)
	assert.Equal(2, countRows(t, st, `SELECT COUNT(*) FROM messages`))
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM sync_runs WHERE status = ?`, store.SyncStatusCompleted))
	assert.Equal(1, countRows(t, st, `SELECT errors_count FROM sync_runs`),
		"the invalid line naming chat-a is an error of its sync run")
}

func TestImportFileCanceledBetweenBatchesRefreshesAndResumes(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	file := strings.Join([]string{
		batchLine("chat-a", "a-1", "first", `, "attachments": [{"path": "missing.pdf"}]`),
		batchLine("chat-a", "a-2", "second", ""),
	}, "\n")
	var statuses []string
	importer := NewImporter(st, Hooks{RefreshCache: func(context.Context, string) error {
		source, err := st.GetOrCreateSource(SourceType, "chat-a")
		require.NoError(err)
		run, err := st.GetLatestSync(source.ID)
		require.NoError(err)
		statuses = append(statuses, fmt.Sprintf("%s:%d", run.Status, run.MessagesAdded))
		execution, err := st.AcquireSyncExecutionContext(t.Context(), source.ID)
		require.NoError(err, "the source must be free")
		return execution.Release()
	}})
	opts := FileOptions{AttachmentsDir: t.TempDir(), AttachmentsRoot: t.TempDir(), batchSize: 1}

	// The missing file is reported after the first message commits.
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)
	opts.Skipped = func(int, error) { cancel() }
	result, err := importer.ImportFile(ctx, strings.NewReader(file), opts)
	require.ErrorIs(err, context.Canceled)
	assert.Equal(BatchResult{Created: 1, AttachmentsSkipped: 1}, result)

	opts.Skipped = nil
	result, err = importer.ImportFile(t.Context(), strings.NewReader(file), opts)
	require.NoError(err)
	assert.Equal(BatchResult{Created: 1, Unchanged: 1, AttachmentsSkipped: 1}, result)
	assert.Equal([]string{"failed:1", "completed:1"}, statuses)
}

func TestImportFileWritesManyMessagesPerTransaction(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	// More than one transaction's worth. The last ID is repeated while its
	// first copy is still buffered, and an email-typed message is written
	// with the chat lines.
	const repeated = "m-2"
	mail := strings.Replace(batchLine("chat-a", "mail-1", "an email body", ""), `"chat_line"`, `"email"`, 1)
	mail = strings.Replace(mail, `{"name": "Example Sender", "id": "sender-1"}`, `{"name": "Mailname", "email": "mail@example.org"}`, 1)
	lines := strings.Join([]string{
		batchLine("chat-a", "m-0", "line 0", ""),
		batchLine("chat-a", "m-1", "line 1", ""),
		batchLine("chat-a", repeated, "line 2", ""),
		batchLine("chat-a", repeated, "edited later in the file", ""),
		mail,
	}, "\n")
	importFile := func() BatchResult {
		result, err := NewImporter(st, Hooks{}).ImportFile(t.Context(), strings.NewReader(lines), FileOptions{
			Skipped:   func(line int, err error) { assert.NoError(err, "line %d", line) },
			batchSize: 2,
		})
		require.NoError(err)
		return result
	}

	assert.Equal(BatchResult{Created: 4, Updated: 1}, importFile())
	assert.Equal(4, countRows(t, st, `SELECT COUNT(*) FROM messages`))
	assert.Equal(1, countRows(t, st, `
		SELECT COUNT(*) FROM messages m JOIN message_bodies b ON b.message_id = m.id
		WHERE m.source_message_id = ? AND b.body_text = ?`, repeated, "edited later in the file"),
		"the later copy of a repeated ID wins")
	assert.Equal(4, countRows(t, st, `SELECT message_count FROM conversations`))
	before, after := testutil.SearchAroundFTSRebuild(t, st, "Mailname", "mail@example.org")
	assert.Len(before["mail@example.org"], 1)
	assert.Empty(before["Mailname"], "email indexes the sender's address only")
	assert.Equal(before, after)

	// The repeated ID is written twice again, as replaying both requests would.
	assert.Equal(BatchResult{Updated: 2, Unchanged: 3}, importFile())
}

func TestImportFileKeepsFileOrderWhenSourceDetailsVary(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	renamed := func(line string) string {
		line = strings.Replace(line, `"account_email": "user@example.com"`,
			`"account_email": "second@example.com", "display_name": "Renamed chat"`, 1)
		return line
	}
	lines := []string{
		renamed(batchLine("chat-a", "a-1", "first version", "")),
		batchLine("chat-a", "a-2", "another line", ""),
		batchLine("chat-a", "a-1", "second version", ""),
	}

	result, skipped, err := importLines(t, st, lines...)
	require.NoError(err)
	assert.Empty(skipped)
	assert.Equal(BatchResult{Created: 2, Updated: 1}, result)
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM sources WHERE source_type = ?`, SourceType))
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM sync_runs`), "one sync run for the source")
	assert.Equal(1, countRows(t, st, `
		SELECT COUNT(*) FROM messages m JOIN message_bodies b ON b.message_id = m.id
		WHERE m.source_message_id = ? AND b.body_text = ?`, "a-1", "second version"),
		"the later line in the file wins")
	assert.Equal(2, countRows(t, st, `
		SELECT COUNT(*) FROM account_identities WHERE address IN (?, ?)`, "user@example.com", "second@example.com"),
		"both account addresses are confirmed")
	assert.Equal(1, countRows(t, st, `SELECT COUNT(*) FROM sources WHERE display_name = ?`, "Renamed chat"))
}

func TestImportFileSkipsALineTooLongToRead(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	const limit = 1024
	lines := []string{
		batchLine("chat-a", "a-1", "before the long line", ""),
		batchLine("chat-a", "a-2", strings.Repeat("x", limit), ""),
		batchLine("chat-a", "a-3", "after the long line", ""),
	}
	var skipped []skippedLine
	result, err := NewImporter(st, Hooks{}).ImportFile(t.Context(), strings.NewReader(strings.Join(lines, "\n")), FileOptions{
		Skipped:      func(line int, err error) { skipped = append(skipped, skippedLine{line, err}) },
		maxLineBytes: limit,
	})
	require.NoError(err)
	assert.Equal(BatchResult{Created: 2, Invalid: 1}, result)
	require.Len(skipped, 1)
	assert.Equal(2, skipped[0].line)
	require.ErrorIs(skipped[0].err, ErrValidation)
	assert.Equal(2, countRows(t, st, `SELECT COUNT(*) FROM messages`))
}

// A file import supports the sender numbers it supplies, as a single API
// import does, so a Cold chat that also holds the number cannot withhold it.
func TestImportFileSenderPhoneSupportGoesWithItsSource(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	chat, err := st.GetOrCreateSource("beeper", "cold-chat")
	require.NoError(err)
	room, err := st.EnsureConversation(t.Context(), chat.ID, "cold-room", "Cold room")
	require.NoError(err)
	participant, err := st.EnsurePhoneParticipantContext(t.Context(), "+15550100133", "")
	require.NoError(err)
	require.NoError(st.EnsureConversationParticipant(room, participant, "member"))
	require.NoError(st.SetConversationPolicyOverride(t.Context(), chat.ID, "cold-room", conversationpolicy.Cold))
	phoneSupported := func() bool {
		var supported bool
		require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT EXISTS(SELECT 1 FROM participants p WHERE p.id = ? AND `+
			store.FullParticipantValueWhere("p.id", "'phone'", "p.phone_number")+`)`), participant).Scan(&supported))
		return supported
	}
	require.False(phoneSupported(), "a Cold room does not support the number")

	line := `{"source": {"identifier": "sms-export", "account_email": "user@example.com"}, ` +
		`"message": {"external_id": "sms-1", "message_type": "sms", ` +
		`"conversation": {"external_id": "thread-1"}, "sender": {"phone": "+1 555 010 0133"}, ` +
		`"sent_at": "2026-11-07T10:00:00Z", "body_text": "hello"}}`
	result, skipped, err := importLines(t, st, line)
	require.NoError(err)
	require.Empty(skipped)
	require.Equal(BatchResult{Created: 1}, result)
	assert.True(t, phoneSupported(), "the file's source supports the number it supplied")
}

func TestImportFileMarkdownIndentation(t *testing.T) {
	st := testutil.NewTestStore(t)
	const quote = "> Approved for release"
	const code = "    " + quote
	line := strings.Replace(batchLine("notes", "note-1", quote, ""), `"body_text"`, `"body_markdown"`, 1)
	result, _, err := importLines(t, st, line)
	require.NoError(t, err)
	require.Equal(t, BatchResult{Created: 1}, result)

	result, _, err = importLines(t, st, strings.Replace(line, quote, code, 1))
	require.NoError(t, err)
	assert.Equal(t, BatchResult{Updated: 1}, result)

	var id int64
	var body string
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT message_id, body_text FROM message_bodies").Scan(&id, &body))
	assert.Equal(t, code, body)
	raw, err := st.GetMessageRawContext(t.Context(), id)
	require.NoError(t, err)
	var message ImportedMessage
	require.NoError(t, json.Unmarshal(raw, &message))
	assert.Equal(t, code, message.BodyMarkdown)
}
