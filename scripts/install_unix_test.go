//go:build !windows

package scripts

import (
	"cmp"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestInstallPath(t *testing.T) {
	req := require.New(t)
	script, err := filepath.Abs("install.sh")
	req.NoError(err)
	_, err = os.ReadFile(script) // Include the child script in Go's test cache inputs.
	req.NoError(err)
	bash, err := exec.LookPath("bash")
	req.NoError(err)
	fixture := t.TempDir()
	transport := filepath.Join(fixture, "transport")
	req.NoError(os.Mkdir(transport, 0o700))
	tools := filepath.Join(fixture, "tools")
	req.NoError(os.Mkdir(tools, 0o700))
	// The shell probes also read system login profiles that use these tools.
	for name := range strings.FieldsSeq("uname mkdir mktemp tar gzip mv chmod grep tail dirname rm cp id run-parts tr cat sed sort awk sha256sum shasum") {
		path, err := exec.LookPath(name)
		if err == nil {
			req.NoError(os.Symlink(path, filepath.Join(tools, name)))
		}
	}
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	name := fmt.Sprintf("msgvault_1.0.0_%s_%s.tar.gz", runtime.GOOS, runtime.GOARCH)
	// publish writes a release of program, and its checksum, into dir.
	publish := func(dir, program string) {
		req.NoError(os.WriteFile(filepath.Join(dir, "msgvault"), []byte(program), 0o700))
		archive := filepath.Join(dir, "release.tar.gz")
		output, err := exec.CommandContext(ctx, "tar", "-czf", archive, "-C", dir, "msgvault").CombinedOutput()
		req.NoError(err, string(output))
		data, err := os.ReadFile(archive)
		req.NoError(err)
		sums := fmt.Sprintf("%x  %s\n", sha256.Sum256(data), name)
		req.NoError(os.WriteFile(filepath.Join(dir, "SHA256SUMS"), []byte(sums), 0o600))
	}
	publish(fixture, "#!/bin/sh\nprintf 'installed sentinel\\n'\n")
	broken := t.TempDir()
	publish(broken, "#!/bin/sh\nexit 1\n")
	damaged, unlisted := t.TempDir(), t.TempDir()
	publish(damaged, "#!/bin/sh\nexit 0\n")
	req.NoError(os.WriteFile(filepath.Join(damaged, "SHA256SUMS"), []byte(strings.Repeat("0", 64)+"  "+name+"\n"), 0o600))
	publish(unlisted, "#!/bin/sh\nexit 0\n")
	req.NoError(os.WriteFile(filepath.Join(unlisted, "SHA256SUMS"), nil, 0o600))
	releases := map[string]string{"won't start": broken, "checksum mismatch": damaged, "no checksum": unlisted}
	reasons := map[string]string{
		"won't start":       "The downloaded msgvault cannot run on this computer",
		"checksum mismatch": "Checksum mismatch for " + name,
		"no checksum":       "SHA256SUMS has no entry for " + name,
	}
	req.NoError(os.WriteFile(filepath.Join(transport, "curl"), []byte(`#!/bin/sh
while [ "$#" -gt 1 ]; do
    if [ "$1" = -o ]; then output=$2; shift; fi
    shift
done
case "$1" in
    https://github.com/kenn-io/msgvault/releases/latest)
        printf https://github.com/kenn-io/msgvault/releases/tag/v1.0.0 ;;
    https://github.com/kenn-io/msgvault/releases/download/v1.0.0/msgvault_1.0.0_*.tar.gz)
        cp "$FIXTURE/release.tar.gz" "$output" ;;
    */SHA256SUMS) cp "$FIXTURE/SHA256SUMS" "$output" ;;
    *) exit 1 ;;
esac
`), 0o700))
	for _, failure := range []string{"tar", "mv", "chmod", "directory", "not executable", "won't start", "checksum mismatch", "no checksum"} {
		t.Run(failure, func(t *testing.T) {
			t.Parallel()
			home := t.TempDir()
			dest := filepath.Join(home, "bin", "msgvault")
			const previous = "#!/bin/sh\n# previous\nexit 0\n"
			release := cmp.Or(releases[failure], fixture)
			keeps := releases[failure] != "" || failure == "tar" || failure == "mv"
			if keeps {
				require.NoError(t, os.MkdirAll(filepath.Dir(dest), 0o700))
				require.NoError(t, os.WriteFile(dest, []byte(previous), 0o700))
			}
			switch failure {
			case "directory":
				require.NoError(t, os.MkdirAll(dest, 0o700))
			case "tar":
				require.NoError(t, os.WriteFile(filepath.Join(home, "tar"), []byte(`#!/bin/sh
if [ "$1" = -tzf ]; then echo msgvault; exit 0; fi
printf partial > "$4/msgvault"
exit 1
`), 0o700))
			case "not executable":
				require.NoError(t, os.WriteFile(filepath.Join(home, "chmod"), []byte("#!/bin/sh\n\""+tools+"/chmod\" -x \"$2\"\n"), 0o700))
			case "mv", "chmod":
				require.NoError(t, os.WriteFile(filepath.Join(home, failure), []byte("#!/bin/sh\nexit 1\n"), 0o700))
			}
			cmd := exec.CommandContext(t.Context(), bash, script)
			cmd.Env = []string{"HOME=" + home, "TMPDIR=" + home, "FIXTURE=" + release,
				"PATH=" + home + ":" + transport + ":" + tools, "MSGVAULT_INSTALL_DIR=" + filepath.Dir(dest)}
			out, err := cmd.CombinedOutput()
			require.Error(t, err, string(out))
			assert.NotContains(t, string(out), "Installed msgvault in")
			assert.Contains(t, string(out), reasons[failure])
			if keeps {
				data, err := os.ReadFile(dest)
				require.NoError(t, err)
				assert.Equal(t, previous, string(data))
			}
			if failure == "directory" {
				assert.NoFileExists(t, filepath.Join(dest, "msgvault"))
			}
			if failure == "no checksum" {
				cmd = exec.CommandContext(t.Context(), bash, script)
				cmd.Env = []string{"HOME=" + home, "TMPDIR=" + home, "FIXTURE=" + release, "PATH=" + transport + ":" + tools,
					"MSGVAULT_INSTALL_DIR=" + filepath.Dir(dest), "MSGVAULT_NO_MODIFY_PATH=1", "MSGVAULT_SKIP_CHECKSUM=1"}
				out, err = cmd.CombinedOutput()
				require.NoError(t, err, string(out))
				data, err := os.ReadFile(dest)
				require.NoError(t, err)
				assert.Equal(t, "#!/bin/sh\nexit 0\n", string(data))
			}
		})
	}
	for _, tc := range []struct {
		name, shell, optOut, pathEntry        string
		relative, loginProfile, exportZdotdir bool
	}{
		{name: "fresh with spaces", shell: "bash", relative: true},
		{name: "existing login", shell: "bash", loginProfile: true},
		{name: "opt out", shell: "bash", optOut: "1"},
		{name: "exact PATH", shell: "bash", pathEntry: "exact"},
		{name: "sibling PATH", shell: "bash", pathEntry: "sibling"},
		{name: "zsh redirects directory", shell: "zsh", exportZdotdir: true},
		{name: "fish custom directory", shell: "fish"},
		{name: "unsupported", shell: "sh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			t.Parallel()
			shell, _ := exec.LookPath(tc.shell)
			// Bash resolves symlinked working directories, including macOS /var.
			home, err := filepath.EvalSymlinks(t.TempDir())
			require.NoError(err)
			destination := filepath.Join(home, ".local", "bin")
			manual := `export PATH="$PATH":'` + destination + `'`
			installDir := destination
			if tc.relative {
				installDir = "bin with spaces"
				destination = filepath.Join(home, installDir)
			}
			path := tools
			switch tc.pathEntry {
			case "exact":
				require.NoError(os.MkdirAll(filepath.Dir(destination), 0o700))
				require.NoError(os.Mkdir(filepath.Join(home, "target"), 0o700))
				require.NoError(os.Symlink(filepath.Join(home, "target"), destination))
				path += ":" + destination
			case "sibling":
				path += ":" + destination + "ary"
			}
			profiles := map[string]string{".bashrc": "# preserved", ".profile": "# preserved"}
			switch tc.shell {
			case "zsh":
				profiles = map[string]string{".zshenv": "# preserved", "zsh/.zshenv": "# preserved"}
				if tc.exportZdotdir {
					profiles[".zshenv"] = `export ZDOTDIR="$HOME/zsh"`
				}
			case "fish":
				profiles = map[string]string{"config/fish/config.fish": "# preserved"}
			}
			if tc.loginProfile {
				profiles[".bash_profile"] = "# preserved\n. \"$HOME/.bashrc\""
			}
			for profile, content := range profiles {
				if tc.relative {
					profiles[profile] = ""
					continue
				}
				file := filepath.Join(home, profile)
				require.NoError(os.MkdirAll(filepath.Dir(file), 0o700))
				require.NoError(os.WriteFile(file, []byte(content), 0o600))
			}
			env := []string{"HOME=" + home, "SHELL=/bin/" + tc.shell, "PATH=" + path, "TMPDIR=" + home,
				"MSGVAULT_INSTALL_DIR=" + installDir, "MSGVAULT_NO_MODIFY_PATH=" + tc.optOut,
				"XDG_CONFIG_HOME=" + filepath.Join(home, "config"),
				"FIXTURE=" + fixture}
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			for run := range 2 {
				cmd := exec.CommandContext(ctx, bash, script)
				cmd.Env = append(append([]string{}, env...), "PATH="+transport+":"+path)
				if tc.exportZdotdir {
					cmd.Env = append(cmd.Env, "ZDOTDIR="+filepath.Join(home, "zsh"))
				}
				cmd.Dir = home
				output, err := cmd.CombinedOutput()
				require.NoError(err, string(output))
				assert.Contains(string(output), "msgvault database init")
				assert.Contains(string(output), "msgvault source gmail add you@gmail.com")
				if tc.optOut != "" {
					assert.Contains(string(output), "add that line to your shell's startup file")
				}
				if tc.shell == "sh" {
					assert.Contains(string(output), "For POSIX shells, add:")
					assert.Contains(string(output), manual)
				} else if tc.pathEntry != "exact" {
					assert.Contains(string(output), "To use msgvault in this terminal, run:")
				}
				for profile, original := range profiles {
					data, err := os.ReadFile(filepath.Join(home, profile))
					require.NoError(err)
					if tc.optOut != "" || tc.pathEntry == "exact" || tc.shell == "sh" || (tc.loginProfile && profile == ".profile") {
						assert.Equal(original, string(data))
						continue
					}
					if run == 0 {
						assert.Contains(string(output), filepath.Join(home, profile))
					}
					assert.Regexp("^"+regexp.QuoteMeta(original)+"\n[^\n]+\n$", string(data))
					line := strings.TrimSuffix(strings.TrimPrefix(string(data), original+"\n"), "\n")
					assert.Contains(string(output), "\n  "+line+"\n")
				}
			}
			if tc.optOut != "" || tc.pathEntry == "exact" {
				return
			}
			probe := `command -v msgvault; msgvault; printf '\nTEST_PATH=%s\n' "$PATH"`
			if tc.shell == "sh" {
				probe = manual + "; " + probe
			}
			if tc.shell == "fish" {
				probe = `command -s msgvault; msgvault; printf '\nTEST_PATH=%s\n' (string join : $PATH)`
			}
			starts := [][]string{}
			if tc.shell == "zsh" && shell == "" {
				for profile := range profiles {
					starts = append(starts, []string{bash, "-c", `. "$1"; ` + probe, "source-profile", filepath.Join(home, profile)})
				}
			}
			if shell != "" {
				starts = append(starts, []string{shell, "-ic", probe})
				if tc.shell == "bash" {
					starts = append(starts, []string{shell, "--login", "-ic", probe})
				}
			}
			for _, args := range starts {
				cmd := exec.CommandContext(ctx, args[0], args[1:]...)
				cmd.Env, cmd.Dir = env, fixture
				output, err := cmd.CombinedOutput()
				require.NoError(err, string(output))
				assert.Contains(string(output), destination+"/msgvault\n")
				assert.Contains(string(output), "installed sentinel\n")
				_, value, found := strings.Cut(string(output), "\nTEST_PATH=")
				require.True(found, string(output))
				count := 0
				for entry := range strings.SplitSeq(strings.TrimSpace(value), ":") {
					if entry == destination {
						count++
					}
				}
				assert.Equal(1, count)
			}
			if shell == "" {
				t.Skipf("%s not installed; startup not checked", tc.shell)
			}
		})
	}
}
