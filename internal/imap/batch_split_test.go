package imap

import (
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/testutil"
)

// budgetConn drops the connection after the server has sent a number of bytes,
// the way a server with a connection time limit cuts off a slow download.
type budgetConn struct {
	net.Conn

	left int
}

func (c *budgetConn) Write(p []byte) (int, error) {
	n, err := c.Conn.Write(p[:min(len(p), c.left)])
	c.left -= n
	if err == nil && n < len(p) {
		_ = c.Close()
		err = io.ErrClosedPipe
	}
	return n, err //nolint:wrapcheck // the fixture preserves the socket error for the server
}

// startBudgetServer serves one INBOX message for each body size and lets each
// connection send at most budget bytes.
func startBudgetServer(t *testing.T, budget int, bodySizes ...int) (*Client, *retryCountingListener, []string) {
	t.Helper()
	base, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	listener := &retryCountingListener{Listener: base, transform: func(conn net.Conn, _ int64) net.Conn {
		return &budgetConn{Conn: conn, left: budget}
	}}
	user := testutil.ServeIMAPMemServer(t, listener, map[string]int{"INBOX": 0}, nil)
	ids := make([]string, len(bodySizes))
	for i, size := range bodySizes {
		testutil.AppendIMAPRawMessage(t, user, "INBOX", fmt.Appendf(nil,
			"From: a@example.com\r\nMessage-ID: <uid-%d@example.com>\r\n\r\n%s", i+1, strings.Repeat("x", size)))
		ids[i] = fmt.Sprintf("INBOX|%d", i+1)
	}
	return newTestClient(t, base.Addr().String()), listener, ids
}

func TestBatchTooSlowForTheConnectionIsSplit(t *testing.T) {
	sizes := make([]int, 10)
	for i := range sizes {
		sizes[i] = 10_000
	}
	client, _, ids := startBudgetServer(t, 35_000, sizes...)

	results, err := client.GetMessagesRawBatchWithErrors(t.Context(), ids)

	require.NoError(t, err)
	for i, result := range results {
		require.NoError(t, result.Err, ids[i])
		require.NotNil(t, result.Message, ids[i])
		assert.Contains(t, string(result.Message.Raw), fmt.Sprintf("<uid-%d@example.com>", i+1))
		assert.Greater(t, len(result.Message.Raw), 10_000)
	}
}

func TestMessageTooSlowForTheConnectionFailsAlone(t *testing.T) {
	client, _, ids := startBudgetServer(t, 35_000, 100, 100, 50_000, 100, 100)

	results, err := client.GetMessagesRawBatchWithErrors(t.Context(), ids)

	require.NoError(t, err)
	for i, result := range results {
		if i == 2 {
			require.Error(t, result.Err)
			assert.True(t, isNetworkError(result.Err), result.Err)
			assert.Nil(t, result.Message)
			continue
		}
		require.NoError(t, result.Err, ids[i])
		assert.NotNil(t, result.Message, ids[i])
	}
}

func TestServerThatDropsEveryFetchStopsTheMailbox(t *testing.T) {
	client, listener, ids := startBudgetServer(t, 5_000,
		10_000, 10_000, 10_000, 10_000, 10_000, 10_000, 10_000, 10_000)

	results, err := client.GetMessagesRawBatchWithErrors(t.Context(), ids)

	require.NoError(t, err)
	for i, result := range results {
		require.Error(t, result.Err, ids[i])
		assert.Equal(t, i >= maxLoneFetchFailures, errors.Is(result.Err, errIMAPSkippedAfterChunkFailed), ids[i])
	}
	// The set of 8 is tried twice, then 4, 2, and the first two messages alone.
	assert.Equal(t, int64(6), listener.accepted.Load())
}

func TestMessageIDBatchTooSlowForTheConnectionIsSplit(t *testing.T) {
	sizes := make([]int, 40)
	client, _, ids := startBudgetServer(t, 3_000, sizes...)

	results, err := client.GetMessageLabelsBatch(t.Context(), ids)

	require.NoError(t, err)
	for i, result := range results {
		require.NoError(t, result.Err, ids[i])
		assert.Equal(t, fmt.Sprintf("uid-%d@example.com", i+1), result.RFC822MessageID)
	}
}

func TestLabelMapTooSlowForTheConnectionIsSplit(t *testing.T) {
	client, _, ids := startBudgetServer(t, 3_000, make([]int, 40)...)
	client.mu.Lock()
	defer client.mu.Unlock()
	require.NoError(t, client.connect(t.Context()))
	uids, err := client.enumerateMailbox(t.Context(), "INBOX", 0)
	require.NoError(t, err)
	require.Len(t, uids, len(ids))

	labels, unidentified, missing, err := client.fetchMailboxMessageIDs(t.Context(), "INBOX", uids)

	require.NoError(t, err)
	assert.Len(t, labels, len(ids))
	assert.Empty(t, unidentified)
	assert.Empty(t, missing)
}
