package beeper

import (
	"context"
	"errors"
	"net/http"
	"sync/atomic"
)

// Label is a provider observation; native label mutation is unsupported.
type Label struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

// ChatCapabilities preserves unknown capability values separately from false.
type ChatCapabilities struct {
	Archive *bool `json:"archive"`
}

// ForTriage bounds explicit live reads without changing importer/draft defaults.
func (c *Client) ForTriage() *Client {
	scoped := *c
	client := *c.http
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	scoped.http = &client
	scoped.readAttempts = 1
	scoped.readMaxBytes = 1 << 20
	return &scoped
}

// ListLabels reads the installation-wide native catalog, if supported.
func (c *Client) ListLabels(ctx context.Context) ([]Label, error) {
	var labels []Label
	if err := c.ForTriage().getJSON(ctx, "/v1/labels", &labels); err != nil {
		return nil, err
	}
	if labels == nil {
		return nil, errors.New("native label catalog did not return a list")
	}
	return labels, nil
}

// Rejected reports a definite provider refusal, excluding an ambiguous timeout.
func (e *ArchiveWriteError) Rejected() bool {
	return e.Status >= 400 && e.Status < 500 && e.Status != 408
}

// requestBudget counts attempts at the private HTTP transport boundary. A
// shared scoped client cannot renew this allowance by capturing another scope.
type requestBudget struct {
	base  http.RoundTripper
	limit int64
	used  atomic.Int64
}

func (b *requestBudget) RoundTrip(req *http.Request) (*http.Response, error) {
	for {
		used := b.used.Load()
		if used >= b.limit {
			return nil, errors.New("beeper request limit")
		}
		if b.used.CompareAndSwap(used, used+1) {
			break
		}
	}
	return b.base.RoundTrip(req)
}

// ForBoundedOperations isolates triage reads and explicit writes from importer
// transport policy. Close the returned scope after the entire operation.
func (c *Client) ForBoundedOperations(maxRequests int) (*Client, func(), error) {
	if maxRequests < 1 || maxRequests > 128 {
		return nil, nil, errors.New("invalid beeper request limit")
	}
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, nil, errors.New("unsupported default context transport")
	}
	if existing, ok := c.http.Transport.(*http.Transport); ok {
		base = existing
	}
	transport := base.Clone()
	transport.DisableKeepAlives = true
	transport.Protocols = new(http.Protocols)
	transport.Protocols.SetHTTP1(true)
	if transport.TLSClientConfig != nil {
		transport.TLSClientConfig.NextProtos = []string{"http/1.1"}
	}
	budget := &requestBudget{base: transport, limit: int64(maxRequests)}
	scoped := *c
	client := *c.http
	client.Transport = budget
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	scoped.http, scoped.requestBudget = &client, budget
	scoped.readAttempts, scoped.readMaxBytes = 1, 1<<20
	return &scoped, transport.CloseIdleConnections, nil
}

// Requests reports physical attempts in this scope, including writes/readback.
func (c *Client) Requests() int {
	if c.requestBudget == nil {
		return 0
	}
	return int(c.requestBudget.used.Load())
}
