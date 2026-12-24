package cmd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/coder/websocket"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/beeper/desktop"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/scheduler"
)

func TestBeeperEventsDisabledWithoutScheduledJob(t *testing.T) {
	newFixture := func(t *testing.T, events bool) (*config.Config, chan struct{}) {
		t.Helper()
		cfg := config.NewDefaultConfig()
		cfg.Data.DataDir = t.TempDir()
		cfg.HomeDir = t.TempDir()
		cfg.Beeper.Enabled = true
		cfg.Beeper.Events = events
		cfg.Beeper.Schedule = "* * * * *"
		require.NoError(t, desktop.SaveToken(cfg.TokensDir(), "synthetic"))
		requests := make(chan struct{}, 1)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			select {
			case requests <- struct{}{}:
			default:
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		t.Cleanup(server.Close)
		cfg.Beeper.URL = server.URL
		return cfg, requests
	}

	// Enabled control proves the fixture reaches discovery when both guards allow startup.
	t.Run("enabled-control-reaches-discovery", func(t *testing.T) {
		cfg, requests := newFixture(t, true)
		rt := startBeeperEvents(t.Context(), cfg, &blockingBeeperScheduler{started: make(chan struct{}), release: make(chan struct{})}, true, beeperWakeupWindow, testDiscardLogger())
		require.NotNil(t, rt)
		t.Cleanup(rt.Stop)
		<-requests
	})

	for _, tt := range []struct {
		name               string
		events, registered bool
	}{
		{"events-opt-out", false, true},
		{"failed-registration", true, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			cfg, requests := newFixture(t, tt.events)
			rt := startBeeperEvents(t.Context(), cfg, nil, tt.registered, beeperWakeupWindow, testDiscardLogger())
			require.Nil(t, rt, "disabled event watcher must not start runtime goroutines")
			rt.Stop()
			assert.Empty(t, requests)
		})
	}
}

func TestBeeperWakeFixedWindowAndRetry(t *testing.T) {
	t.Run("burst-coalesced", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			dirty := make(chan struct{}, 1)
			var calls atomic.Int32
			go runBeeperWakeups(ctx, dirty, beeperWakeupWindow, func() error { calls.Add(1); return nil })
			for range 64 {
				markBeeperDirty(dirty)
			}
			synctest.Wait()
			assert.Zero(t, calls.Load())
			time.Sleep(time.Second)
			synctest.Wait()
			assert.Equal(t, int32(1), calls.Load())
			time.Sleep(3 * time.Second)
			synctest.Wait()
			assert.Equal(t, int32(1), calls.Load())
		})
	})

	t.Run("continuous-traffic-does-not-starve", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			dirty := make(chan struct{}, 1)
			var calls atomic.Int32
			go runBeeperWakeups(ctx, dirty, beeperWakeupWindow, func() error { calls.Add(1); return nil })
			markBeeperDirty(dirty)
			synctest.Wait()
			for range 10 {
				time.Sleep(100 * time.Millisecond)
				markBeeperDirty(dirty)
				synctest.Wait()
			}
			assert.GreaterOrEqual(t, calls.Load(), int32(1))
		})
	})

	t.Run("retries-rejected-admission-and-honors-cancel", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			dirty := make(chan struct{}, 1)
			var calls atomic.Int32
			go runBeeperWakeups(ctx, dirty, beeperWakeupWindow, func() error {
				if calls.Add(1) < 3 {
					return errors.New("admission unavailable")
				}
				return nil
			})
			markBeeperDirty(dirty)
			synctest.Wait()
			for want := int32(1); want <= 3; want++ {
				time.Sleep(time.Second)
				synctest.Wait()
				assert.Equal(t, want, calls.Load())
			}
			time.Sleep(3 * time.Second)
			synctest.Wait()
			assert.Equal(t, int32(3), calls.Load())
		})
	})

	t.Run("hint-during-admission-triggers-next-window", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			dirty := make(chan struct{}, 1)
			var calls atomic.Int32
			go runBeeperWakeups(ctx, dirty, beeperWakeupWindow, func() error {
				if calls.Add(1) == 1 {
					markBeeperDirty(dirty)
				}
				return nil
			})
			markBeeperDirty(dirty)
			synctest.Wait()
			time.Sleep(time.Second)
			synctest.Wait()
			assert.Equal(t, int32(1), calls.Load())
			time.Sleep(time.Second)
			synctest.Wait()
			assert.Equal(t, int32(2), calls.Load())
		})
	})
}

func TestBeeperWakeQueuedAndRunning(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		assertions, requirements := assert.New(t), require.New(t)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		sched := scheduler.New(nil).WithLogger(testDiscardLogger())
		var runs atomic.Int32
		release := make(chan struct{})
		requirements.NoError(sched.AddJob(scheduler.Job{Name: api.BeeperJobName, Schedule: "0 0 1 1 *", Run: func(ctx context.Context) error {
			runs.Add(1)
			select {
			case <-release:
			case <-ctx.Done():
			}
			return nil
		}}))
		sched.Start()
		defer func() { <-sched.Stop().Done() }()
		dirty := make(chan struct{}, 1)
		go runBeeperWakeups(ctx, dirty, beeperWakeupWindow, func() error { _, err := sched.StartJob(api.BeeperJobName, false); return err })
		markBeeperDirty(dirty)
		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()
		assertions.Equal(int32(1), runs.Load())
		for range 3 {
			for range 64 {
				markBeeperDirty(dirty)
			}
			synctest.Wait()
			time.Sleep(time.Second)
			synctest.Wait()
		}
		assertions.Equal(int32(1), runs.Load())
		release <- struct{}{}
		synctest.Wait()
		assertions.Equal(int32(2), runs.Load())
		close(release)
		synctest.Wait()
		assertions.Equal(int32(2), runs.Load())
	})
}

type blockingBeeperScheduler struct {
	started chan struct{}
	release chan struct{}
	once    atomic.Bool
}

func (s *blockingBeeperScheduler) StartJob(string, bool) (scheduler.JobDisposition, error) {
	if s.once.CompareAndSwap(false, true) {
		close(s.started)
	}
	<-s.release
	return scheduler.JobStarted, nil
}

func TestBeeperEventsStopWaits(t *testing.T) {
	subscribed := make(chan struct{})
	jobStarted := make(chan struct{})
	releaseJob := make(chan struct{})
	disconnected := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/info" {
			_, _ = w.Write([]byte(`{"endpoints":{"ws_events":"/events"}}`))
			return
		}
		conn, err := websocket.Accept(w, r, nil)
		if !assert.NoError(t, err) {
			return
		}
		defer func() { _ = conn.CloseNow() }()
		if !assert.NoError(t, conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"ready","version":1}`))) {
			return
		}
		_, command, err := conn.Read(r.Context())
		if !assert.NoError(t, err) {
			return
		}
		var request struct {
			RequestID string `json:"requestID"`
		}
		if !assert.NoError(t, json.Unmarshal(command, &request)) ||
			!assert.NoError(t, conn.Write(r.Context(), websocket.MessageText, []byte(fmt.Sprintf(`{"type":"subscriptions.updated","requestID":%q,"chatIDs":["*"]}`, request.RequestID)))) {
			return
		}
		close(subscribed)
		if !assert.NoError(t, conn.Write(r.Context(), websocket.MessageText, []byte(`{"type":"message.upserted","seq":1,"chatID":"chat-example","ids":["message-example"]}`))) {
			return
		}
		_, _, _ = conn.Read(r.Context())
		close(disconnected)
	}))
	t.Cleanup(server.Close)

	cfg := config.NewDefaultConfig()
	cfg.HomeDir = t.TempDir()
	cfg.Data.DataDir = t.TempDir()
	cfg.Beeper = config.BeeperConfig{Enabled: true, Events: true, Schedule: "* * * * *", URL: server.URL}
	require.NoError(t, desktop.SaveToken(cfg.TokensDir(), "synthetic"))
	sched := &blockingBeeperScheduler{started: jobStarted, release: releaseJob}
	rt := startBeeperEvents(t.Context(), cfg, sched, true, time.Millisecond, testDiscardLogger())
	require.NotNil(t, rt)
	t.Cleanup(func() {
		select {
		case <-releaseJob:
		default:
			close(releaseJob)
		}
		rt.Stop()
	})

	<-subscribed
	<-jobStarted

	stopDone := make(chan struct{})
	go func() {
		rt.Stop()
		close(stopDone)
	}()
	// WebSocket must disconnect while StartJob is still blocked, and Stop()
	// must NOT return until StartJob finishes.
	<-disconnected
	select {
	case <-stopDone:
		require.FailNow(t, "stop returned while StartJob worker was still active")
	default:
	}
	close(releaseJob)
	<-stopDone
	// Repeated stop is safe.
	rt.Stop()
}
