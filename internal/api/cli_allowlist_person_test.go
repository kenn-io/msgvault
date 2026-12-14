package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"go.kenn.io/msgvault/internal/agentgrant"
)

func TestCLIRunCommandAllowedPersonCreateGitHubOnly(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		args []string
		want bool
	}{
		{"separate login", []string{"person", "create", "--github", "octo-cat"}, true},
		{"joined login", []string{"person", "create", "--github=Octo-Cat"}, true},
		{"json and if-exists", []string{"person", "create", "--github", "octo-cat", "--json", "--if-exists", "return"}, true},
		{"forwarded logging flag", []string{"person", "create", "--github", "octo-cat", "--log-level", "debug"}, true},
		{"name only", []string{"person", "create", "--name", "x"}, false},
		{"no flags", []string{"person", "create"}, false},
		{"github with name", []string{"person", "create", "--github", "octo-cat", "--name", "x"}, false},
		{"github with email", []string{"person", "create", "--github=octo-cat", "--email", "a@example.com"}, false},
		{"github with publish", []string{"person", "create", "--github", "octo-cat", "--publish"}, false},
		{"invalid login", []string{"person", "create", "--github", "../octo"}, false},
		{"empty login", []string{"person", "create", "--github="}, false},
		{"empty if-exists", []string{"person", "create", "--github", "octo-cat", "--if-exists", ""}, true},
		{"bad if-exists", []string{"person", "create", "--github", "octo-cat", "--if-exists", "merge"}, false},
		{"positional", []string{"person", "create", "--github", "octo-cat", "extra"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, cliRunCommandAllowed(tc.args))
		})
	}
}

func TestDelegatedGrantsCannotRunPersonCreate(t *testing.T) {
	t.Parallel()
	grant := &agentgrant.Grant{Permissions: []agentgrant.Permission{
		agentgrant.PermissionDraftCreate, agentgrant.PermissionDraftEdit, agentgrant.PermissionDraftDelete,
	}}
	assert.False(t, delegatedCLIRunAdmitted([]string{"person", "create", "--github", "octo-cat"}, grant))
}
