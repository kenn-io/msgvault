// Package parcelsync archives shipment observations from Parcel.
package parcelsync

import (
	"context"
	"crypto/tls"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

const (
	apiBase          = "https://api.parcel.app/external"
	maxResponseBytes = 8 << 20
)

// Client uses a single Parcel Premium API key.
type Client struct {
	key  string
	base string
	http *http.Client
}

// NewClient constructs a client without contacting Parcel.
func NewClient(key string) (*Client, error) {
	key = strings.TrimSpace(key)
	if key == "" || strings.ContainsFunc(key, func(r rune) bool { return r <= ' ' || r >= 0x7f }) {
		return nil, errors.New("invalid Parcel API key")
	}
	// Avoid replay on a stale pooled connection and sending the key across redirects.
	base, ok := http.DefaultTransport.(*http.Transport)
	if !ok {
		return nil, errors.New("cannot configure the HTTP transport for Parcel")
	}
	transport := base.Clone()
	transport.DisableKeepAlives = true
	transport.Protocols = new(http.Protocols)
	transport.Protocols.SetHTTP1(true)
	// The cloned default transport still offers h2 during the TLS handshake.
	// Parcel accepts it, and its HTTP/2 frames then fail HTTP/1 parsing.
	transport.ForceAttemptHTTP2 = false
	transport.TLSClientConfig = &tls.Config{MinVersion: tls.VersionTLS12, NextProtos: []string{"http/1.1"}}
	transport.TLSNextProto = map[string]func(string, *tls.Conn) http.RoundTripper{}
	return &Client{key: key, base: apiBase, http: &http.Client{
		Transport: transport,
		Timeout:   30 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}}, nil
}

type delivery struct {
	CarrierCode          string  `json:"carrier_code"`
	TrackingNumber       string  `json:"tracking_number"`
	Description          string  `json:"description"`
	StatusCode           *int    `json:"status_code"`
	Events               []event `json:"events"`
	DateExpected         string  `json:"date_expected"`
	DateExpectedEnd      string  `json:"date_expected_end"`
	TimestampExpected    int64   `json:"timestamp_expected"`
	TimestampExpectedEnd int64   `json:"timestamp_expected_end"`
}

type event struct {
	Description string `json:"event"`
	Date        string `json:"date"`
	Location    string `json:"location"`
	Additional  string `json:"additional"`
}

type reply struct {
	Success      *bool      `json:"success"`
	Deliveries   []delivery `json:"deliveries"`
	ErrorMessage string     `json:"error_message"`
}

func (c *Client) recent(ctx context.Context) ([]delivery, error) {
	response, err := c.request(ctx, "/deliveries/?filter_mode=recent")
	if err != nil {
		return nil, fmt.Errorf("read recent Parcel deliveries: %w", err)
	}
	if response.Deliveries == nil {
		return nil, errors.New("missing delivery list in Parcel response")
	}
	return response.Deliveries, nil
}

func (c *Client) request(ctx context.Context, path string) (reply, error) {
	var response reply
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+path, nil)
	if err != nil {
		return response, errors.New("create Parcel request")
	}
	request.Header.Set("Accept", "application/json")
	request.Header.Set("Api-Key", c.key)
	res, err := c.http.Do(request)
	if err != nil {
		if ctx.Err() != nil {
			return response, ctx.Err()
		}
		return response, errors.New("request to Parcel failed before a response was available")
	}
	defer func() { _ = res.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes+1))
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		if err == nil && len(data) <= maxResponseBytes && json.Unmarshal(data, &response) == nil && response.ErrorMessage != "" {
			return response, fmt.Errorf("request to Parcel returned HTTP %d: %s", res.StatusCode, response.ErrorMessage)
		}
		return response, fmt.Errorf("request to Parcel returned HTTP %d", res.StatusCode)
	}
	if err != nil || len(data) > maxResponseBytes || json.Unmarshal(data, &response) != nil || response.Success == nil {
		return response, errors.New("unreadable response from Parcel")
	}
	if !*response.Success {
		return response, fmt.Errorf("delivery list request refused by Parcel: %s", response.ErrorMessage)
	}
	return response, nil
}
