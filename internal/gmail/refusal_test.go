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
		{"bad request", 400, "", true},
		{"gone", 410, "", true},
		{"message only", 403, `{"error":{"message":"forbidden"}}`, false},
		{"unauthorized", 401, "", false},
		{"request timeout", 408, "", false},
		{"scope", 403, `insufficient authentication scopes`, false},
		{"insufficient permissions", 403, `{"error":{"errors":[{"reason":"insufficientPermissions"}]}}`, false},
		{"server", 501, "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsRefusal(NewStatusError(tc.status, []byte(tc.body))))
		})
	}
}

func TestSameStatusErrorMessage(t *testing.T) {
	left := NewStatusError(403, []byte(`{"error":{"message":"denied","errors":[{"reason":"forbidden"}]}}`)).Error()
	reordered := NewStatusError(403, []byte(`{"error":{"errors":[{"reason":"forbidden"}],"message":"denied"}}`)).Error()
	different := NewStatusError(403, []byte(`{"error":{"message":"other","errors":[{"reason":"forbidden"}]}}`)).Error()
	assert.True(t, SameStatusErrorMessage(left, reordered))
	assert.False(t, SameStatusErrorMessage(left, different))
}
