package sync

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	imapv2 "github.com/emersion/go-imap/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	testemail "go.kenn.io/msgvault/internal/testutil/email"
)

// groupRecorder records the size of each fetch and how many messages were in the
// archive before it.
type groupRecorder struct {
	*gmail.MockAPI

	store    *store.Store
	sourceID int64
	failAt   int
	sizes    []int
	stored   []int64
}

var errGroupFetch = errors.New("synthetic fetch failure")

func (g *groupRecorder) GetMessagesRawBatchWithErrors(ctx context.Context, ids []string) ([]gmail.RawMessageBatchResult, error) {
	if err := g.record(len(ids)); err != nil {
		return nil, err
	}
	return g.MockAPI.GetMessagesRawBatchWithErrors(ctx, ids)
}

func (g *groupRecorder) record(size int) error {
	stored, err := g.store.CountMessagesForSource(g.sourceID)
	if err != nil {
		return err
	}
	g.sizes, g.stored = append(g.sizes, size), append(g.stored, stored)
	if len(g.sizes) == g.failAt {
		return errGroupFetch
	}
	return nil
}

func TestSyncStoresMessagesBeforeItFetchesMore(t *testing.T) {
	const total = 2*maxHeldMessages + 10
	for _, failAt := range []int{0, 2} {
		t.Run(fmt.Sprintf("IMAP failure %d", failAt), func(t *testing.T) {
			st, client, opts := imapGroup(t, total, false)
			client.recorder.failAt = failAt
			_, err := New(client, st, opts).Full(t.Context(), testEmail)
			if failAt == 0 {
				require.NoError(t, err)
				assert.Equal(t, []int64{0, maxHeldMessages, 2 * maxHeldMessages}, client.recorder.stored)
				return
			}
			require.ErrorIs(t, err, errGroupFetch)
			run, err := st.GetLatestSync(client.recorder.sourceID)
			require.NoError(t, err)
			assert.EqualValues(t, maxHeldMessages, run.MessagesAdded)
			assert.Equal(t, []int64{0, maxHeldMessages}, client.recorder.stored)
		})
	}
	for _, incremental := range []bool{false, true} {
		for _, failAt := range []int{0, 2} {
			t.Run(fmt.Sprintf("incremental %t, failure %d", incremental, failAt), func(t *testing.T) {
				env := newTestEnv(t)
				source := env.CreateSourceWithHistory(t, "100")
				ids := make([]string, total)
				var added []gmail.HistoryMessage
				for i := range ids {
					ids[i] = fmt.Sprintf("message-%02d", i)
					added = append(added, gmail.HistoryMessage{Message: gmail.MessageID{ID: ids[i], ThreadID: "thread"}})
				}
				seedMessages(env, total, 200, ids...)
				env.SetHistory(200, gmail.HistoryRecord{ID: 150, MessagesAdded: added})
				client := &groupRecorder{MockAPI: env.Mock, store: env.Store, sourceID: source.ID, failAt: failAt}
				syncer := New(client, env.Store, nil)
				var err error
				if incremental {
					_, err = syncer.Incremental(t.Context(), source)
				} else {
					_, err = syncer.Full(t.Context(), source.Identifier)
				}
				stored, countErr := env.Store.CountMessagesForSource(source.ID)
				require.NoError(t, countErr)
				if failAt == 0 {
					require.NoError(t, err)
					assert.Equal(t, []int{maxHeldMessages, maxHeldMessages, 10}, client.sizes)
					assert.Equal(t, []int64{0, maxHeldMessages, 2 * maxHeldMessages}, client.stored)
					assert.EqualValues(t, total, stored)
					return
				}
				assert.EqualValues(t, maxHeldMessages, stored, "the first group stays in the archive")
				var recordedAdded, recordedErrors int64
				require.NoError(t, env.Store.DB().QueryRowContext(t.Context(), `SELECT messages_added, errors_count
					FROM sync_runs WHERE source_id = ? ORDER BY id DESC LIMIT 1`, source.ID).Scan(&recordedAdded, &recordedErrors))
				assert.EqualValues(t, maxHeldMessages, recordedAdded)
				assert.EqualValues(t, total-maxHeldMessages, recordedErrors)
			})
		}
	}
}

// relocationRecorder records the size of each fetch from an IMAP server.
type relocationRecorder struct {
	*immediateLabelIMAPClient

	targets map[string]gmail.MessageRelocationTarget
	sizes   []int
	cancel  context.CancelFunc
}

func (r *relocationRecorder) MessageRelocationTarget(sourceMessageID string) (gmail.MessageRelocationTarget, bool) {
	target, ok := r.targets[sourceMessageID]
	return target, ok
}

func (r *relocationRecorder) GetMessagesRawBatchWithErrors(ctx context.Context, ids []string) ([]gmail.RawMessageBatchResult, error) {
	r.sizes = append(r.sizes, len(ids))
	if r.cancel != nil && len(r.sizes) == 2 {
		defer r.cancel() // The first group of moves is saved.
	}
	return r.immediateLabelIMAPClient.GetMessagesRawBatchWithErrors(ctx, ids)
}

func TestIMAPRelocationFetchesMessagesInGroups(t *testing.T) {
	const total = maxHeldMessages + 5
	env := newTestEnv(t)
	opts := DefaultOptions()
	opts.SourceType = sourceTypeIMAP
	addr, user := testutil.StartIMAPMemServerWithSpecialUse(t, map[string]int{"Archive": 0, "INBOX": 0}, nil)
	for i := range total {
		raw := testemail.NewMessage().Subject("Moved").
			Header("Message-ID", fmt.Sprintf("<moved-%d@example.test>", i)).Body("text").CRLF().Bytes()
		testutil.AppendIMAPRawMessage(t, user, "INBOX", raw)
		testutil.AppendIMAPRawMessage(t, user, "Archive", raw)
	}
	inFolder := func(folder string) (count int) {
		t.Helper()
		require.NoError(t, env.Store.DB().QueryRowContext(t.Context(),
			`SELECT COUNT(*) FROM messages WHERE source_message_id LIKE ?`, folder+"|%").Scan(&count))
		return count
	}
	first := newSyncTestIMAPClient(t, addr)
	env.Syncer = New(first, env.Store, opts)
	runFullSync(t, env)
	require.NoError(t, first.Close())
	from, to := "Archive", "INBOX"
	if inFolder(from) == 0 {
		from, to = to, from
	}
	require.Equal(t, total, inFolder(from))

	for uid := range total {
		testutil.ExpungeIMAPMessage(t, addr, from, imapv2.UID(uid+1))
	}
	client := &relocationRecorder{immediateLabelIMAPClient: newSyncTestIMAPClient(t, addr), targets: make(map[string]gmail.MessageRelocationTarget)}
	rows, err := env.Store.DB().QueryContext(t.Context(), `SELECT id, source_id, source_message_id, rfc822_message_id FROM messages`)
	require.NoError(t, err)
	defer func() { require.NoError(t, rows.Close()) }()
	for rows.Next() {
		var target gmail.MessageRelocationTarget
		require.NoError(t, rows.Scan(&target.InternalID, &target.SourceID, &target.SourceMessageID, &target.RFC822MessageID))
		target.NewSourceMessageID = strings.Replace(target.SourceMessageID, from, to, 1)
		client.targets[target.NewSourceMessageID] = target
	}
	require.NoError(t, rows.Err())
	opts.NoResume = true
	opts.OperationID = "paused-moves"
	source, err := env.Store.GetSourceByIdentifier(t.Context(), testEmail)
	require.NoError(t, err)
	_, err = env.Store.CreateSyncOperation(source.ID, opts.OperationID)
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client.cancel = cancel
	env.Syncer = New(client, env.Store, opts)
	_, err = env.Syncer.Full(ctx, testEmail)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, []int{maxHeldMessages, 5}, client.sizes)
	require.Equal(t, maxHeldMessages, inFolder(to))
	run, err := env.Store.GetLatestSync(source.ID)
	require.NoError(t, err)
	assert.EqualValues(t, maxHeldMessages, run.MessagesUpdated)

	require.NoError(t, env.Store.PauseSyncOperationRuns(t.Context(), opts.OperationID))
	for id := range client.targets {
		var moved bool
		require.NoError(t, env.Store.DB().QueryRowContext(t.Context(),
			`SELECT EXISTS(SELECT 1 FROM messages WHERE source_message_id = ?)`, id).Scan(&moved))
		if moved {
			delete(client.targets, id)
		}
	}
	resumed := &relocationRecorder{immediateLabelIMAPClient: newSyncTestIMAPClient(t, addr), targets: client.targets}
	summary, err := New(resumed, env.Store, opts).Full(t.Context(), testEmail)
	require.NoError(t, err)
	assert.Equal(t, total, inFolder(to))
	assert.EqualValues(t, total, summary.MessagesUpdated)
}

type imapGroupRecorder struct {
	*immediateLabelIMAPClient
	recorder groupRecorder
}

func (g *imapGroupRecorder) GetMessagesRawBatchWithErrors(ctx context.Context, ids []string) ([]gmail.RawMessageBatchResult, error) {
	if err := g.recorder.record(len(ids)); err != nil {
		return nil, err
	}
	return g.immediateLabelIMAPClient.GetMessagesRawBatchWithErrors(ctx, ids)
}

func imapGroup(t *testing.T, total int, withFiles bool) (*store.Store, *imapGroupRecorder, *Options) {
	t.Helper()
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(sourceTypeIMAP, testEmail)
	require.NoError(t, err)
	addr, user := testutil.StartIMAPMemServerWithSpecialUse(t, map[string]int{"INBOX": 0}, nil)
	for i := range total {
		msg := testemail.NewMessage().Subject("batchneedle").Header("Message-ID", fmt.Sprintf("<group-%d@example.test>", i)).Body("text").CRLF()
		switch {
		case withFiles && i == 0:
			msg.WithAttachment("report.bin", "application/octet-stream", []byte("report"))
		case withFiles && i == 1:
			msg.From("organizer@example.test").WithAttachment("event.ics", "text/calendar", []byte("BEGIN:VCALENDAR\r\nVERSION:2.0\r\nMETHOD:REQUEST\r\nBEGIN:VEVENT\r\nORGANIZER:mailto:organizer@example.test\r\nUID:group@example.test\r\nDTSTART:20270101T120000Z\r\nSUMMARY:Lunch\r\nEND:VEVENT\r\nEND:VCALENDAR\r\n"))
		}
		testutil.AppendIMAPRawMessage(t, user, "INBOX", msg.Bytes())
	}
	opts := DefaultOptions()
	opts.SourceType, opts.AttachmentsDir = sourceTypeIMAP, t.TempDir()
	return st, &imapGroupRecorder{newSyncTestIMAPClient(t, addr), groupRecorder{store: st, sourceID: source.ID}}, opts
}

func TestIMAPCancelAfterGroupCommit(t *testing.T) {
	st, client, opts := imapGroup(t, maxHeldMessages, true)
	count := func(query string) (n int) {
		t.Helper()
		require.NoError(t, st.DB().QueryRowContext(t.Context(), query).Scan(&n))
		return n
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := testutil.CancelAfterCommit(t, cancel, func() bool { return count("SELECT COUNT(*) FROM messages") > 0 })
	_, err := New(client, st, opts).Full(ctx, testEmail)
	require.True(t, canceled())
	require.ErrorIs(t, err, context.Canceled)
	run, err := st.GetLatestSync(client.recorder.sourceID)
	require.NoError(t, err)
	require.EqualValues(t, maxHeldMessages, run.MessagesAdded)
	assert.Equal(t, 1, count("SELECT COUNT(*) FROM attachments a JOIN messages m ON a.message_id = m.id WHERE a.filename = 'report.bin' AND m.has_attachments AND m.attachment_count = 1"))
	search := "SELECT COUNT(*) FROM messages_fts WHERE messages_fts MATCH 'batchneedle'"
	if st.IsPostgreSQL() {
		search = "SELECT COUNT(*) FROM messages WHERE search_fts @@ to_tsquery('simple', 'batchneedle')"
	}
	assert.Equal(t, maxHeldMessages, count(search))
	client.recorder.sizes = nil
	_, err = New(client, st, opts).Full(t.Context(), testEmail)
	require.NoError(t, err)
	assert.Empty(t, client.recorder.sizes)
	assert.Equal(t, 1, count("SELECT COUNT(*) FROM calendar_events"))
}

func TestIMAPRetryFailedGroup(t *testing.T) {
	st, client, opts := imapGroup(t, maxHeldMessages, false)
	exec := func(query string) {
		t.Helper()
		_, err := st.DB().ExecContext(t.Context(), query)
		require.NoError(t, err)
	}
	drop := "DROP TRIGGER reject_mail"
	if st.IsPostgreSQL() {
		exec("CREATE FUNCTION reject_mail() RETURNS trigger LANGUAGE plpgsql AS $$ BEGIN RAISE EXCEPTION 'rejected'; END $$")
		exec("CREATE TRIGGER reject_mail BEFORE INSERT ON messages FOR EACH ROW WHEN (NEW.source_message_id = 'INBOX|12') EXECUTE FUNCTION reject_mail()")
		drop += " ON messages"
	} else {
		exec("CREATE TRIGGER reject_mail BEFORE INSERT ON messages WHEN NEW.source_message_id = 'INBOX|12' BEGIN SELECT RAISE(ABORT, 'rejected'); END")
	}
	first, err := New(client, st, opts).Full(t.Context(), testEmail)
	require.NoError(t, err)
	assertSummary(t, first, WantSummary{Added: new(int64(maxHeldMessages - 1)), Errors: new(int64(1))})
	run, err := st.GetLatestSync(client.recorder.sourceID)
	require.NoError(t, err)
	items, err := st.ListSyncRunItems(run.ID, store.SyncRunItemStatusError, 2)
	require.NoError(t, err)
	require.Len(t, items, 1)
	assert.Equal(t, "INBOX|12", items[0].SourceMessageID)
	exec(drop)
	second, err := New(client, st, opts).Full(t.Context(), testEmail)
	require.NoError(t, err)
	assert.EqualValues(t, 1, second.MessagesAdded)
	stored, err := st.CountMessagesForSource(client.recorder.sourceID)
	require.NoError(t, err)
	assert.EqualValues(t, maxHeldMessages, stored)
}

func TestIMAPRetryReusesAttachmentWrites(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite trigger rejects one email")
	st, client, opts := imapGroup(t, 2, true)
	_, err := st.DB().ExecContext(t.Context(), `CREATE TRIGGER reject_invite BEFORE INSERT ON messages WHEN NEW.source_message_id = 'INBOX|2' BEGIN SELECT RAISE(ABORT, 'reject invite'); END`)
	require.NoError(t, err)
	opts.AttachmentsDir = filepath.Join(t.TempDir(), "blocked")
	require.NoError(t, os.WriteFile(opts.AttachmentsDir, nil, 0600))
	logs := newSyncLogCapture(nil)
	summary, err := New(client, st, opts).WithLogger(logs.logger()).Full(t.Context(), testEmail)
	require.NoError(t, err)
	assert.EqualValues(t, 1, summary.MessagesAdded)
	assert.Equal(t, 1, strings.Count(logs.String(), "attachment=report.bin"))
	assert.Contains(t, logs.String(), "retrying messages individually")
	assert.Contains(t, logs.String(), "reject invite")
}

func TestIMAPCancelDuringGroupPreparation(t *testing.T) {
	st := testutil.NewTestStore(t)
	addr, user := testutil.StartIMAPMemServer(t, map[string]int{"INBOX": 0})
	for i := range 3 {
		raw := testemail.NewMessage().From(fmt.Sprintf("sender%d@example.test", i)).Header("Message-ID", fmt.Sprintf("<thread-%d@example.test>", i)).Body("mail").CRLF().Bytes()
		testutil.AppendIMAPRawMessage(t, user, "INBOX", raw)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	canceled := testutil.CancelAfterCommit(t, cancel, func() bool {
		var n int
		require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM participants WHERE email_address LIKE 'sender%@example.test'").Scan(&n))
		return n == 2
	})
	_, err := New(newSyncTestIMAPClient(t, addr), st, &Options{SourceType: sourceTypeIMAP}).Full(ctx, testEmail)
	require.True(t, canceled())
	require.ErrorIs(t, err, context.Canceled)
	var threads int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM conversations").Scan(&threads))
	assert.Equal(t, 1, threads, "the first prepared email has a thread but no committed message")
	summary, err := New(newSyncTestIMAPClient(t, addr), st, &Options{SourceType: sourceTypeIMAP}).Full(t.Context(), testEmail)
	require.NoError(t, err)
	assert.EqualValues(t, 3, summary.MessagesAdded)
	require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM conversations").Scan(&threads))
	assert.Equal(t, 3, threads, "resuming reuses the prepared thread")
}

func TestIMAPRemoteImagesBeforeNextCommit(t *testing.T) {
	st := testutil.NewTestStore(t)
	addr, user := testutil.StartIMAPMemServer(t, map[string]int{"INBOX": 0})
	for i := range 2 {
		testutil.AppendIMAPRawMessage(t, user, "INBOX", fmt.Appendf(nil, "Message-ID: <image-%d@example.test>\r\n%s", i, revisionHTMLMIME()))
	}
	fetcher, requests := revisionImageServer(t)
	opts := &Options{SourceType: sourceTypeIMAP, AttachmentsDir: t.TempDir(), RemoteImages: fetcher}
	var firstDownloadAt int
	dial := fetcher.DialContext
	fetcher.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if requests.Load() == 0 {
			if err := st.DB().QueryRowContext(ctx, "SELECT COUNT(*) FROM messages").Scan(&firstDownloadAt); err != nil {
				return nil, err
			}
		}
		return dial(ctx, network, addr)
	}
	summary, err := New(newSyncTestIMAPClient(t, addr), st, opts).Full(t.Context(), testEmail)
	require.NoError(t, err)
	assert.EqualValues(t, 2, summary.MessagesAdded)
	assert.Equal(t, 1, firstDownloadAt)
	assert.Positive(t, requests.Load())
}

func TestIMAPGroupByteLimit(t *testing.T) {
	st := testutil.NewTestStore(t)
	addr, user := testutil.StartIMAPMemServer(t, map[string]int{"INBOX": 0})
	syncer := New(newSyncTestIMAPClient(t, addr), st, &Options{SourceType: sourceTypeIMAP})
	for i := range 3 {
		raw := testemail.NewMessage().Header("Message-ID", fmt.Sprintf("<mail-%d@example.test>", i)).Body("mail").CRLF().Bytes()
		testutil.AppendIMAPRawMessage(t, user, "INBOX", raw)
		syncer.imapBatchBytes = 2 * len(raw)
	}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	var saved int
	canceled := testutil.CancelAfterCommit(t, cancel, func() bool {
		require.NoError(t, st.DB().QueryRowContext(t.Context(), "SELECT COUNT(*) FROM messages").Scan(&saved))
		return saved > 0
	})
	_, err := syncer.Full(ctx, testEmail)
	require.True(t, canceled())
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, 2, saved, "commit at the limit before adding the next message")
}

func TestIMAPReplyWhilePublishingCache(t *testing.T) {
	st := testutil.NewTestStore(t)
	addr, user := testutil.StartIMAPMemServer(t, map[string]int{"INBOX": 0})
	client := newSyncTestIMAPClient(t, addr)
	opts := &Options{SourceType: sourceTypeIMAP}
	testutil.AppendIMAPRawMessage(t, user, "INBOX", testemail.NewMessage().Subject("First subject").Header("Message-ID", "<root@example.test>").Body("First").CRLF().Bytes())
	_, err := New(client, st, opts).Full(t.Context(), testEmail)
	require.NoError(t, err)

	testutil.AppendIMAPRawMessage(t, user, "INBOX", testemail.NewMessage().Subject("Re: First subject").Header("Message-ID", "<reply@example.test>").Header("In-Reply-To", "<root@example.test>").Body("Reply").CRLF().Bytes())
	testutil.HoldConversationPolicyFence(t, st, store.ConversationPolicyShared)
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Second) //nolint:kennlint // deadlinetest: a policy lock upgrade would block until timeout
	defer cancel()
	summary, err := New(client, st, opts).Full(ctx, testEmail)
	require.NoError(t, err)
	assert.EqualValues(t, 1, summary.MessagesAdded)
	var messages int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM messages m JOIN conversations c ON c.id = m.conversation_id
		WHERE c.source_conversation_id = 'root@example.test' AND c.title = 'First subject'`).Scan(&messages))
	assert.Equal(t, 2, messages)
}

func TestIMAPNewThreadPolicyOverride(t *testing.T) {
	for _, account := range []string{testEmail, "other@example.test"} {
		t.Run(account, func(t *testing.T) {
			st, client, opts := imapGroup(t, 1, false)
			settings := conversationpolicy.RecommendedSettings()
			settings.Overrides = []conversationpolicy.Override{{
				SourceType: sourceTypeIMAP, SourceIdentifier: account, ConversationID: "group-0@example.test", Tier: conversationpolicy.Cold,
			}}
			_, err := st.ConfigureConversationPolicy(t.Context(), settings, time.Now())
			require.NoError(t, err)
			summary, err := New(client, st, opts).Full(t.Context(), testEmail)
			require.NoError(t, err)
			require.EqualValues(t, 1, summary.MessagesAdded)
			var cold bool
			require.NoError(t, st.DB().QueryRowContext(t.Context(), `SELECT EXISTS(SELECT 1 FROM conversation_policy p
				JOIN conversations c ON c.id = p.conversation_id WHERE c.source_conversation_id = 'group-0@example.test' AND p.effective_tier = 'cold')`).Scan(&cold))
			assert.Equal(t, account == testEmail, cold)
		})
	}
}
