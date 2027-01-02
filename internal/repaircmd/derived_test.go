package repaircmd

import (
	"bytes"
	"context"
	"database/sql"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/rederive"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestFormatRepairDerivedSummaryReportsMessageMetadata(t *testing.T) {
	got := formatRepairDerivedSummary("discord/example", &rederive.Summary{
		MessagesScanned:          3,
		MessageMetadataRewritten: 2,
		AttachmentsTagged:        4,
		Duration:                 1250 * time.Millisecond,
	})
	assert.Equal(t,
		"discord/example: 3 messages scanned, 2 message metadata rewritten, 0 bodies rewritten, 4 attachments tagged (1s)\n",
		got,
	)
}

func TestRepairDerivedTargetsRejectsUnknownSourceType(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	_, err := st.GetOrCreateSource("gmail", "inbox@example.net")
	require.NoError(err)
	opts := DerivedOptions{SourceTypes: []string{"gmial"}}
	_, err = opts.targets(t.Context(), st)
	require.ErrorContains(err, `no source of type "gmial" to repair`)

	opts.SourceTypes = []string{"gmail"}
	targets, err := opts.targets(t.Context(), st)
	require.NoError(err)
	require.Len(targets, 1)
}

// The caller must not read a stopped repair as a finished one.
func TestRepairDerivedReportsInterruption(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("outlook", "repair@example.net")
	require.NoError(err)
	conv, err := st.EnsureConversation(t.Context(), src.ID, "old", "")
	require.NoError(err)
	id, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "old", MessageType: "email"})
	require.NoError(err)
	require.NoError(st.UpsertMessageRaw(id, []byte("Content-Type: text/plain\r\n\r\nRebuilt archive")))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	refreshed := false
	rt := Runtime{Store: st, Refresh: func(context.Context) error {
		refreshed = true
		return nil
	}}
	var out bytes.Buffer
	err = rt.RepairDerived(ctx, cancelingWriter{&out, cancel}, DerivedOptions{})
	require.ErrorIs(err, context.Canceled)
	require.Contains(out.String(), "Interrupted")
	require.True(refreshed, "finished work still reaches the cache")
}

// cancelingWriter stops the run at its first output.
type cancelingWriter struct {
	*bytes.Buffer

	cancel context.CancelFunc
}

func (w cancelingWriter) Write(p []byte) (int, error) {
	w.cancel()
	_, _ = w.Buffer.Write(p)
	return len(p), nil
}

func TestRepairDerivedSourceRebuildsEmail(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("outlook", "repair@example.net")
	require.NoError(err)
	var out bytes.Buffer
	require.NoError(repairDerivedSource(t.Context(), &out, st, src))
	assert.Empty(out.String())
	conv, err := st.EnsureConversation(t.Context(), src.ID, "old", "")
	require.NoError(err)
	id, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "old", MessageType: "email"})
	require.NoError(err)
	require.NoError(st.UpsertMessageRaw(id, []byte("Content-Type: text/plain\r\n\r\nRebuilt archive")))
	require.NoError(st.UpsertMessageBody(id, sql.NullString{String: "stale", Valid: true}, sql.NullString{}))
	require.NoError(repairDerivedSource(t.Context(), &out, st, src))
	body, err := st.GetMessageBodyText(t.Context(), id)
	require.NoError(err)
	assert.Equal("Rebuilt archive", body)
}

func TestRepairDerivedSourceReportsEmptyRaw(t *testing.T) {
	r, a := require.New(t), assert.New(t)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("gmail", "repair@example.net")
	r.NoError(err)
	conv, err := st.EnsureConversation(t.Context(), src.ID, "retained", "")
	r.NoError(err)
	id, err := st.UpsertMessage(&store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "retained", MessageType: "email"})
	r.NoError(err)
	r.NoError(st.UpsertMessageRaw(id, []byte{}))
	r.NoError(st.UpsertMessageBody(id, sql.NullString{String: "retained body", Valid: true}, sql.NullString{}))
	var out bytes.Buffer
	r.NoError(repairDerivedSource(t.Context(), &out, st, src))
	a.Contains(out.String(), "Couldn't read archived records: 1 left unchanged")
	a.Contains(out.String(), "0 bodies rewritten")
	body, err := st.GetMessageBodyText(t.Context(), id)
	r.NoError(err)
	a.Equal("retained body", body)
}

// The store owns what repair derives; this checks the command runs it and says so.
func TestRepairDerivedSourceReportsEmailLinkage(t *testing.T) {
	require := require.New(t)
	st := testutil.NewTestStore(t)
	src, err := st.GetOrCreateSource("imap", "repair@example.test")
	require.NoError(err)
	conv, err := st.EnsureConversation(t.Context(), src.ID, "thread", "Repair")
	require.NoError(err)
	_, err = st.PersistMessageContext(t.Context(), &store.MessagePersistData{Message: &store.Message{SourceID: src.ID, ConversationID: conv, SourceMessageID: "mail", MessageType: "email"}})
	require.NoError(err)
	var out bytes.Buffer
	require.NoError(repairDerivedSource(t.Context(), &out, st, src))
	assert.Contains(t, out.String(), "  imap/repair@example.test: Indexing 1 emails\n")
	assert.Contains(t, out.String(), "imap/repair@example.test: indexed 1 emails (1 incomplete)\n")
}
