package cmd

import (
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/api/mediasearch"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/docbank"
	"go.kenn.io/msgvault/internal/store/docbank/ledger"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

type documentScheduler struct {
	api.SyncScheduler
}

func (s *documentScheduler) IsJobScheduled(name string) bool {
	return name == api.DocbankAttachmentMirrorJob
}

func (s *documentScheduler) JobStatus() []api.JobStatus {
	return []api.JobStatus{{Name: api.DocbankAttachmentMirrorJob, LastError: "secret diagnostic /private/path"}}
}

func TestMCPDocumentMirrorStatusProjection(t *testing.T) {
	requirements := require.New(t)
	f := storetest.NewOn(t, lendTestArchive(t))
	cfg := config.NewDefaultConfig()
	cfg.Data.DataDir = t.TempDir()
	cfg.Integrations.Docbank.Enabled = true
	cfg.Integrations.Docbank.AttachmentUploadConsent = true
	cfg.Integrations.Docbank.DocumentProfile = "documents"
	hash := strings.Repeat("a", 64)
	requirements.NoError(f.Store.UpsertAttachmentRecord(t.Context(), f.CreateMessage("mirror"), store.AttachmentWrite{ContentHash: hash, Size: 20, StoragePath: "aa/" + hash, State: "stored"}))
	requirements.NoError(docbank.New(f.Store).RecordDocbankAttachment(t.Context(), "destination", docbank.DocbankAttachmentDelivery{ContentHash: hash}, ledger.DocbankAttachmentRef{}, "source_unavailable"))

	server := api.NewServerWithOptions(api.ServerOptions{
		Config:             cfg,
		Store:              f.Store,
		Scheduler:          &documentScheduler{},
		Logger:             slog.New(slog.DiscardHandler),
		DocbankAttachments: &mediasearch.DocbankAttachmentReader{Store: docbank.New(f.Store), Destination: "destination", Folder: "/private/path"},
	})
	backend := sourceOperationFixture(t, server)
	session := loopOperationMCPSession(t, backend, nil, nil)
	call := func(t *testing.T) *sdkmcp.CallToolResult {
		t.Helper()
		result, err := session.CallTool(t.Context(), &sdkmcp.CallToolParams{Name: "get_docbank_attachment_status", Arguments: map[string]any{}})
		require.NoError(t, err)
		return result
	}

	t.Run("omits paths, errors, and unbounded labels", func(t *testing.T) {
		requirements, assertions := require.New(t), assert.New(t)
		status := loopToolOutput[map[string]any](t, call(t))
		assertions.Equal("running", status["state"])
		assertions.Equal(true, status["upload_consent"])
		assertions.NotContains(status, "folder")
		assertions.NotContains(status, "last_error")
		counts, ok := status["counts"].(map[string]any)
		requirements.True(ok)
		assertions.InDelta(1, counts["failed"], 0)
		assertions.NotContains(counts, "reasons")
		processing, ok := status["processing"].(map[string]any)
		requirements.True(ok)
		assertions.NotContains(processing, "outcomes")
	})

	t.Run("reports consent_off without counts", func(t *testing.T) {
		assertions := assert.New(t)
		cfg.Integrations.Docbank.AttachmentUploadConsent = false
		t.Cleanup(func() { cfg.Integrations.Docbank.AttachmentUploadConsent = true })
		off := loopToolOutput[map[string]any](t, call(t))
		assertions.Equal("consent_off", off["state"])
		assertions.Equal(false, off["upload_consent"])
		assertions.NotContains(off, "counts")
		assertions.NotContains(off, "processing")
	})

	t.Run("totals other processing outcomes and rejects unknown states", func(t *testing.T) {
		requirements, assertions := require.New(t), assert.New(t)
		var statusBody atomic.Value
		statusBody.Store(`{"state":"running","upload_consent":true,"folder":"/private","processing":{"waiting":1,"requested":2,"extracted":3,"outcomes":{"operator_required":4,"other_reason":5}}}`)
		future := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			body, ok := statusBody.Load().(string)
			if !ok {
				http.Error(w, "invalid fixture", http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(body))
		}))
		t.Cleanup(future.Close)

		client, err := daemonclient.New(daemonclient.Config{URL: future.URL, AllowInsecure: true})
		requirements.NoError(err)
		newer := &daemonMCPOperations{client: client, supported: []string{"get_docbank_attachment_status"}}

		result, err := newer.ExecuteOperation(t.Context(), "get_docbank_attachment_status", nil)
		requirements.NoError(err)
		projected := operationOutput[mcpserver.DocumentMirrorStatus](t, result)
		requirements.NotNil(projected.Processing)
		assertions.Equal(mcpserver.DocumentProcessingCounts{Waiting: 1, Requested: 2, Extracted: 3, Other: 9}, *projected.Processing)

		statusBody.Store(`{"state":"future_state","upload_consent":true,"folder":"/private"}`)
		result, err = newer.ExecuteOperation(t.Context(), "get_docbank_attachment_status", nil)
		requirements.NoError(err)
		assertLoopRefusal(t, result, "invalid_operation_response", false)
	})
}

func TestMCPDocumentCapabilitiesFollowRoutes(t *testing.T) {
	assertions := assert.New(t)
	capabilities := &apiprotocol.MCPCapabilities{
		Routes: []apiprotocol.MCPRouteDescriptor{{
			OperationID: "getDocbankAttachmentStatus",
			Method:      http.MethodGet,
			Path:        "/api/v1/integrations/docbank/attachments",
		}},
	}
	assertions.Equal([]string{"get_docbank_attachment_status"}, newDaemonMCPOperations(nil, capabilities).capabilities())
	capabilities.Routes[0].Method = http.MethodDelete
	assertions.Empty(newDaemonMCPOperations(nil, capabilities).capabilities())
}
