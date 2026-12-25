package download

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func downloadCacheState(cache *Cache, key Key) (*Snapshot, int) {
	cache.mu.Lock()
	defer cache.mu.Unlock()
	return cache.entries[key], cache.bytes
}

func TestDownloadSnapshotExpiryAndShutdown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		checks := assert.New(t)
		must := require.New(t)
		var cache Cache
		defer cache.Close()
		key := Key{Attachment: 1}
		load := func() (*Snapshot, error) {
			return &Snapshot{Data: []byte("first version")}, nil
		}
		first, err := cache.Get(t.Context(), key, Request{}, load)
		must.NoError(err)
		for _, validationErr := range []error{context.Canceled, errors.New("synthetic authorization failure")} {
			first.Validate = func(context.Context) error { return validationErr }
			_, err = cache.Get(t.Context(), key, Request{}, load)
			must.ErrorIs(err, validationErr)
			entry, size := downloadCacheState(&cache, key)
			checks.Same(first, entry)
			checks.Equal(len(first.Data), size)
		}
		first.Validate = nil
		_, err = cache.Get(t.Context(), key, Request{Digest: "wrong"}, load)
		must.ErrorIs(err, ErrExpired)
		entry, _ := downloadCacheState(&cache, key)
		checks.Same(first, entry)
		first.Validate = func(context.Context) error { return ErrExpired }
		_, err = cache.Get(t.Context(), key, Request{Offset: 1, Digest: first.Digest}, load)
		must.ErrorIs(err, ErrExpired)
		_, size := downloadCacheState(&cache, key)
		checks.Zero(size)
		first, err = cache.Get(t.Context(), key, Request{}, load)
		must.NoError(err, "invalidated entry can restart immediately")
		first.Validate = func(context.Context) error { return fmt.Errorf("snapshot changed: %w", ErrExpired) }
		load = func() (*Snapshot, error) { return &Snapshot{Data: []byte("updated bytes")}, nil }
		first, err = cache.Get(t.Context(), key, Request{}, load)
		must.NoError(err, "offset zero also replaces an invalidated cached entry directly")
		checks.Equal([]byte("updated bytes"), first.Data)
		_, size = downloadCacheState(&cache, key)
		checks.Equal(len(first.Data), size)
		time.Sleep(downloadLifetime)
		synctest.Wait()
		_, err = cache.Get(t.Context(), key, Request{Offset: 1, Digest: first.Digest}, load)
		must.ErrorIs(err, ErrExpired)
		_, size = downloadCacheState(&cache, key)
		checks.Zero(size, "expiry releases the retained download budget")
		_, err = cache.Get(t.Context(), key, Request{}, load)
		must.NoError(err, "offset zero can start a new download")
		cache.Close()
		_, err = cache.Get(t.Context(), key, Request{}, load)
		must.ErrorIs(err, ErrExpired)
		_, size = downloadCacheState(&cache, key)
		checks.Zero(size, "shutdown releases snapshots without waiting for expiry")
	})
}

func TestDownloadSnapshotEviction(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		checks := assert.New(t)
		must := require.New(t)
		var cache Cache
		defer cache.Close()
		load := func() (*Snapshot, error) {
			return &Snapshot{Data: []byte("a")}, nil
		}
		var first *Snapshot
		for i := int64(1); i <= maxDownloads+1; i++ {
			snapshot, err := cache.Get(t.Context(), Key{Attachment: i}, Request{}, load)
			must.NoError(err)
			if i == 1 {
				first = snapshot
			}
			// Distinct virtual timestamps identify the oldest snapshot on every OS.
			time.Sleep(time.Second)
		}
		_, err := cache.Get(t.Context(), Key{Attachment: 1}, Request{Offset: 1, Digest: first.Digest}, load)
		must.ErrorIs(err, ErrExpired)
		_, size := downloadCacheState(&cache, Key{})
		checks.Equal(maxDownloads, size)
	})
}

func TestDownloadSnapshotByteBudget(t *testing.T) {
	checks := assert.New(t)
	must := require.New(t)
	cache := Cache{maxBytes: 10}
	defer cache.Close()
	data := []byte("123456")
	load := func() (*Snapshot, error) {
		return &Snapshot{Data: data}, nil
	}
	first, err := cache.Get(t.Context(), Key{Attachment: 1}, Request{}, load)
	must.NoError(err)
	_, err = cache.Get(t.Context(), Key{Attachment: 2}, Request{}, load)
	must.NoError(err)
	_, err = cache.Get(t.Context(), Key{Attachment: 1}, Request{Offset: 1, Digest: first.Digest}, load)
	must.ErrorIs(err, ErrExpired, "byte budget evicts before the entry limit")
	_, size := downloadCacheState(&cache, Key{})
	checks.Equal(len(data), size)
	_, err = cache.Get(t.Context(), Key{Attachment: 3}, Request{}, func() (*Snapshot, error) {
		return &Snapshot{Data: []byte("12345678901")}, nil
	})
	must.ErrorIs(err, ErrTooLarge)
}

func TestDownloadSnapshotLoadCoordination(t *testing.T) {
	t.Run("successful leader", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var cache Cache
			defer cache.Close()
			started, release := make(chan struct{}), make(chan struct{})
			var reads atomic.Int64
			results := make(chan error, 4)
			for range 4 {
				go func() {
					_, err := cache.Get(t.Context(), Key{Attachment: 1}, Request{}, func() (*Snapshot, error) {
						if reads.Add(1) == 1 {
							close(started)
						}
						<-release
						return &Snapshot{Data: []byte("snapshot")}, nil
					})
					results <- err
				}()
			}
			<-started
			synctest.Wait()
			close(release)
			for range 4 {
				require.NoError(t, <-results)
			}
			assert.Equal(t, int64(1), reads.Load())
		})
	})
	t.Run("canceled leader", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var cache Cache
			defer cache.Close()
			key := Key{Attachment: 1}
			leaderCtx, cancelLeader := context.WithCancel(t.Context())
			waiterCtx, cancelWaiter := context.WithCancel(t.Context())
			defer cancelLeader()
			defer cancelWaiter()
			started := make(chan struct{})
			leader := make(chan error, 1)
			go func() {
				_, err := cache.Get(leaderCtx, key, Request{}, func() (*Snapshot, error) {
					close(started)
					<-leaderCtx.Done()
					return nil, leaderCtx.Err()
				})
				leader <- err
			}()
			<-started
			canceled := make(chan error, 1)
			go func() {
				_, err := cache.Get(waiterCtx, key, Request{}, func() (*Snapshot, error) {
					return nil, errors.New("canceled waiter loaded")
				})
				canceled <- err
			}()
			live := make(chan error, 1)
			go func() {
				_, err := cache.Get(t.Context(), key, Request{}, func() (*Snapshot, error) {
					return &Snapshot{Data: []byte("retry")}, nil
				})
				live <- err
			}()
			synctest.Wait()
			cancelWaiter()
			require.ErrorIs(t, <-canceled, context.Canceled)
			cancelLeader()
			require.ErrorIs(t, <-leader, context.Canceled)
			require.NoError(t, <-live)
		})
	})
	t.Run("close during load", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var cache Cache
			started, release := make(chan struct{}), make(chan struct{})
			result := make(chan error, 1)
			go func() {
				_, err := cache.Get(t.Context(), Key{Attachment: 1}, Request{}, func() (*Snapshot, error) {
					close(started)
					<-release
					return &Snapshot{Data: []byte("slow")}, nil
				})
				result <- err
			}()
			<-started
			closed := make(chan struct{})
			go func() { cache.Close(); close(closed) }()
			select {
			case <-closed:
			case <-time.After(5 * time.Second):
				close(release)
				<-closed
				<-result
				require.FailNow(t, "closing cache waited for the slow load")
			}
			close(release)
			require.ErrorIs(t, <-result, ErrExpired)
		})
	})
	t.Run("profile refresh", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			var cache Cache
			defer cache.Close()
			key := Key{Operation: "get_person_record", Identity: "1"}
			started, release := make(chan struct{}), make(chan struct{})
			old := make(chan error, 1)
			go func() {
				_, err := cache.Get(t.Context(), key, Request{Length: 1}, func() (*Snapshot, error) {
					close(started)
					<-release
					return &Snapshot{Data: []byte("old")}, nil
				})
				old <- err
			}()
			<-started
			type result struct {
				snapshot *Snapshot
				err      error
			}
			updated := make(chan result, 1)
			loadNew := func() (*Snapshot, error) { return &Snapshot{Data: []byte("new")}, nil }
			go func() {
				current, err := cache.Get(t.Context(), key, Request{Length: 1}, loadNew)
				updated <- result{current, err}
			}()
			var current result
			select {
			case current = <-updated:
			case <-time.After(5 * time.Second):
				close(release)
				<-updated
				<-old
				require.FailNow(t, "profile refresh waited for an earlier load")
			}
			close(release)
			require.NoError(t, <-old)
			require.NoError(t, current.err)
			assert.Equal(t, []byte("new"), current.snapshot.Data)
		})
	})
}

func TestPersonDownloadSnapshotReuseRefreshAndSmallResults(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertions, requirements := assert.New(t), require.New(t)
		var cache Cache
		defer cache.Close()
		key := Key{Operation: "get_person_record", Identity: "1"}
		value, reads := "first", 0
		load := func() (*Snapshot, error) {
			reads++
			return &Snapshot{Data: []byte(value), ETag: value}, nil
		}
		first, err := cache.Get(t.Context(), key, Request{Length: 1}, load)
		requirements.NoError(err)
		_, err = cache.Get(t.Context(), key, Request{Offset: 1, Length: 1, Digest: first.Digest}, load)
		requirements.NoError(err)
		assertions.Equal(1, reads)
		value = "second"
		_, err = cache.Get(t.Context(), key, Request{Length: 1, Digest: first.Digest}, load)
		requirements.ErrorIs(err, ErrExpired)
		second, err := cache.Get(t.Context(), key, Request{Length: 1}, load)
		requirements.NoError(err)
		assertions.Equal("second", second.ETag)
		assertions.Equal(3, reads)
		attachmentKey := Key{Attachment: 1}
		attachment, err := cache.Get(t.Context(), attachmentKey, Request{Length: 1}, func() (*Snapshot, error) {
			return &Snapshot{Data: []byte("attachment")}, nil
		})
		requirements.NoError(err)
		time.Sleep(time.Second)
		for personID := range maxDownloads {
			_, err = cache.Get(t.Context(), Key{Operation: "get_person_record", Identity: strconv.Itoa(personID)}, Request{Length: 1024}, func() (*Snapshot, error) {
				return &Snapshot{Data: []byte("small profile")}, nil
			})
			requirements.NoError(err)
		}
		continued, err := cache.Get(t.Context(), attachmentKey, Request{Offset: 1, Length: 1, Digest: attachment.Digest}, load)
		requirements.NoError(err)
		assertions.Equal(attachment.Data, continued.Data)
	})
}
