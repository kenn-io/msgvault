package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/emailpush"
	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/provideridentity"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"golang.org/x/oauth2"
)

type gmailPushClient interface {
	GetProfile(ctx context.Context) (*gmail.Profile, error)
	Watch(ctx context.Context, topic string) (*gmail.WatchResult, error)
	Close() error
}

type gmailPushStageError struct {
	stage     string
	cause     error
	permanent bool
}

func (e *gmailPushStageError) Error() string { return e.stage + " failed" }
func (e *gmailPushStageError) Unwrap() error { return e.cause }
func (e *gmailPushStageError) Is(target error) bool {
	return e.permanent && target == emailpush.ErrPermanent
}

func isPermanentGmailPushError(err error) bool {
	if errors.Is(err, emailpush.ErrSourceUnavailable) || errors.Is(err, emailpush.ErrPermanent) || emailpush.IsTerminalSubscriberError(err) {
		return true
	}
	if stage, ok := errors.AsType[*gmailPushStageError](err); ok && stage.permanent {
		return true
	}
	if _, ok := errors.AsType[*provideridentity.GmailCredentialError](err); ok {
		return true
	}
	if _, ok := errors.AsType[*gmail.ThrottledError](err); ok {
		return false
	}
	if status, ok := errors.AsType[*gmail.StatusError](err); ok {
		return status.StatusCode >= http.StatusBadRequest && status.StatusCode < http.StatusInternalServerError &&
			status.StatusCode != http.StatusRequestTimeout && status.StatusCode != http.StatusTooManyRequests
	}
	return false
}

// gmailPushStopReason names the setup stage that stopped a listener using only
// fixed text or HTTP status codes; provider bodies and credentials never log.
func gmailPushStopReason(err error) string {
	if validation, ok := errors.AsType[*emailpush.ValidationError](err); ok {
		return validation.Error()
	}
	if credential, ok := errors.AsType[*provideridentity.GmailCredentialError](err); ok {
		if remediation := credential.Remediation(); remediation != "" {
			return "Gmail authorization failed: " + remediation
		}
		return "Gmail authorization failed"
	}
	if status, ok := errors.AsType[*emailpush.HTTPError](err); ok {
		return fmt.Sprintf("Pub/Sub rejected the subscriber (HTTP %d); check the subscription and permissions", status.StatusCode)
	}
	if _, ok := errors.AsType[*oauth2.RetrieveError](err); ok {
		return "Pub/Sub subscriber credentials were rejected or revoked; refresh or replace credentials_file"
	}
	if stage, ok := errors.AsType[*gmailPushStageError](err); ok {
		if status, ok := errors.AsType[*gmail.StatusError](err); ok {
			return fmt.Sprintf("%s failed (HTTP %d)", stage.stage, status.StatusCode)
		}
		return stage.stage + " failed"
	}
	if errors.Is(err, emailpush.ErrSourceUnavailable) {
		return "source was removed, retired, replaced, or unscheduled"
	}
	return "source, authentication, or configuration unavailable"
}

func newGmailPushListenerForBinding(
	ctx context.Context, entry config.GmailPushConfig, binding emailPushBinding,
	st *store.Store, sched *scheduler.Scheduler, state *invocation,
	getOAuthMgr func(context.Context, string) (*oauth.Manager, error),
) (*emailpush.GmailListener, io.Closer, error) {
	if err := entry.Validate(); err != nil {
		return nil, nil, &gmailPushStageError{stage: "Gmail push configuration", cause: err, permanent: true}
	}
	if st == nil || sched == nil || state == nil || state.cfg == nil || getOAuthMgr == nil {
		return nil, nil, &gmailPushStageError{stage: "Gmail push configuration", permanent: true}
	}
	current := func(ctx context.Context) (*store.Source, error) {
		if !sched.IsScheduled(binding.identifier) {
			return nil, emailpush.ErrSourceUnavailable
		}
		src, err := binding.current(ctx, st)
		if errors.Is(err, errEmailPushBinding) {
			return nil, emailpush.ErrSourceUnavailable
		}
		return src, err
	}
	source, err := current(ctx)
	if err != nil {
		return nil, nil, err
	}
	apiClient, serviceAccount, err := newDaemonGmailClient(ctx, source.Identifier, source, getOAuthMgr, state, oauth.Scopes)
	if err != nil {
		return nil, nil, &gmailPushStageError{stage: "Gmail source credentials", cause: err, permanent: isPermanentGmailPushError(err)}
	}
	client, ok := apiClient.(gmailPushClient)
	if !ok {
		_ = apiClient.Close()
		return nil, nil, &gmailPushStageError{stage: "Gmail watch capability", permanent: true}
	}
	credPath := state.cfg.ResolveCredentialPath(entry.CredentialsFile)
	subscriber, err := emailpush.NewPubSubFromCredentials(ctx, credPath, entry.Subscription, entry.Topic)
	if err != nil {
		_ = client.Close()
		return nil, nil, &gmailPushStageError{stage: "Gmail subscriber credentials", cause: err, permanent: isPermanentGmailPushError(err)}
	}
	var report func(error)
	if state.logger != nil {
		report = func(err error) {
			state.logger.Warn("Gmail push is retrying; polling remains enabled", "source_id", binding.sourceID, "reason", gmailPushStopReason(err))
		}
	}
	listener := newBoundGmailPushListener(entry.Topic, client, subscriber, current, func() error {
		if _, err := sched.WakeAccount(binding.identifier); err != nil {
			return emailpush.ErrSourceUnavailable
		}
		return nil
	}, serviceAccount, report)
	return listener, client, nil
}

func newBoundGmailPushListener(
	topic string, client gmailPushClient, subscriber emailpush.GmailSubscriber,
	current func(context.Context) (*store.Source, error), wake func() error,
	serviceAccount bool, onError func(error),
) *emailpush.GmailListener {
	return &emailpush.GmailListener{
		Subscriber:     subscriber,
		OnError:        onError,
		ValidateSource: func(ctx context.Context) error { _, err := current(ctx); return err },
		Wake:           wake,
		Watch: func(ctx context.Context) (emailpush.GmailWatch, error) {
			source, err := current(ctx)
			if err != nil {
				return emailpush.GmailWatch{}, err
			}
			profile, err := client.GetProfile(ctx)
			if err != nil {
				classified := provideridentity.ClassifyGmailProfileError(err, serviceAccount)
				return emailpush.GmailWatch{}, &gmailPushStageError{stage: "Gmail profile verification", cause: classified, permanent: isPermanentGmailPushError(classified)}
			}
			if profile == nil {
				return emailpush.GmailWatch{}, &gmailPushStageError{stage: "Gmail profile verification"}
			}
			if _, err := provideridentity.GmailProfileEvidence(source, profile.EmailAddress); err != nil {
				return emailpush.GmailWatch{}, &gmailPushStageError{stage: "Gmail profile binding", cause: emailpush.ErrSourceUnavailable, permanent: true}
			}
			result, err := client.Watch(ctx, topic)
			if err != nil {
				return emailpush.GmailWatch{}, &gmailPushStageError{stage: "Gmail watch setup (check topic and publisher permission)", cause: err, permanent: isPermanentGmailPushError(err)}
			}
			if result == nil {
				return emailpush.GmailWatch{}, &gmailPushStageError{stage: "Gmail watch response"}
			}
			return emailpush.GmailWatch{EmailAddress: profile.EmailAddress, Expiration: result.Expiration}, nil
		},
	}
}

// runGmailPushListener owns the session and client lifetime. Transient setup
// failures retry with bounded jitter; permanent failures leave polling enabled.
func runGmailPushListener(ctx context.Context, entry config.GmailPushConfig, binding emailPushBinding,
	st *store.Store, sched *scheduler.Scheduler, state *invocation,
	getOAuthMgr func(context.Context, string) (*oauth.Manager, error),
) {
	for attempt := 0; ctx.Err() == nil; attempt++ {
		listener, closer, err := newGmailPushListenerForBinding(ctx, entry, binding, st, sched, state, getOAuthMgr)
		if err == nil {
			err = listener.Run(ctx)
			_ = closer.Close()
		}
		if ctx.Err() != nil {
			return
		}
		if isPermanentGmailPushError(err) {
			state.logger.Warn("Gmail push listener stopped; polling remains enabled. Restart the daemon after fixing the cause.",
				"source_id", binding.sourceID, "reason", gmailPushStopReason(err))
			return
		}
		delay := imapPushRetryDelay(attempt)
		state.logger.Warn("Gmail push listener reconnecting; polling remains enabled", "source_id", binding.sourceID, "retry_in", delay)
		if !waitEmailPushRetry(ctx, delay) {
			return
		}
	}
}
