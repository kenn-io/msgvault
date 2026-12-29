package cmd

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/gmail"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/scheduler/pushsync"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/clitest"
)

// emailPushRealIMAPWake binds the fixture source to an in-memory IMAP server
// and routes wake passes through the daemon's real IMAP sync.
func emailPushRealIMAPWake(t *testing.T, addr string) (*store.Store, *store.Source, *scheduler.Scheduler, <-chan error) {
	t.Helper()
	requirements := require.New(t)
	st, cfg, src := clitest.EmailPushFixture(t)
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
	bindings, err := pushsync.Bind(t.Context(), cfg, st, s, slog.New(slog.DiscardHandler))
	requirements.NoError(err)
	s.WithAccountWakeSyncFunc(bindings.WakeSync(st, func(ctx context.Context, current *store.Source) (*gmail.SyncSummary, error) {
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
