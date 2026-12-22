// Package client exposes the generated msgvault HTTP API client.
package client

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"mime"
	"net/http"
	"strconv"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/contentverify"
	"go.kenn.io/msgvault/pkg/client/generated"
)

// Client is a typed msgvault API client generated from the checked-in OpenAPI
// contract.
type Client struct {
	*generated.Client

	apiClient runtime.APIClient
}

// RequestEditorFn mutates generated requests before they are sent.
type RequestEditorFn = runtime.RequestEditorFn

// New creates a typed client using the default generated HTTP transport.
func New(baseURL string, opts ...runtime.APIClientOption) (*Client, error) {
	opts = append([]runtime.APIClientOption{runtime.WithHTTPClient(httpClientDoer{client: http.DefaultClient})}, opts...)
	apiClient, err := runtime.NewAPIClient(baseURL, opts...)
	if err != nil {
		return nil, fmt.Errorf("create API client: %w", err)
	}
	return NewWithAPIClient(apiClient), nil
}

// NewWithAPIClient wraps a caller-provided generated runtime API client.
func NewWithAPIClient(apiClient runtime.APIClient) *Client {
	wrapped := &floatNormalizingAPIClient{inner: apiClient}
	return &Client{
		Client:    generated.NewClient(wrapped),
		apiClient: wrapped,
	}
}

// ListChangedMessages verifies support for start=now before an older server
// can silently return the first page of archive history.
func (c *Client) ListChangedMessages(
	ctx context.Context, options *generated.ListChangedMessagesRequestOptions, reqEditors ...RequestEditorFn,
) (*generated.ListChangedMessagesResponse, error) {
	if err := c.checkChangesStart(ctx, options, reqEditors...); err != nil {
		return nil, err
	}
	return c.Client.ListChangedMessages(ctx, options, reqEditors...)
}

// ListChangedMessagesWithResponse preserves the change feed HTTP response.
func (c *Client) ListChangedMessagesWithResponse(
	ctx context.Context, options *generated.ListChangedMessagesRequestOptions, reqEditors ...RequestEditorFn,
) (*generated.ListChangedMessagesResp, error) {
	if err := c.checkChangesStart(ctx, options, reqEditors...); err != nil {
		return nil, err
	}
	return c.Client.ListChangedMessagesWithResponse(ctx, options, reqEditors...)
}

func (c *Client) checkChangesStart(
	ctx context.Context, options *generated.ListChangedMessagesRequestOptions, reqEditors ...RequestEditorFn,
) error {
	if options == nil || options.Query == nil || options.Query.Start == nil || *options.Query.Start != generated.ListChangedMessagesQueryStartNow {
		return nil
	}
	health, err := c.GetHealth(ctx, reqEditors...)
	if err != nil {
		return fmt.Errorf("check API version for start=now: %w", err)
	}
	if health == nil || health.APISchemaVersion == nil || !apiprotocol.SupportsChangesStartNow(*health.APISchemaVersion) {
		return fmt.Errorf("start=now requires API schema %s or a newer version of the same major", apiprotocol.ChangesStartNowMinVersion)
	}
	return nil
}

// GetAttachmentContent downloads and verifies content against the requested
// SHA-256 path identity before returning it to the caller.
func (c *Client) GetAttachmentContent(
	ctx context.Context,
	options *generated.GetAttachmentContentRequestOptions,
	reqEditors ...runtime.RequestEditorFn,
) (*generated.GetAttachmentContentResponse, error) {
	response, err := c.Client.GetAttachmentContent(ctx, options, reqEditors...)
	if err != nil || response == nil {
		return response, err
	}
	expected, err := attachmentContentHash(options)
	if err != nil {
		return nil, err
	}
	if err := contentverify.VerifyBytes(*response, expected); err != nil {
		return nil, fmt.Errorf("verify downloaded attachment %s: %w", expected, err)
	}
	return response, nil
}

// GetAttachmentContentWithResponse is the response-preserving variant of
// GetAttachmentContent. Successful binary bodies are still hash-verified.
func (c *Client) GetAttachmentContentWithResponse(
	ctx context.Context,
	options *generated.GetAttachmentContentRequestOptions,
	reqEditors ...runtime.RequestEditorFn,
) (*generated.GetAttachmentContentResp, error) {
	response, err := c.Client.GetAttachmentContentWithResponse(ctx, options, reqEditors...)
	if err != nil || response == nil || response.StatusCode != http.StatusOK {
		return response, err
	}
	expected, err := attachmentContentHash(options)
	if err != nil {
		return response, err
	}
	if err := contentverify.VerifyBytes(response.Body, expected); err != nil {
		return response, fmt.Errorf("verify downloaded attachment %s: %w", expected, err)
	}
	return response, nil
}

func attachmentContentHash(options *generated.GetAttachmentContentRequestOptions) (string, error) {
	if options == nil || options.PathParams == nil {
		return "", errors.New("attachment content hash is required")
	}
	return options.PathParams.Hash, nil
}

// floatNormalizingAPIClient works around an upstream defect in the generated
// runtime. The generated request options build their path/query maps via
// runtime.AsMap, a json.Marshal/Unmarshal round-trip that decodes every JSON
// number as float64. The runtime then stringifies those values with
// fmt.Sprintf("%v", ...), which renders float64 values >= ~10^6 in scientific
// notation (e.g. float64(24489626) -> "2.4489626e+07"). Server handlers parse
// path/query IDs with strconv.ParseInt and reject the scientific form with a
// 400. We normalize the maps before the runtime stringifies them.
//
// Delete this wrapper once the runtime dependency renders integral values
// without scientific notation.
type floatNormalizingAPIClient struct {
	inner runtime.APIClient
}

func (c *floatNormalizingAPIClient) GetBaseURL() string {
	return c.inner.GetBaseURL()
}

func (c *floatNormalizingAPIClient) CreateRequest(
	ctx context.Context,
	params runtime.RequestOptionsParameters,
	reqEditors ...runtime.RequestEditorFn,
) (*http.Request, error) {
	if params.Options != nil {
		params.Options = normalizingRequestOptions{inner: params.Options}
	}
	return c.inner.CreateRequest(ctx, params, reqEditors...)
}

func (c *floatNormalizingAPIClient) ExecuteRequest(
	ctx context.Context,
	req *http.Request,
	operationPath string,
) (*runtime.Response, error) {
	return c.inner.ExecuteRequest(ctx, req, operationPath)
}

// normalizingRequestOptions wraps runtime.RequestOptions and rewrites float64
// values in the path and query maps to plain decimal strings. Body and header
// values are delegated unchanged: the body is marshaled from the typed struct
// rather than round-tripped, so it never suffers the float64 defect.
type normalizingRequestOptions struct {
	inner runtime.RequestOptions
}

func (o normalizingRequestOptions) GetPathParams() (map[string]any, error) {
	params, err := o.inner.GetPathParams()
	if err != nil {
		return nil, err
	}
	return normalizeFloatMap(params), nil
}

func (o normalizingRequestOptions) GetQuery() (map[string]any, error) {
	query, err := o.inner.GetQuery()
	if err != nil {
		return nil, err
	}
	return normalizeFloatMap(query), nil
}

func (o normalizingRequestOptions) GetBody() any {
	return o.inner.GetBody()
}

func (o normalizingRequestOptions) GetHeader() (map[string]string, error) {
	return o.inner.GetHeader()
}

func normalizeFloatMap(m map[string]any) map[string]any {
	if m == nil {
		return nil
	}
	out := make(map[string]any, len(m))
	for k, v := range m {
		out[k] = normalizeFloatValue(v)
	}
	return out
}

func normalizeFloatValue(v any) any {
	switch val := v.(type) {
	case float64:
		return strconv.FormatFloat(val, 'f', -1, 64)
	case map[string]any:
		return normalizeFloatMap(val)
	case []any:
		out := make([]any, len(val))
		for i, item := range val {
			out[i] = normalizeFloatValue(item)
		}
		return out
	default:
		return v
	}
}

// APIClient returns the generated runtime client used for requests.
func (c *Client) APIClient() runtime.APIClient {
	if c == nil {
		return nil
	}
	return c.apiClient
}

// RunQueryOutcome contains rows for an immediate result or a cache-build job
// when the query is accepted for asynchronous refresh. Exactly one field is set.
type RunQueryOutcome struct {
	Result   *generated.RunQueryResponse
	Accepted *generated.CacheBuildAccepted
}

// RunQueryWithAccepted handles both successful query statuses. The generated
// RunQuery convenience method returns only rows and treats a valid 202 as an
// error; callers that may need a cache build should use this method instead.
func (c *Client) RunQueryWithAccepted(
	ctx context.Context,
	options *generated.RunQueryRequestOptions,
	reqEditors ...runtime.RequestEditorFn,
) (*RunQueryOutcome, error) {
	resp, err := c.RunQueryWithResponse(ctx, options, reqEditors...)
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return nil, errors.New("query: missing response")
	}
	switch resp.StatusCode {
	case http.StatusOK:
		if resp.JSON200 == nil {
			return nil, errors.New("query: missing result")
		}
		return &RunQueryOutcome{Result: resp.JSON200}, nil
	case http.StatusAccepted:
		if resp.JSON202 == nil || resp.JSON202.JobID == "" {
			return nil, errors.New("query accepted without job_id")
		}
		return &RunQueryOutcome{Accepted: resp.JSON202}, nil
	default:
		return nil, fmt.Errorf("query: unexpected status %d", resp.StatusCode)
	}
}

// AddAccount accepts both documented success statuses. The generated
// convenience method treats only 201 as success even though the daemon returns
// 200 when the account already exists.
func (c *Client) AddAccount(
	ctx context.Context,
	options *generated.AddAccountRequestOptions,
	reqEditors ...runtime.RequestEditorFn,
) (*generated.AddAccountResponseJSON, error) {
	resp, err := c.AddAccountWithResponse(ctx, options, reqEditors...)
	if err != nil {
		return nil, err
	}
	if resp.JSON201 != nil {
		return resp.JSON201, nil
	}
	if resp.JSON200 != nil {
		return resp.JSON200, nil
	}
	err = runtime.NewClientAPIError(
		fmt.Errorf("unexpected status code: %d", resp.StatusCode),
		runtime.WithStatusCode(resp.StatusCode))
	return nil, fmt.Errorf("add account: %w", err)
}

// ImportMeeting accepts both documented success statuses. The generated
// convenience method treats only 201 as success even though an idempotent
// update returns 200.
func (c *Client) ImportMeeting(
	ctx context.Context,
	options *generated.ImportMeetingRequestOptions,
	reqEditors ...runtime.RequestEditorFn,
) (*generated.ImportMeetingResponseJSON, error) {
	resp, err := c.ImportMeetingWithResponse(ctx, options, reqEditors...)
	if err != nil {
		return nil, err
	}
	if resp.JSON201 != nil {
		return resp.JSON201, nil
	}
	if resp.JSON200 != nil {
		return resp.JSON200, nil
	}
	err = runtime.NewClientAPIError(
		fmt.Errorf("unexpected status code: %d", resp.StatusCode),
		runtime.WithStatusCode(resp.StatusCode))
	return nil, fmt.Errorf("import meeting: %w", err)
}

// ImportMessage accepts both documented success statuses. The generated
// convenience method treats only 201 as success even though an idempotent
// update returns 200.
func (c *Client) ImportMessage(
	ctx context.Context,
	options *generated.ImportMessageRequestOptions,
	reqEditors ...runtime.RequestEditorFn,
) (*generated.ImportMessageResponseJSON, error) {
	resp, err := c.ImportMessageWithResponse(ctx, options, reqEditors...)
	if err != nil {
		return nil, err
	}
	if resp.JSON201 != nil {
		return resp.JSON201, nil
	}
	if resp.JSON200 != nil {
		return resp.JSON200, nil
	}
	err = runtime.NewClientAPIError(
		fmt.Errorf("unexpected status code: %d", resp.StatusCode),
		runtime.WithStatusCode(resp.StatusCode))
	return nil, fmt.Errorf("import message: %w", err)
}

// ImportMuesli accepts both documented success statuses. The generated
// convenience method treats only 201 as success; registration and idempotent
// updates return 200.
func (c *Client) ImportMuesli(
	ctx context.Context,
	options *generated.ImportMuesliRequestOptions,
	reqEditors ...runtime.RequestEditorFn,
) (*generated.ImportMuesliResponseJSON, error) {
	resp, err := c.ImportMuesliWithResponse(ctx, options, reqEditors...)
	if err != nil {
		return nil, err
	}
	if len(resp.Body) == 0 {
		return nil, errors.New("import muesli: empty response")
	}
	if resp.JSON201 != nil {
		return resp.JSON201, nil
	}
	if resp.JSON200 != nil {
		return resp.JSON200, nil
	}
	err = runtime.NewClientAPIError(
		fmt.Errorf("unexpected status code: %d", resp.StatusCode),
		runtime.WithStatusCode(resp.StatusCode))
	return nil, fmt.Errorf("import muesli: %w", err)
}

// ImportHex accepts both documented success statuses. The generated
// convenience method treats only 201 as success; registration and idempotent
// updates return 200.
func (c *Client) ImportHex(
	ctx context.Context,
	options *generated.ImportHexRequestOptions,
	reqEditors ...runtime.RequestEditorFn,
) (*generated.ImportHexResponseJSON, error) {
	resp, err := c.ImportHexWithResponse(ctx, options, reqEditors...)
	if err != nil {
		return nil, err
	}
	if len(resp.Body) == 0 {
		return nil, errors.New("import hex: empty response")
	}
	if resp.JSON201 != nil {
		return resp.JSON201, nil
	}
	if resp.JSON200 != nil {
		return resp.JSON200, nil
	}
	err = runtime.NewClientAPIError(
		fmt.Errorf("unexpected status code: %d", resp.StatusCode),
		runtime.WithStatusCode(resp.StatusCode))
	return nil, fmt.Errorf("import hex: %w", err)
}

// StageDeletion accepts both documented success statuses. The generated
// convenience method treats only 201 as success even though the daemon
// returns 200 for dry-run staging requests.
func (c *Client) StageDeletion(
	ctx context.Context,
	options *generated.StageDeletionRequestOptions,
	reqEditors ...runtime.RequestEditorFn,
) (*generated.StageDeletionResponseJSON, error) {
	resp, err := c.StageDeletionWithResponse(ctx, options, reqEditors...)
	if err != nil {
		return nil, err
	}
	if resp.JSON201 != nil {
		return resp.JSON201, nil
	}
	if resp.JSON200 != nil {
		return resp.JSON200, nil
	}
	err = runtime.NewClientAPIError(
		fmt.Errorf("unexpected status code: %d", resp.StatusCode),
		runtime.WithStatusCode(resp.StatusCode))
	return nil, fmt.Errorf("stage deletion: %w", err)
}

// CreatePerson accepts both documented success statuses. The generated
// convenience method treats only 201 as success even though the daemon
// returns 200 for an idempotent re-promotion of an already-promoted cluster.
func (c *Client) CreatePerson(
	ctx context.Context,
	options *generated.CreatePersonRequestOptions,
	reqEditors ...runtime.RequestEditorFn,
) (*generated.CreatePersonResponseJSON, error) {
	resp, err := c.CreatePersonWithResponse(ctx, options, reqEditors...)
	if err != nil {
		return nil, err
	}
	if resp.JSON201 != nil {
		return resp.JSON201, nil
	}
	if resp.JSON200 != nil {
		return resp.JSON200, nil
	}
	err = runtime.NewClientAPIError(
		fmt.Errorf("unexpected status code: %d", resp.StatusCode),
		runtime.WithStatusCode(resp.StatusCode))
	return nil, fmt.Errorf("create person: %w", err)
}

// CreateStandalonePerson accepts both documented creation successes: 201 for
// a new person and 200 for an unchanged match with if_exists=return.
func (c *Client) CreateStandalonePerson(
	ctx context.Context,
	options *generated.CreateStandalonePersonRequestOptions,
	reqEditors ...runtime.RequestEditorFn,
) (*generated.CreateStandalonePersonResponseJSON, error) {
	resp, err := c.CreateStandalonePersonWithResponse(ctx, options, reqEditors...)
	if err != nil {
		return nil, err
	}
	if resp.JSON201 != nil {
		return resp.JSON201, nil
	}
	if resp.JSON200 != nil {
		return resp.JSON200, nil
	}
	err = runtime.NewClientAPIError(
		fmt.Errorf("unexpected status code: %d", resp.StatusCode),
		runtime.WithStatusCode(resp.StatusCode))
	return nil, fmt.Errorf("create standalone person: %w", err)
}

// TimelineOutput holds either a decoded JSON timeline or raw Markdown text
// depending on the response Content-Type from GET /api/v1/timeline.
type TimelineOutput struct {
	Timeline *generated.TimelineResult
	Markdown string
}

// GetTimelineResp extends the generated response with Markdown text when the
// daemon replies with text/markdown.
type GetTimelineResp struct {
	*generated.GetTimelineResp

	Markdown string
}

// GetTimeline fetches GET /api/v1/timeline and returns either parsed JSON or
// Markdown text based on the response Content-Type.
func (c *Client) GetTimeline(
	ctx context.Context,
	options *generated.GetTimelineRequestOptions,
	reqEditors ...runtime.RequestEditorFn,
) (*TimelineOutput, error) {
	resp, err := c.GetTimelineWithResponse(ctx, options, reqEditors...)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		return nil, runtime.NewClientAPIError(
			fmt.Errorf("unexpected status code: %d", resp.StatusCode),
			runtime.WithStatusCode(resp.StatusCode),
		)
	}
	return &TimelineOutput{Timeline: resp.JSON200, Markdown: resp.Markdown}, nil
}

// GetTimelineWithResponse fetches GET /api/v1/timeline while preserving HTTP
// status, raw body, and either JSON or text/markdown success payloads.
func (c *Client) GetTimelineWithResponse(
	ctx context.Context,
	options *generated.GetTimelineRequestOptions,
	reqEditors ...runtime.RequestEditorFn,
) (*GetTimelineResp, error) {
	reqParams := runtime.RequestOptionsParameters{
		RequestURL: c.apiClient.GetBaseURL() + "/api/v1/timeline",
		Method:     http.MethodGet,
		Options:    options,
	}
	req, err := c.apiClient.CreateRequest(ctx, reqParams, reqEditors...)
	if err != nil {
		return nil, fmt.Errorf("error creating request: %w", err)
	}
	resp, err := c.apiClient.ExecuteRequest(ctx, req, "/api/v1/timeline")
	if err != nil {
		return nil, fmt.Errorf("error executing request: %w", err)
	}

	base := &generated.GetTimelineResp{
		HTTPResponse: resp.Raw,
		Body:         resp.Content,
		StatusCode:   resp.StatusCode,
	}
	out := &GetTimelineResp{GetTimelineResp: base}

	decode := func(dst any, targetName string) error {
		if len(resp.Content) == 0 {
			return nil
		}
		if err := json.Unmarshal(resp.Content, dst); err != nil {
			return &runtime.ResponseDecodeError{
				StatusCode:    resp.StatusCode,
				ContentType:   resp.Headers.Get("Content-Type"),
				ContentLength: len(resp.Content),
				TargetType:    targetName,
				Body:          resp.Content,
				Err:           err,
			}
		}
		return nil
	}

	decodeAPIError := func(dst any, targetName string) (*GetTimelineResp, error) {
		if err := decode(dst, targetName); err != nil {
			return out, err
		}
		return out, runtime.NewClientAPIError(fmt.Errorf("API error (status %d)", resp.StatusCode), runtime.WithStatusCode(resp.StatusCode))
	}

	switch resp.StatusCode {
	case http.StatusOK:
		mediaType, _, _ := mime.ParseMediaType(resp.Headers.Get("Content-Type"))
		if mediaType == "text/markdown" {
			out.Markdown = string(resp.Content)
			return out, nil
		}
		base.JSON200 = new(generated.GetTimelineResponse)
		if err := decode(base.JSON200, "GetTimelineResponse"); err != nil {
			return out, err
		}
		return out, nil
	case http.StatusBadRequest:
		base.JSON400 = new(generated.GetTimelineErrorResponse)
		return decodeAPIError(base.JSON400, "GetTimelineErrorResponse")
	case http.StatusUnauthorized:
		base.JSON401 = new(generated.GetTimelineErrorResponseJSON)
		return decodeAPIError(base.JSON401, "GetTimelineErrorResponseJSON")
	case http.StatusForbidden:
		base.JSON403 = new(generated.GetTimelineErrorResponseJSON403)
		return decodeAPIError(base.JSON403, "GetTimelineErrorResponseJSON403")
	case http.StatusConflict:
		base.JSON409 = new(generated.GetTimelineErrorResponseJSON409)
		return decodeAPIError(base.JSON409, "GetTimelineErrorResponseJSON409")
	case http.StatusInternalServerError:
		base.JSON500 = new(generated.GetTimelineErrorResponseJSON500)
		return decodeAPIError(base.JSON500, "GetTimelineErrorResponseJSON500")
	case http.StatusServiceUnavailable:
		base.JSON503 = new(generated.GetTimelineErrorResponseJSON503)
		return decodeAPIError(base.JSON503, "GetTimelineErrorResponseJSON503")
	default:
		base.JSONDefault = new(generated.GetTimelineErrorResponseJSONDefault)
		return decodeAPIError(base.JSONDefault, "GetTimelineErrorResponseJSONDefault")
	}
}

type httpClientDoer struct {
	client *http.Client
}

func (d httpClientDoer) Do(ctx context.Context, req *http.Request) (*http.Response, error) {
	client := d.client
	if client == nil {
		client = http.DefaultClient
	}
	if ctx != nil {
		req = req.WithContext(ctx)
	}
	// #nosec G704 -- this typed client intentionally sends caller-created
	// requests to the caller-configured msgvault API base URL.
	return client.Do(req)
}
