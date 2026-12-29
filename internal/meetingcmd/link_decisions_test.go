package meetingcmd

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/store"
)

type meetingDecisionClient struct {
	meetingRecordClient

	args []string
}

func (c *meetingDecisionClient) DecideMeetingLink(_ context.Context, left, right, decision string) (store.MeetingLinkDecisionResult, error) {
	c.args = []string{left, right, decision}
	state := map[string]string{"link": "link", "unlink": "split", "clear": "automatic"}[decision]
	return store.MeetingLinkDecisionResult{Left: left, Right: right, State: state}, nil
}

func TestMeetingDecisionCLIOutput(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	for _, tc := range []struct{ action, decision, output string }{
		{"link", "link", "Saved link: msg:3 evt:7@20270314\n"},
		{"unlink", "unlink", "Saved split: msg:3 evt:7@20270314\n"},
		{"reset-link", "clear", "No saved choice: msg:3 evt:7@20270314\n"},
	} {
		client := &meetingDecisionClient{}
		command := New(Runtime{Open: func(context.Context) (mcp.MeetingBackend, func(), error) { return client, func() {}, nil }})
		var out bytes.Buffer
		command.SetOut(&out)
		command.SetArgs([]string{tc.action, "msg:3", "evt:7@20270314"})
		require.NoError(command.ExecuteContext(t.Context()))
		assert.Equal(tc.output, out.String())
		assert.Equal([]string{"msg:3", "evt:7@20270314", tc.decision}, client.args)
	}
}
