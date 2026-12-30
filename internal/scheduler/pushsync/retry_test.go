package pushsync

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/clitest"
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
	retry := make(chan struct{}, 8)
	logger := slog.New(&emailPushRetryHandler{retry: retry})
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
		// Park inside httpretry.Wait on listenerCtx.Done() rather than
		// unblocking on parent ctx.Done() with a zero delay before child
		// cancellation propagates.
		return time.Hour
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		runIMAPPushListener(ctx, binding, st, s, logger, func(context.Context, *store.Source) (InboxWatcher, error) {
			return nil, errors.New("unexpected IMAP connection while the source is locked")
		}, retryDelay)
	}()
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
	st, cfg, src := clitest.EmailPushFixture(t)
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
	bindings, err := Bind(t.Context(), cfg, st, s, slog.New(slog.DiscardHandler))
	requirements.NoError(err)
	s.WithAccountWakeSyncFunc(bindings.WakeSync(st, func(context.Context, *store.Source) (*gmail.SyncSummary, error) {
		return &gmail.SyncSummary{}, nil
	}))
	run, err := st.StartSync(src.ID, "incremental")
	requirements.NoError(err)
	requirements.NoError(st.PauseSyncWithCheckpoint(t.Context(), run, &store.Checkpoint{PageToken: "resume-cursor"}))
	_, err = s.WakeAccount(src.Identifier)
	requirements.NoError(err)
	requirements.ErrorIs(<-results, ErrIncomplete, "a clean callback cannot erase durable debt")
	recovered, err := st.StartSync(src.ID, "incremental")
	requirements.NoError(err)
	requirements.NoError(st.CompleteSync(recovered, "1002"))
	_, err = s.WakeAccount(src.Identifier)
	requirements.NoError(err)
	requirements.NoError(<-results, "completed recovery permits the same source to succeed")
}
