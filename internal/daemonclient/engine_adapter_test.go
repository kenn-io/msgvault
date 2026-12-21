package daemonclient

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/search"
)

func TestFastSearchScopedQueryStringIncludesMessageTypes(t *testing.T) {
	assert := assert.New(t)

	filterOnly := fastSearchScopedQueryString(
		search.Parse("message_type:sms"),
		"message_type:sms",
	)
	assert.Equal("message_type:sms", filterOnly)

	withFilter := fastSearchScopedQueryString(
		search.Parse("lunch"),
		"lunch",
	)
	assert.Equal("lunch", withFilter)
}

func TestFastSearchScopedQueryStringEmptyQuery(t *testing.T) {
	for _, q := range []*search.Query{nil, search.Parse("")} {
		got := fastSearchScopedQueryString(q, "")
		assert.Empty(t, got)
		if q != nil {
			assert.Empty(t, q.MessageTypes)
		}
	}
}
