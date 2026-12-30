package peoplesweep

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

const codexIsolationFixtureVersion = "codex-cli 0.149.0"

// codexFixtureDeadline bounds waits that only a failing test reaches.
const codexFixtureDeadline = 30 * time.Second

type isolationCountingStarter struct {
	starts atomic.Int64
}

type syntheticCodexProxy struct {
	attaches atomic.Int64
}

func (p *syntheticCodexProxy) Attach(context.Context, string) (CodexProxySession, error) {
	p.attaches.Add(1)
	return nil, ErrCodexProxyUnreleased
}

func (s *isolationCountingStarter) Start(
	context.Context,
	CodexExecutable,
	[]string,
	[]string,
	string,
) (RPCProcess, error) {
	s.starts.Add(1)
	return nil, errors.New("unexpected Codex process start")
}

type injectedReleasedCodexGate struct {
	registry map[CodexReleaseKey]CodexAttestation
}

func (g injectedReleasedCodexGate) Verify(
	ctx context.Context,
	executable string,
	expectedBoundary string,
) (CodexAttestation, error) {
	return verifyReleasedCodexIsolation(ctx, executable, expectedBoundary, g.registry)
}

func (g injectedReleasedCodexGate) ReverifyForLaunch(attestation CodexAttestation) error {
	return reverifyReleasedCodexIsolation(attestation, g.registry)
}

type replaceAfterVerifyCodexGate struct {
	t        *testing.T
	registry map[CodexReleaseKey]CodexAttestation
	bytes    []byte
}

type codexIsolationExecutableFixture struct {
	version string
	mode    string
	marker  string
	address string
	secret  string
}

// codexFixtureLifeline is a connection that a fixture process holds open for as
// long as it lives. The process exits by itself only when the test ends, so an
// earlier end of the connection means that the process was killed.
type codexFixtureLifeline struct {
	address  string
	accepted chan net.Conn
}

func newCodexFixtureLifeline(t *testing.T) *codexFixtureLifeline {
	t.Helper()
	listener, err := (&net.ListenConfig{}).Listen(t.Context(), "tcp", "127.0.0.1:0")
	require.NoError(t, err)
	lifeline := &codexFixtureLifeline{address: listener.Addr().String(), accepted: make(chan net.Conn, 1)}
	done := make(chan struct{})
	go func() {
		defer close(done)
		if connection, err := listener.Accept(); err == nil {
			lifeline.accepted <- connection
		}
	}()
	t.Cleanup(func() {
		_ = listener.Close()
		<-done
		select {
		case connection := <-lifeline.accepted:
			_ = connection.Close()
		default:
		}
	})
	return lifeline
}

// connected waits for the fixture process to start and returns its connection.
func (l *codexFixtureLifeline) connected(t *testing.T) net.Conn {
	t.Helper()
	select {
	case connection := <-l.accepted:
		t.Cleanup(func() { _ = connection.Close() })
		return connection
	case <-time.After(codexFixtureDeadline):
		require.FailNow(t, "the fixture process did not connect")
		return nil
	}
}

// prepareKilledCodexFixture snapshots a fixture whose process the test kills.
// Windows can keep a killed process's executable locked for a moment, so the
// snapshot lives in a test directory, whose cleanup retries.
func prepareKilledCodexFixture(t *testing.T, executable string, contents []byte) CodexAttestation {
	t.Helper()
	temp := t.TempDir()
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, temp)
	}
	attestation, err := prepareReleasedCodexIsolation(
		executable, CodexExecutionBoundaryV1, codexIsolationFixtureRegistry(contents),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = attestation.Close() })
	return attestation
}

func assertCodexFixtureKilled(t *testing.T, connection net.Conn, message string) {
	t.Helper()
	require.NoError(t, connection.SetReadDeadline(time.Now().Add(codexFixtureDeadline)))
	_, err := connection.Read(make([]byte, 1))
	require.Error(t, err)
	assert.NotErrorIs(t, err, os.ErrDeadlineExceeded, message)
}

func buildCodexIsolationExecutableFixture(
	t *testing.T,
	fixture codexIsolationExecutableFixture,
) (string, []byte) {
	t.Helper()
	filename := "codex-fixture"
	if runtime.GOOS == "windows" {
		filename += ".exe"
	}
	path := filepath.Join(t.TempDir(), filename)
	linkerValues := []string{
		"-X=main.versionBase64=" + base64.StdEncoding.EncodeToString([]byte(fixture.version)),
		"-X=main.mode=" + fixture.mode,
		"-X=main.markerBase64=" + base64.StdEncoding.EncodeToString([]byte(fixture.marker)),
		"-X=main.address=" + fixture.address,
		"-X=main.secret=" + fixture.secret,
	}
	// This read makes Go's test cache rerun the test when the child's inputs change.
	_, err := os.ReadDir(filepath.Join("testdata", "codexfixture"))
	require.NoError(t, err)
	command := exec.CommandContext(
		t.Context(), "go", "build", "-race=false", "-trimpath", "-ldflags", strings.Join(linkerValues, " "), "-o", path, ".",
	)
	command.Dir = filepath.Join("testdata", "codexfixture")
	command.Env = append(os.Environ(), "CGO_ENABLED=0")
	output, err := command.CombinedOutput()
	require.NoError(t, err, string(output))
	contents, err := os.ReadFile(path)
	require.NoError(t, err)
	return path, contents
}

func (g replaceAfterVerifyCodexGate) Verify(
	ctx context.Context,
	executable string,
	expectedBoundary string,
) (CodexAttestation, error) {
	attestation, err := verifyReleasedCodexIsolation(ctx, executable, expectedBoundary, g.registry)
	if err != nil {
		return CodexAttestation{}, err
	}
	require.NoError(g.t, os.WriteFile(attestation.ExecutablePath, g.bytes, 0o700))
	return attestation, nil
}

func (g replaceAfterVerifyCodexGate) ReverifyForLaunch(attestation CodexAttestation) error {
	return reverifyReleasedCodexIsolation(attestation, g.registry)
}

func writeCodexIsolationFixture(t *testing.T, body string) (string, []byte) {
	t.Helper()
	contents := []byte("#!/bin/sh\n" + body)
	path := filepath.Join(t.TempDir(), "codex-fixture")
	require.NoError(t, os.WriteFile(path, contents, 0o700))
	return path, contents
}

func codexIsolationFixtureRegistry(contents []byte) map[CodexReleaseKey]CodexAttestation {
	digestBytes := sha256.Sum256(contents)
	digest := hex.EncodeToString(digestBytes[:])
	key := CodexReleaseKey{
		ExecutableSHA256:  digest,
		ExecutionBoundary: CodexExecutionBoundaryV1,
	}
	return map[CodexReleaseKey]CodexAttestation{
		key: {
			Version:           codexIsolationFixtureVersion,
			ExecutableSHA256:  digest,
			ExecutionBoundary: CodexExecutionBoundaryV1,
			LaunchArtifact:    CodexLaunchArtifactNativeStandaloneV1,
		},
	}
}

func codexIsolationTransportConfig(executable string) ProviderConfig {
	return ProviderConfig{
		Protocol: ProtocolCodexAppServer, Model: "gpt-test", ReasoningEffort: "high",
		Auth: AuthNone, Credential: CredentialNone, OutputMode: OutputModeNativeJSONSchema,
		RetentionPosture: "zero_data_retention", TrainingPosture: "no_training",
		AllowedSources: []SourceClass{SourceConversationText}, SourceSince: "2025-01-01",
		Executable: executable, ExecutionBoundary: CodexExecutionBoundaryV1,
	}
}

// TestCodexProviderIsUnavailableWithoutReleasedBoundary catches a local
// executable or configured version being treated as proof of containment.
func TestCodexProviderIsUnavailableWithoutReleasedBoundary(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "invoked")
	executable, _ := buildCodexIsolationExecutableFixture(t, codexIsolationExecutableFixture{
		version: codexIsolationFixtureVersion, mode: "marker", marker: marker,
	})

	attestation, err := NewReleasedCodexIsolationGate().Verify(
		t.Context(), executable, CodexExecutionBoundaryV1,
	)
	require.ErrorIs(t, err, ErrCodexIsolationUnreleased)
	assert.Empty(t, attestation)
	assert.NoFileExists(t, marker)
}

// TestCodexRegistryCheckPrecedesVersionExecution catches --version running
// before the digest/boundary pair is found in the compiled release registry.
func TestCodexRegistryCheckPrecedesVersionExecution(t *testing.T) {
	marker := filepath.Join(t.TempDir(), "version-ran")
	tempRoot := filepath.Join(t.TempDir(), "not-a-directory")
	require.NoError(t, os.WriteFile(tempRoot, []byte("fixture"), 0o600))
	executable, _ := buildCodexIsolationExecutableFixture(t, codexIsolationExecutableFixture{
		version: codexIsolationFixtureVersion, mode: "marker", marker: marker,
	})
	t.Setenv("TMPDIR", tempRoot)

	_, err := verifyReleasedCodexIsolation(
		t.Context(), executable, CodexExecutionBoundaryV1,
		map[CodexReleaseKey]CodexAttestation{},
	)
	require.ErrorIs(t, err, ErrCodexIsolationUnreleased)
	assert.NoFileExists(t, marker)
}

// TestCodexRegisteredScriptIsNotAReleasableArtifact catches a registry entry
// blessing a shebang, shim, or other launcher whose interpreter/resources are
// outside the verified snapshot.
func TestCodexRegisteredScriptIsNotAReleasableArtifact(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no native shebang execution contract")
	}
	marker := filepath.Join(t.TempDir(), "registered-script-ran")
	executable, contents := writeCodexIsolationFixture(t,
		"printf invoked > '"+marker+"'\nprintf 'codex-cli 0.149.0\\n'\n")

	attestation, err := verifyReleasedCodexIsolation(
		t.Context(), executable, CodexExecutionBoundaryV1, codexIsolationFixtureRegistry(contents),
	)
	require.ErrorIs(t, err, ErrCodexIsolationUnreleased)
	assert.Empty(t, attestation)
	assert.NoFileExists(t, marker)
}

// TestCodexReleasedFixtureAttestsExactIdentity catches a registered digest
// being combined with caller-owned version, boundary, digest, or path data.
func TestCodexReleasedFixtureAttestsExactIdentity(t *testing.T) {
	checks := assert.New(t)
	marker := filepath.Join(t.TempDir(), "version-ran")
	executable, contents := buildCodexIsolationExecutableFixture(t, codexIsolationExecutableFixture{
		version: codexIsolationFixtureVersion, mode: "marker", marker: marker,
	})
	registry := codexIsolationFixtureRegistry(contents)

	attestation, err := verifyReleasedCodexIsolation(
		t.Context(), executable, CodexExecutionBoundaryV1, registry,
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, attestation.Close()) })
	wantDigestBytes := sha256.Sum256(contents)
	wantExecutable, err := filepath.EvalSymlinks(filepath.Clean(executable))
	require.NoError(t, err)
	wantExecutable, err = filepath.Abs(wantExecutable)
	require.NoError(t, err)
	checks.Equal(filepath.Clean(wantExecutable), attestation.ExecutablePath)
	checks.Equal(hex.EncodeToString(wantDigestBytes[:]), attestation.ExecutableSHA256)
	checks.Equal(codexIsolationFixtureVersion, attestation.Version)
	checks.Equal(CodexExecutionBoundaryV1, attestation.ExecutionBoundary)
	checks.Equal(CodexLaunchArtifactNativeStandaloneV1, attestation.LaunchArtifact)
	checks.FileExists(marker, "a registered digest must be version-checked")
}

// TestCodexVersionExecutesAcceptedSnapshotAfterSourceSwap catches Verify
// reopening the configured source path after its accepted digest was copied.
func TestCodexVersionExecutesAcceptedSnapshotAfterSourceSwap(t *testing.T) {
	checks := assert.New(t)
	must := require.New(t)
	verifiedMarker := filepath.Join(t.TempDir(), "verified-version-ran")
	swappedMarker := filepath.Join(t.TempDir(), "swapped-version-ran")
	executable, contents := buildCodexIsolationExecutableFixture(t, codexIsolationExecutableFixture{
		version: codexIsolationFixtureVersion, mode: "marker", marker: verifiedMarker,
	})
	attestation, err := prepareReleasedCodexIsolation(
		executable, CodexExecutionBoundaryV1, codexIsolationFixtureRegistry(contents),
	)
	must.NoError(err)
	t.Cleanup(func() { must.NoError(attestation.Close()) })
	must.NoError(os.Rename(executable, executable+".accepted-source"))
	must.NoError(os.WriteFile(executable, []byte(
		"#!/bin/sh\nprintf swapped > '"+swappedMarker+"'\nprintf 'codex-cli 0.149.0\\n'\n",
	), 0o700))

	version, err := codexExecutableVersion(t.Context(), attestation.VerifiedExecutable(), codexFixtureDeadline)
	must.NoError(err)
	checks.Equal(codexIsolationFixtureVersion, version)
	checks.FileExists(verifiedMarker)
	checks.NoFileExists(swappedMarker)
}

// TestCodexStartExecutesReverifiedSnapshotAfterSourceSwap catches Start
// reopening the configured source or an ancestor after accepted reverification.
func TestCodexStartExecutesReverifiedSnapshotAfterSourceSwap(t *testing.T) {
	checks := assert.New(t)
	must := require.New(t)
	verifiedMarker := filepath.Join(t.TempDir(), "verified-app-server-ran")
	swappedMarker := filepath.Join(t.TempDir(), "swapped-app-server-ran")
	executable, contents := buildCodexIsolationExecutableFixture(t, codexIsolationExecutableFixture{
		version: codexIsolationFixtureVersion, marker: verifiedMarker,
	})
	registry := codexIsolationFixtureRegistry(contents)
	attestation, err := verifyReleasedCodexIsolation(
		t.Context(), executable, CodexExecutionBoundaryV1, registry,
	)
	must.NoError(err)
	verifiedPath := attestation.VerifiedExecutable().verifiedPath
	must.NoError(reverifyReleasedCodexIsolation(attestation, registry))
	must.NoError(os.Rename(executable, executable+".reverified-source"))
	must.NoError(os.WriteFile(executable, []byte(
		"#!/bin/sh\nprintf swapped > '"+swappedMarker+"'\n",
	), 0o700))

	process, err := execCommandStarter{}.Start(
		t.Context(), attestation.VerifiedExecutable(), []string{"app-server"},
		scrubCodexEnvironment(os.Environ()), t.TempDir(),
	)
	must.NoError(err)
	must.NoError(process.Stdin().Close())
	must.NoError(process.Wait())
	checks.FileExists(verifiedMarker)
	checks.NoFileExists(swappedMarker)
	must.NoError(attestation.Close())
	checks.NoFileExists(verifiedPath, "attestation cleanup must remove the owned snapshot")
}

// TestCodexVersionTimeoutKillsHangingFixture catches factory verification
// waiting forever or returning executable output/path content on timeout.
func TestCodexVersionTimeoutKillsHangingFixture(t *testing.T) {
	checks := assert.New(t)
	must := require.New(t)
	lifeline := newCodexFixtureLifeline(t)
	const secret = "HANGING_VERSION_SECRET"
	executable, contents := buildCodexIsolationExecutableFixture(t, codexIsolationExecutableFixture{
		version: codexIsolationFixtureVersion, mode: "hang", address: lifeline.address, secret: secret,
	})
	attestation := prepareKilledCodexFixture(t, executable, contents)

	// The fixture hangs until the test ends, and this call returns only after the
	// fixture exits. An error therefore means that the timeout killed it.
	_, err := codexExecutableVersion(t.Context(), attestation.VerifiedExecutable(), 500*time.Millisecond) //nolint:kennlint // deadlinetest: the timeout expiring is the asserted result
	must.Error(err)
	checks.NotContains(err.Error(), secret)
	checks.NotContains(err.Error(), executable)
}

// TestCodexVersionTimeoutClosesDescendantStdout catches a successful parent
// leaving verification blocked on a descendant that inherited the stdout pipe.
func TestCodexVersionTimeoutClosesDescendantStdout(t *testing.T) {
	checks := assert.New(t)
	must := require.New(t)
	lifeline := newCodexFixtureLifeline(t)
	executable, contents := buildCodexIsolationExecutableFixture(t, codexIsolationExecutableFixture{
		version: codexIsolationFixtureVersion, mode: "descendant", address: lifeline.address,
	})
	attestation := prepareKilledCodexFixture(t, executable, contents)

	_, err := codexExecutableVersion(t.Context(), attestation.VerifiedExecutable(), codexFixtureDeadline)
	must.Error(err)
	checks.NotContains(err.Error(), executable)
	assertCodexFixtureKilled(t, lifeline.connected(t), "stdout-holding descendant must be terminated")
}

// TestCodexAppServerCleanupTerminatesDescendantProcess catches app-server
// cleanup killing only the parent while a descendant retains the stderr pipe.
func TestCodexAppServerCleanupTerminatesDescendantProcess(t *testing.T) {
	must := require.New(t)
	lifeline := newCodexFixtureLifeline(t)
	executable, _ := buildCodexIsolationExecutableFixture(t, codexIsolationExecutableFixture{
		version: codexIsolationFixtureVersion, mode: "app-server-descendant", address: lifeline.address,
	})
	process, err := execCommandStarter{}.Start(
		t.Context(), CodexExecutable{sourcePath: executable, verifiedPath: executable},
		[]string{"app-server"}, scrubCodexEnvironment(os.Environ()), t.TempDir(),
	)
	must.NoError(err)
	client := &CodexRPCClient{Process: process}
	must.NoError(client.initialize())

	descendant := lifeline.connected(t)
	must.NoError(finishCodexProcess(t.Context(), process, client, true))
	assertCodexFixtureKilled(t, descendant, "app-server cleanup must terminate stderr-holding descendants")
}

// TestCodexReleasedFixtureRequiresExactVersion catches a matching digest being
// accepted after its --version output drifts from the registry-owned value.
func TestCodexReleasedFixtureRequiresExactVersion(t *testing.T) {
	executable, contents := buildCodexIsolationExecutableFixture(t, codexIsolationExecutableFixture{
		version: "codex-cli 0.150.0",
	})
	registry := codexIsolationFixtureRegistry(contents)

	attestation, err := verifyReleasedCodexIsolation(
		t.Context(), executable, CodexExecutionBoundaryV1, registry,
	)
	require.ErrorIs(t, err, ErrCodexIsolationUnreleased)
	assert.Empty(t, attestation)
}

// TestCodexFactoryFailsBeforeStartingProcess catches construction of an
// unreleased Codex transport reaching the App Server process boundary.
func TestCodexFactoryFailsBeforeStartingProcess(t *testing.T) {
	assertChecks := assert.New(t)
	requireChecks := require.New(t)
	executable, _ := buildCodexIsolationExecutableFixture(t, codexIsolationExecutableFixture{
		version: codexIsolationFixtureVersion,
	})
	starter := &isolationCountingStarter{}

	registry, err := NewDriverRegistry(nil, starter, NewReleasedCodexIsolationGate())
	requireChecks.NoError(err)
	transport, err := registry.Driver(ProtocolCodexAppServer, codexIsolationTransportConfig(executable))
	requireChecks.ErrorIs(err, ErrCodexIsolationUnreleased)
	assertChecks.Nil(transport)
	assertChecks.Zero(starter.starts.Load())
}

func TestCodexProxySeamDeniesBeforeProcessStart(t *testing.T) {
	assertChecks := assert.New(t)
	requireChecks := require.New(t)
	executable, contents := buildCodexIsolationExecutableFixture(t, codexIsolationExecutableFixture{
		version: codexIsolationFixtureVersion,
	})
	starter := &isolationCountingStarter{}
	proxy := &syntheticCodexProxy{}
	launcher := codexBoundLauncher{
		gate:    injectedReleasedCodexGate{registry: codexIsolationFixtureRegistry(contents)},
		starter: starter, proxy: proxy,
	}
	attestation, err := launcher.Verify(t.Context(), executable)
	requireChecks.NoError(err)
	defer func() { require.NoError(t, attestation.Close()) }()
	process, err := launcher.Start(t.Context(), attestation, "")
	requireChecks.ErrorIs(err, ErrCodexProxyUnreleased)
	assertChecks.Nil(process)
	assertChecks.Zero(starter.starts.Load())
	assertChecks.Zero(proxy.attaches.Load())
}

func TestCodexLauncherRejectsUntrustedAuthHome(t *testing.T) {
	assertChecks := assert.New(t)
	requireChecks := require.New(t)
	if runtime.GOOS == "windows" {
		t.Skip("codex auth home permission gates require Unix permission bits")
	}
	executable, contents := buildCodexIsolationExecutableFixture(t, codexIsolationExecutableFixture{
		version: codexIsolationFixtureVersion,
	})
	starter := &isolationCountingStarter{}
	launcher := codexBoundLauncher{
		gate: injectedReleasedCodexGate{registry: codexIsolationFixtureRegistry(contents)}, starter: starter,
	}
	attestation, err := launcher.Verify(t.Context(), executable)
	requireChecks.NoError(err)
	defer func() { require.NoError(t, attestation.Close()) }()
	privateHome := t.TempDir()
	requireChecks.NoError(os.Chmod(privateHome, 0o700))
	requireChecks.NoError(os.WriteFile(filepath.Join(privateHome, "auth.json"), []byte("SYNTHETIC"), 0o644))
	// Keep this fixture non-private even when the caller uses umask 077.
	requireChecks.NoError(os.Chmod(filepath.Join(privateHome, "auth.json"), 0o644))
	_, err = launcher.Start(t.Context(), attestation, privateHome)
	requireChecks.ErrorContains(err, "private regular file")
	assertChecks.Zero(starter.starts.Load())
	linkHome := filepath.Join(t.TempDir(), "linked-auth")
	requireChecks.NoError(os.Symlink(privateHome, linkHome))
	_, err = launcher.Start(t.Context(), attestation, linkHome)
	requireChecks.ErrorContains(err, "private directory")
	assertChecks.Zero(starter.starts.Load())
	missingHome := filepath.Join(t.TempDir(), "SYNTHETIC_PRIVATE_AUTH_PATH")
	_, err = launcher.Start(t.Context(), attestation, missingHome)
	requireChecks.ErrorContains(err, "auth home is unavailable")
	assertChecks.NotContains(err.Error(), "SYNTHETIC_PRIVATE_AUTH_PATH")
	assertChecks.Zero(starter.starts.Load())
}

// TestCodexReverifyRejectsExecutableReplacement catches an executable being
// swapped at its attested absolute path between Verify and CommandStarter.Start.
func TestCodexReverifyRejectsExecutableReplacement(t *testing.T) {
	must := require.New(t)
	executable, contents := buildCodexIsolationExecutableFixture(t, codexIsolationExecutableFixture{
		version: codexIsolationFixtureVersion,
	})
	gate := replaceAfterVerifyCodexGate{
		t: t, registry: codexIsolationFixtureRegistry(contents),
		bytes: []byte("#!/bin/sh\nprintf 'replacement 0.149.0\\n'\n"),
	}
	starter := &isolationCountingStarter{}
	transport, err := NewCodexAppServerDriver(
		codexIsolationTransportConfig(executable), starter, gate,
	)
	must.NoError(err)
	config := testConfigWithProvider(codexIsolationTransportConfig(executable))
	profile, err := config.Profile()
	must.NoError(err)
	request := StructuredRequest{
		ProgramID: "replacement-test", ProgramVersion: "1",
		Sources:   []SourceDescriptor{{Class: SourceConversationText, ObservedOn: "2026-08-23"}},
		InputText: `{"synthetic":"packet"}`, SchemaName: "empty",
		JSONSchema:      []byte(`{"type":"object","properties":{},"additionalProperties":false}`),
		MaxOutputTokens: 16,
	}
	prepared, err := transport.Prepare(profile, request)
	must.NoError(err)
	_, err = transport.GeneratePrepared(t.Context(), profile, Credential{}, prepared)
	must.ErrorIs(err, ErrCodexIsolationUnreleased)
	assert.Zero(t, starter.starts.Load(), "replacement must fail at reverify before Start")
}
