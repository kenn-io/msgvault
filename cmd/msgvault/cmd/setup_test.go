package cmd

import (
	"bufio"
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
)

func TestCreateNASBundle(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	bundleDir := filepath.Join(t.TempDir(), "nas-bundle")
	apiKey := "test-api-key-1234"
	port := 9090

	// Create a fake client_secret.json to copy
	secretsDir := t.TempDir()
	secretsPath := filepath.Join(secretsDir, "client_secret.json")
	secretsContent := `{"installed":{"client_id":"test"}}`
	require.NoError(os.WriteFile(secretsPath, []byte(secretsContent), 0600), "write secrets")

	err := createNASBundle(bundleDir, apiKey, secretsPath, port, "America/Vancouver")
	require.NoError(err, "createNASBundle")

	// Verify config.toml exists and contains API key
	configPath := filepath.Join(bundleDir, "config.toml")
	configData, err := os.ReadFile(configPath)
	require.NoError(err, "read config.toml")
	configStr := string(configData)
	assert.Contains(configStr, apiKey, "config.toml should contain the API key")
	assert.Contains(configStr, "0.0.0.0", "config.toml should bind to 0.0.0.0")
	assert.Contains(configStr, "[activity]\ntimezone = \"America/Vancouver\"")

	// Verify config.toml has secure permissions
	// Windows doesn't support Unix file permissions.
	info, err := os.Stat(configPath)
	require.NoError(err, "stat config.toml")
	if runtime.GOOS != "windows" {
		assert.Zero(info.Mode().Perm()&0077, "config.toml perm = %04o, want no group/other access", info.Mode().Perm())
	}

	// Verify client_secret.json was copied
	copiedSecrets := filepath.Join(bundleDir, "client_secret.json")
	copiedData, err := os.ReadFile(copiedSecrets)
	require.NoError(err, "read copied client_secret.json")
	assert.Equal(secretsContent, string(copiedData), "copied secrets")

	// Verify docker-compose.yml exists and contains port
	composePath := filepath.Join(bundleDir, "docker-compose.yml")
	composeData, err := os.ReadFile(composePath)
	require.NoError(err, "read docker-compose.yml")
	composeStr := string(composeData)
	assert.Contains(composeStr, "9090:8080", "docker-compose.yml should map port 9090:8080")
	assert.Contains(composeStr, "ghcr.io/kenn-io/msgvault", "docker-compose.yml should reference the msgvault image")
	assert.Contains(
		composeStr,
		`user: "${MSGVAULT_UID:?set it in .env}:${MSGVAULT_GID:?set it in .env}"`,
		"docker-compose.yml should run as the account in .env")
	assert.Contains(
		composeStr,
		"pull_policy: always",
		"docker-compose.yml should refresh the latest image during reconciliation",
	)
	assert.NotContains(composeStr, "healthcheck", "the image's own health check applies")
}

func TestCreateNASBundle_NoSecrets(t *testing.T) {
	require := require.New(t)

	assert := assert.New(t)
	bundleDir := filepath.Join(t.TempDir(), "nas-bundle")

	err := createNASBundle(bundleDir, "key", "", 8080, "")
	require.NoError(
		err, "createNASBundle")

	// config.toml and docker-compose.yml should exist
	_, err = os.Stat(filepath.Join(bundleDir, "config.toml"))
	require.NoError(
		err, "config.toml should exist")

	_, err = os.Stat(filepath.Join(bundleDir, "docker-compose.yml"))
	require.NoError(
		err, "docker-compose.yml should exist")

	// client_secret.json should NOT exist (no source path given)
	_, err = os.Stat(filepath.Join(bundleDir, "client_secret.json"))
	assert.True(os.IsNotExist(err), "client_secret.json should not exist when no secrets path given")

	// config.toml must not point at a credential the bundle does not hold
	cfgData, err := os.ReadFile(filepath.Join(bundleDir, "config.toml"))
	require.NoError(err, "read config.toml")
	assert.NotContains(string(cfgData), "[oauth]")
	assert.NotContains(string(cfgData), "[activity]")
}

// runSetupForTest runs the wizard against a fresh home directory with
// the given answers on stdin and returns the home directory and output.
func runSetupForTest(t *testing.T, answers string, timezoneResolver ...func() (string, error)) (string, string) {
	t.Helper()
	resolver := unavailableSetupTimezone
	if len(timezoneResolver) > 0 {
		resolver = timezoneResolver[0]
	}
	setSetupTimezone(t, resolver)
	home := t.TempDir()
	c := config.NewDefaultConfig()
	c.HomeDir = home
	c.Data.DataDir = home
	testCtx := withTestConfig(t, c)
	_ = testCtx

	var out bytes.Buffer
	cmd := &cobra.Command{}
	cmd.SetContext(testCtx)
	cmd.SetIn(strings.NewReader(answers))
	cmd.SetOut(&out)
	require.NoError(t, runSetup(cmd, nil))
	return home, out.String()
}

func unavailableSetupTimezone() (string, error) {
	return "", errors.New("test timezone unavailable")
}

func setSetupTimezone(t *testing.T, resolver func() (string, error)) {
	t.Helper()
	previous := resolveLocalTimezone
	resolveLocalTimezone = resolver
	t.Cleanup(func() { resolveLocalTimezone = previous })
}

func TestSetupWithoutGoogleCredentials(t *testing.T) {
	// Enter at the credential prompt, then "n" for the remote server.
	home, out := runSetupForTest(t, "\n\nn\n")

	assert.NotContains(t, out, "add-account")
	assert.Contains(t, out, "add-imap")
	_, err := os.Stat(filepath.Join(home, "nas-bundle"))
	assert.True(t, os.IsNotExist(err), "no NAS bundle without a remote")
}

func TestSetupPersistsDetectedActivityTimezone(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	home, _ := runSetupForTest(t, "\ny\ny\nnas\n\n", func() (string, error) { return "America/Vancouver", nil })
	persisted, err := config.Load(filepath.Join(home, "config.toml"), home)
	require.NoError(err)
	assert.Equal("America/Vancouver", persisted.Activity.Timezone)
	bundleConfig, err := os.ReadFile(filepath.Join(home, "nas-bundle", "config.toml"))
	require.NoError(err)
	assert.Contains(string(bundleConfig), "[activity]\ntimezone = \"America/Vancouver\"")
}

func TestSetupNASBundleSavesOnlyAChosenTimezone(t *testing.T) {
	for _, tc := range []struct {
		name, timezoneAnswer string
		want                 *time.Location
	}{
		{"nothing chosen leaves the NAS computer's zone", "", time.Local},
		{"typed UTC is a choice", "UTC", time.UTC},
	} {
		t.Run(tc.name, func(t *testing.T) {
			home, _ := runSetupForTest(t, "\n"+tc.timezoneAnswer+"\ny\nnas\n\n")
			bundle := filepath.Join(home, "nas-bundle")
			cfg, err := config.Load(filepath.Join(bundle, "config.toml"), bundle)
			require.NoError(t, err)
			assert.Same(t, tc.want, cfg.DayLocation())
		})
	}
}

func TestSetupActivityTimezoneRejectsLocal(t *testing.T) {
	setSetupTimezone(t, unavailableSetupTimezone)

	cfg := config.NewDefaultConfig()
	_, err := setupActivityTimezone(bufio.NewReader(strings.NewReader("Local\n")), cfg)
	require.Error(t, err)
	assert.ErrorContains(t, err, "host-dependent")
}

func TestSetupActivityTimezoneAllowsOverrideWhenDetectedMatchesCurrent(t *testing.T) {
	setSetupTimezone(t, func() (string, error) { return "UTC", nil })
	cfg := config.NewDefaultConfig()
	cfg.Activity.Timezone = "UTC"

	got, err := setupActivityTimezone(bufio.NewReader(strings.NewReader("America/Denver\n")), cfg)
	require.NoError(t, err)
	assert.Equal(t, "America/Denver", got)
}

func TestSetupDoesNotPersistHTTPForRuntimeRemoteURL(t *testing.T) { //nolint:paralleltest // process environment
	setSetupTimezone(t, unavailableSetupTimezone)
	require := require.New(t)
	assert := assert.New(t)
	home := t.TempDir()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = home
	cfg.Data.DataDir = home
	cfg.Remote.URL = "https://configured.example.test:8080"
	require.NoError(cfg.Save())

	t.Setenv("MSGVAULT_REMOTE_URL", "http://runtime.example.test:8080")
	runtimeConfig, err := config.Load("", home)
	require.NoError(err)
	cmd := &cobra.Command{}
	cmd.SetContext(withTestConfig(t, runtimeConfig))
	cmd.SetIn(strings.NewReader("\n\ny\n"))
	var output bytes.Buffer
	cmd.SetOut(&output)
	require.NoError(runSetup(cmd, nil))

	persisted, err := os.ReadFile(runtimeConfig.ConfigFilePath())
	require.NoError(err)
	assert.Contains(string(persisted), "https://configured.example.test:8080")
	assert.NotContains(string(persisted), "http://runtime.example.test:8080")
	assert.NotContains(string(persisted), "allow_insecure = true")
}

func TestSetupPersistsExplicitRemoteMatchingEnvironment(t *testing.T) { //nolint:paralleltest // process environment
	setSetupTimezone(t, unavailableSetupTimezone)
	require := require.New(t)
	assert := assert.New(t)
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	require.NoError(os.WriteFile(path, []byte("[remote]\nurl = 'https://old.example.test'\n"), 0o600))
	t.Setenv("MSGVAULT_REMOTE_URL", "http://archive.example.test:8080")
	t.Setenv("MSGVAULT_REMOTE_ALLOW_INSECURE", "true")
	cfg, err := config.Load(path, home)
	require.NoError(err)
	cmd := &cobra.Command{}
	cmd.SetContext(withTestConfig(t, cfg))
	cmd.SetIn(strings.NewReader("\n\nn\ny\narchive.example.test\n8080\n"))
	cmd.SetOut(&bytes.Buffer{})
	require.NoError(runSetup(cmd, nil))
	snapshot, err := config.ReadConfigFile(path)
	require.NoError(err)
	saved, err := config.LoadConfigFile(snapshot, home)
	require.NoError(err)
	assert.Equal("http://archive.example.test:8080", saved.Remote.URL)
	assert.True(saved.Remote.AllowInsecure)
	assert.NotEmpty(saved.Remote.APIKey)
}

func TestSetupWithGoogleCredentialsPrintsGmailSteps(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	secretsPath := filepath.Join(t.TempDir(), "client_secret.json")
	require.NoError(os.WriteFile(secretsPath, []byte(`{"installed":{}}`), 0600))

	home, out := runSetupForTest(t, secretsPath+"\n\nn\n")

	assert.Contains(out, "add-account")
	data, err := os.ReadFile(filepath.Join(home, "config.toml"))
	require.NoError(err, "setup should save config.toml")
	assert.Contains(string(data), "client_secret.json")
}

func TestCreateNASBundle_CopiesSecrets(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	tmpDir := t.TempDir()
	secretsPath := filepath.Join(tmpDir, "client_secret.json")
	require.NoError(os.WriteFile(secretsPath, []byte(`{"installed":{}}`), 0600), "write secrets")

	bundleDir := filepath.Join(t.TempDir(), "nas-bundle")
	err := createNASBundle(bundleDir, "key", secretsPath, 8080, "UTC")
	require.NoError(err, "createNASBundle")

	// client_secret.json should be copied with correct content
	copied := filepath.Join(bundleDir, "client_secret.json")
	data, err := os.ReadFile(copied)
	require.NoError(err, "client_secret.json should exist")
	assert.JSONEq(`{"installed":{}}`, string(data), "copied content")

	// config.toml should reference /data/client_secret.json
	cfgData, err := os.ReadFile(filepath.Join(bundleDir, "config.toml"))
	require.NoError(err, "read config.toml")
	assert.Contains(string(cfgData), `/data/client_secret.json`, "config.toml should reference /data/client_secret.json")
}

func TestCreateNASBundle_InvalidSecretPath(t *testing.T) {
	bundleDir := filepath.Join(t.TempDir(), "nas-bundle")

	err := createNASBundle(bundleDir, "key", "/nonexistent/secret.json", 8080, "UTC")
	require.Error(t, err, "createNASBundle should fail with nonexistent secrets path")
}

func TestGenerateAPIKey(t *testing.T) {
	require := require.New(t)
	assert := assert.New(t)
	key1, err := generateAPIKey()
	require.NoError(err, "generateAPIKey")

	// Should be 64 hex chars (32 bytes)
	assert.Len(key1, 64, "key length")

	// Should be different each time
	key2, err := generateAPIKey()
	require.NoError(err, "generateAPIKey")
	assert.NotEqual(key1, key2, "generateAPIKey should return unique keys")
}

func TestSetupAddAccountCommand(t *testing.T) {
	tests := []struct {
		name  string
		oauth config.OAuthConfig
		want  string
	}{
		{"none", config.OAuthConfig{}, ""},
		{"default secrets", config.OAuthConfig{ClientSecrets: "/c.json"}, "msgvault add-account you@example.com"},
		{"default command", config.OAuthConfig{ClientSecretsCommand: []string{"secret-store"}}, "msgvault add-account you@example.com"},
		{"named command", config.OAuthConfig{Apps: map[string]config.OAuthApp{"work": {ClientSecretsCommand: []string{"secret-store"}}}}, "msgvault add-account you@example.com --oauth-app 'work'"},
		{"service account", config.OAuthConfig{ServiceAccountKey: "/sa.json"}, "msgvault add-account you@example.com"},
		{
			"named apps only",
			config.OAuthConfig{Apps: map[string]config.OAuthApp{
				"work":  {ClientSecrets: "/w.json"},
				"empty": {},
			}},
			"msgvault add-account you@example.com --oauth-app 'work'",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert.Equal(t, tt.want, setupAddAccountCommand(&tt.oauth))
		})
	}
}

func TestPrintSetupNextStepsExportNeedsBundledSecrets(t *testing.T) {
	assert := assert.New(t)
	const named = "msgvault add-account you@example.com --oauth-app 'work'"

	var withSecrets bytes.Buffer
	printSetupNextSteps(&withSecrets, "msgvault add-account you@example.com", true, true, false, "")
	assert.Contains(withSecrets.String(), "msgvault export-token")

	var namedOnly bytes.Buffer
	printSetupNextSteps(&namedOnly, named, true, false, false, "work")
	assert.Contains(namedOnly.String(), "msgvault export-token")
	assert.Contains(namedOnly.String(), "Configure the same OAuth app")
	assert.Contains(namedOnly.String(), "On the NAS, after token upload, bind the account to this app with:\n     msgvault add-account you@example.com --oauth-app 'work'")
}

func TestSetupUsesServiceAccountForSelectedCredential(t *testing.T) {
	for _, tc := range []struct {
		name  string
		oauth config.OAuthConfig
		want  bool
	}{
		{name: "default service account", oauth: config.OAuthConfig{ServiceAccountKey: "/keys/default.json"}, want: true},
		{name: "default client takes precedence", oauth: config.OAuthConfig{ClientSecretsCommand: []string{"secret-store"}, Apps: map[string]config.OAuthApp{"work": {ServiceAccountKey: "/keys/work.json"}}}},
		{name: "named service account", oauth: config.OAuthConfig{Apps: map[string]config.OAuthApp{"work": {ServiceAccountKey: "/keys/work.json"}}}, want: true},
		{name: "named OAuth client", oauth: config.OAuthConfig{Apps: map[string]config.OAuthApp{"work": {ClientSecrets: "/keys/client.json"}}}},
		{name: "no credential"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert.Equal(t, tc.want, setupUsesServiceAccount(&tc.oauth))
		})
	}
}

func TestPrintSetupNextStepsServiceAccountDoesNotExportToken(t *testing.T) {
	var output bytes.Buffer
	printSetupNextSteps(&output, "msgvault add-account you@example.com", true, false, true, "")

	assert.Contains(t, output.String(), "service-account key")
	assert.Contains(t, output.String(), "mint tokens on demand")
	assert.NotContains(t, output.String(), "msgvault export-token")
}

func TestCreateNASBundle_RebuildWithoutSecretsRemovesOldCopy(t *testing.T) {
	require := require.New(t)
	secretsPath := filepath.Join(t.TempDir(), "client_secret.json")
	require.NoError(os.WriteFile(secretsPath, []byte(`{"installed":{}}`), 0600))
	bundleDir := filepath.Join(t.TempDir(), "nas-bundle")

	require.NoError(createNASBundle(bundleDir, "key", secretsPath, 8080, "UTC"))
	require.NoError(createNASBundle(bundleDir, "key", "", 8080, "UTC"))

	_, err := os.Stat(filepath.Join(bundleDir, "client_secret.json"))
	assert.True(t, os.IsNotExist(err), "rebuild without secrets should remove the old copy")
}

func TestPrintSetupNextStepsOmitsLocalImportForRemote(t *testing.T) {
	var local, remote bytes.Buffer
	printSetupNextSteps(&local, "", false, false, false, "")
	printSetupNextSteps(&remote, "", true, false, false, "")

	assert.Contains(t, local.String(), "import-mbox")
	assert.NotContains(t, remote.String(), "import-mbox")
}

func TestSetupReplacesClientCommandWithFile(t *testing.T) {
	setSetupTimezone(t, unavailableSetupTimezone)
	assert := assert.New(t)
	require := require.New(t)
	home := t.TempDir()
	path := filepath.Join(home, "config.toml")
	require.NoError(os.WriteFile(path, []byte("[oauth]\nclient_secrets_command = [\n \"secret-store\", \"client\"\n] # selected source\n[remote]\nurl = \"https://archive.example\"\n"), 0600))
	secrets := filepath.Join(home, "client.json")
	require.NoError(os.WriteFile(secrets, []byte(`{"installed":{"client_id":"example-client"}}`), 0600))
	cfg := config.NewDefaultConfig()
	cfg.HomeDir, cfg.Data.DataDir = home, home
	cfg.OAuth.ClientSecretsCommand = []string{"secret-store", "client"}
	cfg.Remote.URL = "https://archive.example"
	cmd := &cobra.Command{}
	cmd.SetContext(withTestConfig(t, cfg))
	cmd.SetIn(strings.NewReader("n\n" + secrets + "\n\nn\n"))
	cmd.SetOut(&bytes.Buffer{})
	require.NoError(runSetup(cmd, nil))
	snapshot, err := config.ReadConfigFile(path)
	require.NoError(err)
	persisted, err := config.LoadConfigFile(snapshot, home)
	require.NoError(err)
	assert.Nil(persisted.OAuth.ClientSecretsCommand)
	assert.Equal(cfg.OAuth.ClientSecrets, persisted.OAuth.ClientSecrets)
	assert.Equal("https://archive.example", persisted.Remote.URL)
}
