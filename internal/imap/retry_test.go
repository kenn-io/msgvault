package imap

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	gmailapi "go.kenn.io/msgvault/internal/gmail"
	"go.kenn.io/msgvault/internal/testutil"
)

type retryCountingListener struct {
	net.Listener

	accepted  atomic.Int64
	transform func(net.Conn, int64) net.Conn
}

func (l *retryCountingListener) Accept() (net.Conn, error) {
	conn, err := l.Listener.Accept()
	if err != nil {
		return nil, err //nolint:wrapcheck // the listener exposes the socket's typed close cause
	}
	count := l.accepted.Add(1)
	if l.transform != nil {
		conn = l.transform(conn, count)
	}
	return conn, nil
}

type retryDropConn struct {
	net.Conn
}

func (c *retryDropConn) Read([]byte) (int, error) {
	return 0, io.EOF
}

func (c *retryDropConn) Write([]byte) (int, error) {
	return 0, io.ErrClosedPipe
}

type retryNoGreetingConn struct {
	net.Conn

	commandRead chan struct{}
	closeOnce   sync.Once
	reset       bool
}

func newRetryNoGreetingConn(conn net.Conn, reset bool) *retryNoGreetingConn {
	c := &retryNoGreetingConn{
		Conn:        conn,
		commandRead: make(chan struct{}),
		reset:       reset,
	}
	go func() {
		buffer := make([]byte, 128)
		_, _ = conn.Read(buffer)
		close(c.commandRead)
	}()
	return c
}

func (c *retryNoGreetingConn) Write([]byte) (int, error) {
	<-c.commandRead
	c.closeOnce.Do(func() {
		if c.reset {
			if tcpConn, ok := c.Conn.(*net.TCPConn); ok {
				_ = tcpConn.SetLinger(0)
			}
		}
		_ = c.Close()
	})
	return 0, io.ErrClosedPipe
}

type retryShortWriteConn struct {
	net.Conn

	limit int
	wrote bool
}

func (c *retryShortWriteConn) Write(p []byte) (int, error) {
	if c.wrote {
		return 0, io.ErrClosedPipe
	}
	c.wrote = true
	if len(p) > c.limit {
		p = p[:c.limit]
	}
	n, err := c.Conn.Write(p)
	if err != nil {
		return n, err //nolint:wrapcheck // the fixture preserves the socket error for the client
	}
	return n, io.ErrShortWrite
}

func (c *retryShortWriteConn) Close() error {
	if tcpConn, ok := c.Conn.(*net.TCPConn); ok {
		return tcpConn.CloseWrite() //nolint:wrapcheck // the fixture preserves the socket's close cause
	}
	return nil
}

type retryCloseAfterReadConn struct {
	net.Conn

	closeAfter int64
	reset      bool
	reads      atomic.Int64
}

func (c *retryCloseAfterReadConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.reads.Add(1) == c.closeAfter {
		if c.reset {
			if tcpConn, ok := c.Conn.(*net.TCPConn); ok {
				_ = tcpConn.SetLinger(0)
			}
			_ = c.Close()
		} else if tcpConn, ok := c.Conn.(*net.TCPConn); ok {
			_ = tcpConn.CloseWrite()
		} else {
			_ = c.Close()
		}
	}
	return n, err //nolint:wrapcheck // the fixture preserves the socket's typed transport cause
}

type retryCloseAfterHandshakeConn struct {
	net.Conn

	mu        sync.Mutex
	readData  []byte
	closeOnce sync.Once
	reset     bool
}

func (c *retryCloseAfterHandshakeConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 {
		c.mu.Lock()
		c.readData = append(c.readData, p[:n]...)
		// ClientHello only follows a completed STARTTLS response in this server path.
		closeAfterTLSRead := bytes.Contains(c.readData, []byte{0x16, 0x03})
		c.mu.Unlock()
		if closeAfterTLSRead {
			c.closeOnce.Do(func() {
				if tcpConn, ok := c.Conn.(*net.TCPConn); ok {
					if c.reset {
						_ = tcpConn.SetLinger(0)
						_ = tcpConn.Close()
						return
					}
					_ = tcpConn.CloseWrite()
					return
				}
				_ = c.Close()
			})
		}
	}
	return n, err //nolint:wrapcheck // the fixture preserves the socket's typed transport cause
}

func newIMAPServerTLSConfig(t *testing.T) *tls.Config {
	t.Helper()
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	certificate := server.TLS.Certificates[0]
	server.Close()
	return &tls.Config{
		Certificates: []tls.Certificate{certificate},
		NextProtos:   []string{"imap"},
	}
}

func startRetryMemServer(
	t *testing.T,
	mode string,
	transform func(net.Conn, int64) net.Conn,
	startTLSConfig *tls.Config,
) (string, *retryCountingListener) {
	t.Helper()
	base, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = base.Close() })

	listener := base
	if mode == "implicit-tls" {
		listener = tls.NewListener(base, newIMAPServerTLSConfig(t))
	}
	counted := &retryCountingListener{Listener: listener, transform: transform}
	testutil.ServeIMAPMemServer(t, counted, map[string]int{"INBOX": 1}, startTLSConfig)
	return base.Addr().String(), counted
}

func newRetryClient(t *testing.T, addr string, mode string) *Client {
	t.Helper()
	client := newTestClient(t, addr)
	client.config.TLS = mode == "implicit-tls"
	client.config.STARTTLS = mode == "starttls"
	if client.config.TLS || client.config.STARTTLS {
		client.tlsConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // test certificate is intentionally untrusted
	}
	return client
}

func connectRetryClient(ctx context.Context, t *testing.T, client *Client) error {
	t.Helper()
	client.mu.Lock()
	defer client.mu.Unlock()
	return client.connect(ctx)
}

func TestConnectRetry_ImplicitTLSDisconnectBeforeGreeting(t *testing.T) {
	addr, accepted := startRetryMemServer(t, "implicit-tls", func(conn net.Conn, count int64) net.Conn {
		if count != 1 {
			return conn
		}
		tlsConn, ok := conn.(*tls.Conn)
		if ok {
			_ = tlsConn.HandshakeContext(t.Context())
		}
		return &retryDropConn{Conn: conn}
	}, nil)
	client := newRetryClient(t, addr, "implicit-tls")
	client.connectRetryInitialInterval = time.Nanosecond

	response, err := client.ListMessages(t.Context(), "", "")
	require.NoError(t, err)
	require.Len(t, response.Messages, 1)
	assert.Equal(t, int64(2), accepted.accepted.Load())
}

func TestConnectRetry_TransportModesBeforeGreeting(t *testing.T) {
	tests := []struct {
		name  string
		mode  string
		reset bool
	}{
		{name: "plaintext", mode: "plaintext"},
		{name: "implicit TLS", mode: "implicit-tls"},
		{name: "STARTTLS EOF", mode: "starttls"},
		{name: "STARTTLS reset", mode: "starttls", reset: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			transform := func(conn net.Conn, count int64) net.Conn {
				if count == 1 && tt.mode == "starttls" {
					return newRetryNoGreetingConn(conn, tt.reset)
				}
				if count == 1 && tt.mode == "implicit-tls" {
					tlsConn, ok := conn.(*tls.Conn)
					if ok {
						_ = tlsConn.HandshakeContext(t.Context())
					}
				}
				if count == 1 {
					if tcpConn, ok := conn.(*net.TCPConn); ok {
						_ = tcpConn.SetLinger(0)
					}
					_ = conn.Close()
					return &retryDropConn{Conn: conn}
				}
				return conn
			}
			var startTLSConfig *tls.Config
			if tt.mode == "starttls" {
				startTLSConfig = newIMAPServerTLSConfig(t)
			}
			addr, accepted := startRetryMemServer(t, tt.mode, transform, startTLSConfig)
			client := newRetryClient(t, addr, tt.mode)
			var delays []time.Duration
			client.connectRetryInitialInterval = time.Nanosecond
			client.connectRetryNotify = func(_ error, delay time.Duration) {
				delays = append(delays, delay)
			}

			response, err := client.ListMessages(t.Context(), "", "")
			require.NoError(err)
			require.Len(response.Messages, 1)
			assert.InDeltaSlice([]time.Duration{time.Nanosecond}, delays, float64(time.Nanosecond))
			assert.Equal(int64(2), accepted.accepted.Load())
		})
	}
}

func TestConnectRetry_PartialGreetingRetries(t *testing.T) {
	for _, tt := range []struct {
		name           string
		mode           string
		startTLSConfig *tls.Config
	}{
		{name: "plaintext", mode: "plaintext"},
		{name: "STARTTLS", mode: "starttls", startTLSConfig: newIMAPServerTLSConfig(t)},
	} {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			addr, accepted := startRetryMemServer(t, tt.mode, func(conn net.Conn, count int64) net.Conn {
				if count == 1 {
					return &retryShortWriteConn{Conn: conn, limit: 6}
				}
				return conn
			}, tt.startTLSConfig)
			client := newRetryClient(t, addr, tt.mode)
			var delays []time.Duration
			client.connectRetryInitialInterval = time.Nanosecond
			client.connectRetryNotify = func(_ error, delay time.Duration) {
				delays = append(delays, delay)
			}

			response, err := client.ListMessages(t.Context(), "", "")
			require.NoError(err)
			require.Len(response.Messages, 1)
			assert.InDeltaSlice([]time.Duration{time.Nanosecond}, delays, float64(time.Nanosecond))
			assert.Equal(int64(2), accepted.accepted.Load())
		})
	}
}

func TestConnectRetry_ByeGreetingIsTerminal(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(err)
	t.Cleanup(func() { _ = listener.Close() })
	counted := &retryCountingListener{Listener: listener}
	go func() {
		for {
			conn, err := counted.Accept()
			if err != nil {
				return
			}
			_, _ = conn.Write([]byte("* BYE too many connections\r\n"))
			_ = conn.Close()
		}
	}()

	client := newRetryClient(t, listener.Addr().String(), "plaintext")
	retryNotified := false
	client.connectRetryNotify = func(error, time.Duration) {
		retryNotified = true
	}

	err = connectRetryClient(t.Context(), t, client)
	require.Error(err)
	assert.False(retryNotified)
	assert.Equal(int64(1), counted.accepted.Load())
}

func TestConnectRetry_ImplicitTLSHandshakeFailureRetries(t *testing.T) {
	addr, accepted := startRetryMemServer(t, "implicit-tls", func(conn net.Conn, count int64) net.Conn {
		if count == 1 {
			return &retryDropConn{Conn: conn}
		}
		return conn
	}, nil)
	client := newRetryClient(t, addr, "implicit-tls")
	client.connectRetryInitialInterval = time.Nanosecond

	response, err := client.ListMessages(t.Context(), "", "")
	require.NoError(t, err)
	require.Len(t, response.Messages, 1)
	assert.Equal(t, int64(2), accepted.accepted.Load())
}

func TestConnectRetry_CertificateFailureIsTerminal(t *testing.T) {
	for _, mode := range []string{"implicit-tls", "starttls"} {
		t.Run(mode, func(t *testing.T) {
			var serverTLSConfig *tls.Config
			if mode == "starttls" {
				serverTLSConfig = newIMAPServerTLSConfig(t)
			}
			addr, accepted := startRetryMemServer(t, mode, nil, serverTLSConfig)
			client := newTestClient(t, addr)
			client.config.TLS = mode == "implicit-tls"
			client.config.STARTTLS = mode == "starttls"
			retryNotified := false
			client.connectRetryNotify = func(error, time.Duration) {
				retryNotified = true
			}

			_, err := client.ListMessages(t.Context(), "", "")
			require.Error(t, err)
			assert.False(t, retryNotified)
			assert.Equal(t, int64(1), accepted.accepted.Load())
		})
	}
}

type retryTemporaryError struct{}

func (retryTemporaryError) Error() string   { return "temporary transport failure" }
func (retryTemporaryError) Timeout() bool   { return false }
func (retryTemporaryError) Temporary() bool { return true }

type retryTimeoutError struct{}

func (retryTimeoutError) Error() string   { return "timeout transport failure" }
func (retryTimeoutError) Timeout() bool   { return true }
func (retryTimeoutError) Temporary() bool { return false }

func TestConnectRetry_TransportErrorTypes(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{name: "eof", err: io.EOF, want: true},
		{name: "unexpected eof", err: io.ErrUnexpectedEOF, want: true},
		{name: "temporary network error", err: retryTemporaryError{}, want: true},
		{name: "timeout network error", err: retryTimeoutError{}, want: true},
		{name: "platform transport errno", err: fmt.Errorf("write: %w", transportErrnos[0]), want: true},
		{name: "context canceled", err: context.Canceled, want: false},
		{name: "tls record", err: tls.RecordHeaderError{}, want: false},
		{name: "tls alert", err: tls.AlertError(40), want: false},
		{name: "plain error", err: errors.New("connection reset"), want: false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, isRetryableTransportError(tt.err))
		})
	}
}

func TestConnectRetry_BoundedScheduleAndWarnings(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(err)
	counted := &retryCountingListener{Listener: listener, transform: func(conn net.Conn, _ int64) net.Conn {
		if tcpConn, ok := conn.(*net.TCPConn); ok {
			_ = tcpConn.SetLinger(0)
		}
		_ = conn.Close()
		return &retryDropConn{Conn: conn}
	}}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := counted.Accept()
			if err != nil {
				return
			}
			_ = conn.Close()
		}
	}()

	client := newRetryClient(t, listener.Addr().String(), "plaintext")
	var logs bytes.Buffer
	client.logger = slog.New(slog.NewTextHandler(&logs, nil))
	client.connectRetryInitialInterval = time.Millisecond
	var delays []time.Duration
	client.connectRetryNotify = func(_ error, delay time.Duration) {
		delays = append(delays, delay)
	}

	err = connectRetryClient(t.Context(), t, client)
	require.Error(err)
	require.Condition(func() bool {
		return slices.EqualFunc([]time.Duration{time.Millisecond, 3 * time.Millisecond, 9 * time.Millisecond}, delays,
			func(want, got time.Duration) bool { return got >= want/2 && got <= want+want/2 })
	})
	assert.Equal(int64(4), counted.accepted.Load())
	assert.Contains(logs.String(), "attempt=2")
	assert.Contains(logs.String(), "attempt=3")
	assert.Contains(logs.String(), "attempt=4")
	assert.Contains(logs.String(), "limit=4")
	assert.Contains(logs.String(), fmt.Sprintf("delay=%s", delays[0]))
	assert.Contains(logs.String(), fmt.Sprintf("delay=%s", delays[1]))
	assert.Contains(logs.String(), fmt.Sprintf("delay=%s", delays[2]))
	assert.NotContains(logs.String(), testutil.IMAPTestPassword)
	assert.NotContains(logs.String(), "access-token")
}

func TestConnectRetry_AuthenticationExactlyOnce(t *testing.T) {
	tests := []struct {
		name       string
		authMethod AuthMethod
		password   string
	}{
		{name: "LOGIN", password: "wrong-password"},
		{name: "XOAUTH2", authMethod: AuthXOAuth2},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			addr, accepted := startRetryMemServer(t, "plaintext", nil, nil)
			client := newRetryClient(t, addr, "plaintext")
			client.config.AuthMethod = tt.authMethod
			if tt.authMethod == AuthXOAuth2 {
				var tokenCalls atomic.Int64
				client.tokenSource = func(context.Context) (string, error) {
					tokenCalls.Add(1)
					return "access-token", errors.New("token source failed")
				}
				client.password = ""
				defer func() { assert.Equal(t, int64(1), tokenCalls.Load()) }()
			} else {
				client.password = tt.password
			}
			var delays []time.Duration
			client.connectRetryInitialInterval = time.Nanosecond
			client.connectRetryNotify = func(_ error, delay time.Duration) {
				delays = append(delays, delay)
			}

			_, err := client.ListMessages(t.Context(), "", "")
			require.Error(t, err)
			assert.Empty(t, delays)
			assert.Equal(t, int64(1), accepted.accepted.Load())
		})
	}
}

func TestConnectRetry_STARTTLSHandshakeTransportFailureRetries(t *testing.T) {
	for _, reset := range []bool{false, true} {
		t.Run(map[bool]string{false: "eof", true: "reset"}[reset], func(t *testing.T) {
			addr, accepted := startRetryMemServer(t, "starttls", func(conn net.Conn, count int64) net.Conn {
				if count == 1 {
					return &retryCloseAfterHandshakeConn{Conn: conn, reset: reset}
				}
				return conn
			}, newIMAPServerTLSConfig(t))
			client := newRetryClient(t, addr, "starttls")
			client.connectRetryInitialInterval = time.Nanosecond

			response, err := client.ListMessages(t.Context(), "", "")
			require.NoError(t, err)
			require.Len(t, response.Messages, 1)
			assert.Equal(t, int64(2), accepted.accepted.Load())
		})
	}
}

func TestConnectRetry_STARTTLSResponseTransportFailureRetries(t *testing.T) {
	for _, reset := range []bool{false, true} {
		t.Run(map[bool]string{false: "eof", true: "reset"}[reset], func(t *testing.T) {
			addr, accepted := startRetryMemServer(t, "starttls", func(conn net.Conn, count int64) net.Conn {
				if count == 1 {
					return &retryCloseAfterReadConn{Conn: conn, closeAfter: 1, reset: reset}
				}
				return conn
			}, newIMAPServerTLSConfig(t))
			client := newRetryClient(t, addr, "starttls")
			client.connectRetryInitialInterval = time.Nanosecond

			response, err := client.ListMessages(t.Context(), "", "")
			require.NoError(t, err)
			require.Len(t, response.Messages, 1)
			assert.Equal(t, int64(2), accepted.accepted.Load())
		})
	}
}

func TestConnectRetry_STARTTLSProtocolFailureIsTerminal(t *testing.T) {
	addr, accepted := startRetryMemServer(t, "starttls", nil, nil)
	client := newRetryClient(t, addr, "starttls")
	retryNotified := false
	client.connectRetryNotify = func(error, time.Duration) {
		retryNotified = true
	}

	_, err := client.ListMessages(t.Context(), "", "")
	require.Error(t, err)
	assert.False(t, retryNotified)
	assert.Equal(t, int64(1), accepted.accepted.Load())
}

func TestConnectRetry_STARTTLSHandshakeProtocolFailureIsTerminal(t *testing.T) {
	serverTLSConfig := newIMAPServerTLSConfig(t)
	serverTLSConfig.MinVersion = tls.VersionTLS13
	addr, accepted := startRetryMemServer(t, "starttls", nil, serverTLSConfig)
	client := newRetryClient(t, addr, "starttls")
	client.tlsConfig.MaxVersion = serverTLSConfig.MinVersion - 1 // the server refuses every version the client offers
	retryNotified := false
	client.connectRetryNotify = func(error, time.Duration) {
		retryNotified = true
	}

	_, err := client.ListMessages(t.Context(), "", "")
	require.Error(t, err)
	assert.False(t, retryNotified)
	assert.Equal(t, int64(1), accepted.accepted.Load())
}

func TestConnectRetry_CancellationAtBlockingStages(t *testing.T) {
	tests := []struct {
		name string
		run  func(*testing.T, context.Context) error
	}{
		{
			name: "greeting",
			run: func(t *testing.T, ctx context.Context) error {
				t.Helper()
				listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
				require.NoError(t, err)
				defer func() { _ = listener.Close() }()
				counted := &retryCountingListener{Listener: listener}
				go func() {
					conn, err := counted.Accept()
					if err == nil {
						<-t.Context().Done() // Keep the server silent until the client returns.
						_ = conn.Close()
					}
				}()
				client := newRetryClient(t, listener.Addr().String(), "plaintext")
				return connectRetryClient(ctx, t, client)
			},
		},
		{
			name: "STARTTLS",
			run: func(t *testing.T, ctx context.Context) error {
				t.Helper()
				listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
				require.NoError(t, err)
				defer func() { _ = listener.Close() }()
				counted := &retryCountingListener{Listener: listener}
				go func() {
					conn, err := counted.Accept()
					if err == nil {
						<-t.Context().Done() // Keep the server silent until the client returns.
						_ = conn.Close()
					}
				}()
				client := newRetryClient(t, listener.Addr().String(), "starttls")
				return connectRetryClient(ctx, t, client)
			},
		},
		{
			name: "authentication",
			run: func(t *testing.T, ctx context.Context) error {
				t.Helper()
				addr, _ := startRetryMemServer(t, "plaintext", nil, nil)
				client := newRetryClient(t, addr, "plaintext")
				client.config.AuthMethod = AuthXOAuth2
				client.tokenSource = func(ctx context.Context) (string, error) {
					<-ctx.Done()
					return "", ctx.Err()
				}
				return connectRetryClient(ctx, t, client)
			},
		},
		{
			name: "backoff",
			run: func(t *testing.T, ctx context.Context) error {
				t.Helper()
				listener, err := (&net.ListenConfig{}).Listen(ctx, "tcp", "127.0.0.1:0")
				require.NoError(t, err)
				defer func() { _ = listener.Close() }()
				counted := &retryCountingListener{Listener: listener, transform: func(conn net.Conn, _ int64) net.Conn {
					_ = conn.Close()
					return &retryDropConn{Conn: conn}
				}}
				go func() {
					conn, err := counted.Accept()
					if err == nil {
						_ = conn.Close()
					}
				}()
				client := newRetryClient(t, listener.Addr().String(), "plaintext")
				return connectRetryClient(ctx, t, client)
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond) //nolint:kennlint // deadlinetest: the deadline is the expected result; each server never completes the connection, so only the deadline ends the retries
			defer cancel()
			err := tt.run(t, ctx)
			assert.ErrorIs(t, err, context.DeadlineExceeded)
		})
	}
}

func TestConnectRetry_CancelDuringBackoff(t *testing.T) {
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	counted := &retryCountingListener{Listener: listener, transform: func(conn net.Conn, _ int64) net.Conn {
		_ = conn.Close()
		return &retryDropConn{Conn: conn}
	}}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		conn, err := counted.Accept()
		if err == nil {
			_ = conn.Close()
		}
	}()

	client := newRetryClient(t, listener.Addr().String(), "plaintext")
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	client.connectRetryNotify = func(error, time.Duration) {
		cancel()
	}

	err = connectRetryClient(ctx, t, client)
	require.ErrorIs(t, err, context.Canceled)
	assert.Equal(t, int64(1), counted.accepted.Load())
}

func TestReconnectPreservesMailboxCursorState(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	addr, _ := startRetryMemServer(t, "plaintext", nil, nil)
	client := newRetryClient(t, addr, "plaintext")

	client.mu.Lock()
	require.NoError(client.connect(t.Context()))
	require.NoError(client.selectMailbox(t.Context(), "INBOX"))
	uidValidity := client.selectedUIDValidity
	client.messageListCache = []gmailapi.MessageID{{ID: "INBOX|1"}}
	client.msgIDToLabels = map[string][]string{"message": {"INBOX"}}
	require.NoError(client.reconnect(t.Context()))
	client.mu.Unlock()

	assert.Empty(client.selectedMailbox)
	assert.Zero(client.selectedUIDValidity)
	assert.Equal([]gmailapi.MessageID{{ID: "INBOX|1"}}, client.messageListCache)
	assert.Equal(map[string][]string{"message": {"INBOX"}}, client.msgIDToLabels)
	client.mu.Lock()
	require.NoError(client.selectMailbox(t.Context(), "INBOX"))
	client.mu.Unlock()
	assert.Equal(uidValidity, client.selectedUIDValidity)
}
