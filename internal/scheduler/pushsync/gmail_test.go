package pushsync

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/emailpush"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/provideridentity"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil/clitest"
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
	st, cfg, imapSrc := clitest.EmailPushFixture(t)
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
	bindings, err := Bind(t.Context(), cfg, st, sched, slog.New(slog.NewTextHandler(&logs, nil)))
	requirements.NoError(err)
	requirements.Len(bindings, 2)
	assertions.Equal(imapSrc.ID, bindings[imapSrc.Identifier].sourceID)
	assertions.Equal(gmailSrc.ID, bindings[gmailSrc.Identifier].sourceID)
	assertions.Contains(logs.String(), "email push Gmail source skipped; polling fallback retained")
	assertions.Contains(logs.String(), "source is not Gmail")
	assertions.Contains(logs.String(), "source not found")
}
