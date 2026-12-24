package mcp

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mcp/contract"
	"go.kenn.io/msgvault/internal/mcp/messages"
	"go.kenn.io/msgvault/internal/personcard"
	"go.kenn.io/msgvault/internal/query/querytest"
)

type recordingPersonCardsBackend struct {
	gotRef  string
	gotOpts personcard.Options
	result  personcard.PersonCardResult
	err     error
}

func (b *recordingPersonCardsBackend) GetPersonCard(_ context.Context, ref string, opts personcard.Options) (personcard.PersonCardResult, error) {
	b.gotRef = ref
	b.gotOpts = opts
	return b.result, b.err
}

func TestGetPersonCardMCPToolOwnerOnlyAndArgs(t *testing.T) {
	now := time.Date(2026, 6, 15, 12, 0, 0, 0, time.UTC)
	md := "# Alex Rivera\n"
	backend := &recordingPersonCardsBackend{
		result: personcard.PersonCardResult{
			SchemaVersion: 1,
			Status:        "ok",
			Ref:           "person:42",
			AsOf:          now,
			CollectedAt:   now,
			Format:        personcard.FormatMarkdown,
			Content:       &md,
			ContentBytes:  len(md),
			Gaps:          []string{},
			Candidates:    []personcard.Candidate{},
		},
	}

	// Owner session exposes get_person_card and forwards options cleanly.
	ownerOpts := ServeOptions{Engine: &querytest.MockEngine{}, PersonCardsBackend: backend}
	assert.Contains(t, toolsByName(t, rawListTools(t, ownerOpts, false)), ToolGetPersonCard)

	response := rawModernCall(t, ownerOpts, HTTPOptions{}, "tools/call", map[string]any{
		"name": ToolGetPersonCard,
		"arguments": map[string]any{
			"ref":       "person:42",
			"format":    "markdown",
			"max_items": 5,
			"max_bytes": 4096,
			"as_of":     "2026-06-15T12:00:00Z",
		},
	})
	require.NotEqual(t, true, response.Result["isError"], "unexpected tool error: %#v", response.Result)
	assert.Equal(t, "person:42", backend.gotRef)
	assert.Equal(t, personcard.FormatMarkdown, backend.gotOpts.Format)
	assert.Equal(t, 5, backend.gotOpts.MaxItems)
	assert.Equal(t, 4096, backend.gotOpts.MaxBytes)
	assert.Equal(t, now, backend.gotOpts.AsOf)

	// Delegated sessions never expose get_person_card even if a backend is supplied.
	delegatedOpts := ServeOptions{Engine: &querytest.MockEngine{}, PersonCardsBackend: backend, DelegatedOnly: true}
	assert.NotContains(t, toolsByName(t, rawListTools(t, delegatedOpts, false)), ToolGetPersonCard)

	// Direct handler call under delegatedOnly rejects fail-closed.
	h := &handlers{
		Handlers:    messages.Handlers{DelegatedOnly: true},
		personCards: backend,
	}
	denied, err := h.getPersonCard(t.Context(), contract.Request{Arguments: map[string]any{"ref": "person:42"}})
	require.NoError(t, err)
	assert.True(t, denied.IsError)
}
