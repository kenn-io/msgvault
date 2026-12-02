package gmail

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsRefusal(t *testing.T) {
	assert.False(t, IsRefusal(errors.New("network failure")))
	assert.True(t, IsRefusal(fmt.Errorf("request {context}: %w", NewStatusError(403, []byte(`{"error":{"errors":[{"reason":"forbidden"}]}}`)))))
	for _, tc := range []struct {
		name   string
		status int
		body   string
		want   bool
	}{
		{"forbidden", 403, `{"error":{"errors":[{"reason":"forbidden"}]}}`, true},
		{"message only", 403, `{"error":{"message":"forbidden"}}`, false},
		{"unauthorized", 401, "", false},
		{"request timeout", 408, "", false},
		{"scope", 403, `insufficient authentication scopes`, false},
		{"server", 501, "", false},
		{"quota", 403, `{"error":{"errors":[{"reason":"dailyLimitExceeded"}]}}`, false},
		{"domain policy", 403, `{"error":{"errors":[{"reason":"domainPolicy"}]}}`, false},
		{"API disabled", 403, `{"error":{"errors":[{"reason":"accessNotConfigured"}]}}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsRefusal(NewStatusError(tc.status, []byte(tc.body))))
		})
	}
}
