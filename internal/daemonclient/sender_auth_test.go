package daemonclient

import (
	"context"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/senderauth"
	"go.kenn.io/msgvault/internal/senderclass"
)

func TestRemoteMessageReadsKeepSenderAuth(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		read       func(context.Context, *Client) (*query.MessageDetail, error)
	}{
		{"detail", "/api/v1/messages/42", func(ctx context.Context, c *Client) (*query.MessageDetail, error) {
			return NewEngineAdapter(c).GetMessage(ctx, 42)
		}},
		{"CLI", "/api/v1/cli/message", func(ctx context.Context, c *Client) (*query.MessageDetail, error) { return c.GetCLIMessage(ctx, "42") }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client := newGeneratedClientAdapterStore(t, func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, tc.path, r.URL.Path)
				from := any("sender@example.test")
				if tc.name == "CLI" {
					from = []any{map[string]any{"email": "sender@example.test"}}
				}
				writeJSONResponse(t, w, map[string]any{"id": 42, "sent_at": "2026-11-03T12:00:00Z", "from": from, "sender_auth": map[string]any{"verified": true, "domain": "example.test", "authserv_id": "mx.google.com", "spf": "pass", "dkim": "policy", "dmarc": "pass"},
					"sender_class": "verified", "sender_class_basis": "dmarc_pass", "sender_relationship": "none"})
			})
			got, err := tc.read(t.Context(), client)
			require.NoError(t, err)
			require.NotNil(t, got)
			assert.Equal(t, &senderauth.Verdict{Verified: true, Domain: "example.test", AuthservID: "mx.google.com", SPF: "pass", DKIM: "policy", DMARC: "pass"}, got.SenderAuth)
			assert.Equal(t, senderclass.Readout{SenderClass: senderclass.Verified, SenderClassBasis: senderclass.DMARCPass, SenderRelationship: senderclass.RelationshipNone}, got.Readout)
		})
	}
}

func TestRemoteSenderRows(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		row := map[string]any{"id": 42, "sent_at": "2026-11-03T12:00:00Z"}
		var auth *senderauth.Verdict
		var readout senderclass.Readout
		if !legacy {
			auth = &senderauth.Verdict{Verified: true, DMARC: "pass"}
			readout = senderclass.ReadoutFor(false, senderclass.AuthPass, senderclass.RelationshipContact)
			row["sender_auth"] = auth
			row["sender_class"] = readout.SenderClass
			row["sender_class_basis"] = readout.SenderClassBasis
			row["sender_relationship"] = readout.SenderRelationship
		}
		c := newGeneratedClientAdapterStore(t, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/health" {
				writeJSONResponse(t, w, map[string]any{"status": "ok", "api_schema_version": "5.118.0"})
				return
			}
			if r.URL.Path == "/api/v1/messages/42" {
				writeJSONResponse(t, w, row)
				return
			}
			writeJSONResponse(t, w, map[string]any{"messages": []any{row}, "results": []any{row}})
		})
		e := NewEngineAdapter(c)
		check := func(rows []query.MessageSummary, err error) {
			t.Helper()
			require.NoError(t, err)
			require.Len(t, rows, 1)
			assert.Equal(t, auth, rows[0].SenderAuth)
			assert.Equal(t, readout, rows[0].Readout)
		}
		check(e.ListMessages(t.Context(), query.MessageFilter{}))
		check(e.SearchFast(t.Context(), search.Parse("glacier"), query.MessageFilter{}, 10, 0))
		check(e.GetMessageSummariesByIDs(t.Context(), []int64{42}))
		cli, err := c.GetCLISearch(t.Context(), CLISearchRequest{Query: "glacier"})
		require.NoError(t, err)
		check(cli.Results, nil)
		hybrid, err := c.GetCLIHybridSearch(t.Context(), CLIHybridSearchRequest{Query: "glacier", Mode: "hybrid"})
		require.NoError(t, err)
		require.Len(t, hybrid.Results, 1)
		check([]query.MessageSummary{hybrid.Results[0].Message}, nil)
		page, err := e.ListThread(t.Context(), query.ThreadQuery{MessageRef: query.MessageRef{ID: 42}})
		require.NoError(t, err)
		require.Len(t, page.Messages, 1)
		assert.Equal(t, auth, page.Messages[0].SenderAuth)
		assert.Equal(t, readout, page.Messages[0].Readout)
	}
}
