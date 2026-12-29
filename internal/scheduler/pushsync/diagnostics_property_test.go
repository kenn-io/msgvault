//go:build (linux && !android && (amd64 || arm64)) || (darwin && !ios && arm64) || (windows && (amd64 || arm64))

package pushsync

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"hegel.dev/go/hegel"

	"go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/syncerr"
	"go.kenn.io/msgvault/internal/testutil/clitest"
)

type emailPushReleaseTracker struct {
	released chan struct{}
}

func (t *emailPushReleaseTracker) BeginWork() (func(), bool) {
	return t.BeginWorkContext(context.Background())
}

func (t *emailPushReleaseTracker) BeginWorkContext(context.Context) (func(), bool) {
	return func() { t.released <- struct{}{} }, true
}

func TestEmailPushFailureDiagnosticsRedactionProperty(t *testing.T) {
	requirements := require.New(t)
	st, cfg, src := clitest.EmailPushFixture(t)
	tracker := &emailPushReleaseTracker{released: make(chan struct{}, 1)}
	results := make(chan error, 1)
	s := scheduler.New(func(context.Context, string) error { return nil }).
		WithLogger(slog.New(slog.DiscardHandler)).
		WithWorkTracker(tracker).
		WithRunWrapper(func(fn func(context.Context) error) func(context.Context) error {
			return func(ctx context.Context) error {
				err := fn(ctx)
				results <- err
				return err
			}
		})
	_, errs := s.AddAccountsFromConfig(cfg)
	requirements.Empty(errs)
	bindings, err := Bind(t.Context(), cfg, st, s, slog.New(slog.DiscardHandler))
	requirements.NoError(err)
	t.Cleanup(func() { <-s.Stop().Done() })
	hegel.Test(t, func(ht *hegel.T) {
		assertions := assert.New(ht)
		requirements := require.New(ht)
		secret := "synthetic-provider:" + hegel.Draw(ht, hegel.Text())
		for _, tc := range []struct {
			cause  error
			reason string
		}{
			{errors.New(secret), "provider synchronization failed"},
			{&net.DNSError{Err: secret, Name: "mail.example.test", IsTimeout: true}, "transient network"},
			{&net.OpError{Op: "dial", Net: "tcp", Err: errors.New(secret)}, "transient network"},
			{errors.New("dial tcp: " + secret), "provider synchronization failed"},
			{errors.Join(errors.New(secret), context.DeadlineExceeded), "deadline exceeded"},
			{errors.Join(errors.New(secret), context.Canceled), "canceled"},
		} {
			s.WithAccountWakeSyncFunc(bindings.WakeSync(st, func(context.Context, *store.Source) (*gmail.SyncSummary, error) { return nil, tc.cause }))
			_, wakeErr := s.WakeAccount(src.Identifier)
			requirements.NoError(wakeErr)
			err := <-results
			<-tracker.released
			requirements.ErrorIs(err, ErrIncomplete)
			requirements.ErrorContains(err, tc.reason)
			requirements.ErrorContains(err, "source "+strconv.FormatInt(src.ID, 10))
			assertions.NotContains(err.Error(), secret)
			assertions.Equal(syncerr.IsTransientNetwork(tc.cause), syncerr.IsTransientNetwork(err), "failure preserves provider network classification")
			status := s.Status()
			requirements.Len(status, 1)
			assertions.Contains(status[0].LastError, tc.reason)
			assertions.NotContains(status[0].LastError, secret)
		}
	})
}
