package mime

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDeletedInThunderbird(t *testing.T) {
	const status2 = "X-Mozilla-Status2: 00000000\n"
	for _, tc := range []struct {
		raw  string
		want bool
	}{
		{"X-Mozilla-Status: 0008\n" + status2, true},
		{"X-Mozilla-Status: 0009\r\nX-Mozilla-Status2: 10000000\r\nX-Mozilla-Keys: \r\n", true},
		{"X-Mozilla-Status: 100F\n" + status2, true},
		{"X-Mozilla-Status: 100b\n" + status2, true},
		{"X-Mozilla-Status: 0001\n" + status2, false},
		{"X-Mozilla-Status: 8017\n" + status2, false},
		{"X-Mozilla-Status: 0001\nX-Mozilla-Status2: 00000008\n", false},
		{"X-Mozilla-Status: 0001\n" + status2 + "X-Mozilla-Status: 0009\n" + status2, false},
		// Copies of the headers that Thunderbird did not write at the top of its file.
		{"Received: from mail.example.com\nX-Mozilla-Status: 0009\n" + status2, false},
		{"X-GM-THRID: 1\nX-Mozilla-Status: 0009\n" + status2, false},
		{"\nX-Mozilla-Status: 0009\n" + status2, false},
		{"X-Mozilla-Status: 0009\nSubject: Example\n" + status2, false},
		{"X-Mozilla-Status: 0009\n", false},
		{"X-Mozilla-Status: 9\n" + status2, false},
		{"X-Mozilla-Status: 00009\n" + status2, false},
		{"X-Mozilla-Status: 0009\nX-Mozilla-Status2: 0\n", false},
	} {
		assert.Equal(t, tc.want, DeletedInThunderbird([]byte(tc.raw+"Subject: Example\n\nBody\n")), "%q", tc.raw)
	}
}
