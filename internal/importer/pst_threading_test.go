package importer

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"path/filepath"
	"strconv"
	"testing"
	"time"

	pstlib "github.com/mooijtech/go-pst/v6/pkg"
	"github.com/mooijtech/go-pst/v6/pkg/properties"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	pstreader "go.kenn.io/msgvault/internal/pst"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestPstThreadingNUL(t *testing.T) {
	for _, tc := range []struct {
		name, mid, parent, refs, wantID, wantParent, wantKey string
	}{
		{"all invalid", "bad\x00id@example.test", "bad\x00parent@example.test", "<bad\x00root@example.test>", "", "", ""},
		{"message", "bad\x00id@example.test", "parent@example.test", "<root@example.test>", "", "parent@example.test", "root@example.test"},
		{"parent", "child@example.test", "bad\x00parent@example.test", "", "child@example.test", "", "child@example.test"},
		{"references", "child@example.test", "parent@example.test", "<bad\x00root@example.test> <root@example.test>", "child@example.test", "parent@example.test", "root@example.test"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st := testutil.NewTestStore(t)
			src, err := st.GetOrCreateSource("pst", "owner@example.test")
			require.NoError(err)
			headers, body := "From: sender@example.test\r\nSubject: Thread\r\n", "Synthetic body"
			entry, err := pstreader.ExtractMessage(&pstlib.Message{Identifier: 1, Properties: &properties.Message{
				InternetMessageId: &tc.mid, InReplyToId: &tc.parent, InternetReferences: &tc.refs,
				TransportMessageHeaders: &headers, Body: &body,
			}}, "Inbox", 0)
			require.NoError(err)
			require.NotNil(entry)
			raw, err := pstreader.BuildRFC5322(entry, nil)
			require.NoError(err)
			require.NoError(pstMessageIngester(nil, nil)(t.Context(), st, src.ID, src.Identifier,
				t.TempDir(), nil, "pst-synthetic", "synthetic-hash", raw, time.Time{}, slog.Default()))
			ids, err := st.MessageExistsBatch(src.ID, []string{"pst-synthetic"})
			require.NoError(err)
			require.Contains(ids, "pst-synthetic")
			// The existing-row repair path must not restore the omitted facts either.
			require.NoError(recordPstMessageHeadersByID(t.Context(), st, src.ID, ids["pst-synthetic"], raw))
			var mid, metadata sql.NullString
			require.NoError(st.DB().QueryRowContext(t.Context(), st.Rebind(`SELECT rfc822_message_id, metadata FROM messages WHERE id = ?`), ids["pst-synthetic"]).Scan(&mid, &metadata))
			assert.Equal(tc.wantID, mid.String)
			facts := map[string]string{}
			if metadata.Valid {
				require.NoError(json.Unmarshal([]byte(metadata.String), &facts))
			}
			assert.Equal(tc.wantParent, facts["email_in_reply_to"])
			assert.Equal(tc.wantKey, facts["pst_thread_key"])
			require.NoError(st.ResolveEmailReplyParentsContext(t.Context(), src.ID, 0, nil))
			require.NoError(st.ReconcilePstEmailThreadsContext(t.Context(), src.ID))
			stored, err := st.GetMessageRaw(ids["pst-synthetic"])
			require.NoError(err)
			assert.Equal(raw, stored)
		})
	}
}

func TestPstThreadingPipeline(t *testing.T) {
	for _, order := range [][]int{{0, 1, 2}, {2, 1, 0}, {1, 2, 0}} {
		t.Run(fmt.Sprint(order), func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			st := openIntegrationStore(t)
			src, err := st.GetOrCreateSource("pst", "owner@example.test")
			require.NoError(err)
			for _, i := range order {
				mid := fmt.Sprintf("<message-%d@example.test>", i)
				parent := ""
				if i > 0 {
					parent = fmt.Sprintf("<message-%d@example.test>", i-1)
				}
				headers := "From: sender@example.test\r\nSubject: Thread\r\n"
				body := "Synthetic body"
				entry, err := pstreader.ExtractMessage(&pstlib.Message{Identifier: pstlib.Identifier(i + 1), Properties: &properties.Message{InternetMessageId: &mid, InReplyToId: &parent, TransportMessageHeaders: &headers, Body: &body}}, "Inbox", 0)
				require.NoError(err)
				require.NotNil(entry)
				raw, err := pstreader.BuildRFC5322(entry, nil)
				require.NoError(err)
				sourceID := fmt.Sprintf("pst-synthetic-%d", i)
				require.NoError(IngestRawMessage(t.Context(), st, src.ID, "owner@example.test", "", nil, sourceID, strconv.Itoa(i), raw, time.Time{}, slog.Default(), nil))
				ids, err := st.MessageExistsBatch(src.ID, []string{sourceID})
				require.NoError(err)
				require.NoError(recordPstMessageHeadersByID(t.Context(), st, src.ID, ids[sourceID], raw))
			}
			require.NoError(st.ResolveEmailReplyParentsContext(t.Context(), src.ID, 0, nil))
			require.NoError(st.ReconcilePstEmailThreadsContext(t.Context(), src.ID))
			rows, err := st.DB().QueryContext(t.Context(), `SELECT conversation_id, rfc822_message_id, reply_to_message_id FROM messages ORDER BY source_message_id`)
			require.NoError(err)
			defer func() { require.NoError(rows.Close()) }()
			var conv int64
			count := 0
			for i := 0; rows.Next(); i++ {
				count++
				var gotConv int64
				var rfcID string
				var parent sql.NullInt64
				require.NoError(rows.Scan(&gotConv, &rfcID, &parent))
				if i == 0 {
					conv = gotConv
				}
				assert.Equal(conv, gotConv)
				assert.Equal(fmt.Sprintf("message-%d@example.test", i), rfcID)
				assert.Equal(i > 0, parent.Valid)
			}
			require.NoError(rows.Err())
			assert.Equal(3, count)
		})
	}
}

func TestImportPst_RerunRepairsMissingIdentifiers(t *testing.T) {
	keepPstEmails(t, pstDraft, pstImportant)
	assert := assert.New(t)
	require := require.New(t)
	st := openIntegrationStore(t)
	path := filepath.Join(pstTestdataDir, "support.pst")
	opts := PstImportOptions{Identifier: "owner@example.test", NoResume: true}
	first, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(err)
	require.Zero(first.Errors)
	// Query only metadata, then simulate the historical importer losing IDs.
	rows, err := st.DB().QueryContext(t.Context(), `SELECT id, rfc822_message_id FROM messages WHERE rfc822_message_id IS NOT NULL AND rfc822_message_id <> ''`)
	require.NoError(err)
	defer func() { require.NoError(rows.Close()) }()
	original := map[int64]string{}
	for rows.Next() {
		var id int64
		var rfcID string
		require.NoError(rows.Scan(&id, &rfcID))
		original[id] = rfcID
	}
	require.NoError(rows.Err())
	require.NotEmpty(original)
	rawBefore := map[int64][32]byte{}
	for id := range original {
		raw, readErr := st.GetMessageRaw(id)
		require.NoError(readErr)
		rawBefore[id] = sha256.Sum256(raw)
	}
	_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET rfc822_message_id = NULL, metadata = NULL`)
	require.NoError(err)
	// Earlier imports without identifiers keyed conversations by content hash.
	_, err = st.DB().ExecContext(t.Context(), `UPDATE conversations SET source_conversation_id = 'legacy-' || id`)
	require.NoError(err)
	var conversationsBefore int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM conversations`).Scan(&conversationsBefore))
	second, err := ImportPst(t.Context(), st, path, opts)
	require.NoError(err)
	require.Zero(second.Errors)
	assert.Equal(first.MessagesAdded, second.MessagesSkipped)
	assert.Zero(second.MessagesAdded)
	var conversationsAfter int
	require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COUNT(*) FROM conversations`).Scan(&conversationsAfter))
	assert.Equal(conversationsBefore, conversationsAfter, "repair must not add placeholder conversations")
	for id, want := range original {
		var got string
		require.NoError(st.DB().QueryRowContext(t.Context(), `SELECT COALESCE(rfc822_message_id,'') FROM messages WHERE id = ?`, id).Scan(&got))
		assert.Equal(sha256.Sum256([]byte(want)), sha256.Sum256([]byte(got)))
		raw, err := st.GetMessageRaw(id)
		require.NoError(err)
		assert.Equal(rawBefore[id], sha256.Sum256(raw))
	}
}

func TestPstMessageIngester_RebuildsAnalyticsOnlyForSavedMail(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("pst", "owner@example.test")
	require.NoError(err)
	revision := func() int64 {
		n, err := st.DerivedDataRevisionContext(t.Context())
		require.NoError(err)
		return n
	}
	dir := t.TempDir()
	ingest := func(files ...pstreader.AttachmentEntry) {
		raw, err := pstreader.BuildRFC5322(&pstreader.MessageEntry{Subject: "report", SenderEmail: "sender@example.test", BodyText: "see attached"}, files)
		require.NoError(err)
		require.NoError(pstMessageIngester(nil, nil)(t.Context(), st, src.ID, src.Identifier, dir, nil, "pst-a-1", "hash", raw, time.Unix(1, 0), slog.Default()))
	}
	before := revision()
	ingest(pstFile("a.bin"))
	require.Equal(before, revision(), "the next export includes a new email and its file")
	ingest(pstFile("a.bin"), pstFile("b.bin"))
	require.Greater(revision(), before)
}

// failOnce makes the first database call fail and later ones succeed.
type failOnce struct {
	context.Context //nolint:containedctx // a test context has to wrap one

	failed bool
}

func (c *failOnce) Done() <-chan struct{} {
	if c.failed {
		return nil
	}
	done := make(chan struct{})
	close(done)
	return done
}

func (c *failOnce) Err() error {
	if c.failed {
		return nil
	}
	c.failed = true
	return context.DeadlineExceeded
}

func TestPstMessageIngester_FailedExistenceCheckSavesNothing(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("pst", "owner@example.test")
	require.NoError(err)
	raw, err := pstreader.BuildRFC5322(&pstreader.MessageEntry{Subject: "report", BodyText: "see attached"}, []pstreader.AttachmentEntry{pstFile("a.bin")})
	require.NoError(err)
	err = pstMessageIngester(nil, nil)(&failOnce{Context: t.Context()}, st, src.ID, src.Identifier, t.TempDir(), nil, "pst-a-1", "hash", raw, time.Unix(1, 0), slog.Default())
	require.ErrorIs(err, context.DeadlineExceeded)
	messages, _ := pstCounts(t, st)
	require.Zero(messages, "a failed check must stop the ingest, or a saved email reads as new and analytics aren't rebuilt")
}
