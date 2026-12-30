package daemonjobs

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/scheduler"
)

type recordingServeAPIServer struct {
	events *[]string
}

func (s recordingServeAPIServer) Shutdown(context.Context) error {
	*s.events = append(*s.events, "api-shutdown")
	return nil
}

type recordingServeScheduler struct {
	events *[]string
	ctx    context.Context
}

func (s recordingServeScheduler) Stop() context.Context {
	*s.events = append(*s.events, "scheduler-stop")
	return s.ctx
}

type recordingServeGate struct {
	events *[]string
}

func (g recordingServeGate) Holder() (string, time.Time, bool) { return "", time.Time{}, false }

func (g recordingServeGate) StartDrain() {
	*g.events = append(*g.events, "gate-start-drain")
}

func (g recordingServeGate) Wait(context.Context) error {
	*g.events = append(*g.events, "gate-wait")
	return nil
}

func TestShutdownServeRuntimeDrainsGateAroundHTTPAndScheduler(t *testing.T) {
	doneCtx, done := context.WithCancel(t.Context())
	done()
	events := []string{}

	err := Shutdown(
		t.Context(),
		io.Discard,
		recordingServeAPIServer{events: &events},
		recordingServeScheduler{events: &events, ctx: doneCtx},
		recordingServeGate{events: &events},
		false,
	)

	require.NoError(t, err, "Shutdown")
	assert.Equal(t, []string{
		"gate-start-drain",
		"scheduler-stop",
		"api-shutdown",
		"gate-wait",
	}, events, "shutdown order")
}

func TestShutdownReportsUndrainedMediaJobWithIdleGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := api.NewSerialOperationGate()
		primary, media := New(nil, slog.New(slog.DiscardHandler), nil, gate, nil)
		started, release := make(chan struct{}), make(chan struct{})
		defer close(release)
		require.NoError(t, media.AddJob(scheduler.Job{
			Name: MediaSubmitJob, Schedule: beeperMediaSubmitCron,
			Run: func(context.Context) error {
				close(started)
				<-release
				return nil
			},
		}))
		_, err := media.StartJob(MediaSubmitJob, false)
		require.NoError(t, err)
		<-started

		err = Shutdown(t.Context(), io.Discard, nil, Group{primary, media}, gate, false)
		require.ErrorIs(t, err, context.DeadlineExceeded)
	})
}

type funcServeAPIServer func(context.Context) error

func (f funcServeAPIServer) Shutdown(ctx context.Context) error { return f(ctx) }

type activeServeGate struct{ recordingServeGate }

func (activeServeGate) Holder() (string, time.Time, bool) { return "sync", time.Time{}, true }

func TestShutdownServeRuntimeKeepsHTTPShutdownErrors(t *testing.T) {
	failure := errors.New("close listener")
	t.Run("time limit passes during scheduler cleanup", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			done, cancel := context.WithTimeout(t.Context(), APIShutdownTimeout+2*time.Second)
			defer cancel()
			events := []string{}
			server := funcServeAPIServer(func(context.Context) error { return failure })
			err := Shutdown(t.Context(), io.Discard, server,
				recordingServeScheduler{events: &events, ctx: done}, nil, false)
			require.ErrorIs(t, err, failure)
			assert.NotErrorIs(t, err, context.DeadlineExceeded)
		})
	})
	t.Run("joined with a cut off request", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			events := []string{}
			server := funcServeAPIServer(func(ctx context.Context) error {
				<-ctx.Done()
				return errors.Join(failure, ctx.Err())
			})
			err := Shutdown(t.Context(), io.Discard, server, nil,
				activeServeGate{recordingServeGate{events: &events}}, false)
			require.ErrorIs(t, err, failure)
			require.ErrorIs(t, err, context.DeadlineExceeded)
		})
	})
}

type inProcessListener struct {
	connections chan net.Conn
	closed      chan struct{}
	once        sync.Once
}

func (l *inProcessListener) Accept() (net.Conn, error) {
	select {
	case conn := <-l.connections:
		return conn, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *inProcessListener) Close() error {
	l.once.Do(func() { close(l.closed) })
	return nil
}

func (l *inProcessListener) Addr() net.Addr { return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)} }

type stoppingJob struct {
	cancel context.CancelFunc
	done   context.Context
}

func (j stoppingJob) Stop() context.Context {
	j.cancel()
	return j.done
}

func TestShutdownSlowHTTPRequest(t *testing.T) {
	for _, tc := range []struct {
		name                               string
		restarting, archiveWork, scheduled bool
	}{
		{"stop during archive work", false, true, false},
		{"stop during scheduled work", false, false, true},
		{"stop", false, false, false},
		{"restart", true, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				gate := api.NewSerialOperationGate()
				started := make(chan struct{})
				release := make(chan struct{})
				listener := &inProcessListener{connections: make(chan net.Conn), closed: make(chan struct{})}
				server := &http.Server{ReadHeaderTimeout: time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					if tc.archiveWork {
						releaseWork, ok := gate.BeginWork()
						if assert.True(t, ok) {
							defer releaseWork()
						}
					}
					close(started)
					<-release
					w.WriteHeader(http.StatusNoContent)
				})}
				serveDone := make(chan error, 1)
				go func() { serveDone <- server.Serve(listener) }()
				transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
					client, server := net.Pipe()
					select {
					case listener.connections <- server:
						return client, nil
					case <-ctx.Done():
						_ = client.Close()
						_ = server.Close()
						return nil, ctx.Err()
					}
				}}
				defer transport.CloseIdleConnections()
				requestDone := make(chan error, 1)
				req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://example.test/", nil)
				require.NoError(t, err)
				go func() {
					resp, err := (&http.Client{Transport: transport}).Do(req)
					if err == nil {
						err = resp.Body.Close()
					}
					requestDone <- err
				}()
				<-started
				var sched Stoppable
				if tc.scheduled {
					unlock, ok := gate.BeginWork()
					require.True(t, ok)
					job, cancel := context.WithCancel(t.Context())
					done, finish := context.WithCancel(t.Context())
					sched = stoppingJob{cancel, done}
					go func() {
						<-job.Done()
						time.Sleep(3 * time.Second)
						unlock()
						finish()
					}()
				}
				shutdownDone := make(chan error, 1)
				go func() {
					shutdownDone <- Shutdown(t.Context(), io.Discard, server, sched, gate, tc.restarting)
				}()
				time.Sleep(APIShutdownTimeout + time.Second)
				synctest.Wait()
				returned := false
				wait := tc.restarting || tc.archiveWork
				if wait {
					select {
					case err := <-shutdownDone:
						returned = true
						assert.Fail(t, "shutdown returned while request was active", "%v", err)
					default:
					}
				} else {
					select {
					case err := <-shutdownDone:
						require.ErrorIs(t, err, context.DeadlineExceeded)
					default:
						assert.Fail(t, "stop did not time out")
					}
				}
				close(release)
				require.NoError(t, <-requestDone)
				if wait && !returned {
					require.NoError(t, <-shutdownDone)
				}
				require.ErrorIs(t, <-serveDone, http.ErrServerClosed)
			})
		})
	}
}
