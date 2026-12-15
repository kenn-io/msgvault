package messageimport

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestImportReferences(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, Hooks{})
	engine := query.NewEngine(st.DB(), st.IsPostgreSQL())
	req, err := DecodeRequest(strings.NewReader(validRequestJSON), MaxRequestBytes)
	require.NoError(t, err)
	save := func(key string, refs ...MessageReference) Result {
		t.Helper()
		req.Message.ExternalID, req.Message.Related = key, refs
		result, err := importer.Import(ctx, req)
		require.NoError(t, err)
		return result
	}
	check := func(ctx context.Context, id int64, want ...int64) {
		t.Helper()
		m, err := st.GetMessageContext(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, want, m.LinkedMessageIDs)
		detail, err := engine.GetMessage(ctx, id)
		require.NoError(t, err)
		assert.Equal(t, want, detail.LinkedMessageIDs)
	}
	bare := MessageReference{RFCMessageID: "order@example.test"}
	bracketed := MessageReference{RFCMessageID: "<order@example.test>"}
	dispatch := MessageReference{SourceIdentifier: req.Source.Identifier, ExternalID: "dispatch"}
	first := save("box-a", bare, bracketed, dispatch)
	second := save("box-b", bare)
	check(ctx, first.MessageID)
	notice := save("dispatch", dispatch) // self links never appear
	check(ctx, notice.MessageID, first.MessageID)
	mail := func(address, header string) (int64, int64) {
		t.Helper()
		src, id, err := testutil.CreateIndexedSourceMessage(ctx, st, address, "mail", "Order", "Confirmation")
		require.NoError(t, err)
		_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE messages SET rfc822_message_id = ? WHERE id = ?"), header, id)
		require.NoError(t, err)
		return src.ID, id
	}
	source, original := mail("a@example.test", bare.RFCMessageID)
	_, duplicate := mail("b@example.test", bracketed.RFCMessageID)
	check(ctx, first.MessageID, notice.MessageID, original, duplicate)
	check(ctx, original, first.MessageID, second.MessageID)
	check(ctx, duplicate, first.MessageID, second.MessageID)
	_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE messages SET deleted_from_source_at = CURRENT_TIMESTAMP WHERE id IN (?, ?)"), first.MessageID, original)
	require.NoError(t, err)
	window := []store.APIMessage{{ID: first.MessageID}, {ID: original}}
	require.NoError(t, store.PopulateRelatedMessagesContext(ctx, st.DB(), st.Rebind, func(s string) string { return "LOWER(" + s + ")" }, "", window))
	assert.Contains(t, window[0].LinkedMessageIDs, original)
	assert.Contains(t, window[1].LinkedMessageIDs, first.MessageID)
	_, err = st.DB().ExecContext(ctx, st.Rebind("UPDATE messages SET deleted_from_source_at = NULL WHERE id IN (?, ?)"), first.MessageID, original)
	require.NoError(t, err)
	restricted := sourcescope.WithSourceIDs(ctx, []int64{first.SourceID, source})
	check(restricted, second.MessageID, original)
	check(sourcescope.WithSourceIDs(ctx, []int64{source}), original)
	check(sourcescope.WithIncomingSenders(restricted, map[int64][]string{
		first.SourceID: nil, source: {"other@example.test"},
	}), first.MessageID, notice.MessageID)
	assert.Equal(t, first.MessageID, save("box-a", bracketed, dispatch).MessageID)
	check(ctx, original, first.MessageID, second.MessageID)
	assert.Equal(t, first.MessageID, save("box-a").MessageID)
	check(ctx, original, second.MessageID)
	check(ctx, notice.MessageID)
	check(ctx, first.MessageID)
}

func TestImportReferenceValidation(t *testing.T) {
	for _, refs := range [][]MessageReference{
		{{}}, {{SourceIdentifier: "source"}}, {{ExternalID: "key"}},
		{{RFCMessageID: "abc", SourceIdentifier: "source"}},
		{{SourceIdentifier: strings.Repeat("a", 129), ExternalID: "id"}},
		{{RFCMessageID: "<broken"}}, {{RFCMessageID: "a\x00b"}}, {{RFCMessageID: "id\n"}},
		{{RFCMessageID: "<>"}}, {{RFCMessageID: strings.Repeat("a", 513)}},
	} {
		_, err := normalizeReferences(refs)
		require.ErrorIs(t, err, ErrValidation)
	}
}

func TestImportManyReferences(t *testing.T) {
	req, err := DecodeRequest(strings.NewReader(validRequestJSON), MaxRequestBytes)
	require.NoError(t, err)
	for i := range 65 {
		req.Message.Related = append(req.Message.Related, MessageReference{SourceIdentifier: "shop", ExternalID: fmt.Sprintf("item-%d", i)})
	}
	st := testutil.NewTestStore(t)
	result, err := NewImporter(st, Hooks{}).Import(t.Context(), req)
	require.NoError(t, err)
	var count int
	err = st.DB().QueryRowContext(t.Context(), st.Rebind("SELECT COUNT(*) FROM import_message_links WHERE message_id = ?"), result.MessageID).Scan(&count)
	require.NoError(t, err)
	assert.Equal(t, 65, count)
}

func TestImportReferenceToMergedSource(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, Hooks{})
	req, err := DecodeRequest(strings.NewReader(validRequestJSON), MaxRequestBytes)
	require.NoError(t, err)
	req.Source.Identifier = "first-example"
	req.Message.ExternalID = "original"
	target, err := importer.Import(ctx, req)
	require.NoError(t, err)
	req.Source.Identifier = "linker"
	req.Message.ExternalID = "link"
	req.Message.Related = []MessageReference{{SourceIdentifier: "first-example", ExternalID: "original"}}
	link, err := importer.Import(ctx, req)
	require.NoError(t, err)
	second, err := st.GetOrCreateSource(SourceType, "second-example")
	require.NoError(t, err)
	third, err := st.GetOrCreateSource(SourceType, "third-example")
	require.NoError(t, err)
	for _, pair := range [][2]int64{{target.SourceID, second.ID}, {second.ID, third.ID}} {
		_, err = st.MergeSourcesContext(ctx, store.MergeSourcesRequest{FromSourceID: pair[0], IntoSourceID: pair[1]})
		require.NoError(t, err)
	}
	for _, pair := range [][2]int64{{link.MessageID, target.MessageID}, {target.MessageID, link.MessageID}} {
		message, err := st.GetMessageContext(ctx, pair[0])
		require.NoError(t, err)
		assert.Equal(t, []int64{pair[1]}, message.LinkedMessageIDs)
	}
}

func TestImportReferenceSourceTypeCollisions(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	importer := NewImporter(st, Hooks{})
	req, err := DecodeRequest(strings.NewReader(validRequestJSON), MaxRequestBytes)
	require.NoError(t, err)
	req.Source.Identifier = "shared"
	req.Message.ExternalID = "same"
	imported, err := importer.Import(ctx, req)
	require.NoError(t, err)
	source, err := st.GetOrCreateSource("beeper", "shared")
	require.NoError(t, err)
	conversation, err := st.EnsureConversation(ctx, source.ID, "room", "Chat")
	require.NoError(t, err)
	chat, err := st.UpsertMessage(&store.Message{SourceID: source.ID, ConversationID: conversation, SourceMessageID: "same", MessageType: "beeper"})
	require.NoError(t, err)
	req.Message.ExternalID = "link"
	req.Message.Related = []MessageReference{{SourceIdentifier: "shared", ExternalID: "same"}}
	link, err := importer.Import(ctx, req)
	require.NoError(t, err)
	for _, tc := range []struct {
		id   int64
		want []int64
	}{
		{imported.MessageID, []int64{link.MessageID}},
		{chat, nil},
		{link.MessageID, []int64{imported.MessageID}},
	} {
		message, err := st.GetMessageContext(ctx, tc.id)
		require.NoError(t, err)
		assert.Equal(t, tc.want, message.LinkedMessageIDs)
	}
}

func TestImportReferenceRejectsSourceType(t *testing.T) {
	body := strings.Replace(validRequestJSON, `"metadata":`, `"related":[{"source_type":"beeper","source_identifier":"shared","external_id":"same"}],"metadata":`, 1)
	_, err := DecodeRequest(strings.NewReader(body), MaxRequestBytes)
	require.ErrorIs(t, err, ErrMalformedRequest)
}
