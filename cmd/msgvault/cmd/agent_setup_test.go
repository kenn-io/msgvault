package cmd

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/BurntSushi/toml"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/kit/agentsetup"
)

func TestAgentSetup(t *testing.T) {
	home := t.TempDir()
	setTestHome(t, home)
	t.Setenv("PATH", t.TempDir())
	opts := agentsetup.Options{Agents: []string{"gemini"}, SetupCommand: "msgvault agent setup", Items: agentSetupItems}
	report, err := agentsetup.Run(t.Context(), opts)
	require.NoError(t, err)
	require.Len(t, report.Rows, 1)
}

func TestAgentSetupOnlyCodexRecordsEnvironment(t *testing.T) {
	home := t.TempDir()
	setTestHome(t, home)
	t.Setenv("PATH", t.TempDir())
	t.Setenv("GEMINI_CLI_HOME", home)
	remoteVars := []string{
		"MSGVAULT_REMOTE_URL", "MSGVAULT_REMOTE_ALLOW_INSECURE",
		"MSGVAULT_REMOTE_API_KEY", "MSGVAULT_REMOTE_API_KEY_FILE", "MSGVAULT_REMOTE_API_KEY_ENV",
	}
	for _, name := range remoteVars {
		t.Setenv(name, "")
		require.NoError(t, os.Unsetenv(name))
	}
	t.Setenv("ARCHIVE_TOKEN", "example-secret")
	t.Chdir(t.TempDir())
	cwd, err := os.Getwd()
	require.NoError(t, err)
	for _, tc := range []struct {
		name, value               string
		want                      map[string]string
		keySource                 string
		brokenConfig, invalidBool bool
	}{
		{name: "default"},
		{name: "relative", value: "mail", want: map[string]string{"MSGVAULT_HOME": filepath.Join(cwd, "mail")}, keySource: "env"},
		{name: "tilde", value: "~/my mail", want: map[string]string{"MSGVAULT_HOME": filepath.Join(home, "my mail")}, keySource: "env"},
		{name: "broken config", keySource: "env", brokenConfig: true},
		{name: "invalid boolean", keySource: "env", invalidBool: true},
		{name: "remote key from config", keySource: "config"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			claude := t.TempDir()
			t.Setenv("CLAUDE_CONFIG_DIR", claude)
			codex := t.TempDir()
			t.Setenv("CODEX_HOME", codex)
			t.Setenv("MSGVAULT_HOME", tc.value)
			if tc.brokenConfig {
				dir := t.TempDir()
				t.Setenv("MSGVAULT_HOME", dir)
				tc.want = map[string]string{"MSGVAULT_HOME": dir}
				require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[remote"), 0o600))
			}
			if tc.invalidBool {
				t.Setenv("MSGVAULT_REMOTE_ALLOW_INSECURE", "invalid")
			}
			var wantVars []string
			if tc.keySource != "" {
				t.Setenv("MSGVAULT_REMOTE_URL", "https://archive.example.com")
				if tc.keySource == "config" {
					dir := filepath.Join(home, ".msgvault")
					require.NoError(t, os.MkdirAll(dir, 0o700))
					require.NoError(t, os.WriteFile(filepath.Join(dir, "config.toml"), []byte("[remote]\napi_key_env = \"ARCHIVE_TOKEN\"\n"), 0o600))
				} else {
					t.Setenv("MSGVAULT_REMOTE_API_KEY_ENV", "ARCHIVE_TOKEN")
				}
				wantVars = slices.Concat(remoteVars, []string{"ARCHIVE_TOKEN"})
			}
			opts := agentsetup.Options{Agents: []string{"claude", "codex", "gemini"}, SetupCommand: "msgvault agent setup", Items: agentSetupItems}
			_, err := agentsetup.Run(t.Context(), opts)
			require.NoError(t, err)
			type config struct {
				Servers map[string]struct {
					Env     map[string]string `toml:"env" json:"env"`
					EnvVars []string          `toml:"env_vars" json:"env_vars"`
				} `toml:"mcp_servers" json:"mcpServers"`
			}
			var cfg config
			_, err = toml.DecodeFile(filepath.Join(codex, "config.toml"), &cfg)
			require.NoError(t, err)
			require.Contains(t, cfg.Servers, "msgvault")
			assert.Equal(t, tc.want, cfg.Servers["msgvault"].Env)

			assert.ElementsMatch(t, wantVars, cfg.Servers["msgvault"].EnvVars)

			for _, path := range []string{filepath.Join(claude, ".claude.json"), filepath.Join(home, ".gemini", "settings.json")} {
				data, err := os.ReadFile(path)
				require.NoError(t, err)
				var other config
				require.NoError(t, json.Unmarshal(data, &other))
				require.Contains(t, other.Servers, "msgvault")
				assert.Nil(t, other.Servers["msgvault"].Env)
				assert.Nil(t, other.Servers["msgvault"].EnvVars)
			}
		})
	}
}

func TestAgentSetupCustomRootsAndModifiedSkill(t *testing.T) {
	home := t.TempDir()
	claude := t.TempDir()
	codex := t.TempDir()
	setTestHome(t, home)
	t.Setenv("CLAUDE_CONFIG_DIR", claude)
	t.Setenv("CODEX_HOME", codex)
	t.Setenv("PATH", t.TempDir())
	opts := agentsetup.Options{Agents: []string{"claude", "codex"}, SetupCommand: "msgvault agent setup", Items: agentSetupItems}
	_, err := agentsetup.Run(t.Context(), opts)
	require.NoError(t, err)
	claudeSkill := filepath.Join(claude, "skills", "msgvault-search", "SKILL.md")
	codexSkill := filepath.Join(codex, "skills", "msgvault-search", "SKILL.md")
	require.FileExists(t, claudeSkill)
	require.FileExists(t, codexSkill)
	require.NoError(t, os.WriteFile(claudeSkill, []byte("claude custom"), 0o600))
	require.NoError(t, os.WriteFile(codexSkill, []byte("codex custom"), 0o600))
	report, err := agentsetup.Run(t.Context(), opts)
	require.NoError(t, err)
	assert.Equal(t, agentsetup.StateModified, report.Rows[0].State)
	assert.Contains(t, report.Rows[0].Reason, "has no msgvault marker")
	assert.Equal(t, "Move "+claudeSkill+" aside; then run msgvault agent setup --agent claude (overwrites other marked skills)", report.Rows[0].NextStep)
	content, err := os.ReadFile(codexSkill)
	require.NoError(t, err)
	assert.Equal(t, "codex custom", string(content))
}

func TestAgentSetupSelectsInstalledAgents(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell stub requires Unix")
	}
	home := t.TempDir()
	setTestHome(t, home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, ".claude"))
	t.Setenv("CODEX_HOME", filepath.Join(home, ".codex"))
	bin := t.TempDir()
	t.Setenv("PATH", bin)
	status, err := checkAgentSetup(t.Context())
	require.NoError(t, err)
	assert.Empty(t, status.Rows)
	require.NoError(t, os.WriteFile(filepath.Join(bin, "claude"), []byte("#!/bin/sh\nexit 1\n"), 0o755))
	status, err = checkAgentSetup(t.Context())
	require.NoError(t, err)
	require.Len(t, status.Rows, 2)
	assert.NoDirExists(t, filepath.Join(home, ".claude"))
	assert.NoDirExists(t, filepath.Join(home, ".codex"))
}
