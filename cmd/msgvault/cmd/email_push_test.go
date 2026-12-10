package cmd

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"net"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	imapapi "github.com/emersion/go-imap/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/gmail"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func emailPushFixture(t *testing.T) (*store.Store, *config.Config, *store.Source) {
	t.Helper()
	requirements := require.New(t)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource(sourceTypeIMAP, "imap://owner@example.test")
	requirements.NoError(err)
	dir := t.TempDir()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = dir
	cfg.Data.DataDir = dir
	cfg.EmailPush.IMAPSourceIDs = []int64{src.ID}
	cfg.Accounts = []config.AccountSchedule{{Email: src.Identifier, Schedule: "0 0 * * *", Enabled: true}}
	return st, cfg, src
}

func TestEmailPushBindingValidation(t *testing.T) {
	for _, tc := range []struct {
		kind       string
		wantReason string
	}{
		{kind: "valid"},
		{kind: "wrong-type", wantReason: "source is not IMAP"},
		{kind: "missing", wantReason: "source not found"},
		{kind: "retired", wantReason: "source is retired"},
		{kind: "disabled", wantReason: "source needs an enabled account schedule"},
		{kind: "empty-schedule", wantReason: "source needs an enabled account schedule"},
		{kind: "alias-key", wantReason: "source needs exactly one enabled schedule using its account identifier"},
		{kind: "duplicate-key", wantReason: "source needs exactly one enabled schedule using its account identifier"},
	} {
		t.Run(tc.kind, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)
			st, cfg, src := emailPushFixture(t)
			s := scheduler.New(func(context.Context, string) error { return nil })
			switch tc.kind {
			case "wrong-type":
				other, err := st.GetOrCreateSource(sourceTypeGmail, "other@example.test")
				requirements.NoError(err)
				cfg.EmailPush.IMAPSourceIDs = []int64{other.ID}
				cfg.Accounts[0].Email = other.Identifier
			case "missing":
				cfg.EmailPush.IMAPSourceIDs = []int64{src.ID + 999}
			case "retired":
				dest, err := st.GetOrCreateSource(sourceTypeIMAP, "imap://dest@example.test")
				requirements.NoError(err)
				_, err = st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: src.ID, IntoSourceID: dest.ID})
				requirements.NoError(err)
			case "disabled":
				cfg.Accounts[0].Enabled = false
			case "empty-schedule":
				cfg.Accounts[0].Schedule = ""
			case "alias-key":
				cfg.Accounts[0].Email = "friendly"
			case "duplicate-key":
				cfg.Accounts = append(cfg.Accounts, cfg.Accounts[0])
			}
			_, errs := s.AddAccountsFromConfig(cfg)
			requirements.Empty(errs)
			var logs bytes.Buffer
			logger := slog.New(slog.NewTextHandler(&logs, nil))
			bindings, err := emailPushBindings(t.Context(), cfg, st, s, logger)
			requirements.NoError(err, "per-source push issues must warn and fall back to polling without failing startup")
			if tc.kind == "valid" {
				assertions.Equal(src.ID, bindings[src.Identifier].sourceID)
				assertions.Empty(logs.String())
			} else {
				assertions.Empty(bindings)
				assertions.Contains(logs.String(), "email push IMAP source skipped; polling fallback retained")
				assertions.Contains(logs.String(), tc.wantReason)
			}
			<-s.Stop().Done()
		})
	}
}

func TestEmailPushStartupSkipsRemovedSourceAndKeepsValidSource(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st, cfg, validSrc := emailPushFixture(t)
	removedSrc, err := st.GetOrCreateSource(sourceTypeIMAP, "imap://removed@example.test")
	requirements.NoError(err)
	_, _, err = st.RemoveSourceSerialized(t.Context(), removedSrc.ID)
	requirements.NoError(err)

	cfg.EmailPush.IMAPSourceIDs = []int64{removedSrc.ID, validSrc.ID}
	s := scheduler.New(func(context.Context, string) error { return nil }).WithLogger(slog.New(slog.DiscardHandler))
	_, errs := s.AddAccountsFromConfig(cfg)
	requirements.Empty(errs)
	t.Cleanup(func() { <-s.Stop().Done() })

	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	bindings, err := emailPushBindings(t.Context(), cfg, st, s, logger)
	requirements.NoError(err)
	requirements.Len(bindings, 1)
	assertions.Equal(validSrc.ID, bindings[validSrc.Identifier].sourceID)
	assertions.Contains(logs.String(), "email push IMAP source skipped; polling fallback retained")
	assertions.Contains(logs.String(), "source_id="+strconv.FormatInt(removedSrc.ID, 10))
	assertions.Contains(logs.String(), "source not found")
}

// Lookup failures keep the Store's useful context without repeating it.
func TestEmailPushBindingCurrentLookupErrors(t *testing.T) {
	st, _, src := emailPushFixture(t)
	binding := emailPushBinding{sourceID: src.ID, sourceType: src.SourceType, identifier: src.Identifier, token: "synthetic-token"}
	canceled, cancel := context.WithCancel(t.Context())
	cancel()
	deadline, cancelDeadline := context.WithDeadline(t.Context(), time.Unix(0, 0))
	defer cancelDeadline()
	for _, tc := range []struct {
		name  string
		ctx   context.Context
		cause error
	}{
		{"canceled", canceled, context.Canceled},
		{"deadline", deadline, context.DeadlineExceeded},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := binding.current(tc.ctx, st)
			require.ErrorIs(t, err, tc.cause)
			assert.Nil(t, got)
			require.EqualError(t, err, "read email push source binding: "+tc.cause.Error())
			assert.NotErrorIs(t, err, errEmailPushBinding)
		})
	}
	t.Run("missing-token", func(t *testing.T) {
		missing := binding
		missing.token = ""
		got, err := missing.current(t.Context(), st)
		assert.Nil(t, got)
		require.EqualError(t, err, "email push source binding is missing")
		assert.NotErrorIs(t, err, errEmailPushBinding)
	})
}

func TestEmailPushSourceGuardRejectsRetirementAndReplacement(t *testing.T) {
	for _, change := range []string{"merged", "identifier", "replacement", "alias-collision", "same-id-replacement"} {
		t.Run(change, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)
			st, cfg, src := emailPushFixture(t)
			s := scheduler.New(func(context.Context, string) error { return nil })
			_, errs := s.AddAccountsFromConfig(cfg)
			requirements.Empty(errs)
			bindings, err := emailPushBindings(t.Context(), cfg, st, s, slog.New(slog.DiscardHandler))
			requirements.NoError(err)
			var ran atomic.Int32
			callback := emailPushWakeSync(bindings, st, func(_ context.Context, selected *store.Source) (*gmail.SyncSummary, error) {
				assertions.Equal(src.ID, selected.ID)
				ran.Add(1)
				return &gmail.SyncSummary{}, nil
			})
			switch change {
			case "merged":
				other, e := st.GetOrCreateSource(sourceTypeIMAP, "imap://destination@example.test")
				requirements.NoError(e)
				_, err = st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: src.ID, IntoSourceID: other.ID})
				requirements.NoError(err)
			case "same-id-replacement":
				_, _, err = st.RemoveSourceSerialized(t.Context(), src.ID)
				requirements.NoError(err)
				replacement, e := st.GetOrCreateSource(sourceTypeIMAP, src.Identifier)
				requirements.NoError(e)
				if !st.IsPostgreSQL() {
					assertions.Equal(src.ID, replacement.ID)
				}
			case "identifier", "replacement":
				requirements.NoError(st.UpdateSourceIdentifier(t.Context(), src.ID, "imap://renamed@example.test"))
				if change == "replacement" {
					other, e := st.GetOrCreateSource(sourceTypeIMAP, src.Identifier)
					requirements.NoError(e)
					assertions.NotEqual(src.ID, other.ID)
				}
			case "alias-collision":
				other, e := st.GetOrCreateSource(sourceTypeGmail, "other@example.test")
				requirements.NoError(e)
				// Legacy catalogs can contain colliding display selectors. Exact
				// numeric binding must ignore the ordinary fuzzy dispatcher.
				_, err = st.DB().ExecContext(t.Context(), st.Rebind("UPDATE sources SET display_name = ? WHERE id = ?"), src.Identifier, other.ID)
				requirements.NoError(err)
			}
			err = callback(t.Context(), src.Identifier)
			if change == "alias-collision" {
				requirements.NoError(err)
				assertions.Equal(int32(1), ran.Load())
			} else {
				requirements.Error(err)
				assertions.Zero(ran.Load())
			}
			<-s.Stop().Done()
		})
	}
}

func TestEmailPushStrictSummaryOutcome(t *testing.T) {
	requirements := require.New(t)
	st, cfg, src := emailPushFixture(t)
	s := scheduler.New(func(context.Context, string) error { return nil })
	_, errs := s.AddAccountsFromConfig(cfg)
	requirements.Empty(errs)
	bindings, err := emailPushBindings(t.Context(), cfg, st, s, slog.New(slog.DiscardHandler))
	requirements.NoError(err)
	for _, tc := range []struct {
		name    string
		summary *gmail.SyncSummary
		err     error
		ok      bool
		reason  string
	}{
		{"complete", &gmail.SyncSummary{}, nil, true, ""},
		{"partial with nil error", &gmail.SyncSummary{Errors: 1}, nil, false, "Some mail could not be archived"},
		{"missing summary", nil, nil, false, "Sync completion unknown"},
		{"failed", nil, errors.New("synthetic provider error"), false, "provider synchronization failed"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assertions := assert.New(t)
			requirements := require.New(t)
			callback := emailPushWakeSync(bindings, st, func(context.Context, *store.Source) (*gmail.SyncSummary, error) { return tc.summary, tc.err })
			err := callback(t.Context(), src.Identifier)
			if tc.ok {
				requirements.NoError(err)
			} else {
				requirements.ErrorIs(err, errEmailPushIncomplete)
				requirements.ErrorContains(err, tc.reason)
				assertions.NotContains(err.Error(), "synthetic provider error")
			}
		})
	}
	<-s.Stop().Done()
}

func TestEmailPushRealFactoryKeepsCredentialsSourceBound(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st, cfg, src := emailPushFixture(t)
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
	st, cfg, src := emailPushFixture(t)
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
	runtime, err := startEmailPush(t.Context(), cfg, st, s, state, nil, nil)
	requirements.NoError(err)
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

type emailPushHeldGate struct{ entered, release chan struct{} }

func (g *emailPushHeldGate) BeginWork() (func(), bool) {
	return g.BeginWorkContext(context.Background())
}
func (g *emailPushHeldGate) BeginWorkContext(ctx context.Context) (func(), bool) {
	g.entered <- struct{}{}
	select {
	case <-g.release:
		return func() {}, true
	case <-ctx.Done():
		return nil, false
	}
}

func TestEmailPushSourceRetiredBetweenAdmissionAndGate(t *testing.T) {
	assertions := assert.New(t)
	requirements := require.New(t)
	st, cfg, src := emailPushFixture(t)
	gate := &emailPushHeldGate{entered: make(chan struct{}, 1), release: make(chan struct{})}
	var calls atomic.Int32
	result := make(chan error, 1)
	s := scheduler.New(func(context.Context, string) error { return errors.New("ordinary callback must not run") }).
		WithWorkTracker(gate).
		WithRunWrapper(func(fn func(context.Context) error) func(context.Context) error {
			return func(ctx context.Context) error {
				err := fn(ctx)
				result <- err
				return err
			}
		})
	_, errs := s.AddAccountsFromConfig(cfg)
	requirements.Empty(errs)
	bindings, err := emailPushBindings(t.Context(), cfg, st, s, slog.New(slog.DiscardHandler))
	requirements.NoError(err)
	s.WithAccountWakeSyncFunc(emailPushWakeSync(bindings, st, func(context.Context, *store.Source) (*gmail.SyncSummary, error) {
		calls.Add(1)
		return &gmail.SyncSummary{}, nil
	}))
	_, err = s.WakeAccount(src.Identifier)
	requirements.NoError(err)
	<-gate.entered
	other, err := st.GetOrCreateSource(sourceTypeIMAP, "imap://destination@example.test")
	requirements.NoError(err)
	_, err = st.MergeSourcesContext(t.Context(), store.MergeSourcesRequest{FromSourceID: src.ID, IntoSourceID: other.ID})
	requirements.NoError(err)
	close(gate.release)
	requirements.Error(<-result)
	assertions.Zero(calls.Load())
	<-s.Stop().Done()
}
