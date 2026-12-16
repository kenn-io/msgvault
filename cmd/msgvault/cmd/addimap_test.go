package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestAddIMAPUsesDaemonRunnerAndForwardsPasswordEnv(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	const host = "localhost"
	server, requests := newDaemonCLIRunnerTestServer(t, func(req daemonCLIRunTestRequest) {
		assert.Equal([]string{
			"add-imap",
			"--host=" + host,
			"--no-tls",
			"--port=1",
			"--username=alice@example.com",
		}, req.Args, "args")
		assert.Equal(map[string]string{"MSGVAULT_IMAP_PASSWORD": "secret"}, req.Env, "env")
	}, `{"type":"stdout","data":"IMAP account added successfully!\n"}`, `{"type":"complete"}`)

	savedHost := imapHost
	savedPort := imapPort
	savedUsername := imapUsername
	savedNoTLS := imapNoTLS
	savedStartTLS := imapSTARTTLS
	savedNoDefaultIdentity := noDefaultIdentityAddImap
	t.Cleanup(func() {
		imapHost = savedHost
		imapPort = savedPort
		imapUsername = savedUsername
		imapNoTLS = savedNoTLS
		imapSTARTTLS = savedStartTLS
		noDefaultIdentityAddImap = savedNoDefaultIdentity
	})
	testCtx := configureRemoteDaemonForTest(t, server.URL)
	_ = testCtx
	t.Setenv("MSGVAULT_IMAP_PASSWORD", "secret")

	var stdout bytes.Buffer
	var stderr bytes.Buffer
	cmd := newAddIMAPCmd()
	cmd.SetContext(testCtx)
	cmd.SetOut(&stdout)
	cmd.SetErr(&stderr)
	cmd.SetArgs([]string{
		"--host", host,
		"--port", "1",
		"--username", "alice@example.com",
		"--no-tls",
	})

	require.NoError(cmd.Execute(), "add-imap")

	assert.Equal(1, int(requests.Load()), "runner endpoint calls")
	assert.Equal("IMAP account added successfully!\n", stdout.String(), "stdout")
	assert.Contains(stderr.String(), "Using password from MSGVAULT_IMAP_PASSWORD", "stderr")
}

func TestAddIMAPConnectionFailureHint(t *testing.T) {
	addr, _ := testutil.StartIMAPMemServer(t, nil)
	host, port, err := net.SplitHostPort(addr)
	require.NoError(t, err)

	savedHost, savedPort, savedUsername, savedNoTLS, savedSTARTTLS := imapHost, imapPort, imapUsername, imapNoTLS, imapSTARTTLS
	t.Cleanup(func() {
		imapHost, imapPort, imapUsername, imapNoTLS, imapSTARTTLS = savedHost, savedPort, savedUsername, savedNoTLS, savedSTARTTLS
	})
	t.Setenv(daemonCLISubprocessEnv, strconv.Itoa(os.Getppid()))

	run := func(t *testing.T, host, port, password string, security ...string) *cliError {
		t.Helper()
		t.Setenv("MSGVAULT_IMAP_PASSWORD", password)
		cmd := newAddIMAPCmd()
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
		defer cancel()
		cmd.SetContext(testInvocationContext(ctx, config.NewDefaultConfig(), invocationOptions{}))
		if security == nil {
			security = []string{"--no-tls"}
		}
		cmd.SetArgs(append([]string{"--host", host, "--port", port, "--username", testutil.IMAPTestUsername}, security...))
		err := cmd.Execute()
		require.Error(t, err)
		return classifyCLIError(cmd, err)
	}

	t.Run("unreachable server", func(t *testing.T) {
		assert := assert.New(t)
		got := run(t, "imap.invalid", "993", "secret")
		assert.Contains(got.Message, "couldn't reach mail server imap.invalid:993")
		assert.Equal("check the server name and port", got.Hint)
	})

	t.Run("SSL/TLS against a plain server", func(t *testing.T) {
		got := run(t, host, port, "secret", "--starttls=false")
		assert.Contains(t, got.Message, "first record does not look like a TLS handshake")
		assert.NotContains(t, got.Message, "couldn't reach")
		assert.Equal(t, "check that the Security choice and port match your mail server's settings", got.Hint)
	})

	t.Run("oversized TLS record gets no Security hint", func(t *testing.T) {
		ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			// Drain the ClientHello before responding so closing the socket does not discard the response.
			var header [5]byte
			if _, err := io.ReadFull(conn, header[:]); err != nil {
				return
			}
			if _, err := io.CopyN(io.Discard, conn, int64(binary.BigEndian.Uint16(header[3:]))); err != nil {
				return
			}
			_, _ = conn.Write([]byte{0x16, 0x03, 0x03, 0xff, 0xff})
			_, _ = io.Copy(io.Discard, conn)
		}()
		oversizedHost, oversizedPort, err := net.SplitHostPort(ln.Addr().String())
		require.NoError(t, err)
		got := run(t, oversizedHost, oversizedPort, "secret", "--starttls=false")
		assert.Contains(t, got.Message, "oversized record received")
		assert.Empty(t, got.Hint)
	})

	t.Run("TLS alert and STARTTLS handshake failure", func(t *testing.T) {
		assert := assert.New(t)
		ln, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = ln.Close() })
		go func() {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			// Read the ClientHello, then answer with a fatal handshake_failure alert.
			var header [5]byte
			if _, err := io.ReadFull(conn, header[:]); err != nil {
				return
			}
			if _, err := io.CopyN(io.Discard, conn, int64(binary.BigEndian.Uint16(header[3:]))); err != nil {
				return
			}
			_, _ = conn.Write([]byte{0x15, 0x03, 0x03, 0x00, 0x02, 0x02, 0x28})
			_, _ = io.Copy(io.Discard, conn)
		}()
		alertHost, alertPort, err := net.SplitHostPort(ln.Addr().String())
		require.NoError(t, err)

		got := run(t, alertHost, alertPort, "secret", "--starttls=false")
		assert.Contains(got.Message, "handshake failure")
		assert.NotContains(got.Message, "couldn't reach")
		assert.Empty(got.Hint)

		startTLSListener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
		require.NoError(t, err)
		t.Cleanup(func() { _ = startTLSListener.Close() })
		go func() {
			conn, err := startTLSListener.Accept()
			if err != nil {
				return
			}
			defer func() { _ = conn.Close() }()
			_, _ = fmt.Fprint(conn, "* OK [CAPABILITY IMAP4rev1 STARTTLS] ready\r\n")
			line, err := bufio.NewReader(conn).ReadString('\n')
			if err != nil {
				return
			}
			_, _ = fmt.Fprintf(conn, "%s OK begin TLS\r\n", strings.Fields(line)[0])
			// Drain the ClientHello so closing the socket does not discard the response.
			var header [5]byte
			if _, err := io.ReadFull(conn, header[:]); err != nil {
				return
			}
			if _, err := io.CopyN(io.Discard, conn, int64(binary.BigEndian.Uint16(header[3:]))); err != nil {
				return
			}
			_, _ = fmt.Fprint(conn, "plain text instead of TLS\r\n")
			_, _ = io.Copy(io.Discard, conn)
		}()
		startTLSHost, startTLSPort, err := net.SplitHostPort(startTLSListener.Addr().String())
		require.NoError(t, err)
		got = run(t, startTLSHost, startTLSPort, "secret", "--starttls")
		assert.Contains(got.Message, "first record does not look like a TLS handshake")
		assert.Empty(got.Hint)
	})

	t.Run("rejected password", func(t *testing.T) {
		assert := assert.New(t)
		got := run(t, host, port, "wrong")
		assert.Contains(got.Message, "IMAP login")
		assert.NotContains(got.Message, "couldn't reach")
		assert.Empty(got.Hint)
	})
}
