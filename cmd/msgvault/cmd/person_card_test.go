package cmd

import (
	"bytes"
	"context"
	"encoding/json/v2"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/personcard"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

type stubPersonCardClient struct {
	result  personcard.PersonCardResult
	gotRef  string
	gotOpts personcard.Options
}

func (s *stubPersonCardClient) GetPersonCard(_ context.Context, ref string, opts personcard.Options) (personcard.PersonCardResult, error) {
	s.gotRef = ref
	s.gotOpts = opts
	return s.result, nil
}

func TestPersonCardCommandFormatsAndFlags(t *testing.T) {
	md := "# Alex Rivera\n"
	stub := &stubPersonCardClient{
		result: personcard.PersonCardResult{
			SchemaVersion: 1,
			Status:        "ok",
			Ref:           "person:42",
			Format:        personcard.FormatMarkdown,
			Content:       &md,
		},
	}
	deps := personCardCommandDeps{
		open: func(context.Context) (personCardCommandClient, func(), error) {
			return stub, func() {}, nil
		},
	}

	// Default format is markdown and prints Content verbatim; truncated cards warn on stderr.
	stub.result.Truncated = true
	stub.result.Omitted = personcard.Omitted{Brief: true, Items: 2}
	var out, errBuf bytes.Buffer
	cmd := newPersonCardCommand(deps)
	cmd.SetOut(&out)
	cmd.SetErr(&errBuf)
	cmd.SetArgs([]string{"person:42", "--as-of", "2026-06-15T12:00:00Z", "--max-items", "5", "--max-bytes", "8192"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, md, out.String())
	assert.Contains(t, errBuf.String(), "brief, 2 follow-up(s)")
	assert.Contains(t, errBuf.String(), "--max-bytes=8192")
	assert.Equal(t, "person:42", stub.gotRef)
	assert.Equal(t, personcard.FormatMarkdown, stub.gotOpts.Format)
	assert.Equal(t, 5, stub.gotOpts.MaxItems)
	assert.Equal(t, 8192, stub.gotOpts.MaxBytes)
	assert.Equal(t, time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC), stub.gotOpts.AsOf)

	// --json overrides --format=markdown and prints the JSON envelope.
	stub.result.Format = personcard.FormatJSON
	stub.result.Content = nil
	out.Reset()
	cmd = newPersonCardCommand(deps)
	cmd.SetOut(&out)
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"email:alex@example.com", "--format", "markdown", "--json"})
	require.NoError(t, cmd.Execute())
	assert.Equal(t, personcard.FormatJSON, stub.gotOpts.Format)
	var decoded personcard.PersonCardResult
	require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
	assert.Equal(t, "ok", decoded.Status)

	// Invalid --as-of timestamp fails before calling daemon.
	cmd = newPersonCardCommand(deps)
	cmd.SetOut(&bytes.Buffer{})
	cmd.SetErr(&bytes.Buffer{})
	cmd.SetArgs([]string{"person:42", "--as-of", "not-a-timestamp"})
	require.Error(t, cmd.Execute())
}

func TestServePersonCardThroughStoreAPIAdapter(t *testing.T) {
	ctx := t.Context()
	st := testutil.NewTestStore(t)
	srv := api.NewServerWithOptions(api.ServerOptions{
		Config: &config.Config{},
		Store:  &storeAPIAdapter{store: st},
		Logger: slog.New(slog.DiscardHandler),
	})
	t.Cleanup(func() { require.NoError(t, srv.Shutdown(context.WithoutCancel(ctx))) })

	partID, err := st.EnsureParticipantContext(ctx, "taylor@example.com", "Taylor Chen", "example.com")
	require.NoError(t, err)
	person, _, err := st.CreatePersonFromParticipantContext(ctx, partID)
	require.NoError(t, err)
	_, err = st.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
		AddressKind:   store.ContactAddressEmail,
		OriginalValue: "taylor@example.com",
		Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	_, err = st.AddPersonCategoryContext(ctx, person.ID, store.PersonCategoryInput{
		OriginalValue: "Engineering",
		Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)

	src, err := st.GetOrCreateSourceContext(ctx, "granola", "owner@example.com")
	require.NoError(t, err)
	convID, err := st.EnsureConversation(ctx, src.ID, "conv-adapter-meet", "Adapter Sync")
	require.NoError(t, err)
	meetAt := time.Now().UTC().Add(-24 * time.Hour).Truncate(time.Second)
	_, err = st.DB().ExecContext(ctx, st.Rebind(`
		INSERT INTO messages (source_id, conversation_id, source_message_id, message_type, sender_id, subject, sent_at)
		VALUES (?, ?, 'meet-adapter-1', 'meeting_transcript', ?, 'Adapter Sync', ?)`),
		src.ID, convID, partID, meetAt)
	require.NoError(t, err)

	for _, path := range []string{
		fmt.Sprintf("/api/v1/people/person:%d/card", person.ID),
		fmt.Sprintf("/api/v1/people/participant:%d/card", partID),
		"/api/v1/people/email:taylor@example.com/card",
	} {
		req := httptest.NewRequestWithContext(ctx, http.MethodGet, path, nil)
		rec := httptest.NewRecorder()
		srv.Router().ServeHTTP(rec, req)
		require.Equal(t, http.StatusOK, rec.Code, "path=%s body=%s", path, rec.Body.String())

		var res personcard.PersonCardResult
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &res))
		assert.Equal(t, "ok", res.Status)
		require.NotNil(t, res.Card)
		assert.Equal(t, person.ID, res.Card.Person.PersonID)
		assert.Equal(t, []string{"taylor@example.com"}, res.Card.Person.Emails)
		assert.Equal(t, []string{"Engineering"}, res.Card.Person.UntrustedText.Categories)
		assert.Equal(t, 1, res.Card.Meetings.Count)
		assert.NotContains(t, res.Gaps, "meetings_unavailable")
	}
}
