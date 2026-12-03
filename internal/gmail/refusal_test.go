package gmail

import (
	"errors"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestIsRefusal(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want bool
	}{
		{"forbidden", NewStatusError(403, []byte(`{"error":{"errors":[{"reason":"forbidden"}]}}`)), true},
		{"wrapped forbidden", fmt.Errorf("request {context}: %w", NewStatusError(403, []byte(`{"error":{"errors":[{"reason":"forbidden"}]}}`))), true},
		{"network failure", errors.New("network failure"), false},
		{"bad request", NewStatusError(400, nil), true},
		{"gone", NewStatusError(410, nil), true},
		{"message only", NewStatusError(403, []byte(`{"error":{"message":"forbidden"}}`)), false},
		{"unauthorized", NewStatusError(401, nil), false},
		{"scope", NewStatusError(403, []byte(`insufficient authentication scopes`)), false},
		{"insufficient permissions", NewStatusError(403, []byte(`{"error":{"errors":[{"reason":"insufficientPermissions"}]}}`)), false},
		{"server", NewStatusError(501, nil), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsRefusal(tc.err))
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
