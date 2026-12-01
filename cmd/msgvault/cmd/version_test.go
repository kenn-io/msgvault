package cmd

import (
	"archive/tar"
	"bytes"
	"errors"
	"io"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseSourceArchive(t *testing.T) {
	sha1 := "c6735b3d0e36aba7faf183ec0537d3a1732aaa00"
	sha256 := strings.Repeat("ab", 32)
	for _, tc := range []struct {
		name, input string
		commit      string
		committed   string
	}{
		{name: "sha1 with offset", input: sha1 + " 2026-11-19T15:58:53-06:00\n", commit: sha1, committed: "2026-11-19T21:58:53Z"},
		{name: "sha256", input: sha256 + " 2026-11-19T21:58:53Z", commit: sha256, committed: "2026-11-19T21:58:53Z"},
		{name: "unexpanded placeholder", input: "$Format:%H %cI$\n"},
		{name: "short commit", input: "c6735b3d 2026-11-19T21:58:53Z"},
		{name: "not hex", input: strings.Repeat("g", 40) + " 2026-11-19T21:58:53Z"},
		{name: "bad time", input: sha1 + " 2026-11-19"},
		{name: "extra field", input: sha1 + " 2026-11-19T21:58:53Z HEAD -> main"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			commit, committed, ok := parseSourceArchive(tc.input)
			if tc.commit == "" {
				assert.False(t, ok)
				return
			}
			require.True(t, ok)
			assert.Equal(t, tc.commit, commit)
			assert.Equal(t, tc.committed, committed.Format(time.RFC3339))
		})
	}
}

// A build from a tag tarball has no .git directory, so its commit comes from
// the export-subst file that git archive fills in.
func TestSourceArchiveStampsCommit(t *testing.T) {
	git := func(args ...string) string {
		out, err := exec.CommandContext(t.Context(), "git", args...).Output()
		if err != nil && os.Getenv("CI") == "" {
			t.Skip("not in a Git checkout")
		}
		require.NoError(t, err, "git %s", strings.Join(args, " "))
		return strings.TrimSpace(string(out))
	}
	root := git("rev-parse", "--show-toplevel")
	head := git("-C", root, "rev-parse", "HEAD")
	committed, err := time.Parse(time.RFC3339, git("-C", root, "log", "-1", "--format=%cI", "HEAD"))
	require.NoError(t, err)

	archive := git("-C", root, "archive", "--format=tar", "HEAD", "cmd/msgvault/cmd/source_archive.txt")
	r := tar.NewReader(bytes.NewReader([]byte(archive)))
	var stamp []byte
	for {
		hdr, err := r.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		if hdr.Name == "cmd/msgvault/cmd/source_archive.txt" {
			stamp, err = io.ReadAll(r)
			require.NoError(t, err)
		}
	}
	require.NotNil(t, stamp, "archive lacks source_archive.txt")

	commit, got, ok := parseSourceArchive(string(stamp))
	require.True(t, ok, "archive stamp %q", stamp)
	assert.Equal(t, head, commit)
	assert.True(t, committed.Equal(got), "committed %s, archive says %s", committed, got)
}

func TestVersionCommand(t *testing.T) {
	version, commit, buildDate, distribution, source := Version, Commit, BuildDate, Distribution, sourceTime
	t.Cleanup(func() {
		Version, Commit, BuildDate, Distribution, sourceTime = version, commit, buildDate, distribution, source
	})
	run := func(args ...string) (string, error) {
		root := newRootCommand()
		root.AddCommand(newVersionCommand())
		root.SetArgs(append([]string{"--home", t.TempDir(), "version"}, args...))
		var out bytes.Buffer
		root.SetOut(&out)
		root.SetErr(io.Discard)
		err := executeRootContext(t.Context(), root)
		return out.String(), err
	}
	committed := time.Date(2026, 11, 19, 21, 58, 53, 0, time.UTC)

	t.Run("package build", func(t *testing.T) {
		Version, Commit, BuildDate, Distribution, sourceTime = "0.27.0", "c6735b3d0e36aba7faf183ec0537d3a1732aaa00", "2026-11-20T08:00:00Z", "homebrew", committed
		out, err := run("--json")
		require.NoError(t, err)
		assert.JSONEq(t, `{"schema_version":1,"version":"0.27.0","commit":"c6735b3d0e36aba7faf183ec0537d3a1732aaa00","build_time":"2026-11-20T08:00:00Z","source_time":"2026-11-19T21:58:53Z","distribution":"homebrew"}`, out)
		out, err = run()
		require.NoError(t, err)
		assert.Contains(t, out, "  commit:  c6735b3d0e36aba7faf183ec0537d3a1732aaa00\n  built:   2026-11-20T08:00:00Z\n  source:  2026-11-19T21:58:53Z\n")
		assert.Contains(t, out, "  package: homebrew\n")
	})
	t.Run("unstamped source build", func(t *testing.T) {
		Version, Commit, BuildDate, Distribution, sourceTime = "dev", "unknown", "unknown", "", time.Time{}
		out, err := run("--json")
		require.NoError(t, err)
		assert.JSONEq(t, `{"schema_version":1,"version":"dev"}`, out)
		out, err = run()
		require.NoError(t, err)
		assert.NotContains(t, out, "source:")
	})
	t.Run("malformed build date", func(t *testing.T) {
		Version, Commit, BuildDate, Distribution, sourceTime = "0.27.0", "unknown", "Nov 20 2026", "", time.Time{}
		out, err := run("--json")
		require.ErrorContains(t, err, `build date stamp "Nov 20 2026" is not RFC 3339`)
		assert.Empty(t, out)
	})
}
