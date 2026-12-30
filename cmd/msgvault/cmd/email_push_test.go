package cmd

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"

	imapapi "github.com/emersion/go-imap/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/testutil/clitest"
)

func TestEmailPushRealFactoryKeepsCredentialsSourceBound(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st, cfg, src := clitest.EmailPushFixture(t)
	addr, _ := testutil.StartIMAPMemServer(t, map[string]int{"INBOX": 1})
	host, portText, err := net.SplitHostPort(addr)
	requirements.NoError(err)
	port, err := strconv.Atoi(portText)
	requirements.NoError(err)
	imapCfg := &imaplib.Config{Host: host, Port: port, Username: testutil.IMAPTestUsername}
	encoded, err := imapCfg.ToJSON()
	requirements.NoError(err)
	requirements.NoError(st.UpdateSourceSyncConfig(t.Context(), src.ID, encoded))
	src, err = st.GetSourceByID(src.ID)
	requirements.NoError(err)
	requirements.NoError(imaplib.SaveCredentials(cfg.TokensDir(), src.Identifier, testutil.IMAPTestPassword))
	state := testInvocationWithConfig(cfg)
	watcher, err := newEmailPushIMAPWatcher(t.Context(), src, state)
	requirements.NoError(err)
	client, ok := watcher.(*imaplib.Client)
	requirements.True(ok)
	profile, err := client.GetProfile(t.Context())
	requirements.NoError(err)
	assertions.Equal(int64(1), profile.MessagesTotal)
	requirements.NoError(watcher.Close())
	other, err := st.GetOrCreateSource(sourceTypeIMAP, "imap://other@example.test")
	requirements.NoError(err)
	requirements.NoError(st.UpdateSourceSyncConfig(t.Context(), other.ID, encoded))
	other, err = st.GetSourceByID(other.ID)
	requirements.NoError(err)
	_, err = newEmailPushIMAPWatcher(t.Context(), other, state)
	requirements.Error(err, "another source's credentials must not supply this source")
}

type emailPushReadyHandler struct {
	ready chan struct{}
	once  sync.Once
}

func (h *emailPushReadyHandler) Enabled(context.Context, slog.Level) bool { return true }
func (h *emailPushReadyHandler) Handle(_ context.Context, r slog.Record) error {
	if r.Message == "email push IMAP listener connected" {
		h.once.Do(func() { close(h.ready) })
	}
	return nil
}
func (h *emailPushReadyHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *emailPushReadyHandler) WithGroup(string) slog.Handler      { return h }

func TestEmailPushHintArchivesThroughRealIMAPSync(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st, cfg, src := clitest.EmailPushFixture(t)
	addr, user := testutil.StartIMAPMemServerForDrafts(t, testutil.IMAPDraftServerOptions{MessagesPerMailbox: map[string]int{"INBOX": 1}, Caps: imapapi.CapSet{imapapi.CapIMAP4rev1: {}, imapapi.CapIdle: {}}})
	host, portText, err := net.SplitHostPort(addr)
	requirements.NoError(err)
	port, err := strconv.Atoi(portText)
	requirements.NoError(err)
	imapCfg := &imaplib.Config{Host: host, Port: port, Username: testutil.IMAPTestUsername}
	encoded, err := imapCfg.ToJSON()
	requirements.NoError(err)
	requirements.NoError(st.UpdateSourceSyncConfig(t.Context(), src.ID, encoded))
	requirements.NoError(imaplib.SaveCredentials(cfg.TokensDir(), src.Identifier, testutil.IMAPTestPassword))
	ready := &emailPushReadyHandler{ready: make(chan struct{})}
	state := testInvocationWithConfig(cfg)
	state.logger = slog.New(ready)
	// Use the actual cache policy, including its invocation-context check.
	// SQL/live-data mode needs no subprocess or generated analytics files.
	cfg.Analytics.AutoBuildCache = false
	var ordinary, totalRuns atomic.Int32
	syncDone := make(chan error, 8)
	s := scheduler.New(func(context.Context, string) error {
		ordinary.Add(1)
		return errors.New("unexpected ordinary dispatcher")
	}).WithLogger(slog.New(slog.DiscardHandler)).WithRunWrapper(func(fn func(context.Context) error) func(context.Context) error {
		return func(ctx context.Context) error {
			err := fn(ctx)
			totalRuns.Add(1)
			syncDone <- err
			return err
		}
	})
	_, errs := s.AddAccountsFromConfig(cfg)
	requirements.Empty(errs)
	start, err := prepareEmailPush(t.Context(), cfg, st, s, state, nil, nil)
	requirements.NoError(err)
	runtime := start()
	stopped := sync.OnceFunc(func() { runtime.Stop(); <-s.Stop().Done() })
	t.Cleanup(stopped)
	<-ready.ready
	count := func() int {
		var got int
		requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COUNT(*) FROM messages WHERE source_id = ?"), src.ID).Scan(&got))
		return got
	}
	// Startup requests exactly one catchup sync after IDLE is established.
	requirements.NoError(<-syncDone, "startup catchup sync must succeed with cache disabled")
	assertions.Equal(1, count())

	// Append a second message after the first sync finished so only the IDLE
	// hint can trigger its archival.
	testutil.AppendIMAPMessageWithoutMessageID(t, user, "INBOX", "second synthetic message")
	requirements.NoError(<-syncDone, "IDLE hint sync must succeed")
	assertions.Equal(2, count())

	stopped()
	assertions.Equal(int32(2), totalRuns.Load(), "connect and one IDLE update must trigger exactly two syncs")
	assertions.True(s.IsScheduled(src.Identifier), "poll fallback remains registered")
	assertions.Zero(ordinary.Load())
}
