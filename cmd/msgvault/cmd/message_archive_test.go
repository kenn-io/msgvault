package cmd

import (
	"bytes"
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/emailtags"
)

type cliArchiveBackend struct {
	id      int64
	change  emailtags.ArchiveChange
	failure error
}

func (b *cliArchiveBackend) ArchiveMessage(_ context.Context, id int64, change emailtags.ArchiveChange) (*emailtags.ArchiveResult, error) {
	b.id, b.change = id, change
	if b.failure != nil {
		return nil, b.failure
	}
	return &emailtags.ArchiveResult{MessageID: id, Archived: *change.Archived, Changed: true, DryRun: change.DryRun}, nil
}
func TestArchiveMessageCommands(t *testing.T) {
	assertionsForTest := assert.New(t)
	requirementsForTest := require.New(t)
	for _, archived := range []bool{true, false} {
		backend := &cliArchiveBackend{}
		command := newMessageArchiveCommand(archived)
		var output bytes.Buffer
		command.SetOut(&output)
		command.SetArgs([]string{"--message", "7", "--dry-run", "--whole-chat", "--json"})
		requirementsForTest.NoError(command.ExecuteContext(replacingCLIGraph(t.Context(), graphValue[messageArchiveBackend](backend))))
		assertionsForTest.Equal(int64(7), backend.id)
		assertionsForTest.Equal(archived, *backend.change.Archived)
		assertionsForTest.True(backend.change.DryRun)
		assertionsForTest.True(backend.change.WholeChat)
		assertionsForTest.Contains(output.String(), `"dry_run":true`)
	}
	for _, args := range [][]string{{"--message", "0"}} {
		backend := &cliArchiveBackend{}
		command := newMessageArchiveCommand(true)
		command.SetArgs(args)
		command.SetOut(&bytes.Buffer{})
		command.SetErr(&bytes.Buffer{})
		requirementsForTest.Error(command.ExecuteContext(replacingCLIGraph(t.Context(), graphValue[messageArchiveBackend](backend))))
		assertionsForTest.Zero(backend.id)
	}

	failure := emailtags.Failure("remote_unknown", "Read current tags", &emailtags.MessageTagResult{Provider: "gmail", Tags: []string{"UNREAD"}}, nil)
	backend := &cliArchiveBackend{failure: failure}
	command := newMessageArchiveCommand(true)
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"--message", "7", "--json"})
	requirementsForTest.ErrorIs(command.ExecuteContext(replacingCLIGraph(t.Context(), graphValue[messageArchiveBackend](backend))), failure)
	assertionsForTest.Contains(output.String(), `"error":"remote_unknown"`)
	assertionsForTest.Contains(output.String(), `"tags":["UNREAD"]`)
}
