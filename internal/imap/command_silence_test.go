package imap

import (
	"bufio"
	"context"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// pipedClient connects a client to serve, which answers the first command.
func pipedClient(t *testing.T, serve func(conn net.Conn, tag string)) *Client {
	t.Helper()
	local, remote := net.Pipe()
	go func() {
		defer func() { _ = remote.Close() }()
		_, _ = io.WriteString(remote, "* PREAUTH [CAPABILITY IMAP4rev1] ready\r\n")
		reader := bufio.NewReader(remote)
		line, err := reader.ReadString('\n')
		if err != nil {
			return
		}
		go func() { _, _ = io.Copy(io.Discard, reader) }()
		tag, _, _ := strings.Cut(line, " ")
		serve(remote, tag)
	}()
	client := NewClient(&Config{Host: "imap.example.test"}, "")
	client.conn = imapclient.New(&transportProbe{Conn: local, received: &client.received}, nil)
	t.Cleanup(func() { _ = local.Close() })
	require.NoError(t, client.conn.WaitGreeting())
	return client
}

func search(ctx context.Context, client *Client) (*imap.SearchData, error) {
	client.mu.Lock()
	defer client.mu.Unlock()
	return client.searchCommand(ctx, &imap.SearchCriteria{})
}

func TestCommandEndsWhenCanceled(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		stop := make(chan struct{})
		defer close(stop)
		client := pipedClient(t, func(net.Conn, string) { cancel(); <-stop })
		start := time.Now()
		_, err := search(ctx, client)
		require.ErrorIs(t, err, context.Canceled)
		assert.Zero(t, time.Since(start), "canceling must not wait for the silence limit")
		assert.Nil(t, client.conn, "a connection with an unanswered command must not be used again")
	})
}

func TestCommandEndsWhenTheServerGoesSilent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stop := make(chan struct{})
		defer close(stop)
		client := pipedClient(t, func(net.Conn, string) { <-stop })
		start := time.Now()
		_, err := search(t.Context(), client)
		require.ErrorIs(t, err, errServerSilent)
		assert.True(t, isNetworkError(err), "the caller must reconnect")
		assert.Equal(t, commandSilence, time.Since(start))
	})
}

func TestSlowCommandContinuesWhileTheServerSends(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		client := pipedClient(t, func(conn net.Conn, tag string) {
			for range 5 {
				time.Sleep(commandSilence - time.Second)
				_, _ = io.WriteString(conn, "* OK still searching\r\n")
			}
			_, _ = fmt.Fprintf(conn, "* SEARCH 7\r\n%s OK done\r\n", tag)
		})
		data, err := search(t.Context(), client)
		require.NoError(t, err)
		assert.Equal(t, []imap.UID{7}, data.AllUIDs())
	})
}

func TestTLSHandshakeEndsWhenTheServerGoesSilent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		local, remote := net.Pipe()
		go func() { _, _ = io.Copy(io.Discard, remote) }()
		client := NewClient(&Config{Host: "imap.example.test", TLS: true}, "")
		start := time.Now()
		_, err := client.handshakeTLS(t.Context(), local)
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
		assert.Equal(t, connectTimeout, time.Since(start))
		_ = local.Close()
	})
}

func TestLoginEndsWhenTheServerGoesSilent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		stop := make(chan struct{})
		defer close(stop)
		client := pipedClient(t, func(net.Conn, string) { <-stop })
		conn := client.conn
		start := time.Now()
		err := waitAuthenticationContext(t.Context(), conn, func() error { return conn.Login("user", "password").Wait() })
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
		assert.Equal(t, commandSilence, time.Since(start))
	})
}
