package sync

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"

	imapv2 "github.com/emersion/go-imap/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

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
	stored, err := g.store.CountMessagesForSource(g.sourceID)
	if err != nil {
		return nil, err
	}
	g.sizes, g.stored = append(g.sizes, len(ids)), append(g.stored, stored)
	if len(g.sizes) == g.failAt {
		return nil, errGroupFetch
	}
	return g.MockAPI.GetMessagesRawBatchWithErrors(ctx, ids)
}

func TestSyncStoresMessagesBeforeItFetchesMore(t *testing.T) {
	const total = 2*maxHeldMessages + 10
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
