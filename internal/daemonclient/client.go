package daemonclient

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/doordash-oss/oapi-codegen-dd/v3/pkg/runtime"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/daemonauth"
	"go.kenn.io/msgvault/internal/httpretry"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"go.kenn.io/msgvault/pkg/client/generated"
	"go.opentelemetry.io/otel/propagation"
)

var daemonW3CPropagator = propagation.NewCompositeTextMapPropagator(
	propagation.TraceContext{},
	propagation.Baggage{},
)

type RequestMode uint8

const (
	RequestModeBounded RequestMode = iota
	RequestModeCLI
)

// Config holds configuration for creating a daemon HTTP client.
type Config struct {
	URL        string
	APIKey     string
	AgentToken string
	// Credential returns the bearer for each request, such as one a credential
	// helper issued. It excludes APIKey and AgentToken, and the client then
	// refuses redirects so the bearer reaches only URL.
	Credential       func(context.Context) (string, error)
	LocalDaemonToken string
	AllowInsecure    bool
	Timeout          time.Duration
	// BusyWaitLimit bounds retries on daemon operation_in_progress responses for
	// non-streaming requests. Zero uses the default ceiling; a negative duration
	// disables retries for both streaming and non-streaming requests.
	BusyWaitLimit time.Duration
	HTTPClient    *http.Client
	Context       context.Context
	RequestMode   RequestMode
}

// Client provides HTTP access to a local or configured remote msgvault daemon.
type Client struct {
	baseURL          string
	apiKey           string
	agentToken       string
	credential       func(context.Context) (string, error)
	httpClient       *http.Client
	typedClient      *apiclient.Client
	busyNotify       func(message string)
	busyWaitLimit    time.Duration
	rootContext      context.Context
	requestMode      RequestMode
	localDaemonToken string
}

// SetBusyNotifier registers a callback invoked when the daemon reports that
// another operation holds its gate and this client is waiting to retry. The
// message names the running operation.
func (c *Client) SetBusyNotifier(f func(message string)) {
	c.busyNotify = f
}

// SetBusyWaitLimit sets the maximum time non-streaming requests spend retrying
// daemon operation_in_progress responses. A negative duration disables busy
// retries for both streaming and non-streaming requests; zero uses
// the default ceiling.
func (c *Client) SetBusyWaitLimit(limit time.Duration) {
	c.busyWaitLimit = limit
}

// operationBusyRetryDelay is variable only so tests can shorten it.
var operationBusyRetryDelay = time.Second

// SetOperationBusyRetryDelayForTest replaces the delay before a client asks a
// busy daemon again. The returned function restores the previous delay.
func SetOperationBusyRetryDelayForTest(delay time.Duration) func() {
	previous := operationBusyRetryDelay
	operationBusyRetryDelay = delay
	return func() { operationBusyRetryDelay = previous }
}

// operationBusyWaitLimit bounds how long non-streaming requests retry when
// another operation holds the daemon gate. Variable only so tests can shorten it.
var operationBusyWaitLimit = time.Minute

const operationBusyNotifyEvery = 30 * time.Second

// operationBusyWaiter coordinates retrying requests the daemon turned away
// because another operation holds its gate: notify (rate-limited), pause,
// retry until the gate frees or the context ends.
type operationBusyWaiter struct {
	c          *Client
	lastNotify time.Time
}

// notify reports the current gate owner without repeating frequent notices.
func (w *operationBusyWaiter) notify(err error, _ time.Duration) {
	var busy *OperationInProgressError
	if !errors.As(err, &busy) {
		return
	}
	if w.c.busyNotify != nil &&
		(w.lastNotify.IsZero() || time.Since(w.lastNotify) >= operationBusyNotifyEvery) {
		w.c.busyNotify(busy.Message)
		w.lastNotify = time.Now()
	}
}

// New creates a daemon HTTP client.
func New(cfg Config) (*Client, error) {
	if cfg.URL == "" {
		return nil, errors.New("daemon URL is required")
	}
	if cfg.APIKey != "" && cfg.AgentToken != "" {
		return nil, errors.New("APIKey and AgentToken are mutually exclusive")
	}
	if cfg.Credential != nil && (cfg.APIKey != "" || cfg.AgentToken != "") {
		return nil, errors.New("a credential excludes APIKey and AgentToken")
	}

	parsedURL, err := url.Parse(cfg.URL)
	if err != nil {
		return nil, fmt.Errorf("invalid URL: %w", err)
	}

	if parsedURL.Scheme == "http" && !cfg.AllowInsecure {
		if cfg.AgentToken != "" {
			return nil, errors.New("HTTPS required for agent token connections\n\n" +
				"Options:\n" +
				"  1. Use HTTPS for the daemon URL\n" +
				"  2. Pass --agent-allow-insecure to override (trusted networks only)")
		}
		return nil, errors.New("HTTPS required for daemon connections\n\n" +
			"Options:\n" +
			"  1. Use HTTPS for configured remote servers\n" +
			"  2. For trusted networks: add 'allow_insecure = true' to [remote] in config.toml")
	}

	if parsedURL.Scheme != "http" && parsedURL.Scheme != "https" {
		return nil, fmt.Errorf("URL scheme must be http or https, got: %s", parsedURL.Scheme)
	}

	if parsedURL.Host == "" {
		return nil, errors.New("daemon URL must include a host (e.g., http://nas:8080)")
	}

	timeout := cfg.Timeout
	if cfg.RequestMode == RequestModeCLI {
		timeout = 0
	} else if timeout == 0 {
		timeout = 30 * time.Second
	}
	rootContext := cfg.Context
	if rootContext == nil {
		rootContext = context.Background()
	}

	httpClient := &http.Client{}
	if cfg.HTTPClient != nil {
		clone := *cfg.HTTPClient
		httpClient = &clone
	}
	httpClient.Timeout = timeout

	// Delegated callers must not follow redirects: a redirect to a login page
	// would silently drop the agent token header, making the error opaque.
	if cfg.APIKey != "" {
		httpClient.CheckRedirect = apiclient.RefuseRedirect
	}
	if cfg.AgentToken != "" {
		httpClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
			return errors.New("agent token client does not follow redirects")
		}
	}
	if cfg.Credential != nil {
		httpClient.CheckRedirect = func(_ *http.Request, _ []*http.Request) error {
			return errors.New("credential helper client does not follow redirects")
		}
	}

	c := &Client{
		baseURL:          strings.TrimSuffix(cfg.URL, "/"),
		apiKey:           cfg.APIKey,
		agentToken:       cfg.AgentToken,
		credential:       cfg.Credential,
		httpClient:       httpClient,
		busyWaitLimit:    cfg.BusyWaitLimit,
		rootContext:      rootContext,
		requestMode:      cfg.RequestMode,
		localDaemonToken: cfg.LocalDaemonToken,
	}
	if _, err := c.GeneratedClient(); err != nil {
		return nil, err
	}
	return c, nil
}

// Close is a no-op for HTTP clients.
func (c *Client) Close() error {
	return nil
}

// BaseURL returns the daemon base URL used by this client.
func (c *Client) BaseURL() string {
	if c == nil {
		return ""
	}
	return c.baseURL
}

func (c *Client) currentDaemonURL() string {
	if c == nil {
		return ""
	}
	if c.httpClient != nil {
		if recovery, ok := c.httpClient.Transport.(*localDaemonRecovery); ok {
			return recovery.connection().endpoint.URL
		}
	}
	return c.baseURL
}

// Timeout returns the HTTP timeout configured for non-streaming requests.
func (c *Client) Timeout() time.Duration {
	if c == nil || c.httpClient == nil {
		return 0
	}
	return c.httpClient.Timeout
}

func (c *Client) requestContext() context.Context {
	if c == nil || c.rootContext == nil {
		return context.Background()
	}
	return c.rootContext
}

// GeneratedClient returns the typed OpenAPI client used for daemon requests.
func (c *Client) GeneratedClient() (*apiclient.Client, error) {
	if c.typedClient != nil {
		return c.typedClient, nil
	}
	apiClient, err := apiclient.New(
		c.baseURL,
		runtime.WithHTTPClient(httpDoer{
			client:      c.httpClient,
			rootContext: c.requestContext(),
			credential:  c.credential,
		}),
		runtime.WithRequestEditorFn(requestEditor(c.apiKey, c.agentToken, c.credential, c.requestMode, c.localDaemonToken)),
	)
	if err != nil {
		return nil, fmt.Errorf("create generated API client: %w", err)
	}
	c.typedClient = apiClient
	return apiClient, nil
}

// DoGeneratedRequestWithContext uses the generated request builder while
// leaving the response body open for callers that need raw responses.
func (c *Client) DoGeneratedRequestWithContext(
	ctx context.Context,
	method string,
	path string,
	options runtime.RequestOptions,
) (*http.Response, error) {
	return c.doGeneratedRequestWithHTTPClient(ctx, method, path, options, c.httpClient, maxErrorBodyBytes)
}

// DoGeneratedAttributeWriteWithContext allows larger conflict responses for attribute writes.
func (c *Client) DoGeneratedAttributeWriteWithContext(ctx context.Context, method, path string, options runtime.RequestOptions) (*http.Response, error) {
	return c.doGeneratedRequestWithHTTPClient(ctx, method, path, options, c.httpClient, 1<<20)
}

// DoGeneratedStreamingRequestWithContext is like DoGeneratedRequestWithContext
// but disables http.Client.Timeout so long-running NDJSON streams are not cut
// off by an absolute body-read deadline.
func (c *Client) DoGeneratedStreamingRequestWithContext(
	ctx context.Context,
	method string,
	path string,
	options runtime.RequestOptions,
) (*http.Response, error) {
	return c.doGeneratedRequestWithHTTPClient(ctx, method, path, options, httpClientWithoutTimeout(c.httpClient), maxErrorBodyBytes)
}

func (c *Client) doGeneratedRequestWithHTTPClient(
	ctx context.Context,
	method string,
	path string,
	options runtime.RequestOptions,
	httpClient *http.Client,
	errorBodyLimit int64,
) (*http.Response, error) {
	client, err := c.GeneratedClient()
	if err != nil {
		return nil, err
	}

	apiClient := client.APIClient()
	if apiClient == nil {
		return nil, errors.New("generated API client is unavailable")
	}
	req, err := apiClient.CreateRequest(ctx, runtime.RequestOptionsParameters{
		RequestURL: apiClient.GetBaseURL() + path,
		Method:     method,
		Options:    options,
	})
	if err != nil {
		return nil, fmt.Errorf("create generated request: %w", err)
	}

	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	resp, err := doRequestWithRootContext(c.requestContext(), httpClient, req, errorBodyLimit, c.credential)
	if err != nil {
		return nil, fmt.Errorf("request failed: %w", err)
	}
	return resp, nil
}

func httpClientWithoutTimeout(client *http.Client) *http.Client {
	if client == nil {
		client = http.DefaultClient
	}
	clone := *client
	clone.Timeout = 0
	return &clone
}

type httpDoer struct {
	client      *http.Client
	rootContext context.Context
	credential  func(context.Context) (string, error)
}

func (d httpDoer) Do(ctx context.Context, req *http.Request) (*http.Response, error) {
	client := d.client
	if client == nil {
		client = http.DefaultClient
	}
	if ctx != nil {
		req = req.WithContext(ctx)
	}
	return doRequestWithRootContext(d.rootContext, client, req, maxErrorBodyBytes, d.credential)
}

const (
	rateLimitRetryMaxElapsed  = time.Minute
	rateLimitRetryMaxAttempts = 60
)

func doRequestWithRootContext(
	rootContext context.Context,
	client *http.Client,
	req *http.Request,
	errorBodyLimit int64,
	credential func(context.Context) (string, error),
) (*http.Response, error) {
	requestContext := req.Context()
	var (
		mergedCtx            context.Context
		stopRootCancellation func() bool
		cancelMerged         context.CancelCauseFunc
	)
	switch {
	case rootContext == nil || rootContext.Done() == nil:
		// The per-call context remains the only cancellation source.
		mergedCtx = requestContext
	case requestContext.Done() == nil:
		mergedCtx = rootContext
		req = req.WithContext(rootContext)
	default:
		mergedCtx, cancelMerged = context.WithCancelCause(requestContext)
		stopRootCancellation = context.AfterFunc(rootContext, func() {
			cancelMerged(context.Cause(rootContext))
		})
		req = req.WithContext(mergedCtx)
	}
	cleanupMerged := func() {
		if stopRootCancellation != nil {
			stopRootCancellation()
			cancelMerged(nil)
		}
	}

	canRetry := req.Body == nil || req.Body == http.NoBody || req.GetBody != nil
	start := time.Now()
	attemptReq := req

	for attempt := 0; ; attempt++ {
		// #nosec G704 -- daemonclient intentionally sends requests to the
		// caller-resolved msgvault daemon URL after New validates the scheme.
		resp, err := client.Do(attemptReq)
		if err != nil {
			cleanupMerged()
			return nil, err
		}
		if resp.StatusCode == http.StatusTooManyRequests && canRetry && attempt < rateLimitRetryMaxAttempts {
			if delay, ok := httpretry.ParseRetryAfter(resp.Header.Get("Retry-After"), 0, time.Now()); ok {
				if time.Since(start)+delay <= rateLimitRetryMaxElapsed {
					_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
					_ = resp.Body.Close()
					if err := waitRetryAfter(mergedCtx, delay); err != nil {
						cleanupMerged()
						return nil, err
					}
					nextReq, err := cloneRetryRequest(mergedCtx, req, credential)
					if err != nil {
						cleanupMerged()
						return nil, err
					}
					attemptReq = nextReq
					continue
				}
			}
		}

		if stopRootCancellation != nil {
			resp.Body = &cancelOnCloseBody{
				ReadCloser:           resp.Body,
				stopRootCancellation: stopRootCancellation,
				cancel:               cancelMerged,
			}
		}
		return boundErrorBody(resp, errorBodyLimit), nil
	}
}

func waitRetryAfter(ctx context.Context, delay time.Duration) error {
	if delay <= 0 {
		return ctx.Err()
	}
	timer := time.NewTimer(delay)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func cloneRetryRequest(
	ctx context.Context,
	req *http.Request,
	credential func(context.Context) (string, error),
) (*http.Request, error) {
	clone := req.Clone(ctx)
	if credential != nil {
		bearer, err := credential(ctx)
		if err != nil {
			return nil, err
		}
		clone.Header.Set("Authorization", "Bearer "+bearer)
	}
	if req.Body != nil && req.Body != http.NoBody {
		body, err := req.GetBody()
		if err != nil {
			return nil, err
		}
		clone.Body = body
	}
	return clone, nil
}

const maxErrorBodyBytes = 64 << 10

// boundErrorBody caps how much of an error response any caller can buffer.
func boundErrorBody(resp *http.Response, limit int64) *http.Response {
	if resp.StatusCode >= http.StatusBadRequest {
		resp.Body = &boundedErrorBody{ReadCloser: resp.Body, remaining: limit + 1, limit: limit}
	}
	return resp
}

type boundedErrorBody struct {
	io.ReadCloser

	remaining int64
	limit     int64
}

func (b *boundedErrorBody) Read(p []byte) (int, error) {
	if b.remaining <= 0 {
		return 0, fmt.Errorf("error response exceeds %d KiB", b.limit>>10)
	}
	if int64(len(p)) > b.remaining {
		p = p[:b.remaining]
	}
	n, err := b.ReadCloser.Read(p)
	b.remaining -= int64(n)
	if b.remaining <= 0 {
		return n, fmt.Errorf("error response exceeds %d KiB", b.limit>>10)
	}
	return n, err
}

type cancelOnCloseBody struct {
	io.ReadCloser

	stopRootCancellation func() bool
	cancel               context.CancelCauseFunc
}

func (b *cancelOnCloseBody) Close() error {
	err := b.ReadCloser.Close()
	b.stopRootCancellation()
	b.cancel(nil)
	return err
}

// ownerProofContextKey asks for the token that proves this client can read the
// local daemon's private runtime file.
type ownerProofContextKey struct{}

func requestEditor(apiKey, agentToken string, credential func(context.Context) (string, error), mode RequestMode, localDaemonToken string) apiclient.RequestEditorFn {
	return func(ctx context.Context, req *http.Request) error {
		if credential != nil {
			bearer, err := credential(ctx)
			if err != nil {
				return err
			}
			req.Header.Set("Authorization", "Bearer "+bearer)
		} else if agentToken != "" {
			// #nosec G101 -- this is a header value set from the configured agent
			// token, not a hardcoded credential.
			req.Header.Set(apiprotocol.AgentTokenHeader, agentToken)
		} else if apiKey != "" {
			req.Header.Set("X-Api-Key", apiKey)
		}
		if mode == RequestModeCLI {
			req.Header.Set(apiprotocol.ClientClassHeader, apiprotocol.ClientClassCLI)
		}
		if prove, _ := ctx.Value(ownerProofContextKey{}).(bool); prove {
			req.Header.Set(apiprotocol.DaemonRuntimeTokenHeader, localDaemonToken)
		}
		if localDaemonToken != "" {
			proof, err := daemonauth.ClientProof(localDaemonToken)
			if err != nil {
				return fmt.Errorf("prove local client: %w", err)
			}
			req.Header.Set(apiprotocol.LocalClientProofHeader, proof)
		}
		req.Header.Set("Accept", "application/json")
		daemonW3CPropagator.Inject(ctx, propagation.HeaderCarrier(req.Header))
		return nil
	}
}

// DaemonHealth is the subset of the daemon's /health payload the CLI
// consumes.
type DaemonHealth struct {
	Status          string
	AnalyticsEngine string
}

// GetHealth fetches the daemon's health status, including the analytics
// engine mode the daemon selected at startup (empty on daemons that
// predate the field).
func (c *Client) GetHealth(ctx context.Context) (*DaemonHealth, error) {
	resp, err := APIResponse(c, func(client *apiclient.Client) (*generated.HealthResp, error) {
		return client.HealthWithResponse(ctx)
	})
	if err != nil {
		return nil, err
	}
	health := &DaemonHealth{}
	if resp.JSON200 != nil {
		health.Status = resp.JSON200.Status
		if resp.JSON200.AnalyticsEngine != nil {
			health.AnalyticsEngine = *resp.JSON200.AnalyticsEngine
		}
	}
	return health, nil
}
