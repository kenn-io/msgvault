package emailpush

import (
	"context"
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"fmt"
	"math/rand/v2"
	"net/http"
	"net/mail"
	"time"

	"go.kenn.io/msgvault/internal/oauth"
	"golang.org/x/oauth2"
)

// ErrSourceUnavailable indicates the watched Gmail source was removed, retired,
// replaced, or unscheduled, so the listener must stop.
var ErrSourceUnavailable = errors.New("gmail push source is unavailable")

// ErrPermanent indicates an unrecoverable provider or authorization failure
// (such as revoked OAuth or missing topic publish permission) that should stop
// the listener instead of retrying.
var ErrPermanent = errors.New("permanent gmail push failure")

// GmailSubscriber is an exclusive, account-bound Pub/Sub Pull transport.
type GmailSubscriber interface {
	Validate(ctx context.Context) error
	Pull(ctx context.Context) ([]Delivery, error)
	Acknowledge(ctx context.Context, ids []string) error
}

// GmailWatch is returned after profile verification and mailbox-wide watch setup.
type GmailWatch struct {
	EmailAddress string
	Expiration   time.Time
}

// GmailListener pulls Gmail Pub/Sub notifications on an exclusive subscription,
// ACKs deliveries on receipt, and wakes the source's existing scheduled sync.
// Cron polling remains the durable safety net for missed hints or sync retries.
type GmailListener struct {
	Subscriber         GmailSubscriber
	Watch              func(context.Context) (GmailWatch, error)
	ValidateSource     func(context.Context) error
	Wake               func() error
	OnError            func(error)
	RetryMin, RetryMax time.Duration
}

// Run blocks until cancellation, source unavailability, or a permanent setup or
// subscriber failure. On return all listener goroutines have exited.
func (l *GmailListener) Run(parent context.Context) error {
	if l.Subscriber == nil || l.Watch == nil || l.ValidateSource == nil || l.Wake == nil {
		return errors.New("gmail listener requires subscriber, watch, source check, and wake callbacks")
	}
	retryMin, retryMax := l.RetryMin, l.RetryMax
	if retryMin == 0 {
		retryMin = time.Second
	}
	if retryMax == 0 {
		retryMax = max(time.Minute, retryMin)
	}
	if retryMin < 0 || retryMax < retryMin {
		return errors.New("invalid Gmail listener retry bounds")
	}
	if err := parent.Err(); err != nil {
		return err
	}
	if err := l.ValidateSource(parent); err != nil {
		return err
	}
	if err := l.Subscriber.Validate(parent); err != nil {
		return err
	}
	initial, err := l.Watch(parent)
	if err != nil {
		return err
	}
	if !bareEmail(initial.EmailAddress) || !initial.Expiration.After(time.Now()) {
		return errors.New("gmail watch setup returned invalid identity or expiration")
	}
	if err := l.Wake(); err != nil {
		return err
	}

	ctx, cancel := context.WithCancelCause(parent)
	renewed := make(chan struct{})
	go func() {
		defer close(renewed)
		cancel(l.renewLoop(ctx, initial, retryMin, retryMax))
	}()
	defer func() {
		cancel(context.Canceled)
		<-renewed
	}()

	err = l.pullLoop(ctx, initial.EmailAddress, retryMin, retryMax)
	if ctx.Err() != nil {
		return cancelError(ctx)
	}
	return err
}

func (l *GmailListener) pullLoop(ctx context.Context, verifiedEmail string, retryMin, retryMax time.Duration) error {
	delay := retryMin
	recovering := false
	for {
		deliveries, err := l.Subscriber.Pull(ctx)
		if err != nil {
			if ctx.Err() != nil || IsTerminalSubscriberError(err) {
				return err
			}
			l.report(err)
			recovering = true
			if !waitTimer(ctx, jitterDelay(delay)) {
				return cancelError(ctx)
			}
			delay = min(retryMax, delay*2)
			continue
		}
		delay = retryMin
		if recovering {
			recovering = false
			if err := l.ValidateSource(ctx); err != nil {
				return err
			}
			if err := l.Wake(); err != nil {
				return err
			}
		}
		if len(deliveries) == 0 {
			continue
		}
		if err := l.ValidateSource(ctx); err != nil {
			if errors.Is(err, ErrSourceUnavailable) || ctx.Err() != nil {
				return err
			}
			l.report(err)
			if !waitTimer(ctx, jitterDelay(delay)) {
				return cancelError(ctx)
			}
			delay = min(retryMax, delay*2)
			continue
		}
		ackIDs := make([]string, 0, len(deliveries))
		shouldWake := false
		for _, d := range deliveries {
			if d.AckID != "" && len(d.AckID) <= MaxAckIDBytes {
				ackIDs = append(ackIDs, d.AckID)
			}
			if !isForeignNotification(d.Data, verifiedEmail) {
				shouldWake = true
			}
		}
		if err := l.Subscriber.Acknowledge(ctx, ackIDs); err != nil {
			if ctx.Err() != nil || IsTerminalSubscriberError(err) {
				return err
			}
			l.report(err)
		}
		if shouldWake {
			if err := l.Wake(); err != nil {
				return err
			}
		}
	}
}

func (l *GmailListener) renewLoop(ctx context.Context, initial GmailWatch, retryMin, retryMax time.Duration) error {
	delay := min(24*time.Hour, time.Until(initial.Expiration)/2)
	retry := retryMin
	for {
		if !waitTimer(ctx, delay) {
			return cancelError(ctx)
		}
		if err := l.ValidateSource(ctx); err != nil {
			if errors.Is(err, ErrSourceUnavailable) || ctx.Err() != nil {
				return err
			}
			l.report(err)
			delay = jitterDelay(retry)
			retry = min(retryMax, retry*2)
			continue
		}
		watch, err := l.Watch(ctx)
		if err != nil {
			if errors.Is(err, ErrSourceUnavailable) || errors.Is(err, ErrPermanent) || ctx.Err() != nil {
				return err
			}
			l.report(err)
			delay = jitterDelay(retry)
			retry = min(retryMax, retry*2)
			continue
		}
		if !bareEmail(watch.EmailAddress) || !oauth.SameGoogleAccount(initial.EmailAddress, watch.EmailAddress) {
			return ErrSourceUnavailable
		}
		if !watch.Expiration.After(time.Now()) {
			l.report(errors.New("gmail watch renewal returned expired timestamp"))
			delay = jitterDelay(retry)
			retry = min(retryMax, retry*2)
			continue
		}
		if err := l.Wake(); err != nil && errors.Is(err, ErrSourceUnavailable) {
			return err
		}
		retry = retryMin
		delay = min(24*time.Hour, time.Until(watch.Expiration)/2)
	}
}

func (l *GmailListener) report(err error) {
	if l.OnError != nil {
		l.OnError(err)
	}
}

// isForeignNotification returns true only when a decoded Pub/Sub payload
// explicitly names a different Google account. Any other delivery (including
// numeric historyId, unknown JSON fields, or minimal payloads) wakes catch-up.
func isForeignNotification(data, verifiedEmail string) bool {
	if data == "" || len(data) > base64.StdEncoding.EncodedLen(4096) {
		return false
	}
	var decoded []byte
	var err error
	for _, enc := range []*base64.Encoding{base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding} {
		decoded, err = enc.DecodeString(data)
		if err == nil {
			break
		}
	}
	if err != nil {
		return false
	}
	var payload struct {
		EmailAddress string `json:"emailAddress"`
	}
	if json.Unmarshal(decoded, &payload) != nil || !bareEmail(payload.EmailAddress) {
		return false
	}
	return !oauth.SameGoogleAccount(payload.EmailAddress, verifiedEmail)
}

func bareEmail(value string) bool {
	addr, err := mail.ParseAddress(value)
	return err == nil && addr.Name == "" && addr.Address == value
}

func cancelError(ctx context.Context) error {
	return fmt.Errorf("gmail listener canceled: %w", context.Cause(ctx))
}

func waitTimer(ctx context.Context, delay time.Duration) bool {
	if delay <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return ctx.Err() == nil
	}
}

func jitterDelay(delay time.Duration) time.Duration {
	lower := max(time.Nanosecond, delay/2)
	return lower + time.Duration(rand.Int64N(int64(delay-lower)+1)) //nolint:gosec // Retry timing jitter is not a security primitive.
}

// IsTerminalSubscriberError reports whether a Pub/Sub error is permanent and
// should stop the listener instead of retrying, including rejected OAuth2
// subscriber token refreshes.
func IsTerminalSubscriberError(err error) bool {
	if _, ok := errors.AsType[*ValidationError](err); ok {
		return true
	}
	if status, ok := errors.AsType[*HTTPError](err); ok {
		return isPermanentHTTPStatus(status.StatusCode)
	}
	if retrieve, ok := errors.AsType[*oauth2.RetrieveError](err); ok {
		switch retrieve.ErrorCode {
		case "invalid_grant", "invalid_client", "unauthorized_client", "invalid_scope":
			return true
		}
		if retrieve.Response != nil && isPermanentHTTPStatus(retrieve.Response.StatusCode) {
			return true
		}
	}
	return false
}

func isPermanentHTTPStatus(code int) bool {
	return code >= http.StatusBadRequest && code < http.StatusInternalServerError &&
		code != http.StatusRequestTimeout && code != http.StatusTooManyRequests
}
