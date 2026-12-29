package clitest

import (
	"bytes"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

// HeadlessNativeArgLists returns the arguments that shell passes for each line.
// sh and pwsh run all lines in one process, because starting a shell is slow.
func HeadlessNativeArgLists(t *testing.T, shell, fixture string, lines ...string) [][]string {
	t.Helper()
	path, err := exec.LookPath(shell)
	if err != nil {
		t.Skipf("native shell unavailable: %s", shell)
	}
	var script strings.Builder
	var output []byte
	run := func(args ...string) {
		t.Helper()
		// #nosec G204 -- Only the three test shells below run generated fixture commands.
		command := exec.CommandContext(t.Context(), path, args...)
		if shell == "cmd" {
			command.Dir = filepath.Dir(fixture)
		}
		data, err := command.CombinedOutput()
		require.NoError(t, err, "%s", data)
		output = append(output, data...)
	}
	for _, line := range lines {
		tail := strings.TrimPrefix(strings.TrimPrefix(line, "'msgvault' "), "msgvault ")
		switch shell {
		case "cmd":
			run("/d", "/c", ".\\"+filepath.Base(fixture)+" argv "+tail)
		case "pwsh":
			script.WriteString("& '" + strings.ReplaceAll(fixture, "'", "''") + "' argv " + tail + "\n")
		case "sh":
			script.WriteString("\"$1\" argv " + tail + " || exit 1\n")
		}
	}
	switch shell {
	case "pwsh":
		run("-NoProfile", "-NonInteractive", "-Command", script.String())
	case "sh":
		run("-c", script.String(), "sh", filepath.ToSlash(fixture))
	}
	var lists [][]string
	decoder := jsontext.NewDecoder(bytes.NewReader(output))
	for decoder.PeekKind() == '[' {
		var args []string
		require.NoError(t, json.UnmarshalDecode(decoder, &args), "%s", output)
		lists = append(lists, args)
	}
	require.Len(t, lists, len(lines), "%s", output)
	return lists
}
