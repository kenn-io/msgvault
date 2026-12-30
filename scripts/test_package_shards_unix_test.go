//go:build !windows

package scripts

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestPackageShardsUnix(t *testing.T) {
	dir, run := newPackageShardsUnixFixture(t, "4", `package shardfixture
import ("flag"; "fmt"; "os"; "testing")
func TestMain(m *testing.M) {
    flag.Parse()
    // A successful shard may produce no named outcome records.
    if flag.Lookup("test.run").Value.String() == "^(TestSilent)$" { os.Exit(0) }
    os.Exit(m.Run())
}
func TestPass(t *testing.T) { fmt.Println("noisy success sentinel") }
func TestSkip(t *testing.T) { t.Skip("skip reason sentinel") }
func TestNested(t *testing.T) {
    t.Run("routes", func(t *testing.T) {
        t.Run("get", func(t *testing.T) {
            if os.Getenv("SHARD_FAIL") == "1" { t.Log("nested failure sentinel"); t.Fail() }
        })
        t.Run("skipped", func(t *testing.T) { t.Skip("nested skip reason") })
    })
}
func TestSilent(t *testing.T) {}
`)
	for _, fail := range []string{"1", "0"} {
		t.Run("SHARD_FAIL="+fail, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			t.Setenv("SHARD_FAIL", fail)
			result, err := run(t)
			if fail == "1" {
				require.Error(err, result)
			} else {
				require.NoError(err, result)
			}
			// Each shard ends with the package line go test prints after a package's results.
			blocks := regexp.MustCompile(`(?m)^ok  \texample\.com/shardfixture\t\d+\.\d{3}s\n`).Split(result, -1)
			require.GreaterOrEqual(len(blocks), 4, result)
			assert.Contains(blocks[0], "--- PASS: TestPass (")
			assert.Contains(blocks[1], "--- SKIP: TestSkip (")
			assert.NotContains(result, "noisy success sentinel")
			assert.NotContains(result, "skip reason sentinel")
			assert.Contains(result, "--- SKIP: TestNested/routes/skipped (")
			assert.Contains(result, "ok shard 4: 1 tests")
			assert.Regexp(`(?m)^-test\.shuffle \d+$`, result)
			if fail == "1" {
				assert.Contains(blocks[2], "=== RUN   TestNested/routes/get")
				assert.Contains(blocks[2], "nested failure sentinel")
				assert.Contains(result, "-test.run=^(TestNested)$")
				assert.Contains(blocks[2], "--- FAIL: TestNested/routes/get (")
				assert.Regexp(`(?m)^FAIL\texample\.com/shardfixture\t\d+\.\d{3}s$`, blocks[2])
			} else {
				assert.Len(blocks, 5, result)
				assert.Contains(blocks[2], "--- PASS: TestNested/routes/get (")
				assert.Contains(blocks[2], "--- PASS: TestNested (")
				assert.NotContains(result, "=== RUN")
				assert.NotContains(result, "FAIL")
			}

			// Every shard's test2json events land in one file named after the package.
			events, err := os.ReadFile(filepath.Join(dir, "gotestsum", "shardfixture.json"))
			require.NoError(err)
			outcomes := map[string]string{}
			packageResults := 0
			for line := range strings.Lines(string(events)) {
				var event struct {
					Action  string `json:"Action"`
					Package string `json:"Package"`
					Test    string `json:"Test"`
				}
				require.NoError(json.Unmarshal([]byte(line), &event), line)
				require.Equal("example.com/shardfixture", event.Package, line)
				switch event.Action {
				case "pass", "fail", "skip":
					if event.Test == "" {
						packageResults++
					} else {
						outcomes[event.Test] = event.Action
					}
				}
			}
			assert.Equal(4, packageResults, "one package result per shard")
			wantGet := "pass"
			if fail == "1" {
				wantGet = "fail"
			}
			assert.Equal(map[string]string{
				"TestPass":                  "pass",
				"TestSkip":                  "skip",
				"TestNested":                wantGet,
				"TestNested/routes":         wantGet,
				"TestNested/routes/get":     wantGet,
				"TestNested/routes/skipped": "skip",
			}, outcomes)
		})
	}
}

func TestPackageShardsUnixWeights(t *testing.T) {
	dir, run := newPackageShardsUnixFixture(t, "2", `package shardfixture
import "testing"
func TestHeavy(t *testing.T) {}
func TestA(t *testing.T) {}
func TestB(t *testing.T) {}
func TestC(t *testing.T) {}
func TestD(t *testing.T) {}
func TestUnlisted(t *testing.T) {}
`)
	require.NoError(t, os.Mkdir(filepath.Join(dir, "testdata"), 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "testdata", "shard-weights-postgres.txt"), []byte(`# Recorded top-level outcomes.
--- PASS: TestHeavy (7.00s)
--- PASS: TestA (4.00s)
--- SKIP: TestB (3.00s)
--- FAIL: TestC (2.00s)
--- PASS: TestD (1.00s)
--- PASS: TestRemoved (100.00s)
`), 0o600))
	for _, backend := range []string{"postgres", "postgresql", "sqlite", "other", "postgres-stale"} {
		t.Run(backend, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			if backend == "postgres-stale" {
				require.NoError(os.WriteFile(filepath.Join(dir, "testdata", "shard-weights-postgres.txt"), []byte("--- PASS: TestRemoved (100.00s)\n"), 0o600))
			}
			switch backend {
			case "postgres", "postgres-stale":
				t.Setenv("MSGVAULT_TEST_DB", "postgres://example.com/shardfixture")
			case "postgresql":
				t.Setenv("MSGVAULT_TEST_DB", "postgresql://example.com/shardfixture")
			case "other":
				t.Setenv("MSGVAULT_TEST_DB", "unused")
			}
			result, err := run(t)
			require.NoError(err, result)
			blocks := regexp.MustCompile(`(?m)^ok  \texample\.com/shardfixture\t\d+\.\d{3}s\n`).Split(result, -1)
			require.Len(blocks, 3, result)
			want := [][]string{{"TestHeavy", "TestUnlisted"}, {"TestA", "TestB", "TestC", "TestD"}}
			if backend != "postgres" && backend != "postgresql" {
				want = [][]string{{"TestHeavy", "TestB", "TestD"}, {"TestA", "TestC", "TestUnlisted"}}
			}
			for i, names := range want {
				for _, name := range names {
					assert.Contains(blocks[i], "--- PASS: "+name+" (")
					assert.NotContains(blocks[1-i], "--- PASS: "+name+" (")
				}
			}
		})
	}
}

func TestPackageShardsUnixLeavesOutSkippedTests(t *testing.T) {
	_, run := newPackageShardsUnixFixture(t, "2", `package shardfixture

import "testing"

func TestKept(t *testing.T) {}

func TestElsewhere(t *testing.T) { t.Fatal("must not run") }
`)
	t.Setenv("TEST_SKIP", "^(TestElsewhere)$")
	result, err := run(t)
	require.NoError(t, err, result)
	assert.Contains(t, result, "--- PASS: TestKept (")
	assert.NotContains(t, result, "TestElsewhere (")
}

func TestPackageShardsUnixPartsCoverEveryTestOnce(t *testing.T) {
	_, run := newPackageShardsUnixFixture(t, "2", `package shardfixture

import "testing"

func TestA(t *testing.T) {}
func TestB(t *testing.T) {}
func TestC(t *testing.T) {}
func TestD(t *testing.T) {}
func TestE(t *testing.T) {}
`)
	var ran []string
	for _, part := range []string{"1/2", "2/2"} {
		t.Setenv("TEST_PART", part)
		result, err := run(t)
		require.NoError(t, err, result)
		names := regexp.MustCompile(`--- PASS: (Test\w)`).FindAllStringSubmatch(result, -1)
		assert.GreaterOrEqual(t, len(names), 2, "part %s", part)
		for _, name := range names {
			ran = append(ran, name[1])
		}
	}
	assert.ElementsMatch(t, []string{"TestA", "TestB", "TestC", "TestD", "TestE"}, ran)

	t.Setenv("TEST_PART", "3/2")
	result, err := run(t)
	require.Error(t, err)
	assert.Contains(t, result, "Invalid TEST_PART: 3/2")
}

func newPackageShardsUnixFixture(t *testing.T, shards, source string) (string, func(*testing.T) (string, error)) {
	t.Helper()
	script, err := filepath.Abs("test-package-shards.sh")
	require.NoError(t, err)
	// This read makes Go's test cache rerun the test when the child's inputs change.
	_, err = os.ReadFile(script)
	require.NoError(t, err)
	bash, err := exec.LookPath("bash")
	require.NoError(t, err)
	dir := filepath.Join(t.TempDir(), "package with spaces")
	require.NoError(t, os.Mkdir(dir, 0o700))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "go.mod"), []byte("module example.com/shardfixture\n\ngo 1.25\n"), 0o600))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "fixture_test.go"), []byte(source), 0o600))
	t.Setenv("MSGVAULT_TEST_DB", "")
	t.Setenv("TEST_PART", "") // CI sets this for the job that runs these tests.
	return dir, func(t *testing.T) (string, error) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), 2*time.Minute)
		defer cancel()
		cmd := exec.CommandContext(ctx, bash, script, ".", shards, "fts5 sqlite_vec", "30s")
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off")
		output, err := cmd.CombinedOutput()
		return string(output), err
	}
}
