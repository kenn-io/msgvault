package credentialprovider

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRemoteTokenRenewal(t *testing.T) {
	for _, lifetime := range []time.Duration{10 * time.Second, 5 * time.Minute} {
		t.Run(lifetime.String(), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var issued int
				source := &RemoteSource{fetch: func(context.Context) ([]byte, error) {
					issued++
					expires := time.Now().Add(lifetime).Format(time.RFC3339)
					return fmt.Appendf(nil, `{"version":1,"token":"lease-%d","expires_at":%q}`, issued, expires), nil
				}}
				get := func() string {
					token, err := source.Token(t.Context())
					require.NoError(t, err)
					return token.Bearer
				}
				assert.Equal(t, "lease-1", get())
				renewAfter := 5 * time.Second
				if lifetime == 5*time.Minute {
					renewAfter = 270 * time.Second
				}
				time.Sleep(renewAfter - time.Second)
				assert.Equal(t, "lease-1", get())
				time.Sleep(time.Second)
				assert.Equal(t, "lease-2", get())
			})
		})
	}
}

func TestRemoteRefreshSharedAndCancelable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var runs atomic.Int32
		source := &RemoteSource{fetch: func(context.Context) ([]byte, error) {
			runs.Add(1)
			<-release
			return []byte(`{"version":1,"token":"same-value"}`), nil
		}}
		var group sync.WaitGroup
		results := make(chan error, 8)
		for range cap(results) {
			group.Go(func() {
				token, err := source.Token(t.Context())
				results <- err
				assert.Equal(t, "same-value", token.Bearer)
			})
		}
		synctest.Wait()
		assert.Equal(t, int32(1), runs.Load())
		ctx, cancel := context.WithCancel(t.Context())
		canceled := make(chan error, 1)
		go func() {
			_, err := source.Token(ctx)
			canceled <- err
		}()
		synctest.Wait()
		cancel()
		require.ErrorIs(t, <-canceled, context.Canceled)
		close(release)
		group.Wait()
		close(results)
		for err := range results {
			require.NoError(t, err)
		}

		original, err := source.Token(t.Context())
		require.NoError(t, err)
		assert.Equal(t, int32(1), runs.Load())
		source.Invalidate(original)
		_, err = source.Token(t.Context())
		require.NoError(t, err)
		source.Invalidate(original) // Late 401 from the first batch.
		_, err = source.Token(t.Context())
		require.NoError(t, err)
		assert.Equal(t, int32(2), runs.Load())
	})
}

func TestRemoteRefreshSurvivesFirstCallerCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		var runs atomic.Int32
		source := &RemoteSource{fetch: func(ctx context.Context) ([]byte, error) {
			runs.Add(1)
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-release:
				return []byte(`{"version":1,"token":"shared"}`), nil
			}
		}}
		type result struct {
			token RemoteToken
			err   error
		}
		request := func(ctx context.Context) <-chan result {
			done := make(chan result, 1)
			go func() {
				token, err := source.Token(ctx)
				done <- result{token, err}
			}()
			return done
		}

		ctx, cancel := context.WithCancel(t.Context())
		first := request(ctx)
		synctest.Wait() // The first caller started the helper.
		second := request(t.Context())
		synctest.Wait() // The second caller joined the refresh.
		cancel()
		synctest.Wait()
		assert.Len(t, first, 1, "the canceled caller must return before the helper finishes")
		assert.Empty(t, second)
		close(release)
		require.ErrorIs(t, (<-first).err, context.Canceled)
		got := <-second
		require.NoError(t, got.err)
		assert.Equal(t, "shared", got.token.Bearer)
		assert.Equal(t, int32(1), runs.Load())
	})
}

func TestRemoteTokenRejectsInvalidResponses(t *testing.T) {
	for _, tc := range []struct {
		response string
		want     error
	}{
		{`{"version":2,"token":"synthetic"}`, ErrInvalidResponse},
		{`{"version":1,"token":""}`, ErrInvalidResponse},
		{`{"version":1,"token":"synthetic\n"}`, ErrInvalidResponse},
		{`{"version":1,"token":"synthetic","token":"other"}`, ErrInvalidResponse},
		{`{"version":1,"token":"synthetic","unexpected":true}`, ErrInvalidResponse},
		{`{"version":1,"token":"synthetic","expires_at":null}`, ErrInvalidResponse},
		{`{"version":1,"token":"synthetic","expires_at":"invalid"}`, ErrInvalidResponse},
		{`{"version":1,"token":"synthetic","expires_at":"2000-01-01T00:00:00Z"}`, ErrCredentialExpired},
		{`{"version":1,"token":"synthetic"} {}`, ErrInvalidResponse},
	} {
		source := &RemoteSource{fetch: func(context.Context) ([]byte, error) { return []byte(tc.response), nil }}
		got, err := source.Token(t.Context())
		require.ErrorIs(t, err, tc.want)
		assert.Empty(t, got.Bearer)
		assert.NotContains(t, err.Error(), "synthetic")
	}
}
