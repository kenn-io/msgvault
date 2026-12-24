// Package contract defines MCP tool requests, results and user confirmation.
package contract

import (
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
)

type Request struct {
	Arguments                     map[string]any
	Session                       *sdkmcp.ServerSession
	InputResponses                sdkmcp.InputResponseMap
	ToolName                      string
	RequestState                  string
	Confirmations                 *confirmationChallenges
	ConfirmationSessionKey        string
	RequireConfirmationSessionKey bool
}

func (r Request) GetArguments() map[string]any {
	return r.Arguments
}

type EmbeddedResource struct {
	URI      string
	MIMEType string
	Blob     string
}

type Result struct {
	Text              string
	StructuredContent jsontext.Value
	EmbeddedResource  *EmbeddedResource
	InputRequests     sdkmcp.InputRequestMap
	RequestState      string
	IsError           bool
}

type InternalError struct {
	Operation string
	Cause     error
}

func (e *InternalError) Error() string {
	return fmt.Sprintf("%s: %v", e.Operation, e.Cause)
}

func (e *InternalError) Unwrap() error {
	return e.Cause
}

func NewInternalError(operation string, err error) error {
	if _, ok := errors.AsType[*InternalError](err); ok {
		return err
	}
	return &InternalError{Operation: operation, Cause: err}
}

func JSONResult(v any) (*Result, error) {
	data, err := json.Marshal(v, json.Deterministic(true))
	if err != nil {
		return nil, &InternalError{
			Operation: "marshal tool result",
			Cause:     err,
		}
	}

	raw := jsontext.Value(data)
	return &Result{
		Text:              string(raw),
		StructuredContent: raw,
	}, nil
}

func ErrorResult(text string) *Result {
	return &Result{
		Text:    text,
		IsError: true,
	}
}
