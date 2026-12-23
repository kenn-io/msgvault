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
		command := newMessageArchiveCommand(archived, backend)
		var output bytes.Buffer
		command.SetOut(&output)
		command.SetArgs([]string{"--message", "7", "--dry-run", "--whole-chat", "--json"})
		requirementsForTest.NoError(command.ExecuteContext(t.Context()))
		assertionsForTest.Equal(int64(7), backend.id)
		assertionsForTest.Equal(archived, *backend.change.Archived)
		assertionsForTest.True(backend.change.DryRun)
		assertionsForTest.True(backend.change.WholeChat)
		assertionsForTest.Contains(output.String(), `"dry_run":true`)
	}
	for _, tc := range []struct {
		archived bool
		args     []string
		exit     int
	}{
		{true, []string{"--message", "0"}, 3},
		{false, []string{"--message", "-1"}, 3},
		{true, []string{}, 2},
	} {
		backend := &cliArchiveBackend{}
		command := newMessageArchiveCommand(tc.archived, backend)
		command.SetArgs(tc.args)
		command.SetOut(&bytes.Buffer{})
		command.SetErr(&bytes.Buffer{})
		err := command.ExecuteContext(t.Context())
		requirementsForTest.EqualError(err, "--message must be a positive archived message ID")
		assertionsForTest.Equal(tc.exit, ExitCode(err), "%s %v", command.Name(), tc.args)
		assertionsForTest.Zero(backend.id)
	}

	failure := emailtags.Failure("remote_unknown", "Read current tags", &emailtags.MessageTagResult{Provider: "gmail", Tags: []string{"UNREAD"}}, nil)
	backend := &cliArchiveBackend{failure: failure}
	command := newMessageArchiveCommand(true, backend)
	var output bytes.Buffer
	command.SetOut(&output)
	command.SetErr(&bytes.Buffer{})
	command.SetArgs([]string{"--message", "7", "--json"})
	requirementsForTest.ErrorIs(command.ExecuteContext(t.Context()), failure)
	assertionsForTest.Contains(output.String(), `"error":"remote_unknown"`)
	assertionsForTest.Contains(output.String(), `"tags":["UNREAD"]`)
}
