package cmd

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/spf13/pflag"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/testutil"
)

const feedCommandsAtom = `<?xml version="1.0" encoding="utf-8"?>
<feed xmlns="http://www.w3.org/2005/Atom">
  <title>Example Project releases</title>
  <link href="https://example.com/"/>
  <id>urn:example:releases</id>
  <updated>2026-11-07T15:00:00Z</updated>
  <entry>
    <title>Example Project 1.2.0</title>
    <link href="https://example.com/releases/1.2.0"/>
    <id>urn:example:release:1.2.0</id>
    <updated>2026-11-07T15:00:00Z</updated>
    <content type="html">Faster widgetsync.</content>
  </entry>
</feed>`

// runRootForTest runs one msgvault command line in this process and returns
// its stdout.
func runRootForTest(t *testing.T, home string, args ...string) (string, error) {
	t.Helper()
	var stdout bytes.Buffer
	err := executeRootForTest(t.Context(), nil, &stdout, io.Discard, append([]string{"--home", home}, args...)...)
	return stdout.String(), err
}

// runChildCommandForTest runs a command that the daemon would start as a child
// process in this process instead, with the child's arguments and environment.
func runChildCommandForTest(ctx context.Context, child *exec.Cmd) (stdout, stderr string, err error) {
	previous := os.Environ()
	defer func() { err = errors.Join(err, replaceEnvironment(previous)) }()
	if err := replaceEnvironment(child.Environ()); err != nil {
		return "", "", err
	}
	// The child checks that these name its parent process.
	for _, name := range []string{backupScannerEnv, buildCacheDaemonSubprocessEnv} {
		if os.Getenv(name) == strconv.Itoa(os.Getpid()) {
			if err := os.Setenv(name, strconv.Itoa(os.Getppid())); err != nil {
				return "", "", err
			}
		}
	}
	var out, errOut bytes.Buffer
	err = executeRootForTest(ctx, nil, &out, &errOut, child.Args[1:]...)
	return out.String(), errOut.String(), err
}

func replaceEnvironment(environment []string) error {
	os.Clearenv()
	for _, entry := range environment {
		// Windows keeps entries such as "=C:=C:\\dir", which cannot be set.
		if name, value, _ := strings.Cut(entry, "="); name != "" {
			if err := os.Setenv(name, value); err != nil {
				return err
			}
		}
	}
	return nil
}

// executeRootForTest runs one command line on the shared root command and
// restores the root afterward.
func executeRootForTest(ctx context.Context, stdin io.Reader, stdout, stderr io.Writer, args ...string) error {
	// Find needs the canonical command paths before executeRootContext runs.
	ensureCommandGrammar(rootCmd)
	command, _, err := rootCmd.Find(args)
	if err != nil {
		return fmt.Errorf("find command: %w", err)
	}
	homeFlag := rootCmd.PersistentFlags().Lookup("home")
	previousHome, previousHomeChanged := homeFlag.Value.String(), homeFlag.Changed
	prevIn, prevOut, prevErr := rootCmd.InOrStdin(), rootCmd.OutOrStdout(), rootCmd.ErrOrStderr()
	defer func() {
		command.Flags().VisitAll(func(flag *pflag.Flag) {
			// A slice flag's DefValue is the text "[]"; setting it would
			// store that text as an element.
			if slice, ok := flag.Value.(pflag.SliceValue); ok {
				_ = slice.Replace(nil)
			} else {
				_ = flag.Value.Set(flag.DefValue)
			}
			flag.Changed = false
		})
		_ = homeFlag.Value.Set(previousHome)
		homeFlag.Changed = previousHomeChanged
		rootCmd.SetIn(prevIn)
		rootCmd.SetOut(prevOut)
		rootCmd.SetErr(prevErr)
		rootCmd.SetArgs(nil)
	}()
	// Tests that run a global command, such as search, under a throwaway root
	// leave that root as its parent, and its canceled context becomes the
	// command's. Hand each global command back to the real root.
	for _, child := range slices.Clone(rootCmd.Commands()) {
		if child.Parent() != rootCmd {
			rootCmd.RemoveCommand(child)
			rootCmd.AddCommand(child)
		}
	}
	rootCmd.SetIn(stdin)
	rootCmd.SetOut(stdout)
	rootCmd.SetErr(stderr)
	rootCmd.SetArgs(args)
	return executeRootContext(ctx, rootCmd)
}

func TestFeedCommandsEndToEnd(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	st := testutil.NewTestStore(t)
	adapter := &storeAPIAdapter{store: st, config: sourceTestConfig(t)}
	run := func(args ...string) (string, error) {
		out, _, err := runDaemonSource(t.Context(), t, adapter, args...)
		return out, err
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/releases.atom" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("If-None-Match") == `"v1"` {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.Header().Set("ETag", `"v1"`)
		_, _ = w.Write([]byte(feedCommandsAtom))
	}))
	t.Cleanup(server.Close)
	feedURL := server.URL + "/releases.atom"

	out, err := run("source", "feeds", "add", feedURL)
	require.NoError(err)
	assert.Contains(out, "Example Project releases: 1 new of 1 items")

	out, err = run("source", "feeds", "list")
	require.NoError(err)
	assert.Contains(out, "Example Project releases")
	assert.Contains(out, feedURL)

	out, err = run("source", "feeds", "sync")
	require.NoError(err)
	assert.Contains(out, "Example Project releases: unchanged")

	out, err = run("source", "feeds", "add", server.URL+"/missing.atom")
	require.Error(err, "a URL that is not a feed fails the command")
	assert.Contains(out, "failed")

	out, err = run("source", "feeds", "remove", feedURL)
	require.NoError(err)
	assert.Contains(out, "Stopped following")
	out, err = run("source", "feeds", "list")
	require.NoError(err)
	assert.Contains(out, "No feeds followed")
	out, err = run("source", "feeds", "list", "--all", "--json")
	require.NoError(err)
	assert.Contains(out, `"followed":false`)

	dir := t.TempDir()
	opml := filepath.Join(dir, "subscriptions.opml")
	require.NoError(os.WriteFile(opml, []byte(`<opml version="2.0"><body>
  <outline type="rss" text="Releases" xmlUrl="`+feedURL+`"/>
  <outline type="rss" text="Other" xmlUrl="https://other.example.com/feed.xml"/>
</body></opml>`), 0o600))
	// The daemon resolves a relative path against the caller's directory.
	var opmlOut strings.Builder
	err = adapter.RunCLICommand(t.Context(), api.CLIRunRequest{Args: []string{"source", "feeds", "add", "--opml", "subscriptions.opml"}, Cwd: dir}, func(event api.CLIRunEvent) error {
		opmlOut.WriteString(event.Data)
		return nil
	})
	require.NoError(err)
	assert.Contains(opmlOut.String(), "Following 2 new feeds (0 already followed)")
}
