package cmd

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf16"
	"unicode/utf8"

	"github.com/shirou/gopsutil/v4/process"
	"go.kenn.io/kit/agenthook"
	"go.kenn.io/kit/daemon"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/cliarchive"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonauth"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/update"
	apiclient "go.kenn.io/msgvault/pkg/client"
	"golang.org/x/crypto/argon2"
	"golang.org/x/mod/semver"
)

const (
	daemonService                   = "msgvault"
	daemonAPIVersion                = 1
	defaultDaemonBindAddr           = "127.0.0.1"
	runtimeHost                     = "host"
	runtimePort                     = "port"
	runtimeAPIVersion               = "api_version"
	runtimeAPISchemaVersion         = "api_schema_version"
	runtimeAuthFingerprint          = "auth_fingerprint"
	runtimeCreateTime               = "create_time"
	runtimeShutdownToken            = "shutdown_token"
	runtimeStartupPhase             = "startup_phase"
	runtimeBackground               = "background"
	runtimePersistent               = "persistent"
	runtimeIdleTimeout              = "idle_timeout"
	runtimeBackgroundValue          = "true"
	runtimeStartupCacheBuildOutcome = "startup_cache_build_outcome"
	daemonProbeTick                 = 250 * time.Millisecond
	// daemonExitTick is short because it only checks a process or a lock file,
	// and the user waits for the result.
	daemonExitTick = 25 * time.Millisecond
)

// daemonStartupPhaseInitial is published in the runtime record the moment the
// daemon claims ownership. Startup steps overwrite it with more specific
// phases, and the daemon clears it once the HTTP server starts answering
// pings.
const daemonStartupPhaseInitial = "starting up"

var daemonAuthFingerprintSalt = []byte("msgvault-daemon-auth-fingerprint-v1")

var localDaemonHTTPClient = &http.Client{
	CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	},
}

type DaemonRuntime struct {
	Record           daemon.RuntimeRecord
	Host             string
	Port             int
	API              int
	APISchemaVersion string
}

func daemonRuntimeStore(dataDir string) daemon.RuntimeStore {
	// RuntimeStore rejects a symlink as its directory even when the target is
	// a private directory owned by the current user. Resolve existing data-dir
	// symlinks so supported MSGVAULT_HOME layouts keep working while the store
	// still validates the canonical target. Leave unresolved paths unchanged so
	// RuntimeStore preserves its existing errors for dangling or invalid paths.
	if resolved, err := filepath.EvalSymlinks(dataDir); err == nil {
		dataDir = resolved
	}
	return daemon.RuntimeStore{Dir: dataDir}
}

func writeDaemonRuntime(dataDir string, host string, port int, version string, apiKey string, idleTimeout time.Duration) (daemon.RuntimeRecord, string, error) {
	shutdownToken, err := newDaemonShutdownToken()
	if err != nil {
		return daemon.RuntimeRecord{}, "", fmt.Errorf("create shutdown token: %w", err)
	}
	ep := daemon.Endpoint{
		Network: daemon.NetworkTCP,
		Address: net.JoinHostPort(probeHostForDial(host), strconv.Itoa(port)),
	}
	rec := daemon.NewRuntimeRecord(daemonService, version, ep)
	rec.Metadata = map[string]string{
		runtimeIdleTimeout:      idleTimeout.String(),
		runtimeHost:             host,
		runtimePort:             strconv.Itoa(port),
		runtimeAPIVersion:       strconv.Itoa(daemonAPIVersion),
		runtimeAPISchemaVersion: api.APISchemaVersion,
		runtimeAuthFingerprint:  daemonAPIKeyFingerprint(apiKey),
		runtimeShutdownToken:    shutdownToken,
		runtimeStartupPhase:     daemonStartupPhaseInitial,
	}
	if createTime, ok := processCreateTimeMillisForRun(os.Getpid()); ok {
		rec.Metadata[runtimeCreateTime] = strconv.FormatInt(createTime, 10)
	}
	if os.Getenv(serveBackgroundChildEnv) == "1" {
		rec.Metadata[runtimeBackground] = runtimeBackgroundValue
		rec.Metadata[runtimePersistent] = strconv.FormatBool(os.Getenv(servePersistentChildEnv) == runtimeBackgroundValue)
	}
	if _, err := daemonRuntimeStore(dataDir).Write(rec); err != nil {
		return daemon.RuntimeRecord{}, "", fmt.Errorf("write daemon runtime record: %w", err)
	}
	return rec, shutdownToken, nil
}

func daemonAPIKeyFingerprint(apiKey string) string {
	if apiKey == "" {
		return "none"
	}
	key := argon2.IDKey([]byte(apiKey), daemonAuthFingerprintSalt, 1, 8*1024, 1, 32)
	return "argon2id:v1:" + hex.EncodeToString(key)
}

func newDaemonShutdownToken() (string, error) {
	var b [32]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", fmt.Errorf("read random shutdown token: %w", err)
	}
	return hex.EncodeToString(b[:]), nil
}

func removeDaemonRuntime(dataDir string) {
	path, err := daemonRuntimeStore(dataDir).Path(os.Getpid())
	if err == nil {
		_ = os.Remove(path)
	}
}

func findDaemonRuntime(ctx context.Context, dataDir string) *DaemonRuntime {
	rt, err := findCompatibleDaemonRuntimeContext(ctx, dataDir)
	if err != nil {
		return nil
	}
	return rt
}

func findCompatibleDaemonRuntimeContext(ctx context.Context, dataDir string) (*DaemonRuntime, error) {
	rt, _, err := findRespondingDaemonRuntime(ctx, dataDir, func(_ *DaemonRuntime, compatErr error) bool {
		return compatErr == nil
	})
	return rt, err
}

// findAnyDaemonRuntime returns a responding daemon runtime for dataDir,
// compatible with this client or not. Guards that only need to know whether
// a live process owns the archive (like the restore-into-home refusal) must
// use this rather than findDaemonRuntime: a daemon left running across a
// CLI upgrade or downgrade fails the compatibility check, yet it still holds
// the database open.
func findAnyDaemonRuntime(dataDir string) *DaemonRuntime {
	return findAnyDaemonRuntimeContext(context.Background(), dataDir)
}

// findAnyDaemonRuntimeContext is the context-aware form of
// findAnyDaemonRuntime. Guards that only need to know whether a live
// process owns the archive (like the restore-into-home refusal) must use
// this rather than findDaemonRuntime: a daemon left running across a CLI
// upgrade or downgrade fails the compatibility check, yet it still holds
// the database open.
func findAnyDaemonRuntimeContext(ctx context.Context, dataDir string) *DaemonRuntime {
	// findRespondingDaemonRuntime returns the accepted runtime's
	// compatibility error alongside it; an incompatible daemon is exactly
	// what this lookup must still surface, so only found matters here.
	rt, found, _ := findRespondingDaemonRuntime(ctx, dataDir,
		func(*DaemonRuntime, error) bool { return true })
	if !found {
		return nil
	}
	return rt
}

func findIncompatibleDaemonRuntime(ctx context.Context, dataDir string) (*DaemonRuntime, bool, error) {
	rt, found, err := findRespondingDaemonRuntime(ctx, dataDir, func(_ *DaemonRuntime, compatErr error) bool {
		return compatErr != nil
	})
	if err != nil {
		return rt, found, err
	}
	return nil, false, nil
}

// findLegacyDaemonRuntimeForLifecycle recognizes daemons from the transition
// period before /api/daemon/identity existed. It is intentionally restricted
// to lifecycle decisions: the ownership lock and a matching public ping show
// that a daemon still owns the data directory, but do not authorize sending an
// API key or signaling its PID.
func findLegacyDaemonRuntimeForLifecycle(ctx context.Context, dataDir string) (*DaemonRuntime, bool, error) {
	ownershipHeld, err := cliarchive.DaemonOwnerLockHeld(dataDir)
	if err != nil {
		return nil, false, fmt.Errorf("inspect daemon ownership: %w", err)
	}
	if !ownershipHeld {
		return nil, false, nil
	}
	records, err := listLiveDaemonRuntimeRecordsContext(ctx, dataDir)
	if err != nil {
		return nil, false, err
	}
	for _, rec := range records {
		identity := runtimeRecordIdentity(rec)
		if identity != createTimeSkew && identity != createTimeUnknown {
			continue
		}
		proof, proofErr := probeDaemonRuntimeIdentity(ctx, rec)
		if proofErr != nil || proof != daemonIdentityUnsupported {
			continue
		}
		info, probeErr := probeDaemonRuntimeRecord(ctx, rec)
		if probeErr != nil || info.PID != rec.PID {
			continue
		}
		ownershipHeld, ownershipErr := cliarchive.DaemonOwnerLockHeld(dataDir)
		if ownershipErr != nil {
			return nil, false, fmt.Errorf("recheck daemon ownership: %w", ownershipErr)
		}
		if !ownershipHeld {
			continue
		}
		rt := daemonRuntimeFromRecord(rec)
		return rt, true, daemonRuntimeCompatibilityError(rt)
	}
	return nil, false, nil
}

func findRespondingDaemonRuntime(
	ctx context.Context,
	dataDir string,
	accept func(*DaemonRuntime, error) bool,
) (*DaemonRuntime, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	records, err := listLiveDaemonRuntimeRecordsContext(ctx, dataDir)
	if err != nil {
		return nil, false, err
	}
	for _, rec := range records {
		switch runtimeRecordIdentity(rec) {
		case createTimeMatch:
		case createTimeMismatch, createTimeSkew, createTimeUnknown:
			proved, proofErr := proveDaemonRuntimeIdentity(ctx, rec)
			if proofErr != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return nil, false, ctxErr
				}
				continue
			}
			if !proved {
				continue
			}
		}
		info, err := probeDaemonRuntimeRecord(ctx, rec)
		if err != nil {
			if ctxErr := ctx.Err(); ctxErr != nil {
				return nil, false, ctxErr
			}
			continue
		}
		if info.PID != rec.PID {
			continue
		}
		rt := daemonRuntimeFromRecord(rec)
		compatErr := daemonRuntimeCompatibilityError(rt)
		if accept(rt, compatErr) {
			return rt, true, compatErr
		}
	}
	return nil, false, nil
}

func listLiveDaemonRuntimeRecords(dataDir string) ([]daemon.RuntimeRecord, error) {
	return listLiveDaemonRuntimeRecordsContext(context.Background(), dataDir)
}

func listLiveDaemonRuntimeRecordsContext(ctx context.Context, dataDir string) ([]daemon.RuntimeRecord, error) {
	records, _, err := inspectDaemonRuntimeRecords(ctx, dataDir)
	return records, err
}

// inspectDaemonRuntimeRecords reports ownership only when there are records to validate.
func inspectDaemonRuntimeRecords(ctx context.Context, dataDir string) ([]daemon.RuntimeRecord, bool, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return nil, false, err
	}
	store := daemonRuntimeStore(dataDir)
	_, _ = store.CleanupDead()
	records, err := store.List()
	if err != nil {
		return nil, false, fmt.Errorf("list daemon runtimes: %w", err)
	}
	if len(records) == 0 {
		// Probing takes the ownership lock briefly. Leave startup free to claim
		// it while there are no runtime records to validate.
		return records, false, nil
	}
	ownershipHeld, err := cliarchive.DaemonOwnerLockHeld(dataDir)
	if err != nil {
		return nil, false, fmt.Errorf("inspect daemon ownership: %w", err)
	}
	alive := make([]daemon.RuntimeRecord, 0, len(records))
	for _, rec := range records {
		if rec.Service != "" && rec.Service != daemonService {
			continue
		}
		if daemon.RuntimeProcessScope(rec) != daemon.ProcessScopeLocal {
			continue
		}
		if !daemon.ProcessAlive(rec.PID) {
			continue
		}
		if runtimeRecordIdentityMismatched(rec) {
			if ownershipHeld && rec.Metadata[runtimeStartupPhase] != "" {
				alive = append(alive, rec)
				continue
			}
			proved, proofErr := proveDaemonRuntimeIdentity(ctx, rec)
			if proofErr != nil {
				if ctxErr := ctx.Err(); ctxErr != nil {
					return nil, false, ctxErr
				}
				continue
			}
			if !proved {
				continue
			}
		}
		alive = append(alive, rec)
	}
	return alive, ownershipHeld, nil
}

func daemonRuntimeFromRecord(rec daemon.RuntimeRecord) *DaemonRuntime {
	ep := rec.Endpoint()
	host, portText, _ := net.SplitHostPort(ep.Address)
	port, _ := strconv.Atoi(portText)
	apiVersion := 0
	apiSchemaVersion := ""
	if rec.Metadata != nil {
		if h := rec.Metadata[runtimeHost]; h != "" {
			host = h
		}
		if p := rec.Metadata[runtimePort]; p != "" {
			if parsed, err := strconv.Atoi(p); err == nil {
				port = parsed
			}
		}
		apiVersion, _ = strconv.Atoi(rec.Metadata[runtimeAPIVersion])
		apiSchemaVersion = rec.Metadata[runtimeAPISchemaVersion]
	}
	return &DaemonRuntime{
		Record:           rec,
		Host:             host,
		Port:             port,
		API:              apiVersion,
		APISchemaVersion: apiSchemaVersion,
	}
}

func daemonRuntimeCompatibilityError(rt *DaemonRuntime) error {
	if rt == nil {
		return nil
	}
	if rt.API != daemonAPIVersion {
		return fmt.Errorf(
			"daemon API version %d is incompatible with client API version %d",
			rt.API, daemonAPIVersion,
		)
	}
	if err := apiSchemaCompatibilityError(rt.APISchemaVersion); err != nil {
		return err
	}
	return nil
}

func apiSchemaCompatibilityError(peerVersion string) error {
	return compareAPISchemas(peerVersion, api.APISchemaVersion)
}

func compareAPISchemas(peerVersion, clientVersion string) error {
	if peerVersion == "" {
		// Every daemon that writes a runtime record or serves authenticated
		// health has reported its schema version since the daemon-only
		// migration, so an unreported version means a daemon that predates
		// schema 2.0.0 and its route-meaning changes.
		return fmt.Errorf(
			"daemon does not report an API schema version, so it predates schema "+
				"2.0.0 and is incompatible with this CLI (schema %s); upgrade the daemon",
			clientVersion)
	}
	peerMajor, ok := apiSchemaMajor(peerVersion)
	if !ok {
		return fmt.Errorf("daemon API schema version %q is invalid", peerVersion)
	}
	currentMajor, ok := apiSchemaMajor(clientVersion)
	if !ok {
		return fmt.Errorf("client API schema version %q is invalid", clientVersion)
	}
	if peerMajor != currentMajor {
		return fmt.Errorf(
			"daemon API schema version %q is incompatible with client API schema version %q",
			peerVersion, clientVersion,
		)
	}
	// The CLI and its daemon ship in the same release. A newer daemon of the
	// same major version only adds to the contract, but one with an older
	// schema version may widen results or actions. Additive changes need no
	// version bump, so a daemon with the same version may still lack routes
	// and fields this CLI has.
	if !daemonclient.APISchemaVersionAtLeast(peerVersion, clientVersion) {
		return fmt.Errorf(
			"daemon API schema version %q is older than this CLI's API schema %s; upgrade the daemon",
			peerVersion, clientVersion,
		)
	}
	return nil
}

func apiSchemaMajor(version string) (int, bool) {
	for i, r := range version {
		if r == '.' {
			version = version[:i]
			break
		}
	}
	major, err := strconv.Atoi(version)
	return major, err == nil
}

func probeRuntime(
	ctx context.Context,
	rec daemon.RuntimeRecord,
	opts daemon.ProbeOptions,
) (daemon.PingInfo, error) {
	info, err := daemon.Probe(ctx, rec.Endpoint(), opts)
	if err != nil {
		return daemon.PingInfo{}, fmt.Errorf("probe daemon runtime: %w", err)
	}
	return info, nil
}

var daemonProbeTimeout = 500 * time.Millisecond

func probeDaemonRuntimeRecord(ctx context.Context, rec daemon.RuntimeRecord) (daemon.PingInfo, error) {
	return probeRuntime(ctx, rec, daemon.ProbeOptions{
		ExpectedService: daemonService,
		Timeout:         daemonProbeTimeout,
	})
}

type daemonIdentityProofResult int

const (
	daemonIdentityUnverified daemonIdentityProofResult = iota
	daemonIdentityVerified
	daemonIdentityUnsupported
)

// probeDaemonRuntimeIdentity verifies possession of the private runtime secret
// without transmitting that secret or the configured API key. Unsupported is
// reserved for a definite 404/405 from a reachable endpoint so callers can
// distinguish an older daemon from a failed or rejected proof.
func probeDaemonRuntimeIdentity(ctx context.Context, rec daemon.RuntimeRecord) (daemonIdentityProofResult, error) {
	if rec.Metadata == nil || rec.Metadata[runtimeShutdownToken] == "" {
		return daemonIdentityUnverified, nil
	}
	url := urlFromDaemonRuntime(daemonRuntimeFromRecord(rec))
	if url == "" {
		return daemonIdentityUnverified, nil
	}
	challenge, err := daemonauth.NewChallenge()
	if err != nil {
		return daemonIdentityUnverified, err
	}
	if ctx == nil {
		ctx = context.Background()
	}
	proofCtx, cancel := context.WithTimeout(ctx, 500*time.Millisecond)
	defer cancel()
	client, err := localDaemonAPIClient(localDaemonHTTPClient, url, "", "")
	if err != nil {
		return daemonIdentityUnverified, fmt.Errorf("create daemon identity client: %w", err)
	}
	resp, err := client.DaemonIdentityWithResponse(proofCtx, func(_ context.Context, req *http.Request) error {
		req.Header.Set(api.DaemonIdentityChallengeHeader, challenge)
		return nil
	})
	if resp == nil {
		return daemonIdentityUnverified, fmt.Errorf("send daemon identity request: %w", err)
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		return daemonIdentityUnsupported, nil
	}
	if resp.StatusCode != http.StatusNoContent {
		return daemonIdentityUnverified, nil
	}
	if !daemonauth.VerifyProof(
		rec.Metadata[runtimeShutdownToken],
		challenge,
		rec.PID,
		resp.HTTPResponse.Header.Get(api.DaemonIdentityProofHeader),
	) {
		return daemonIdentityUnverified, nil
	}
	return daemonIdentityVerified, nil
}

// proveDaemonRuntimeIdentity is the strict identity gate used before any
// authenticated API request. Legacy capability detection is intentionally not
// accepted here because it does not prove endpoint possession.
func proveDaemonRuntimeIdentity(ctx context.Context, rec daemon.RuntimeRecord) (bool, error) {
	result, err := probeDaemonRuntimeIdentity(ctx, rec)
	return result == daemonIdentityVerified, err
}

// runtimeRecordIdentityMismatched reports whether rec.PID demonstrably
// belongs to a different process than the daemon that wrote the record
// (PID reuse). An indeterminate or tolerance-skewed comparison keeps the
// record, but an affirmative mismatch is never overridden by the
// unauthenticated HTTP ping at the recorded address. This function never
// deletes the record file: processes proven gone are reaped by CleanupDead,
// and anything else is left in place for inspection.
func runtimeRecordIdentityMismatched(rec daemon.RuntimeRecord) bool {
	return runtimeRecordIdentity(rec) == createTimeMismatch
}

func runtimeRecordIdentity(rec daemon.RuntimeRecord) createTimeComparison {
	if rec.Metadata == nil || rec.Metadata[runtimeCreateTime] == "" {
		return createTimeUnknown
	}
	return compareProcessCreateTime(rec.PID, rec.Metadata[runtimeCreateTime])
}

func init() {
	// Keep the same boot time across PID checks during stop. In containers,
	// gopsutil estimates it from uptime and can round differently on each read.
	process.EnableBootTimeCache(true)
}

// processCreateTimeMillisForRun is swappable in tests to simulate gopsutil
// failures and skewed create-time reads.
var processCreateTimeMillisForRun = processCreateTimeMillis

func processCreateTimeMillis(pid int) (int64, bool) {
	const maxInt32 = 1<<31 - 1
	if pid <= 0 || pid > maxInt32 {
		return 0, false
	}
	proc, err := process.NewProcess(int32(pid))
	if err != nil {
		return 0, false
	}
	created, err := proc.CreateTime()
	if err != nil {
		return 0, false
	}
	return created, true
}

// createTimeComparison distinguishes exact process identity from tolerated
// create-time jitter. Skew is sufficient to keep a record live, but only an
// exact match may authorize an OS signal. "Unknown" remains distinct from
// "mismatch": gopsutil can fail transiently (permission denied on /proc,
// hidepid, namespace quirks), and treating those failures as a mismatch is
// what allowed live daemons' runtime records to be pruned.
type createTimeComparison int

const (
	createTimeMatch createTimeComparison = iota
	createTimeSkew
	createTimeMismatch
	createTimeUnknown
)

// The daemon and CLI can still estimate different boot times. Treat small
// differences as skew for discovery, never as permission to signal a PID.
const createTimeToleranceMillis int64 = 2000

func compareProcessCreateTime(pid int, recordedMillis string) createTimeComparison {
	recorded, err := strconv.ParseInt(recordedMillis, 10, 64)
	if err != nil {
		return createTimeUnknown
	}
	live, ok := processCreateTimeMillisForRun(pid)
	if !ok {
		return createTimeUnknown
	}
	delta := live - recorded
	if delta < 0 {
		delta = -delta
	}
	if delta == 0 {
		return createTimeMatch
	}
	if delta <= createTimeToleranceMillis {
		return createTimeSkew
	}
	return createTimeMismatch
}

// processCreateTimeMatches reports whether the recorded create time
// exactly matches the live process. Tolerance-only skew and indeterminate
// reads report false: callers use a positive match as permission to act on
// the PID (for example to signal it during daemon stop), so every non-exact
// state must stay conservative.
func processCreateTimeMatches(pid int, recordedMillis string) bool {
	return compareProcessCreateTime(pid, recordedMillis) == createTimeMatch
}

func probeHostForDial(host string) string {
	switch host {
	case "", "0.0.0.0":
		return defaultDaemonBindAddr
	case "::":
		return "::1"
	default:
		return host
	}
}

func urlFromDaemonRuntime(rt *DaemonRuntime) string {
	if rt == nil {
		return ""
	}
	return "http://" + net.JoinHostPort(probeHostForDial(rt.Host), strconv.Itoa(rt.Port))
}

func shouldUpgradeDaemonRuntimeWithPolicy(rt *DaemonRuntime, currentVersion string, policy string) bool {
	if rt == nil {
		return false
	}
	switch policy {
	case "", config.DaemonAutoRestartNewer:
		return shouldUpgradeDaemonRuntimeToNewer(rt, currentVersion)
	case config.DaemonAutoRestartNever:
		return false
	case config.DaemonAutoRestartAlways:
		return rt.Record.Version != currentVersion
	default:
		return shouldUpgradeDaemonRuntimeToNewer(rt, currentVersion)
	}
}

func shouldUpgradeDaemonRuntimeToNewer(rt *DaemonRuntime, currentVersion string) bool {
	if rt.Record.Version == "" {
		return !update.IsDevBuildVersion(currentVersion)
	}
	if cli, daemon, source := sourceBuildVersions(rt, currentVersion); source {
		release := !update.IsDevBuildVersion(rt.Record.Version) && !strings.HasSuffix(rt.Record.Version, "-dirty")
		return semver.IsValid(cli) && semver.IsValid(daemon) && (update.IsNewer(cli, daemon) || release && !update.IsNewer(daemon, cli))
	}
	return update.IsNewer(currentVersion, rt.Record.Version)
}

// sourceBuildVersions reports whether currentVersion is a source build, a dirty
// build of a tag included, and returns both versions in semver form without
// their dirty suffixes.
func sourceBuildVersions(rt *DaemonRuntime, currentVersion string) (cli, daemon string, source bool) {
	if rt == nil || !update.IsDevBuildVersion(currentVersion) && !strings.HasSuffix(currentVersion, "-dirty") {
		return "", "", false
	}
	cli = "v" + strings.TrimPrefix(strings.TrimSuffix(currentVersion, "-dirty"), "v")
	daemon = "v" + strings.TrimPrefix(strings.TrimSuffix(rt.Record.Version, "-dirty"), "v")
	return cli, daemon, true
}

// shouldReportRetainedDaemonVersion covers a kept daemon the default policy
// would replace, and another source build of this CLI's release, which is kept
// because version strings can't tell which of two source builds is newer.
func shouldReportRetainedDaemonVersion(rt *DaemonRuntime, currentVersion string) bool {
	if shouldUpgradeDaemonRuntimeWithPolicy(rt, currentVersion, config.DaemonAutoRestartNewer) {
		return true
	}
	cli, daemon, source := sourceBuildVersions(rt, currentVersion)
	return source && semver.IsValid(cli) && semver.IsValid(daemon) && rt.Record.Version != currentVersion &&
		!update.IsNewer(cli, daemon) && !update.IsNewer(daemon, cli)
}

func reportRetainedDaemonVersion(ctx context.Context, w io.Writer, rt *DaemonRuntime) bool {
	if shouldReportRetainedDaemonVersion(rt, Version) {
		consequence := "use this version"
		if rt.Record.Metadata[runtimePersistent] != runtimeBackgroundValue && rt.Record.Metadata[runtimeBackground] == runtimeBackgroundValue {
			consequence += " and keep it running until stopped"
		}
		_, _ = fmt.Fprintf(w, "msgvault: daemon %s is running; this CLI is %s. Run %s to %s.\n", rt.Record.Version, Version, daemonRestartCommand(ctx), consequence)
		return true
	}
	return false
}

func daemonRestartCommand(ctx context.Context) string {
	return daemonRestartCommandFor(ctx, nativeCommandExecutable())
}

func daemonRestartCommandFor(ctx context.Context, executable string) string {
	options := optionsFromContext(ctx)
	args := invocationGlobalArgs(invocationOptions{cfgFile: options.cfgFile, homeDir: options.homeDir})
	restart, _ := formatCommand(executable, append(args, "daemon", "restart"), runtime.GOOS)
	return restart
}

func formatNativeCommand(args []string) (string, error) {
	return formatCommand(nativeCommandExecutable(), args, runtime.GOOS)
}

func formatCommand(executable string, args []string, goos string) (string, error) {
	if executable == "" {
		return "", errors.New("executable is empty")
	}
	values := append([]string{executable}, args...)

	var parts, assignments []string
	for i, value := range values {
		if !utf8.ValidString(value) || strings.IndexFunc(value, unicode.IsControl) >= 0 || (goos == "windows" && strings.ContainsAny(value, "\u2018\u2019\u201c\u201d")) {
			if goos == "windows" {
				var chars []string
				for _, char := range utf16.Encode([]rune(value)) {
					chars = append(chars, fmt.Sprintf("0x%04x", char))
				}
				parts = append(parts, "([string]::new([char[]]@("+strings.Join(chars, ",")+")))")
			} else {
				var encoded strings.Builder
				for _, b := range []byte(value) {
					fmt.Fprintf(&encoded, "\\0%03o", b)
				}
				name := fmt.Sprintf("_msgvault_arg_%d", i)
				// The suffix keeps command substitution from dropping trailing newlines.
				assignments = append(assignments, fmt.Sprintf("%s=$(printf '%%b_' '%s')", name, encoded.String()))
				parts = append(parts, "\"${"+name+"%_}\"")
			}
			continue
		}
		quoted, _ := agenthook.BuildCommand("x", value)
		if goos == "windows" {
			parts = append(parts, strings.TrimPrefix(quoted.PowerShell, "& 'x' "))
		} else {
			parts = append(parts, strings.TrimPrefix(quoted.POSIX, "x "))
		}
	}
	line := strings.Join(parts, " ")
	if goos == "windows" {
		return "& " + line, nil
	}
	if len(assignments) != 0 {
		return "( " + strings.Join(assignments, "; ") + "; " + line + " )", nil
	}
	return line, nil
}

func nativeCommandExecutable() string {
	executable, err := daemonCLIExecutableResolver()
	if err != nil {
		executable = os.Args[0]
	}
	return executable
}

// shouldUpgradeIncompatibleDaemonRuntimeWithPolicy reports whether to replace
// a local daemon this CLI cannot use. Unless restarts are turned off, a daemon
// with an older API schema is always replaced, even when binary versions
// cannot be ordered (two source builds of one release), so a CLI in the
// default mode never stops on a daemon it could restart.
func shouldUpgradeIncompatibleDaemonRuntimeWithPolicy(rt *DaemonRuntime, currentVersion string, policy string) bool {
	if rt == nil || rt.API > daemonAPIVersion {
		return false
	}
	if rt.APISchemaVersion != "" {
		peerMajor, peerOK := apiSchemaMajor(rt.APISchemaVersion)
		currentMajor, currentOK := apiSchemaMajor(api.APISchemaVersion)
		if peerOK && currentOK && peerMajor > currentMajor {
			return false
		}
	}
	if policy != config.DaemonAutoRestartNever &&
		!daemonclient.APISchemaVersionAtLeast(rt.APISchemaVersion, api.APISchemaVersion) {
		return true
	}
	return shouldUpgradeDaemonRuntimeWithPolicy(rt, currentVersion, policy)
}

// localDaemonAPIClient returns a client for the daemon at baseURL. Requests with a
// key or a token need an httpClient from provedDaemonHTTPClient. runtimeToken is
// the private token from the runtime record of the daemon, or empty if it is not
// needed.
func localDaemonAPIClient(httpClient *http.Client, baseURL, apiKey, runtimeToken string) (*apiclient.Client, error) {
	client, err := daemonclient.New(daemonclient.Config{
		URL: baseURL, APIKey: apiKey, LocalDaemonToken: runtimeToken, AllowInsecure: true, HTTPClient: httpClient,
	})
	if err != nil {
		return nil, err
	}
	return client.GeneratedClient()
}

var daemonCLIExecutableResolver = os.Executable
