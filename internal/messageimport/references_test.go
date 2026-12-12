package messageimport

import (
	"context"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/sourcescope"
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
		{{RFCMessageID: "<broken"}}, {{RFCMessageID: "a b"}},
		{{RFCMessageID: "<>"}}, {{RFCMessageID: strings.Repeat("a", 513)}},
		make([]MessageReference, 65),
	} {
		_, err := normalizeReferences(refs)
		require.ErrorIs(t, err, ErrValidation)
	}
}
