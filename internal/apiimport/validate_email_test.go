package apiimport

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeEmail(t *testing.T) {
	for _, tc := range []struct{ input, want, errorText string }{
		{` "Robin Guest"@Example.org `, `"robin guest"@example.org`, ""},
		{"Guest <guest@example.org>", "", "must be one email address without a display name"},
		{"", "", "is required"},
		{"\xff@example.org", "", "must be valid UTF-8"},
		{"a\x00@example.org", "", "must not contain NUL"},
	} {
		t.Run(tc.input, func(t *testing.T) {
			got, err := NormalizeEmail("email", tc.input)
			if tc.errorText != "" {
				require.ErrorIs(t, err, ErrValidation)
				assert.ErrorContains(t, err, tc.errorText)
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, tc.want, got)
		})
	}
}
