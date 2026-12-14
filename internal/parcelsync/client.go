// Package parcelsync archives shipment observations from Parcel.
package parcelsync

import (
	"bytes"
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

var errEnrollmentRefused = errors.New("enrollment refused by Parcel")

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
	// Each attempt has a separately reserved slot. Avoid net/http replay on
	// a stale pooled connection and never send the key across a redirect.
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

type enrollment struct {
	TrackingNumber string `json:"tracking_number"`
	CarrierCode    string `json:"carrier_code"`
	Description    string `json:"description"`
}

type reply struct {
	Success    *bool      `json:"success"`
	Deliveries []delivery `json:"deliveries"`
}

func (c *Client) recent(ctx context.Context) ([]delivery, error) {
	response, err := c.request(ctx, http.MethodGet, "/deliveries/?filter_mode=recent", nil)
	if err != nil {
		return nil, fmt.Errorf("read recent Parcel deliveries: %w", err)
	}
	if response.Deliveries == nil {
		return nil, errors.New("missing delivery list in Parcel response")
	}
	return response.Deliveries, nil
}

func (c *Client) enroll(ctx context.Context, shipment enrollment) error {
	// This struct contains only fields the owner authorized for enrollment.
	body, err := json.Marshal(shipment)
	if err != nil {
		return errors.New("encode Parcel enrollment")
	}
	_, err = c.request(ctx, http.MethodPost, "/add-delivery/", body)
	return err
}

func (c *Client) request(ctx context.Context, method, path string, body []byte) (reply, error) {
	var response reply
	request, err := http.NewRequestWithContext(ctx, method, c.base+path, bytes.NewReader(body))
	if err != nil {
		return response, errors.New("create Parcel request")
	}
	if method == http.MethodPost {
		request.Header.Set("Content-Type", "application/json")
		request.GetBody = nil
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
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return response, fmt.Errorf("request to Parcel returned HTTP %d", res.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes+1))
	if err != nil || len(data) > maxResponseBytes || json.Unmarshal(data, &response) != nil || response.Success == nil {
		return response, errors.New("unreadable response from Parcel")
	}
	if !*response.Success {
		if method == http.MethodPost {
			return response, errEnrollmentRefused
		}
		return response, errors.New("delivery list request refused by Parcel")
	}
	return response, nil
}
