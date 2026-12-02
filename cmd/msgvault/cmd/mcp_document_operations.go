package cmd

import (
	"context"
	"net/http"

	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/pkg/client/generated"
)

func documentMCPCapabilities(hasRoute mcpRouteCheck) []string {
	if hasRoute("getDocbankAttachmentStatus", http.MethodGet, "/api/v1/integrations/docbank/attachments") {
		return []string{"get_docbank_attachment_status"}
	}
	return nil
}

func (b *daemonMCPOperations) executeDocumentOperation(ctx context.Context, name string, _ map[string]any) (*mcpserver.OperationResult, bool, error) {
	if name != "get_docbank_attachment_status" {
		return nil, false, nil
	}
	result, err := readMCPOperationJSON[generated.DocbankAttachmentStatus](ctx, b.client, http.MethodGet, "/api/v1/integrations/docbank/attachments", nil, http.StatusOK)
	if err != nil || result.IsError {
		return result, true, err
	}
	status, ok := result.Output.(generated.DocbankAttachmentStatus)
	if !ok {
		return operationFailure("invalid_operation_response", false), true, nil
	}
	if err := status.State.Validate(); err != nil {
		return operationFailure("invalid_operation_response", false), true, nil //nolint:nilerr // Invalid states become a fixed structured tool refusal.
	}
	safe := mcpserver.DocumentMirrorStatus{State: string(status.State), UploadConsent: status.UploadConsent}
	if c := status.Counts; c != nil {
		safe.Counts = &mcpserver.DocumentMirrorCounts{Sending: c.Sending, Delivered: c.Delivered, Remaining: c.Remaining, Failed: c.Failed}
	}
	if p := status.Processing; p != nil {
		safe.Processing = &mcpserver.DocumentProcessingCounts{Waiting: p.Waiting, Requested: p.Requested, Extracted: p.Extracted}
		for _, count := range p.Outcomes {
			safe.Processing.Other += count
		}
	}
	result.Output = safe
	return result, true, nil
}
