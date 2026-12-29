package imap

import (
	"errors"
	"fmt"
	"io"
	"net"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"

	imapapi "github.com/emersion/go-imap/v2"
	"github.com/emersion/go-imap/v2/imapclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

var fetchedUIDs = regexp.MustCompile(`UID FETCH ([0-9:,]+) `)

// startTimedServer serves one INBOX message for each entry in minutes, which
// says how long that message takes to download. Like Yahoo, it closes every
// connection after five minutes of downloads, between two messages.
func startTimedServer(t *testing.T, minutes ...int) (client *Client, ids []string, fetches func() []string) {
	t.Helper()
	uids := make([]imapapi.UID, len(minutes))
	ids = make([]string, len(minutes))
	for i := range minutes {
		uids[i] = imapapi.UID(i + 1)
		ids[i] = fmt.Sprintf("INBOX|%d", i+1)
	}
	var mu sync.Mutex
	var commands []string
	used := make(map[int]int)
	addr, _ := startQresyncTestServer(t, qresyncServerConfig{
		capabilities: []string{"IMAP4rev1"}, uidValidity: 1, uidNext: uint32(len(minutes) + 1), searchUIDs: uids,
		commandHook: func(conn net.Conn, connID int, line string) bool {
			match := fetchedUIDs.FindStringSubmatch(line)
			if match == nil {
				return false
			}
			mu.Lock()
			defer mu.Unlock()
			commands = append(commands, match[1])
			for part := range strings.SplitSeq(match[1], ",") {
				first, last, isRange := strings.Cut(part, ":")
				if !isRange {
					last = first
				}
				from, _ := strconv.Atoi(first)
				to, _ := strconv.Atoi(last)
				for uid := from; uid <= to; uid++ {
					used[connID] += minutes[uid-1]
					if used[connID] > 5 {
						_ = conn.Close()
						return true
					}
					body := fmt.Sprintf("Message-ID: <uid-%d@example.com>\r\n\r\n", uid)
					section := `HEADER.FIELDS ("MESSAGE-ID")`
					if strings.Contains(line, "BODY.PEEK[]") {
						body, section = body+"hello", ""
					}
					_, _ = fmt.Fprintf(conn, "* %d FETCH (UID %d FLAGS () BODY[%s] {%d}\r\n%s)\r\n",
						uid, uid, section, len(body), body)
				}
			}
			tag, _, _ := strings.Cut(line, " ")
			_, _ = io.WriteString(conn, tag+" OK UID FETCH completed\r\n")
			return true
		},
	})
	return newTestClient(t, addr), ids, func() []string {
		mu.Lock()
		defer mu.Unlock()
		return commands
	}
}

func TestBatchTooSlowForTheConnectionIsSplit(t *testing.T) {
	client, ids, fetches := startTimedServer(t, 1, 1, 1, 1, 1, 1, 1, 1)

	results, err := client.GetMessagesRawBatchWithErrors(t.Context(), ids)

	require.NoError(t, err)
	for i, result := range results {
		require.NoError(t, result.Err, ids[i])
		require.NotNil(t, result.Message, ids[i])
		assert.Equal(t, fmt.Sprintf("Message-ID: <uid-%d@example.com>\r\n\r\nhello", i+1), string(result.Message.Raw))
	}
	// The second half fails once on the connection that carried the first half,
	// then fits on a new one, so it is not split again.
	assert.Equal(t, []string{"1:8", "1:8", "1:4", "5:8", "5:8"}, fetches())
}

func TestMessageTooSlowForTheConnectionFailsAlone(t *testing.T) {
	client, ids, _ := startTimedServer(t, 1, 1, 9, 1, 1)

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
	client, ids, fetches := startTimedServer(t, 9, 9, 9, 9, 9, 9, 9, 9)

	results, err := client.GetMessagesRawBatchWithErrors(t.Context(), ids)

	require.NoError(t, err)
	for i, result := range results {
		require.Error(t, result.Err, ids[i])
		assert.Equal(t, i >= 2, errors.Is(result.Err, errIMAPSkippedAfterChunkFailed), ids[i])
	}
	assert.Equal(t, []string{"1:8", "1:8", "1:4", "1:2", "1", "2"}, fetches())
}

func TestDroppedRecheckStopsTheMailbox(t *testing.T) {
	items := make([]batchFetchItem, fetchChunkSize+1)
	for i := range items {
		items[i] = batchFetchItem{idx: i, uid: imapapi.UID(i + 1)}
	}
	var fetched []string
	fetch := func(set imapapi.UIDSet) ([]*imapclient.FetchMessageBuffer, bool, error) {
		fetched = append(fetched, set.String())
		if len(fetched) == 1 {
			return nil, false, nil // The first response omits every message.
		}
		return nil, false, io.ErrUnexpectedEOF
	}
	results := newLabelBatchResults(make([]string, len(items)))

	err := fetchMailboxItems(t.Context(), items, fetch,
		func(chunk []batchFetchItem, err error) { markLabelBatchError(results, chunk, err) },
		func(chunk []batchFetchItem, _ []*imapclient.FetchMessageBuffer) []batchFetchItem { return chunk },
		func([]batchFetchItem) {})

	require.NoError(t, err)
	assert.NotContains(t, fetched, strconv.Itoa(fetchChunkSize+1), "the outer pass must not ask again")
	require.ErrorIs(t, results[0].Err, io.ErrUnexpectedEOF)
	require.ErrorIs(t, results[fetchChunkSize].Err, errIMAPSkippedAfterChunkFailed)
}

func TestMessageIDBatchTooSlowForTheConnectionIsSplit(t *testing.T) {
	client, ids, _ := startTimedServer(t, 1, 1, 1, 1, 1, 1, 1, 1)

	results, err := client.GetMessageLabelsBatch(t.Context(), ids)

	require.NoError(t, err)
	for i, result := range results {
		require.NoError(t, result.Err, ids[i])
		assert.Equal(t, fmt.Sprintf("uid-%d@example.com", i+1), result.RFC822MessageID)
	}
}

func TestLabelMapTooSlowForTheConnection(t *testing.T) {
	client, _, _ := startTimedServer(t, 1, 1, 1, 1, 1, 9, 1, 1)
	client.mu.Lock()
	defer client.mu.Unlock()
	require.NoError(t, client.connect(t.Context()))

	labels, unidentified, missing, err := client.fetchMailboxMessageIDs(
		t.Context(), "INBOX", []imapapi.UID{1, 2, 3, 4, 5, 6, 7, 8})

	require.NoError(t, err)
	assert.Len(t, labels, 7)
	assert.Empty(t, unidentified)
	assert.Equal(t, []imapapi.UID{6}, missing)
}
