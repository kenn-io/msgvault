package daemonclient

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"time"

	"github.com/cenkalti/backoff/v7"
	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"go.kenn.io/msgvault/internal/vector"
	apiclient "go.kenn.io/msgvault/pkg/client"
)

type apiErrorBody struct {
	Details jsontext.Value `json:"details,omitempty"`
	Error   string         `json:"error"`
	Message string         `json:"message"`
}

// APIError preserves the daemon's non-CLI HTTP status, stable machine code,
// and sanitized message. Error retains the historical client-facing text.
type APIError struct {
	RetryAfter time.Duration
	Details    jsontext.Value
	cli        bool
	Status     int
	Code       string
	Message    string
}

func (e *APIError) Error() string {
	if e.cli {
		return e.Message
	}
	return fmt.Sprintf("API error (%d): %s", e.Status, e.Message)
}

// APIErrorCode returns the daemon's stable machine-readable error code.
func (e *APIError) APIErrorCode() string {
	return e.Code
}

// SearchPhaseDiagnostics carries bounded, privacy-safe phase timings and
// cancellation provenance returned by daemon vector/similar search errors.
type SearchPhaseDiagnostics struct {
	Phase              string `json:"phase"`
	Accelerator        string `json:"accelerator,omitempty"`
	CancellationOrigin string `json:"cancellation_origin,omitempty"`
	TookMS             int64  `json:"took_ms"`
	QueryEmbeddingMS   int64  `json:"query_embedding_ms,omitzero"`
	SeedLookupMS       int64  `json:"seed_lookup_ms,omitzero"`
	RetrievalMS        int64  `json:"retrieval_ms,omitzero"`
	HydrationMS        int64  `json:"hydration_ms,omitzero"`
}

// DecodeSearchPhaseDiagnostics extracts privacy-safe search timing details
// from a daemon APIError, if present.
func DecodeSearchPhaseDiagnostics(err error) (SearchPhaseDiagnostics, bool) {
	apiErr, ok := errors.AsType[*APIError](err)
	if !ok || len(apiErr.Details) == 0 {
		return SearchPhaseDiagnostics{}, false
	}
	var diag SearchPhaseDiagnostics
	if json.Unmarshal(apiErr.Details, &diag) != nil || diag.Phase == "" {
		return SearchPhaseDiagnostics{}, false
	}
	return diag, true
}

// Unwrap maps only the daemon's documented vector-state codes to their domain
// sentinels. Unknown daemon codes remain ordinary private API failures.
func (e *APIError) Unwrap() error {
	switch e.Code {
	case "vector_not_enabled":
		return vector.ErrNotEnabled
	case "index_stale":
		return vector.ErrIndexStale
	case "index_building":
		return vector.ErrIndexBuilding
	case "embedding_timeout":
		return vector.ErrEmbeddingTimeout
	case "index_scope_mismatch":
		return vector.ErrIndexScopeMismatch
	default:
		return nil
	}
}

// CLIRunError marks a decoded daemon CLI refusal or stream error event.
type CLIRunError struct {
	code string
	err  error
}

func (e *CLIRunError) Error() string { return e.err.Error() }

func (e *CLIRunError) Unwrap() error { return e.err }

// APIErrorCode returns the daemon error code carried by a wrapped APIError or
// a recognized fixed error code streamed by an in-process daemon command.
func (e *CLIRunError) APIErrorCode() string {
	if e.code != "" {
		return e.code
	}
	if apiErr, ok := errors.AsType[*APIError](e.err); ok {
		return apiErr.Code
	}
	return ""
}

// recognizedStreamErrorCode extracts fixed machine codes emitted by in-process
// daemon CLI handlers (such as draft operations) while leaving arbitrary error
// prose unclassified.
func recognizedStreamErrorCode(raw string) string {
	switch raw {
	case "invalid_args", "from_ambiguous",
		"invalid_from", "invalid_source", "invalid_parent", "invalid_mailbox",
		"message_not_found", "draft_not_found", "source_not_found",
		"draft_disabled",
		"revision_mismatch", "draft_exists", "draft_conflict",
		"not_permitted", "permission_denied", "insufficient_scope":
		return raw
	default:
		return ""
	}
}

// operationInProgressCode is the daemon's error code for "the operation gate
// is held by other work"; clients wait and retry instead of failing.
const operationInProgressCode = "operation_in_progress"

// OperationInProgressError reports that the daemon turned a request away
// because another operation holds the gate. Message names the holder.
type OperationInProgressError struct {
	Message string
}

func (e *OperationInProgressError) Error() string {
	return "daemon busy: " + e.Message + "; retry later"
}

// APIErrorCode returns the daemon's stable machine-readable busy code.
func (e *OperationInProgressError) APIErrorCode() string {
	return operationInProgressCode
}

// OperationInProgressFromBody recognizes a busy response with a message naming the holder.
func OperationInProgressFromBody(body []byte) *OperationInProgressError {
	var apiErr apiErrorBody
	if json.Unmarshal(body, &apiErr) == nil &&
		apiErr.Error == operationInProgressCode && apiErr.Message != "" {
		return &OperationInProgressError{Message: apiErr.Message}
	}
	return nil
}

// HandleErrorResponse reads a non-CLI error response body and returns an
// error that includes the HTTP status.
func HandleErrorResponse(resp *http.Response) error {
	return handleRawErrorResponse(resp, handleErrorBody)
}

func handleRawErrorResponse(
	resp *http.Response,
	decodeErrorBody func(status int, body []byte) error,
) error {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return fmt.Errorf("API error (%d): could not read response body: %w", resp.StatusCode, err)
	}
	return decodeErrorBody(resp.StatusCode, body)
}

func handleErrorBody(status int, body []byte) error {
	if err := OperationInProgressFromBody(body); err != nil {
		return err
	}
	message, code, _ := apiErrorMessage(body)
	var decoded apiErrorBody
	_ = json.Unmarshal(body, &decoded)
	return &APIError{Status: status, Code: code, Message: message, Details: decoded.Details}
}

func handleCLIErrorBody(status int, body []byte) error {
	if err := OperationInProgressFromBody(body); err != nil {
		return err
	}
	message, code, decoded := apiErrorMessage(body)
	if decoded {
		var detail apiErrorBody
		_ = json.Unmarshal(body, &detail)
		return &APIError{Status: status, Code: code, Message: message, Details: detail.Details, cli: true}
	}

	return fmt.Errorf("API error (%d): %s", status, message)
}

func apiErrorMessage(body []byte) (message, code string, decoded bool) {
	var apiErr apiErrorBody
	if err := json.Unmarshal(body, &apiErr); err == nil && apiErr.Message != "" {
		return apiErr.Message, apiErr.Error, true
	}

	return string(body), "", false
}

func handleCLIRunErrorBody(status int, body []byte) error {
	err := handleCLIErrorBody(status, body)
	if _, busy := errors.AsType[*OperationInProgressError](err); busy {
		return err
	}
	if _, _, decoded := apiErrorMessage(body); decoded {
		return &CLIRunError{err: err}
	}
	return err
}

// APIResponseError maps generated non-CLI responses to daemonclient errors.
func APIResponseError(resp any, err error) error {
	return responseError(resp, err, []int{http.StatusOK}, handleErrorBody)
}

// CLIResponseError maps generated CLI responses to user-facing errors.
func CLIResponseError(resp any, err error) error {
	return responseError(resp, err, []int{http.StatusOK}, handleCLIErrorBody)
}

// CLIResponseWithStatuses keeps CLI error wording while allowing an endpoint
// to return an accepted asynchronous operation alongside ordinary results.
func CLIResponseWithStatuses[R any](
	c *Client, successStatuses []int,
	request func(*apiclient.Client) (R, error),
) (R, error) {
	return generatedResponse(c, request, func(resp any, err error) error {
		return responseError(resp, err, successStatuses, handleCLIErrorBody)
	})
}

// APIResponse executes a generated request and validates its response.
func APIResponse[R any](
	c *Client,
	request func(*apiclient.Client) (R, error),
) (R, error) {
	return generatedResponse(c, request, APIResponseError)
}

// APIResponseWithStatuses executes a generated request and validates it
// against an explicit set of success statuses instead of the default 200 OK.
func APIResponseWithStatuses[R any](
	c *Client,
	expectedStatuses []int,
	request func(*apiclient.Client) (R, error),
) (R, error) {
	return generatedResponse(c, request, func(resp any, err error) error {
		return responseError(resp, err, expectedStatuses, handleErrorBody)
	})
}

func apiResponseWithErrorDecoder[R any](
	c *Client,
	request func(*apiclient.Client) (R, error),
	decodeErrorBody func(status int, body []byte) error,
) (R, error) {
	return generatedResponse(c, request, func(resp any, err error) error {
		return responseError(resp, err, []int{http.StatusOK}, decodeErrorBody)
	})
}

// APIResponseWithNotFound executes a generated request and allows callers to
// translate 404 responses into domain-specific not-found errors.
func APIResponseWithNotFound[R any](
	c *Client,
	request func(*apiclient.Client) (R, error),
	notFound func(R) error,
) (R, error) {
	var zero R
	client, err := c.GeneratedClient()
	if err != nil {
		return zero, err
	}
	resp, err := request(client)
	if meta, ok := responseMetadata(resp); ok &&
		meta.Status == http.StatusNotFound && !contractDecodeError(err, false) {
		return zero, notFound(resp)
	}
	if err := APIResponseError(resp, err); err != nil {
		return zero, err
	}
	return resp, nil
}

// CLIResponse executes a generated CLI request and validates its response.
func CLIResponse[R any](
	c *Client,
	request func(*apiclient.Client) (R, error),
) (R, error) {
	return generatedResponse(c, request, CLIResponseError)
}

func generatedResponse[R any](
	c *Client,
	request func(*apiclient.Client) (R, error),
	checkResponse func(any, error) error,
) (R, error) {
	var zero R
	client, err := c.GeneratedClient()
	if err != nil {
		return zero, err
	}
	waiter := &operationBusyWaiter{c: c}
	ctx := c.requestContext()
	retryOpts := []backoff.RetryOption{
		backoff.WithBackOff(backoff.NewConstantBackOff(operationBusyRetryDelay)),
		backoff.WithNotify(waiter.notify),
	}
	switch {
	case c.busyWaitLimit < 0:
		retryOpts = append(retryOpts, backoff.WithMaxTries(1), backoff.WithMaxElapsedTime(0))
	case c.busyWaitLimit > 0:
		retryOpts = append(retryOpts, backoff.WithMaxTries(0), backoff.WithMaxElapsedTime(c.busyWaitLimit))
	default:
		retryOpts = append(retryOpts, backoff.WithMaxTries(0), backoff.WithMaxElapsedTime(operationBusyWaitLimit))
	}
	resp, err := backoff.Retry(ctx, func() (R, error) {
		resp, err := request(client)
		checkErr := checkResponse(resp, err)
		if checkErr == nil {
			return resp, nil
		}
		if err := ctx.Err(); err != nil {
			return zero, backoff.Permanent(err)
		}
		if _, busy := errors.AsType[*OperationInProgressError](checkErr); !busy {
			return zero, backoff.Permanent(checkErr)
		}
		return zero, checkErr
	}, retryOpts...)
	if err == nil {
		return resp, nil
	}
	if ctx.Err() != nil {
		return zero, ctx.Err()
	}
	return zero, backoff.AsRetryError(err).LastErr
}

func responseError(
	resp any,
	err error,
	expectedStatuses []int,
	decodeErrorBody func(status int, body []byte) error,
) error {
	if resp == nil {
		if err != nil {
			return err
		}
		return errors.New("generated response missing")
	}
	meta, ok := responseMetadata(resp)
	if !ok {
		if err != nil {
			return err
		}
		return fmt.Errorf("unexpected generated response type %T", resp)
	}
	expected := slices.Contains(expectedStatuses, meta.Status)
	if contractDecodeError(err, expected) {
		return fmt.Errorf("decode generated response: %w", err)
	}
	if !expected {
		return decodeErrorBody(meta.Status, meta.Body)
	}
	if err != nil {
		return fmt.Errorf("decode generated response: %w", err)
	}
	if meta.Status == http.StatusOK && meta.HasJSON200 && len(bytes.TrimSpace(meta.Body)) == 0 {
		return errors.New("decode generated response: empty 200 JSON response body")
	}
	if meta.Status == http.StatusOK && meta.MissingJSON200 {
		return errors.New("decode generated response: missing 200 JSON response body")
	}
	// The generated client turns an empty body into a zero value, which would
	// print as a created record with ID 0.
	if meta.Status == http.StatusCreated && meta.HasJSON201 && len(bytes.TrimSpace(meta.Body)) == 0 {
		return errors.New("decode generated response: empty 201 JSON response body")
	}
	return nil
}

type responseInfo struct {
	Status         int
	Body           []byte
	HasJSON200     bool
	MissingJSON200 bool
	HasJSON201     bool
}

func responseMetadata(resp any) (responseInfo, bool) {
	// oapi-codegen emits distinct response structs per operation, but each
	// WithResponse struct carries the same StatusCode, Body, and optional
	// JSON200 and JSON201 fields.
	v := reflect.ValueOf(resp)
	if v.Kind() == reflect.Pointer {
		if v.IsNil() {
			return responseInfo{}, false
		}
		v = v.Elem()
	}
	if v.Kind() != reflect.Struct {
		return responseInfo{}, false
	}
	status := v.FieldByName("StatusCode")
	body := v.FieldByName("Body")
	if !status.IsValid() || !body.IsValid() ||
		status.Kind() != reflect.Int || body.Kind() != reflect.Slice ||
		body.Type().Elem().Kind() != reflect.Uint8 {
		return responseInfo{}, false
	}
	info := responseInfo{
		Status: int(status.Int()),
		Body:   body.Bytes(),
	}
	info.HasJSON201 = v.FieldByName("JSON201").IsValid()
	json200 := v.FieldByName("JSON200")
	if !json200.IsValid() {
		return info, true
	}
	info.HasJSON200 = true
	switch json200.Kind() {
	case reflect.Pointer, reflect.Interface, reflect.Map, reflect.Slice:
		info.MissingJSON200 = json200.IsNil()
	default:
	}
	return info, true
}

// contractDecodeError reports whether a generated decode failure breaks the
// API contract. The generated client also decodes error bodies, so a proxy or
// router error page in plain text fails to decode. Only a success response or
// a body labelled as JSON is a contract failure; other error bodies go to the
// raw error decoders.
func contractDecodeError(err error, successStatus bool) bool {
	decodeErr, ok := errors.AsType[*runtime.ResponseDecodeError](err)
	if !ok {
		return false
	}
	if successStatus {
		return true
	}
	mediaType, _, parseErr := mime.ParseMediaType(decodeErr.ContentType)
	return parseErr == nil &&
		(mediaType == "application/json" || strings.HasSuffix(mediaType, "+json"))
}

// DecodeGeneratedSearchBody decodes a generated search response body into the
// concrete response type required by callers.
func DecodeGeneratedSearchBody[T any](operation string, body []byte) (T, error) {
	var out T
	if err := json.Unmarshal(body, &out); err != nil {
		return out, fmt.Errorf("decode %s response: %w", operation, err)
	}
	return out, nil
}
