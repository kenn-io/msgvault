package mime

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseWithRecoveryAndInlineBodyCount(t *testing.T) {
	raw := []byte("MIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=x\r\n\r\n--x\r\nContent-Type: text/plain\r\n\r\nBody\r\n--x\r\nContent-Type: text/html\r\nContent-Disposition: inline\r\nContent-ID: <part>\r\n\r\n<p>Inline</p>\r\n--x--\r\n")
	msg, count, err := ParseWithRecoveryAndInlineBodyCount(raw, "")
	require.NoError(t, err)
	assert.Empty(t, msg.Attachments)
	assert.Equal(t, 1, count)
}
