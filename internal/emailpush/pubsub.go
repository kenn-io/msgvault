// Package emailpush provides outbound Gmail Pub/Sub Pull notification transport.
// Notifications are hints to wake an existing scheduled sync, never archive data.
package emailpush

import (
	"bytes"
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"time"

	"go.kenn.io/msgvault/internal/gmail"
	"golang.org/x/oauth2"
	"golang.org/x/oauth2/google"
)

const (
	MaxPullMessages     = 10
	MaxResponseBytes    = 128 << 10
	MaxAckIDBytes       = 4096
	MaxCredentialsBytes = 1 << 20
	requestTimeout      = 30 * time.Second
	pullTimeout         = 60 * time.Second
	pubsubURL           = "https://pubsub.googleapis.com/v1/"
	subscriberScope     = "https://www.googleapis.com/auth/pubsub"
)

// ValidationError identifies unsupported configuration without including
// subscription identifiers, credentials, or provider response bodies.
type ValidationError struct{ Reason string }

func (e *ValidationError) Error() string { return "invalid Pub/Sub configuration: " + e.Reason }

// HTTPError reports status without retaining a provider response body.
type HTTPError struct{ StatusCode int }

func (e *HTTPError) Error() string {
	return fmt.Sprintf("Pub/Sub request failed (HTTP %d)", e.StatusCode)
}

type requestError struct{ cause error }

func (e *requestError) Error() string { return "Pub/Sub request failed" }
func (e *requestError) Unwrap() error { return e.cause }

// Delivery retains the broker ACK token and opaque base64 data.
type Delivery struct{ AckID, Data string }

// PubSub accesses one Pull subscription assigned to one Gmail account.
type PubSub struct {
	client              *http.Client
	subscription, topic string
}

// NewPubSub uses an explicit HTTP client, allowing source-controlled credentials
// and synthetic transports.
func NewPubSub(client *http.Client, subscription, topic string) (*PubSub, error) {
	if client == nil {
		return nil, &ValidationError{Reason: "HTTP client is required"}
	}
	if !gmail.IsValidPubSubSubscription(subscription) || !gmail.IsValidPubSubTopic(topic) {
		return nil, &ValidationError{Reason: "subscription and topic resources are required"}
	}
	return &PubSub{client: client, subscription: subscription, topic: topic}, nil
}

// NewPubSubFromCredentials reads only the explicitly supplied service-account or
// authorized-user JSON file. It never discovers Application Default Credentials.
func NewPubSubFromCredentials(ctx context.Context, path, subscription, topic string) (*PubSub, error) {
	ps, err := NewPubSub(&http.Client{}, subscription, topic)
	if err != nil {
		return nil, err
	}
	if path == "" {
		return nil, &ValidationError{Reason: "subscriber credential file is required"}
	}
	file, err := os.Open(path)
	if err != nil {
		return nil, &ValidationError{Reason: "subscriber credential file is unavailable"}
	}
	defer func() { _ = file.Close() }()
	data, err := io.ReadAll(io.LimitReader(file, MaxCredentialsBytes+1))
	if err != nil || len(data) > MaxCredentialsBytes {
		return nil, &ValidationError{Reason: "subscriber credential file is unreadable or too large"}
	}
	var credentialType struct {
		Type google.CredentialsType `json:"type"`
	}
	if err := json.Unmarshal(data, &credentialType); err != nil || (credentialType.Type != google.ServiceAccount && credentialType.Type != google.AuthorizedUser) {
		return nil, &ValidationError{Reason: "subscriber requires service-account or authorized-user JSON"}
	}
	tokenCtx := context.WithValue(ctx, oauth2.HTTPClient, &http.Client{Timeout: requestTimeout})
	credentials, err := google.CredentialsFromJSONWithType(tokenCtx, data, credentialType.Type, subscriberScope)
	if err != nil {
		return nil, &ValidationError{Reason: "subscriber credential JSON is invalid"}
	}
	// Per-request timeouts govern Pull (long-poll) vs control calls; avoid a
	// shorter client-wide Timeout cutting off idle Pull waits.
	ps.client = oauth2.NewClient(tokenCtx, credentials.TokenSource)
	return ps, nil
}

// Validate checks that the subscription matches the configured resource and
// topic and uses Pull delivery (no push endpoint).
func (p *PubSub) Validate(ctx context.Context) error {
	data, err := p.request(ctx, requestTimeout, http.MethodGet, "", nil)
	if err != nil {
		return err
	}
	var cfg *struct {
		Name       string                    `json:"name"`
		Topic      string                    `json:"topic"`
		PushConfig map[string]jsontext.Value `json:"pushConfig"`
	}
	if err := json.Unmarshal(data, &cfg); err != nil || cfg == nil {
		return &ValidationError{Reason: "invalid subscription response"}
	}
	if cfg.Name != p.subscription || cfg.Topic != p.topic {
		return &ValidationError{Reason: "subscription or topic does not match"}
	}
	if len(cfg.PushConfig) != 0 {
		return &ValidationError{Reason: "subscription must use Pull delivery"}
	}
	return nil
}

// Pull long-polls for up to MaxPullMessages broker deliveries. A per-request
// long-poll timeout while ctx is still live returns an empty batch, not an error.
func (p *PubSub) Pull(ctx context.Context) ([]Delivery, error) {
	body, err := json.Marshal(struct {
		MaxMessages int `json:"maxMessages"`
	}{MaxPullMessages})
	if err != nil {
		return nil, &requestError{cause: err}
	}
	data, err := p.request(ctx, pullTimeout, http.MethodPost, ":pull", body)
	if err != nil {
		if errors.Is(err, context.DeadlineExceeded) && ctx.Err() == nil {
			return nil, nil
		}
		return nil, err
	}
	var response *struct {
		Messages []struct {
			AckID   string `json:"ackId"`
			Message struct {
				Data string `json:"data"`
			} `json:"message"`
		} `json:"receivedMessages"`
	}
	if err := json.Unmarshal(data, &response); err != nil || response == nil {
		return nil, errors.New("invalid Pub/Sub Pull response")
	}
	if len(response.Messages) > MaxPullMessages {
		return nil, errors.New("Pub/Sub Pull batch exceeds limit")
	}
	deliveries := make([]Delivery, len(response.Messages))
	for i, message := range response.Messages {
		if message.AckID == "" || len(message.AckID) > MaxAckIDBytes {
			return nil, errors.New("invalid Pub/Sub ACK token")
		}
		deliveries[i] = Delivery{AckID: message.AckID, Data: message.Message.Data}
	}
	return deliveries, nil
}

// Acknowledge confirms delivery of up to MaxPullMessages ACK tokens.
func (p *PubSub) Acknowledge(ctx context.Context, ids []string) error {
	if len(ids) == 0 {
		return nil
	}
	if len(ids) > MaxPullMessages {
		return errors.New("Pub/Sub ACK batch exceeds limit")
	}
	for _, id := range ids {
		if id == "" || len(id) > MaxAckIDBytes {
			return errors.New("invalid Pub/Sub ACK token")
		}
	}
	body, err := json.Marshal(struct {
		AckIDs []string `json:"ackIds"`
	}{ids})
	if err != nil {
		return &requestError{cause: err}
	}
	data, err := p.request(ctx, requestTimeout, http.MethodPost, ":acknowledge", body)
	if err != nil {
		return err
	}
	var response map[string]any
	if err := json.Unmarshal(data, &response); err != nil || response == nil {
		return errors.New("invalid Pub/Sub ACK response")
	}
	return nil
}

func (p *PubSub) request(ctx context.Context, timeout time.Duration, method, action string, body []byte) ([]byte, error) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, method, pubsubURL+p.subscription+action, bytes.NewReader(body))
	if err != nil {
		return nil, &requestError{cause: err}
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := p.client.Do(req)
	if err != nil {
		return nil, &requestError{cause: err}
	}
	defer func() { _ = resp.Body.Close() }()
	data, err := io.ReadAll(io.LimitReader(resp.Body, MaxResponseBytes+1))
	if err != nil {
		return nil, &requestError{cause: err}
	}
	if len(data) > MaxResponseBytes {
		return nil, errors.New("Pub/Sub response exceeds size limit")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &HTTPError{StatusCode: resp.StatusCode}
	}
	return data, nil
}
