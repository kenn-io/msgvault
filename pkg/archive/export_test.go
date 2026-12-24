package archive

import (
	"testing"

	"go.kenn.io/msgvault/internal/slack"
)

// WithoutSlackPacing drops Slack's request pacing until the test ends, for tests
// that sync from a local server.
func WithoutSlackPacing(t *testing.T) {
	t.Helper()
	previous := newSlackClient
	newSlackClient = func(baseURL, token string) *slack.Client {
		return previous(baseURL, token).WithoutRateLimits()
	}
	t.Cleanup(func() { newSlackClient = previous })
}
