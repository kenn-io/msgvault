package querytest

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/query"
)

func TestMockEngineGetMessage(t *testing.T) {
	message := &query.MessageDetail{ID: 1}
	for _, tc := range []struct {
		name     string
		messages map[int64]*query.MessageDetail
		want     *query.MessageDetail
	}{
		{name: "found", messages: map[int64]*query.MessageDetail{1: message}, want: message},
		{name: "missing from populated map", messages: map[int64]*query.MessageDetail{2: {ID: 2}}},
		{name: "unconfigured"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			engine := &MockEngine{Messages: tc.messages}
			got, err := engine.GetMessage(t.Context(), 1)
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
