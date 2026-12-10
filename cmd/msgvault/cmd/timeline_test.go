package cmd

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/timeline"
)

type stubTimelineClient struct {
	gotReq   timeline.Request
	result   *timeline.Timeline
	markdown string
	err      error
}

func (s *stubTimelineClient) Timeline(_ context.Context, req timeline.Request) (*timeline.Timeline, string, error) {
	s.gotReq = req
	return s.result, s.markdown, s.err
}

func TestTimelineCommand(t *testing.T) {
	origOpen := timelineOpen
	t.Cleanup(func() { timelineOpen = origOpen })

	t.Run("markdown default forwards explicit zero before/after and sanitizes terminal escapes", func(t *testing.T) {
		stub := &stubTimelineClient{markdown: "# Timeline 2026-10-22\n\x1b[2J\x1b[H- 14:00 [email] Alice — Ready\n"}
		timelineOpen = func(context.Context) (timelineClient, func(), error) {
			return stub, func() {}, nil
		}
		cmd := newTimelineCommand()
		var stdout, stderr bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		cmd.SetArgs([]string{"--around", "msg:42", "--before", "0", "--after", "0"})
		require.NoError(t, cmd.ExecuteContext(t.Context()))
		assert.Equal(t, "# Timeline 2026-10-22\n- 14:00 [email] Alice — Ready\n", stdout.String())
		assert.NotContains(t, stdout.String(), "\x1b")
		assert.Equal(t, "markdown", stub.gotReq.Format)
		assert.Equal(t, "msg:42", stub.gotReq.Around)
		assert.True(t, stub.gotReq.BeforeSet)
		assert.Zero(t, stub.gotReq.Before)
		assert.True(t, stub.gotReq.AfterSet)
		assert.Zero(t, stub.gotReq.After)
	})

	t.Run("json output prints compact JSON", func(t *testing.T) {
		stub := &stubTimelineClient{
			result: &timeline.Timeline{Mode: timeline.ModeDay},
		}
		timelineOpen = func(context.Context) (timelineClient, func(), error) {
			return stub, func() {}, nil
		}
		cmd := newTimelineCommand()
		var stdout bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetArgs([]string{"--date", "2026-10-22", "--json"})
		require.NoError(t, cmd.ExecuteContext(t.Context()))
		assert.Equal(t, "json", stub.gotReq.Format)
		assert.Contains(t, stdout.String(), `"mode":"day"`)
	})

	t.Run("rejects explicit zero days", func(t *testing.T) {
		cmd := newTimelineCommand()
		cmd.SilenceUsage = true
		cmd.SilenceErrors = true
		cmd.SetArgs([]string{"--days", "0"})
		assert.Error(t, cmd.ExecuteContext(t.Context()))
	})

	t.Run("ambiguous reference prints candidates to stderr", func(t *testing.T) {
		stub := &stubTimelineClient{
			err: &timeline.ErrAmbiguousReference{
				Candidates: []timeline.Candidate{
					{PersonID: 7, DisplayName: "Alice North", Address: "alice@example.test"},
					{ParticipantID: 19, DisplayName: "Alice South", Address: "alice.s@example.test"},
				},
			},
		}
		timelineOpen = func(context.Context) (timelineClient, func(), error) {
			return stub, func() {}, nil
		}
		cmd := newTimelineCommand()
		cmd.SilenceUsage = true
		cmd.SilenceErrors = true
		var stdout, stderr bytes.Buffer
		cmd.SetOut(&stdout)
		cmd.SetErr(&stderr)
		cmd.SetArgs([]string{"--with", "Alice"})
		err := cmd.ExecuteContext(t.Context())
		require.Error(t, err)
		assert.Empty(t, stdout.String())
		assert.Contains(t, stderr.String(), "person:7\tAlice North\talice@example.test")
		assert.Contains(t, stderr.String(), "participant:19\tAlice South\talice.s@example.test")
	})

	t.Run("timeline is permitted in agent-delegated mode", func(t *testing.T) {
		cmd, _, err := rootCmd.Find([]string{"timeline"})
		require.NoError(t, err)
		assert.True(t, agentDelegatedCapable(cmd))
	})
}
