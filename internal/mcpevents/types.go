// Package mcpevents implements opt-in native MCP Events (SEP-3415) for
// content-free webhook wakeups when archived conversations receive new messages.
package mcpevents

import (
	"encoding/base64"
	"encoding/json/v2"
	"errors"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"

	"go.kenn.io/msgvault/internal/netguard"
)

// EventName is the SEP-3415 event type for live conversation message arrivals.
const EventName = "msgvault.messages.changed"

const (
	minTTL                  = 60 * time.Second
	defaultTTL              = 24 * time.Hour
	maxTTL                  = 30 * 24 * time.Hour
	maxCallbackURLLen       = 2048
	categoryChallengeFailed = "challenge_failed"

	// MaxTTLMs is the maximum subscription TTL in milliseconds (30 days),
	// used when an MCP client requests ttlMs: null.
	MaxTTLMs = int64(maxTTL / time.Millisecond)
)

// Error carries an HTTP status code and a safe machine-readable reason.
type Error struct {
	Status int
	Reason string
}

func (e *Error) Error() string { return "MCP Events: " + e.Reason }

func failure(status int, reason string) error { return &Error{Status: status, Reason: reason} }

// MCPEventsArguments selects one archived conversation for change pings.
type MCPEventsArguments struct {
	ConversationID int64 `json:"conversation_id"`
	IncomingOnly   *bool `json:"incoming_only,omitempty"`
}

// Incoming reports whether owner-sent messages are excluded (default true).
func (a MCPEventsArguments) Incoming() bool { return a.IncomingOnly == nil || *a.IncomingOnly }

// MCPEventsDelivery specifies the signed HTTPS webhook callback.
type MCPEventsDelivery struct {
	Mode   string `json:"mode,omitempty"`
	URL    string `json:"url"`
	Secret string `json:"secret,omitempty"`
}

// MCPEventsSubscribeRequest registers or refreshes a webhook subscription.
type MCPEventsSubscribeRequest struct {
	Name      string             `json:"name"`
	Arguments MCPEventsArguments `json:"arguments"`
	Delivery  MCPEventsDelivery  `json:"delivery"`
	TTLMs     *int64             `json:"ttlMs,omitempty"`
}

// MCPEventsUnsubscribeRequest removes a webhook subscription by (name, arguments, delivery.url).
type MCPEventsUnsubscribeRequest struct {
	Name      string             `json:"name"`
	Arguments MCPEventsArguments `json:"arguments"`
	Delivery  MCPEventsDelivery  `json:"delivery"`
}

// MCPEventsUnsubscribeResult is the empty unsubscribe acknowledgment.
type MCPEventsUnsubscribeResult struct{}

// MCPEventsSubscribeResult is returned by POST /api/v1/mcp-events/subscribe.
type MCPEventsSubscribeResult struct {
	ID            string    `json:"id"`
	RefreshBefore time.Time `json:"refreshBefore"`
}

// Definition describes one MCP Events type for events/list.
type Definition struct {
	Name          string         `json:"name"`
	Description   string         `json:"description"`
	Delivery      []string       `json:"delivery"`
	InputSchema   map[string]any `json:"inputSchema"`
	PayloadSchema map[string]any `json:"payloadSchema"`
}

// Definitions returns the static SEP-3415 event catalog served by msgvault.
func Definitions() []Definition {
	return []Definition{{
		Name:        EventName,
		Description: "Signed content-free ping when new or updated recent messages appear in a subscribed conversation. Read list_changes with your own cursor after a ping.",
		Delivery:    []string{"webhook"},
		InputSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"conversation_id"},
			"properties": map[string]any{
				"conversation_id": map[string]any{
					"type":        "integer",
					"minimum":     1,
					"description": "Archived conversation ID to watch.",
				},
				"incoming_only": map[string]any{
					"type":        "boolean",
					"default":     true,
					"description": "When true (default), exclude messages sent by the archive owner.",
				},
			},
		},
		PayloadSchema: map[string]any{
			"type":                 "object",
			"additionalProperties": false,
			"required":             []string{"subscription_id"},
			"properties": map[string]any{
				"subscription_id": map[string]any{"type": "string"},
			},
		},
	}}
}

// DecodeSecret validates and decodes a Standard Webhooks signing secret ("whsec_<base64>").
func DecodeSecret(secret string) ([]byte, error) {
	encoded, ok := strings.CutPrefix(secret, "whsec_")
	if !ok {
		return nil, errors.New("invalid secret")
	}
	decoded, err := base64.StdEncoding.Strict().DecodeString(encoded)
	if err != nil || len(decoded) < 24 || len(decoded) > 64 || base64.StdEncoding.EncodeToString(decoded) != encoded {
		return nil, errors.New("invalid secret")
	}
	return decoded, nil
}

// ValidateCallbackURL enforces public HTTPS callbacks without credentials, fragments, or prohibited destinations.
func ValidateCallbackURL(raw string) error {
	if len(raw) > maxCallbackURLLen {
		return errors.New("callback URL exceeds maximum length")
	}
	target, err := url.Parse(raw)
	if err != nil || target.Scheme != "https" || target.Hostname() == "" ||
		target.User != nil || target.Fragment != "" || target.Opaque != "" || strings.Contains(raw, "#") {
		return errors.New("invalid callback")
	}
	if _, err := netguard.TargetPort(target); err != nil {
		return errors.New("invalid callback")
	}
	host := target.Hostname()
	if ip, err := netip.ParseAddr(host); err == nil {
		if netguard.ProhibitedIP(ip) {
			return errors.New("prohibited callback")
		}
		return nil
	}
	if netguard.ProhibitedHostname(host) {
		return errors.New("prohibited callback")
	}
	return nil
}

func clampTTL(ttlMs *int64) (time.Duration, error) {
	if ttlMs == nil {
		return defaultTTL, nil
	}
	if *ttlMs <= 0 {
		return 0, failure(http.StatusBadRequest, "invalid_ttl")
	}
	minMS := int64(minTTL / time.Millisecond)
	clamped := max(minMS, min(*ttlMs, MaxTTLMs))
	return time.Duration(clamped) * time.Millisecond, nil
}

func validateTarget(name string, args MCPEventsArguments, delivery MCPEventsDelivery, requireMode bool) error {
	if name == "" {
		return failure(http.StatusBadRequest, "invalid_params")
	}
	if name != EventName {
		return failure(http.StatusNotFound, "event")
	}
	if args.ConversationID <= 0 {
		return failure(http.StatusBadRequest, "invalid_arguments")
	}
	if delivery.Mode != "" && delivery.Mode != "webhook" {
		return failure(http.StatusBadRequest, "unsupported_delivery")
	}
	if (requireMode && delivery.Mode == "") || delivery.URL == "" || (requireMode && delivery.Secret == "") {
		return failure(http.StatusBadRequest, "invalid_delivery")
	}
	if err := ValidateCallbackURL(delivery.URL); err != nil {
		return failure(http.StatusBadRequest, "invalid_callback")
	}
	return nil
}

func validateSubscribe(req MCPEventsSubscribeRequest) ([]byte, time.Duration, error) {
	if err := validateTarget(req.Name, req.Arguments, req.Delivery, true); err != nil {
		return nil, 0, err
	}
	secret, err := DecodeSecret(req.Delivery.Secret)
	if err != nil {
		return nil, 0, failure(http.StatusBadRequest, "invalid_secret")
	}
	ttl, err := clampTTL(req.TTLMs)
	if err != nil {
		return nil, 0, err
	}
	return secret, ttl, nil
}

func validateUnsubscribe(req MCPEventsUnsubscribeRequest) error {
	return validateTarget(req.Name, req.Arguments, req.Delivery, false)
}

// Decode strictly unmarshals a JSON payload, rejecting unknown fields.
func Decode[T any](raw []byte) (T, error) {
	var req T
	if err := json.Unmarshal(raw, &req, json.RejectUnknownMembers(true)); err != nil {
		return req, failure(http.StatusBadRequest, "invalid_params")
	}
	return req, nil
}
