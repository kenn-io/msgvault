package cmd

import (
	"context"
	"errors"
	"slices"
	"strings"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/apiprotocol"
	"go.kenn.io/msgvault/internal/daemonclient"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
)

func mcpDraftCommands(delegated bool) []string {
	commands := []string{api.DraftCompose, api.DraftDelete, api.DraftEdit, api.DraftForward, api.DraftGet, api.DraftRecover, api.DraftReply, api.DraftSendAs}
	if delegated {
		commands = slices.DeleteFunc(commands, func(command string) bool { return !agentDelegatedCommand(command) })
	}
	return commands
}

type daemonMCPDraftRunner struct{ client *daemonclient.Client }

func (r daemonMCPDraftRunner) RunDraftCommand(ctx context.Context, request apiprotocol.DraftRequest) (mcpserver.DraftCommandResult, error) {
	var stdout, stderr strings.Builder
	err := r.client.RunDraft(ctx, request, func(stream, data string) error {
		switch stream {
		case cliStreamStdout:
			stdout.WriteString(data)
		case cliStreamStderr:
			stderr.WriteString(data)
		}
		return nil
	})
	result := mcpserver.DraftCommandResult{Stdout: stdout.String(), Stderr: stderr.String()}
	if _, reported := errors.AsType[*daemonclient.CLIRunError](err); reported {
		return result, &mcpserver.DraftCommandError{Message: err.Error(), Stderr: result.Stderr}
	}
	return result, err
}
