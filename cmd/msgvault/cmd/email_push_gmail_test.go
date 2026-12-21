package cmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/emailpush"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/provideridentity"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	syncer "go.kenn.io/msgvault/internal/sync"
	"go.kenn.io/msgvault/internal/testutil"
	emailfixture "go.kenn.io/msgvault/internal/testutil/email"
	"golang.org/x/oauth2"
)

const gmailReplayAccount = "reader@example.com"

type stubGmailPushClient struct {
	profile    *gmail.Profile
	profileErr error
	watch      *gmail.WatchResult
	watches    atomic.Int32
}

func (s *stubGmailPushClient) GetProfile(context.Context) (*gmail.Profile, error) {
	return s.profile, s.profileErr
}

func (s *stubGmailPushClient) Watch(context.Context, string) (*gmail.WatchResult, error) {
	s.watches.Add(1)
	return s.watch, nil
}

func (s *stubGmailPushClient) Close() error { return nil }

type stubGmailSubscriber struct{}

func (stubGmailSubscriber) Validate(context.Context) error                     { return nil }
func (stubGmailSubscriber) Pull(context.Context) ([]emailpush.Delivery, error) { return nil, nil }
func (stubGmailSubscriber) Acknowledge(context.Context, []string) error        { return nil }

func TestGmailPushProfileVerificationAndStopReasons(t *testing.T) {
	src := &store.Source{ID: 1, SourceType: sourceTypeGmail, Identifier: "reader@gmail.com"}

	t.Run("alias-accepted-and-foreign-rejected-before-watch", func(t *testing.T) {
		okClient := &stubGmailPushClient{
			profile: &gmail.Profile{EmailAddress: "r.e.a.d.e.r@googlemail.com"},
			watch:   &gmail.WatchResult{HistoryID: "99", Expiration: time.Now().Add(time.Hour)},
		}
		l := newBoundGmailPushListener("projects/example/topics/mail", okClient, stubGmailSubscriber{},
			func(context.Context) (*store.Source, error) { return src, nil },
			func() error { return nil }, false, nil,
		)
		watch, err := l.Watch(t.Context())
		require.NoError(t, err)
		assert.Equal(t, "r.e.a.d.e.r@googlemail.com", watch.EmailAddress)
		assert.Equal(t, int32(1), okClient.watches.Load())

		foreignClient := &stubGmailPushClient{
			profile: &gmail.Profile{EmailAddress: "foreign@example.com"},
			watch:   &gmail.WatchResult{HistoryID: "99", Expiration: time.Now().Add(time.Hour)},
		}
		lForeign := newBoundGmailPushListener("projects/example/topics/mail", foreignClient, stubGmailSubscriber{},
			func(context.Context) (*store.Source, error) { return src, nil },
			func() error { return nil }, false, nil,
		)
		_, err = lForeign.Watch(t.Context())
		require.ErrorIs(t, err, emailpush.ErrSourceUnavailable)
		assert.True(t, isPermanentGmailPushError(err))
		assert.Zero(t, foreignClient.watches.Load())
		assert.NotContains(t, err.Error(), "foreign@example.com")
	})

	t.Run("stop-reasons-redact-secrets", func(t *testing.T) {
		for _, tc := range []struct {
			name, want, forbidden string
			err                   error
		}{
			{"pubsub-validation", "subscriber credential file is unavailable", "/operator/path", &emailpush.ValidationError{Reason: "subscriber credential file is unavailable"}},
			{"pubsub-http", "HTTP 403", "projects/", &emailpush.HTTPError{StatusCode: http.StatusForbidden}},
			{"pubsub-oauth-rejected", "Pub/Sub subscriber credentials were rejected or revoked", "secret-refresh-body", &oauth2.RetrieveError{ErrorCode: "invalid_grant", Body: []byte("secret-refresh-body")}},
			{"gmail-credential", "Gmail authorization failed", "secret-body", provideridentity.ClassifyGmailProfileError(fmt.Errorf("secret-body: %w", &gmail.StatusError{StatusCode: http.StatusUnauthorized}), false)},
			{"gmail-watch-status", "Gmail watch setup failed (HTTP 403)", "secret-topic", &gmailPushStageError{stage: "Gmail watch setup", cause: fmt.Errorf("secret-topic: %w", &gmail.StatusError{StatusCode: http.StatusForbidden}), permanent: true}},
			{"source-unavailable", "source was removed, retired, replaced, or unscheduled", "", emailpush.ErrSourceUnavailable},
			{"fallback", "source, authentication, or configuration unavailable", "raw-secret", errors.New("raw-secret")},
		} {
			t.Run(tc.name, func(t *testing.T) {
				reason := gmailPushStopReason(tc.err)
				assert.Contains(t, reason, tc.want)
				if tc.forbidden != "" {
					assert.NotContains(t, reason, tc.forbidden)
				}
			})
		}
	})
}

func TestEmailPushGmailUnionBindingsAndSkipOnInvalid(t *testing.T) {
	requirements, assertions := require.New(t), assert.New(t)
	st, cfg, imapSrc := emailPushFixture(t)
	gmailSrc, err := st.GetOrCreateSource(sourceTypeGmail, gmailReplayAccount)
	requirements.NoError(err)
	otherIMAP, err := st.GetOrCreateSource(sourceTypeIMAP, "imap://other@example.test")
	requirements.NoError(err)
	cfg.Accounts = append(cfg.Accounts,
		config.AccountSchedule{Email: gmailSrc.Identifier, Schedule: "0 0 * * *", Enabled: true},
		config.AccountSchedule{Email: otherIMAP.Identifier, Schedule: "0 0 * * *", Enabled: true},
	)
	cfg.EmailPush.Gmail = []config.GmailPushConfig{
		{SourceID: gmailSrc.ID, Topic: "projects/example/topics/mail", Subscription: "projects/example/subscriptions/mail", CredentialsFile: "subscriber.json"},
		{SourceID: otherIMAP.ID, Topic: "projects/example/topics/mail", Subscription: "projects/example/subscriptions/wrong-type", CredentialsFile: "subscriber.json"},
		{SourceID: gmailSrc.ID + 999, Topic: "projects/example/topics/mail", Subscription: "projects/example/subscriptions/missing", CredentialsFile: "subscriber.json"},
	}

	sched := scheduler.New(func(context.Context, string) error { return nil }).WithLogger(slog.New(slog.DiscardHandler))
	_, errs := sched.AddAccountsFromConfig(cfg)
	requirements.Empty(errs)
	t.Cleanup(func() { <-sched.Stop().Done() })

	var logs bytes.Buffer
	bindings, err := emailPushBindings(t.Context(), cfg, st, sched, slog.New(slog.NewTextHandler(&logs, nil)))
	requirements.NoError(err)
	requirements.Len(bindings, 2)
	assertions.Equal(imapSrc.ID, bindings[imapSrc.Identifier].sourceID)
	assertions.Equal(gmailSrc.ID, bindings[gmailSrc.Identifier].sourceID)
	assertions.Contains(logs.String(), "email push Gmail source skipped; polling fallback retained")
	assertions.Contains(logs.String(), "source is not Gmail")
	assertions.Contains(logs.String(), "source not found")
}

type gmailPushFakeTransport struct {
	mu              sync.Mutex
	history         uint64
	historyExpired  bool
	profileEmail    string
	labels          []string
	delivered       bool
	raw             []byte
	watched         chan struct{}
	acked           chan struct{}
	releaseDelivery chan struct{}
	pullBlocked     chan struct{}
	pullCanceled    chan struct{}
	releasePull     chan struct{}
	pullExited      chan struct{}
	requests        []string
}

func newGmailPushFakeTransport(t *testing.T, labels []string) *gmailPushFakeTransport {
	t.Helper()
	p := &gmailPushFakeTransport{
		history:         1000,
		profileEmail:    gmailReplayAccount,
		labels:          labels,
		watched:         make(chan struct{}, 4),
		acked:           make(chan struct{}, 4),
		releaseDelivery: make(chan struct{}),
		pullBlocked:     make(chan struct{}, 4),
		pullCanceled:    make(chan struct{}, 4),
		releasePull:     make(chan struct{}),
		pullExited:      make(chan struct{}, 4),
		raw:             emailfixture.NewMessage().From("sender@example.com").To(gmailReplayAccount).Header("Message-ID", "<push-msg@example.com>").Body("Synthetic push body").Bytes(),
	}
	origClient, origTransport := http.DefaultClient, http.DefaultTransport
	http.DefaultClient = &http.Client{Transport: p}
	http.DefaultTransport = p
	t.Cleanup(func() { http.DefaultClient = origClient; http.DefaultTransport = origTransport })
	return p
}

func (p *gmailPushFakeTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.Body != nil {
		defer func() { _ = r.Body.Close() }()
	}
	reply := func(status int, body any) (*http.Response, error) {
		data, err := json.Marshal(body)
		if err != nil {
			return nil, err
		}
		return &http.Response{StatusCode: status, Header: http.Header{"Content-Type": []string{"application/json"}}, Body: io.NopCloser(strings.NewReader(string(data))), Request: r}, nil
	}
	p.mu.Lock()
	p.requests = append(p.requests, r.URL.Host+r.URL.Path)
	switch r.URL.Host {
	case "oauth2.googleapis.com":
		p.mu.Unlock()
		return reply(http.StatusOK, map[string]any{"access_token": "synthetic-access", "token_type": "Bearer", "expires_in": 3600})
	case "pubsub.googleapis.com":
		switch {
		case r.Method == http.MethodGet:
			p.mu.Unlock()
			return reply(http.StatusOK, map[string]any{"name": "projects/example/subscriptions/mail", "topic": "projects/example/topics/mail", "pushConfig": map[string]any{}})
		case strings.HasSuffix(r.URL.Path, ":pull"):
			if p.delivered {
				p.mu.Unlock()
				select {
				case p.pullBlocked <- struct{}{}:
				default:
				}
				<-r.Context().Done()
				select {
				case p.pullCanceled <- struct{}{}:
				default:
				}
				<-p.releasePull
				select {
				case p.pullExited <- struct{}{}:
				default:
				}
				return nil, r.Context().Err()
			}
			p.delivered = true
			p.mu.Unlock()
			select {
			case <-p.releaseDelivery:
			case <-r.Context().Done():
				return nil, r.Context().Err()
			}
			// Real Gmail notification JSON uses numeric historyId.
			payload := `{"emailAddress":"reader@example.com","historyId":77777}`
			return reply(http.StatusOK, map[string]any{"receivedMessages": []any{map[string]any{"ackId": "ack-1", "message": map[string]string{"data": base64.StdEncoding.EncodeToString([]byte(payload))}}}})
		case strings.HasSuffix(r.URL.Path, ":acknowledge"):
			p.mu.Unlock()
			select {
			case p.acked <- struct{}{}:
			default:
			}
			return reply(http.StatusOK, map[string]any{})
		}
	case "gmail.googleapis.com":
		history, profileEmail, labels, raw, expired := p.history, p.profileEmail, p.labels, p.raw, p.historyExpired
		p.mu.Unlock()
		switch {
		case strings.HasSuffix(r.URL.Path, "/profile"):
			return reply(http.StatusOK, map[string]any{"emailAddress": profileEmail, "historyId": strconv.FormatUint(history, 10), "messagesTotal": 1})
		case strings.HasSuffix(r.URL.Path, "/watch"):
			select {
			case p.watched <- struct{}{}:
			default:
			}
			return reply(http.StatusOK, map[string]string{"historyId": "99999", "expiration": strconv.FormatInt(time.Now().Add(time.Hour).UnixMilli(), 10)})
		case strings.HasSuffix(r.URL.Path, "/labels"):
			return reply(http.StatusOK, map[string]any{"labels": []any{map[string]string{"id": "INBOX", "name": "INBOX", "type": "system"}, map[string]string{"id": "SPAM", "name": "SPAM", "type": "system"}}})
		case strings.HasSuffix(r.URL.Path, "/history"):
			if expired {
				return reply(http.StatusNotFound, map[string]any{"error": map[string]any{"code": 404, "message": "history expired"}})
			}
			var records []any
			if history > 1000 && r.URL.Query().Get("startHistoryId") == "1000" {
				records = []any{map[string]any{"id": strconv.FormatUint(history, 10), "messagesAdded": []any{map[string]any{"message": map[string]any{"id": "push-msg", "threadId": "thread-1", "labelIds": labels}}}}}
			}
			return reply(http.StatusOK, map[string]any{"history": records, "historyId": strconv.FormatUint(history, 10)})
		case strings.HasSuffix(r.URL.Path, "/messages"):
			return reply(http.StatusOK, map[string]any{"messages": []any{}})
		case strings.HasSuffix(r.URL.Path, "/messages/push-msg"):
			return reply(http.StatusOK, map[string]any{"id": "push-msg", "threadId": "thread-1", "historyId": strconv.FormatUint(history, 10), "internalDate": "1700000000000", "labelIds": labels, "raw": base64.RawURLEncoding.EncodeToString(raw)})
		}
	}
	p.mu.Unlock()
	return nil, fmt.Errorf("unexpected request %s %s", r.Method, r.URL.Host+r.URL.Path)
}

func TestGmailPushIngestionRejectsForeignTokenAndHonorsSpamTrash(t *testing.T) {
	t.Run("foreign-mailbox-token-rejected-before-history", func(t *testing.T) {
		requirements, assertions := require.New(t), assert.New(t)
		manager, state := setupCommandOAuth(t)
		putCommandToken(t, state, gmailReplayAccount, oauth.ScopesGmailReadonly)
		provider := newGmailPushFakeTransport(t, []string{"INBOX"})
		provider.history = 1001
		provider.profileEmail = "other-mailbox@example.com"
		st := testutil.NewTestStore(t)
		source, err := st.GetOrCreateSource(sourceTypeGmail, gmailReplayAccount)
		requirements.NoError(err)
		requirements.NoError(st.UpdateSourceSyncCursor(source.ID, "1000"))
		source, err = st.GetSourceByID(source.ID)
		requirements.NoError(err)
		_, err = runEmailPushSource(t.Context(), source, st, state, func(context.Context, string) (*oauth.Manager, error) { return manager, nil })
		requirements.ErrorIs(err, errEmailPushIncomplete)
		assertions.NotContains(err.Error(), "other-mailbox@example.com")
		current, err := st.GetSourceByID(source.ID)
		requirements.NoError(err)
		assertions.Equal("1000", current.SyncCursor.String)
		var runs int
		requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COUNT(*) FROM sync_runs WHERE source_id = ?"), source.ID).Scan(&runs))
		assertions.Zero(runs)
		provider.mu.Lock()
		reqs := append([]string(nil), provider.requests...)
		provider.mu.Unlock()
		for _, path := range reqs {
			assertions.NotContains(path, "/history")
			assertions.NotContains(path, "/messages/")
		}
	})

	t.Run("spam-trash-exclusion", func(t *testing.T) {
		requirements, assertions := require.New(t), assert.New(t)
		manager, state := setupCommandOAuth(t)
		putCommandToken(t, state, gmailReplayAccount, oauth.ScopesGmailReadonly)
		provider := newGmailPushFakeTransport(t, []string{"SPAM"})
		provider.history = 1001
		st := testutil.NewTestStore(t)
		source, err := st.GetOrCreateSource(sourceTypeGmail, gmailReplayAccount)
		requirements.NoError(err)
		requirements.NoError(st.UpdateSourceSyncCursor(source.ID, "1000"))
		source, err = st.GetSourceByID(source.ID)
		requirements.NoError(err)
		state.cfg.Accounts = []config.AccountSchedule{{Email: source.Identifier, Schedule: "0 0 * * *", Enabled: true, GmailSkipSpamTrash: true}}
		summary, err := runEmailPushSource(t.Context(), source, st, state, func(context.Context, string) (*oauth.Manager, error) { return manager, nil })
		requirements.NoError(err)
		requirements.NotNil(summary)
		assertions.Zero(summary.MessagesAdded)
	})
}

func TestEmailPushGmailRuntimeArchivesAndJoinsPullOnStop(t *testing.T) {
	requirements, assertions := require.New(t), assert.New(t)
	manager, state := setupCommandOAuth(t)
	putCommandToken(t, state, gmailReplayAccount, oauth.ScopesGmailReadonly)
	provider := newGmailPushFakeTransport(t, []string{"INBOX"})
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(sourceTypeGmail, gmailReplayAccount)
	requirements.NoError(err)
	requirements.NoError(st.UpdateSourceSyncCursor(source.ID, "1000"))
	state.cfg.Accounts = []config.AccountSchedule{{Email: source.Identifier, Schedule: "0 0 * * *", Enabled: true}}
	state.cfg.Analytics.AutoBuildCache = false
	credentialsPath := filepath.Join(state.cfg.HomeDir, "subscriber.json")
	requirements.NoError(os.WriteFile(credentialsPath, []byte(`{"type":"authorized_user","client_id":"synthetic","client_secret":"synthetic","refresh_token":"synthetic"}`), 0o600))
	_, err = toml.Decode(fmt.Sprintf(`[[email_push.gmail]]
source_id = %d
topic = "projects/example/topics/mail"
subscription = "projects/example/subscriptions/mail"
credentials_file = %q
`, source.ID, filepath.ToSlash(credentialsPath)), state.cfg)
	requirements.NoError(err)

	syncDone := make(chan error, 8)
	sched := scheduler.New(func(context.Context, string) error { return errors.New("ordinary dispatcher must not run") }).
		WithLogger(slog.New(slog.DiscardHandler)).
		WithRunWrapper(func(fn func(context.Context) error) func(context.Context) error {
			return func(ctx context.Context) error {
				err := fn(ctx)
				syncDone <- err
				return err
			}
		})
	_, scheduleErrors := sched.AddAccountsFromConfig(state.cfg)
	requirements.Empty(scheduleErrors)
	runtime, err := startEmailPush(t.Context(), state.cfg, st, sched, state, nil, func(context.Context, string) (*oauth.Manager, error) { return manager, nil })
	requirements.NoError(err)
	releaseDeliveryOnce := sync.OnceFunc(func() { close(provider.releaseDelivery) })
	releaseOnce := sync.OnceFunc(func() { close(provider.releasePull) })
	t.Cleanup(func() { releaseDeliveryOnce(); releaseOnce(); runtime.Stop(); <-sched.Stop().Done() })

	<-provider.watched
	// Complete startup catch-up at history 1000 before releasing any Pub/Sub delivery.
	requirements.NoError(<-syncDone)
	var count int
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COUNT(*) FROM messages WHERE source_id = ?"), source.ID).Scan(&count))
	assertions.Zero(count, "startup catch-up at history 1000 must not archive the later notification message")

	// Advance mailbox history and release the first Pub/Sub notification; only
	// the notification-triggered wake sync can now archive the new message.
	provider.mu.Lock()
	provider.history = 1001
	provider.mu.Unlock()
	releaseDeliveryOnce()
	<-provider.acked
	<-provider.pullBlocked
	requirements.NoError(<-syncDone)
	requirements.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COUNT(*) FROM messages WHERE source_id = ?"), source.ID).Scan(&count))
	assertions.Equal(1, count)

	// Prove runtime.Stop() cancels Pull and waits for it to exit before returning.
	stopDone := make(chan struct{})
	go func() {
		runtime.Stop()
		close(stopDone)
	}()
	<-provider.pullCanceled
	select {
	case <-stopDone:
		requirements.FailNow("runtime.Stop() returned before Pull exited")
	default:
	}
	releaseOnce()
	<-provider.pullExited
	<-stopDone
	assertions.True(sched.IsScheduled(source.Identifier), "push shutdown preserves registered polling fallback")
}

func TestGmailStopOnExpiredAndRecoversAfterStop(t *testing.T) {
	manager, state := setupCommandOAuth(t)
	putCommandToken(t, state, gmailReplayAccount, oauth.ScopesGmailReadonly)
	provider := newGmailPushFakeTransport(t, nil)
	provider.history = 2000
	provider.historyExpired = true
	st := testutil.NewTestStore(t)
	source, err := st.GetOrCreateSource(sourceTypeGmail, gmailReplayAccount)
	require.NoError(t, err)
	require.NoError(t, st.UpdateSourceSyncCursor(source.ID, "1000"))
	source, err = st.GetSourceByID(source.ID)
	require.NoError(t, err)
	state.cfg.Accounts = []config.AccountSchedule{{Email: source.Identifier, GmailStopOnExpiredHistory: true}}
	state.cfg.Analytics.AutoBuildCache = false
	getManager := func(context.Context, string) (*oauth.Manager, error) { return manager, nil }
	command := fmt.Sprintf("msgvault sync --recover-expired-history --source-id %d", source.ID)
	_, err = runScheduledGmailSyncWithOptions(t.Context(), source.Identifier, source, st, getManager, state, false)
	var stopped *syncer.HistoryRecoveryStoppedError
	require.ErrorAs(t, err, &stopped)
	_, err = runEmailPushSource(t.Context(), source, st, state, getManager)
	require.ErrorIs(t, err, errEmailPushIncomplete)
	assert.Contains(t, err.Error(), command)
	assert.NotContains(t, err.Error(), source.Identifier)
	current, err := st.GetSourceByID(source.ID)
	require.NoError(t, err)
	err = runIncrementalSync(t.Context(), st, getManager, current, state, false)
	require.ErrorAs(t, err, &stopped)
	require.NoError(t, runIncrementalSync(t.Context(), st, getManager, current, state, true))
	current, err = st.GetSourceByID(source.ID)
	require.NoError(t, err)
	assert.Equal(t, "2000", current.SyncCursor.String)
}
