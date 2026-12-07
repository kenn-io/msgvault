package cmd

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"net"
	"path/filepath"
	"strconv"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"pgregory.net/rapid"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gmail"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// A DELETE-journal exclusive transaction gives a real, immediate SQLite read
// failure while the source and incarnation remain unchanged on disk.
func emailPushLockedStore(t *testing.T) (*store.Store, emailPushBinding, func()) {
	t.Helper()
	requirements := require.New(t)
	path := filepath.Join(t.TempDir(), "retry.db")
	st := testutil.NewSQLiteTestStoreAt(t, path)
	src, err := st.GetOrCreateSource(sourceTypeIMAP, "imap://retry@example.test")
	requirements.NoError(err)
	_, token, err := st.BindEmailPushSource(t.Context(), src.ID)
	requirements.NoError(err)
	st.DB().SetMaxOpenConns(1)
	var mode string
	requirements.NoError(st.DB().QueryRowContext(t.Context(), "PRAGMA journal_mode=DELETE").Scan(&mode))
	requirements.Equal("delete", mode)
	_, err = st.DB().ExecContext(t.Context(), "PRAGMA busy_timeout=0")
	requirements.NoError(err)
	dialect := &store.SQLiteDialect{}
	lockingDB, err := sql.Open(dialect.DriverName(), path)
	requirements.NoError(err)
	lockingConn, err := lockingDB.Conn(t.Context())
	requirements.NoError(err)
	_, err = lockingConn.ExecContext(t.Context(), "BEGIN EXCLUSIVE")
	requirements.NoError(err)
	release := sync.OnceFunc(func() {
		_, err := lockingConn.ExecContext(context.WithoutCancel(t.Context()), "ROLLBACK")
		requirements.NoError(err)
		requirements.NoError(lockingConn.Close())
		requirements.NoError(lockingDB.Close())
	})
	t.Cleanup(release)
	_, err = st.EmailPushBoundSource(t.Context(), src.ID, token)
	requirements.True(dialect.IsBusyError(err), "fixture must produce real read contention")
	return st, emailPushBinding{sourceID: src.ID, sourceType: src.SourceType, identifier: src.Identifier, token: token}, release
}

func TestEmailPushBindingPreservesTransientStoreFailureProperty(t *testing.T) {
	st, binding, release := emailPushLockedStore(t)
	dialect := &store.SQLiteDialect{}
	rapid.Check(t, func(rt *rapid.T) {
		assertions := assert.New(rt)
		reads := 1 + rapid.IntRange(0, 7).Draw(rt, "reads")
		for range reads {
			_, err := binding.current(t.Context(), st)
			assertions.True(dialect.IsBusyError(err), "preserve the underlying retryable error")
			assertions.NotErrorIs(err, errEmailPushBinding, "contention does not retire a source")
		}
	})
	release()
	src, err := binding.current(t.Context(), st)
	require.NoError(t, err)
	assert.Equal(t, binding.sourceID, src.ID, "unlocking restores the same incarnation")
}

type emailPushRetryHandler struct {
	retry chan struct{}
}

func (h *emailPushRetryHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *emailPushRetryHandler) Handle(_ context.Context, record slog.Record) error {
	if record.Message == "email push IMAP reconnecting; polling fallback retained" {
		select {
		case h.retry <- struct{}{}:
		default:
		}
	}
	return nil
}
func (h *emailPushRetryHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *emailPushRetryHandler) WithGroup(string) slog.Handler      { return h }

func TestEmailPushListenerRetriesTransientStoreRead(t *testing.T) {
	requirements := require.New(t)
	st, binding, release := emailPushLockedStore(t)
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = cfg.HomeDir
	state := testInvocationWithConfig(cfg)
	retry := make(chan struct{}, 8)
	state.logger = slog.New(&emailPushRetryHandler{retry: retry})
	s := scheduler.New(func(context.Context, string) error { return errors.New("unexpected sync") }).WithLogger(slog.New(slog.DiscardHandler))
	requirements.NoError(s.AddAccount(binding.identifier, "0 0 * * *"))
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan struct{})
	go func() { defer close(done); runIMAPPushListener(ctx, binding, st, s, state) }()
	t.Cleanup(func() {
		cancel()
		release()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			requirements.FailNow("listener did not join after cancellation")
		}
		<-s.Stop().Done()
	})
	// The second retry log proves the listener survived a full backoff and
	// read the still-locked store again instead of stopping after one failure.
	for attempt := range 2 {
		select {
		case <-retry:
		case <-done:
			requirements.FailNow("transient store failure permanently stopped the listener", "after %d retries", attempt)
		case <-time.After(10 * time.Second):
			requirements.FailNow("listener did not admit a retry", "after %d retries", attempt)
		}
	}
	select {
	case <-done:
		requirements.FailNow("listener stopped while the store stayed locked")
	default:
	}
}

func TestEmailPushStrictDurableDebt(t *testing.T) {
	requirements := require.New(t)
	st, cfg, src := emailPushFixture(t)
	s := scheduler.New(func(context.Context, string) error { return errors.New("unexpected ordinary sync") }).WithLogger(slog.New(slog.DiscardHandler))
	t.Cleanup(func() { <-s.Stop().Done() })
	_, failures := s.AddAccountsFromConfig(cfg)
	requirements.Empty(failures)
	bindings, err := emailPushBindings(t.Context(), cfg, st, s)
	requirements.NoError(err)
	s.WithAccountWakeSyncFunc(emailPushWakeSync(bindings, st, func(context.Context, *store.Source) (*gmail.SyncSummary, error) {
		return &gmail.SyncSummary{}, nil
	}))
	run, err := st.StartSync(src.ID, "incremental")
	requirements.NoError(err)
	requirements.NoError(st.PauseSyncWithCheckpoint(t.Context(), run, &store.Checkpoint{PageToken: "resume-cursor"}))
	requirements.ErrorIs(s.WakeAccountAndWait(t.Context(), src.Identifier), errEmailPushIncomplete, "a clean callback cannot erase durable debt")
	recovered, err := st.StartSync(src.ID, "incremental")
	requirements.NoError(err)
	requirements.NoError(st.CompleteSync(recovered, "1002"))
	requirements.NoError(s.WakeAccountAndWait(t.Context(), src.Identifier), "completed recovery permits the same source to acknowledge")
}

// emailPushRealIMAPWake binds the fixture source to an in-memory IMAP server
// and routes wake passes through the daemon's real IMAP sync.
func emailPushRealIMAPWake(t *testing.T, addr string) (*store.Store, *store.Source, *scheduler.Scheduler) {
	t.Helper()
	requirements := require.New(t)
	st, cfg, src := emailPushFixture(t)
	host, portText, err := net.SplitHostPort(addr)
	requirements.NoError(err)
	port, err := strconv.Atoi(portText)
	requirements.NoError(err)
	encoded, err := (&imaplib.Config{Host: host, Port: port, Username: testutil.IMAPTestUsername}).ToJSON()
	requirements.NoError(err)
	requirements.NoError(st.UpdateSourceSyncConfig(t.Context(), src.ID, encoded))
	requirements.NoError(imaplib.SaveCredentials(cfg.TokensDir(), src.Identifier, testutil.IMAPTestPassword))
	cfg.Analytics.AutoBuildCache = false
	state := testInvocationWithConfig(cfg)
	s := scheduler.New(func(context.Context, string) error { return errors.New("unexpected ordinary sync") }).WithLogger(slog.New(slog.DiscardHandler))
	t.Cleanup(func() { <-s.Stop().Done() })
	_, failures := s.AddAccountsFromConfig(cfg)
	requirements.Empty(failures)
	bindings, err := emailPushBindings(t.Context(), cfg, st, s)
	requirements.NoError(err)
	s.WithAccountWakeSyncFunc(emailPushWakeSync(bindings, st, func(ctx context.Context, current *store.Source) (*gmail.SyncSummary, error) {
		return runEmailPushSource(ctx, current, st, state, nil)
	}))
	return st, src, s
}

func TestEmailPushIMAPRecoversEarlierFetchFailure(t *testing.T) {
	requirements := require.New(t)
	addr, _ := testutil.StartIMAPMemServer(t, map[string]int{"INBOX": 1})
	st, src, s := emailPushRealIMAPWake(t, addr)
	// An earlier IMAP sync could not fetch the message. IMAP never records an
	// incremental run, so only this pass's own outcome can show recovery.
	failed, err := st.StartSync(src.ID, "full")
	requirements.NoError(err)
	requirements.NoError(st.RecordSyncRunItem(store.SyncRunItem{SyncRunID: failed, SourceMessageID: "INBOX|1", Phase: "fetch", Status: store.SyncRunItemStatusError, ErrorKind: "fetch_error"}))
	requirements.NoError(st.FailSync(failed, "synthetic fetch failure"))
	requirements.NoError(s.WakeAccountAndWait(t.Context(), src.Identifier), "a clean full IMAP pass archives the message and acknowledges")
	var archived int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COUNT(*) FROM messages WHERE source_id = ?"), src.ID).Scan(&archived))
	assert.Equal(t, 1, archived)
}

func TestEmailPushIMAPFailsWhenMailboxCannotBeScanned(t *testing.T) {
	addr, _ := testutil.StartIMAPMemServerWithSelectError(t, map[string]int{"INBOX": 1, "Archive": 1}, nil, "Archive")
	st, src, s := emailPushRealIMAPWake(t, addr)
	for range 3 {
		err := s.WakeAccountAndWait(t.Context(), src.Identifier)
		require.ErrorIs(t, err, errEmailPushIncomplete, "an included mailbox that cannot be selected leaves mail unarchived")
		require.ErrorContains(t, err, "Some mailboxes could not be scanned")
	}
	// Each incomplete pass fails its own sync run, so source health and
	// failing-source alerts see three failures in a row.
	failing, err := st.ListSourceFailureRuns(t.Context(), 3)
	require.NoError(t, err)
	require.Len(t, failing, 1)
	assert.Equal(t, src.Identifier, failing[0].Identifier)
	assert.Equal(t, 3, failing[0].ConsecutiveFailures)
	assert.Contains(t, failing[0].LastError, imaplib.ErrMailboxScanIncomplete.Error())
	assert.NotContains(t, failing[0].LastError, "Archive", "the recorded reason names no mailbox")
}
