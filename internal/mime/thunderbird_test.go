package mime

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDeletedInThunderbird(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"X-Mozilla-Status: 0001", false},
		{"X-Mozilla-Status: 0008", true},
		{"x-mozilla-status: 0009", true},
		{"X-Mozilla-Status: 7001", false},
		{"X-Mozilla-Status: 0010", false},
		{"X-Mozilla-Status2: 0008", false},
		{"X-Mozilla-Status: oops", false},
		{"X-Mozilla-Status: 8", false},
		{"X-Mozilla-Status: 0001\nX-Mozilla-Status: 0008", false},
		{"Subject: Example\n\nX-Mozilla-Status: 0008", false},
	} {
		assert.Equal(t, tc.want, DeletedInThunderbird([]byte(tc.raw+"\n\n")), tc.raw)
	}
}
