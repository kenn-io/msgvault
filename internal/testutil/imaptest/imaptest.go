// Package imaptest reads back the IMAP state that sync tests produce.
package imaptest

import (
	"context"
	"net"
	"strconv"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

// ListedClient returns an IMAP client that has enumerated the test
// server, so it holds observed folder states ready for persistence.
func ListedClient(t *testing.T, addr string, opts ...imaplib.Option) *imaplib.Client {
	t.Helper()
	host, portStr, err := net.SplitHostPort(addr)
	require.NoError(t, err)
	port, err := strconv.Atoi(portStr)
	require.NoError(t, err)

	client := imaplib.NewClient(&imaplib.Config{
		Host:     host,
		Port:     port,
		Username: testutil.IMAPTestUsername,
	}, testutil.IMAPTestPassword, opts...)
	t.Cleanup(func() { _ = client.Close() })

	ctx, cancel := context.WithTimeout(t.Context(), 30*time.Second)
	defer cancel()
	pageToken := ""
	for {
		resp, err := client.ListMessages(ctx, "", pageToken)
		require.NoError(t, err)
		if resp.NextPageToken == "" {
			return client
		}
		pageToken = resp.NextPageToken
	}
}

// MembershipRowCount counts the source's saved IMAP membership rows.
func MembershipRowCount(t *testing.T, st *store.Store, sourceID int64) int {
	t.Helper()
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM imap_message_memberships WHERE source_id = ?`,
	), sourceID).Scan(&count))
	return count
}

// TombstonedMessageCount counts the source's messages marked deleted from the source.
func TombstonedMessageCount(t *testing.T, st *store.Store, sourceID int64) int {
	t.Helper()
	var count int
	require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(
		`SELECT COUNT(*) FROM messages
		 WHERE source_id = ? AND deleted_from_source_at IS NOT NULL`,
	), sourceID).Scan(&count))
	return count
}
