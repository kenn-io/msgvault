package api

import (
	"testing"

	"github.com/stretchr/testify/assert"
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
		{"no flags", []string{"person", "create"}, false},
		{"github with name", []string{"person", "create", "--github", "octo-cat", "--name", "x"}, false},
		{"invalid login", []string{"person", "create", "--github", "../octo"}, false},
		{"bad if-exists", []string{"person", "create", "--github", "octo-cat", "--if-exists", "merge"}, false},
		{"positional", []string{"person", "create", "--github", "octo-cat", "extra"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, cliRunCommandAllowed(tc.args))
		})
	}
}
