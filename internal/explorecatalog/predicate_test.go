package explorecatalog

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseConversationScope(t *testing.T) {
	t.Parallel()
	scope, err := ParseConversationScope([]string{"source:2", "conversation:9007199254740993"})
	require.NoError(t, err)
	assert.Equal(t, []ScopeValue{
		{Value: "source:2", ID: 2, IsSource: true},
		{Value: "conversation:9007199254740993", ID: 9007199254740993},
	}, scope)
	for _, value := range []string{"source:0", "conversation:-1", "conversation:x", "room:42", "conversation:", "42", "source:2:3", "source:9223372036854775808"} {
		_, err := ParseConversationScope([]string{"source:2", value})
		assert.Error(t, err, value)
	}
}
