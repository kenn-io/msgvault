package api

import (
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/carddav"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
)

func TestICloudConcurrentPreflightReturnsExistingSyncActiveError(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := savedICloudAccountFixture(t)
	entered, release := make(chan struct{}), make(chan struct{})
	var first atomic.Bool
	f.discoverHook = func(string) {
		if first.CompareAndSwap(false, true) {
			close(entered)
			<-release
		}
	}
	done := make(chan error, 1)
	go func() { _, err := f.controller.Current().Sync(t.Context(), carddav.SyncOptions{}); done <- err }()
	select {
	case <-entered:
	case err := <-done:
		require.FailNow("sync returned before preflight", "%v", err)
	}
	_, overlapErr := f.controller.Current().Sync(t.Context(), carddav.SyncOptions{})
	close(release)
	require.NoError(<-done)
	require.ErrorIs(overlapErr, carddavrepo.ErrSyncActive)
	assert.Equal(1, f.syncCalls)
	assert.Equal([]string{"https://p42-contacts.icloud.com"}, f.discovered)
}

func TestICloudNewRetryGateDuringBootstrapPreventsReplacement(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := savedICloudAccountFixture(t)
	f.partition, f.partitionErr = "p43", &carddav.StatusError{StatusCode: http.StatusGone}
	f.discoverHook = func(base string) {
		if base == carddav.ICloudDiscoveryURL {
			require.NoError(carddavrepo.New(f.controller.store.Core()).SetRetryAfter(t.Context(), time.Now().Add(time.Hour), carddavrecord.DefaultAccountID))
		}
	}
	_, err := f.controller.Current().Sync(t.Context(), carddav.SyncOptions{})
	require.ErrorIs(err, carddavrecord.ErrRetryAfter)
	assert.Equal("https://p42-contacts.icloud.com", f.controller.cardDAVConfigSnapshot().BaseURL)
	assert.Zero(f.syncCalls)
	gate, err := carddavrepo.New(f.controller.store.Core()).GetRetryAfter(t.Context(), carddavrecord.DefaultAccountID)
	require.NoError(err)
	assert.NotNil(gate)
}

func TestICloudLateRetryAfterDoesNotPauseReplacement(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	f := savedICloudAccountFixture(t)
	f.partition = "p43"
	f.partitionErr = &carddav.StatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: time.Hour}
	entered, release := make(chan struct{}), make(chan struct{})
	f.discoverHook = func(base string) {
		if base == "https://p42-contacts.icloud.com" {
			close(entered)
			<-release
		}
	}
	done := make(chan error, 1)
	go func() { _, err := f.controller.Current().Sync(t.Context(), carddav.SyncOptions{}); done <- err }()
	select {
	case <-entered:
	case err := <-done:
		require.FailNow("sync returned before old discovery", "%v", err)
	}
	_, saveErr := f.controller.Save(t.Context(), iCloudAccountRequest())
	close(release)
	require.NoError(saveErr)
	require.Error(<-done)
	gate, err := carddavrepo.New(f.controller.store.Core()).GetRetryAfter(t.Context(), carddavrecord.DefaultAccountID)
	require.NoError(err)
	assert.Nil(gate)
	assert.Equal("https://p43-contacts.icloud.com", f.controller.cardDAVConfigSnapshot().BaseURL)
}
