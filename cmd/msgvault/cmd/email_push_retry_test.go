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
	attempts := make(chan int, 2)
	retryDelay := func(attempt int) time.Duration {
		select {
		case attempts <- attempt:
		case <-ctx.Done():
			return time.Hour
		}
		if attempt == 0 {
			return 0
		}
		// Park inside waitEmailPushRetry on listenerCtx.Done() rather than
		// unblocking on parent ctx.Done() with a zero delay before child
		// cancellation propagates.
		return time.Hour
	}
	done := make(chan struct{})
	go func() { defer close(done); runIMAPPushListener(ctx, binding, st, s, state, retryDelay) }()
	t.Cleanup(func() {
		cancel()
		release()
		<-done
		<-s.Stop().Done()
	})
	// Receiving attempt 0 and attempt 1 proves the listener survived backoff
	// and read the still-locked store again instead of stopping after one failure.
	for wantAttempt := range 2 {
		select {
		case gotAttempt := <-attempts:
			requirements.Equal(wantAttempt, gotAttempt)
		case <-done:
			requirements.FailNow("transient store failure permanently stopped the listener", "before attempt %d", wantAttempt)
		}
	}
	select {
	case <-retry:
	case <-done:
		requirements.FailNow("listener stopped before logging reconnect warning")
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
	results := make(chan error, 2)
	s := scheduler.New(func(context.Context, string) error { return errors.New("unexpected ordinary sync") }).
		WithLogger(slog.New(slog.DiscardHandler)).
		WithRunWrapper(func(fn func(context.Context) error) func(context.Context) error {
			return func(ctx context.Context) error {
				err := fn(ctx)
				results <- err
				return err
			}
		})
	t.Cleanup(func() { <-s.Stop().Done() })
	_, failures := s.AddAccountsFromConfig(cfg)
	requirements.Empty(failures)
	bindings, err := emailPushBindings(t.Context(), cfg, st, s, slog.New(slog.DiscardHandler))
	requirements.NoError(err)
	s.WithAccountWakeSyncFunc(emailPushWakeSync(bindings, st, func(context.Context, *store.Source) (*gmail.SyncSummary, error) {
		return &gmail.SyncSummary{}, nil
	}))
	run, err := st.StartSync(src.ID, "incremental")
	requirements.NoError(err)
	requirements.NoError(st.PauseSyncWithCheckpoint(t.Context(), run, &store.Checkpoint{PageToken: "resume-cursor"}))
	_, err = s.WakeAccount(src.Identifier)
	requirements.NoError(err)
	requirements.ErrorIs(<-results, errEmailPushIncomplete, "a clean callback cannot erase durable debt")
	recovered, err := st.StartSync(src.ID, "incremental")
	requirements.NoError(err)
	requirements.NoError(st.CompleteSync(recovered, "1002"))
	_, err = s.WakeAccount(src.Identifier)
	requirements.NoError(err)
	requirements.NoError(<-results, "completed recovery permits the same source to succeed")
}

// emailPushRealIMAPWake binds the fixture source to an in-memory IMAP server
// and routes wake passes through the daemon's real IMAP sync.
func emailPushRealIMAPWake(t *testing.T, addr string) (*store.Store, *store.Source, *scheduler.Scheduler, <-chan error) {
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
	results := make(chan error, 4)
	s := scheduler.New(func(context.Context, string) error { return errors.New("unexpected ordinary sync") }).
		WithLogger(slog.New(slog.DiscardHandler)).
		WithRunWrapper(func(fn func(context.Context) error) func(context.Context) error {
			return func(ctx context.Context) error {
				err := fn(ctx)
				results <- err
				return err
			}
		})
	t.Cleanup(func() { <-s.Stop().Done() })
	_, failures := s.AddAccountsFromConfig(cfg)
	requirements.Empty(failures)
	bindings, err := emailPushBindings(t.Context(), cfg, st, s, slog.New(slog.DiscardHandler))
	requirements.NoError(err)
	s.WithAccountWakeSyncFunc(emailPushWakeSync(bindings, st, func(ctx context.Context, current *store.Source) (*gmail.SyncSummary, error) {
		return runEmailPushSource(ctx, current, st, state, nil)
	}))
	return st, src, s, results
}

func TestEmailPushIMAPRecoversEarlierFetchFailure(t *testing.T) {
	requirements := require.New(t)
	addr, _ := testutil.StartIMAPMemServer(t, map[string]int{"INBOX": 1})
	st, src, s, results := emailPushRealIMAPWake(t, addr)
	// An earlier IMAP sync could not fetch the message. IMAP never records an
	// incremental run, so only this pass's own outcome can show recovery.
	failed, err := st.StartSync(src.ID, "full")
	requirements.NoError(err)
	requirements.NoError(st.RecordSyncRunItem(store.SyncRunItem{SyncRunID: failed, SourceMessageID: "INBOX|1", Phase: "fetch", Status: store.SyncRunItemStatusError, ErrorKind: "fetch_error"}))
	requirements.NoError(st.FailSync(failed, "synthetic fetch failure"))
	_, err = s.WakeAccount(src.Identifier)
	requirements.NoError(err)
	requirements.NoError(<-results, "a clean full IMAP pass archives the message and succeeds")
	var archived int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COUNT(*) FROM messages WHERE source_id = ?"), src.ID).Scan(&archived))
	assert.Equal(t, 1, archived)
}
