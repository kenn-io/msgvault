package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"runtime"
	"slices"

	"github.com/spf13/cobra"
	"go.kenn.io/kit/backup"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/backupapp"
	"go.kenn.io/msgvault/internal/backupcmd"
	"go.kenn.io/msgvault/internal/cliarchive"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/cliprogress"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/packcatalog"
)

var (
	backupInitRepo   string
	backupCreateRepo string
	backupListRepo   string
	backupVerifyRepo string

	backupCreateIncludeConfig         bool
	backupCreateIncludeTokens         bool
	backupCreateAllowPlaintextSecrets bool
	backupCreateTag                   string
	backupCreateForceUnlock           bool
	backupCreateJobs                  int

	backupVerifyAll         bool
	backupVerifyQuick       bool
	backupVerifyForceUnlock bool
	backupVerifyJobs        int

	backupRestoreRepo             string
	backupRestoreTarget           string
	backupRestoreOverwrite        bool
	backupRestorePermissionsOnly  bool
	backupRestoreForceUnlock      bool
	backupRestoreJobs             int
	backupRestoreLooseAttachments bool
	backupRestoreIntegrityCheck   bool

	// backupCreateProgress selects backup create's progress rendering mode:
	// auto (default), bar, or plain. It is hidden/undocumented — see
	// backupcmd.ResolveClientProgressFlag for why it exists
	// at all (the daemon-proxied subprocess can't detect the real terminal).
	backupCreateProgress string
)

// backupRestoreAfterDaemonPreflight is a narrow test barrier for exercising
// ownership races between the early diagnostic check and Kit's authoritative
// target coordination. Production leaves it nil.
var backupRestoreAfterDaemonPreflight func()

var backupCmd = &cobra.Command{
	Use:   "backup",
	Short: "Back up the archive to a snapshot repository",
}

var backupInitCmd = &cobra.Command{
	Use:   "init",
	Short: "Initialize a new backup repository",
	Args:  cobra.NoArgs,
	RunE:  runBackupInit,
}

var backupCreateCmd = &cobra.Command{
	Use:   "create",
	Short: "Create a backup snapshot",
	Args:  cobra.NoArgs,
	RunE:  runBackupCreate,
}

var backupListCmd = &cobra.Command{
	Use:   cmdUseList,
	Short: "List backup snapshots",
	Args:  cobra.NoArgs,
	RunE:  runBackupList,
}

var backupVerifyCmd = &cobra.Command{
	Use:   "verify [SNAPSHOT]",
	Short: "Verify backup repository integrity",
	Args:  cobra.MaximumNArgs(1),
	RunE:  runBackupVerify,
}

var backupRestoreCmd = &cobra.Command{
	Use:   "restore [SNAPSHOT]",
	Short: "Restore a snapshot into a target directory",
	Args:  cobra.MaximumNArgs(1),
	// A blank SNAPSHOT from an unset variable would restore the latest.
	PreRunE: refuseBlankSelector("snapshot ID"),
	RunE:    runBackupRestore,
}

// resolveBackupRepo applies the standard --repo precedence for every backup
// subcommand: an explicit flag wins, else the configured [backup] repo,
// else an error naming both ways to set it.
func resolveBackupRepo(flagValue string, cfg *config.Config) (string, error) {
	if flagValue != "" {
		return flagValue, nil
	}
	if cfg != nil && cfg.Backup.Repo != "" {
		return cfg.Backup.Repo, nil
	}
	return "", errors.New("backup: no repository configured; pass --repo or set [backup] repo in config.toml")
}

func runBackupInit(cmd *cobra.Command, _ []string) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	repo, err := resolveBackupRepo(backupInitRepo, state.cfg)
	if err != nil {
		return err
	}
	r, err := backup.Init(repo)
	if err != nil {
		return fmt.Errorf("initializing backup repository: %w", err)
	}
	if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Initialized backup repository %s at %s\n",
		r.Config().RepoID, r.Root()); err != nil {
		return fmt.Errorf("write backup init output: %w", err)
	}
	return nil
}

func runBackupList(cmd *cobra.Command, _ []string) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	repo, err := resolveBackupRepo(backupListRepo, state.cfg)
	if err != nil {
		return err
	}
	r, err := backup.Open(repo)
	if err != nil {
		return fmt.Errorf("opening backup repository: %w", err)
	}
	snapshots, err := r.ListSnapshots()
	if err != nil {
		return fmt.Errorf("listing snapshots: %w", err)
	}
	return printBackupSnapshots(cmd.OutOrStdout(), snapshots)
}

func printBackupSnapshots(w io.Writer, snapshots []*backup.Manifest) error {
	if len(snapshots) == 0 {
		if _, err := fmt.Fprintln(w, "No snapshots found."); err != nil {
			return fmt.Errorf("write backup list output: %w", err)
		}
		return nil
	}
	tw := newTableWriter(w)
	_, _ = fmt.Fprintln(tw, "SNAPSHOT\tCREATED\tMESSAGES\tDOCUMENT TEXT\tBYTES ADDED\tTAG")
	for _, m := range snapshots {
		tag := m.Options.Tag
		if tag == "" {
			tag = "-"
		}
		st, err := backupapp.ParseStats(m.Stats)
		if err != nil {
			return fmt.Errorf("snapshot %s: parsing manifest stats: %w", m.SnapshotID, err)
		}
		documentText := "no"
		if backupapp.ManifestContainsDocumentPlaintext(m) {
			documentText = "normalized plaintext"
		}
		_, _ = fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\n",
			m.SnapshotID, m.CreatedAt, clioutput.FormatCount(st.Messages), documentText, clioutput.FormatSize(m.BytesAdded), tag)
	}
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("write backup list output: %w", err)
	}
	return nil
}

func runBackupVerify(cmd *cobra.Command, args []string) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	repo, err := resolveBackupRepo(backupVerifyRepo, state.cfg)
	if err != nil {
		return err
	}
	r, err := backup.Open(repo)
	if err != nil {
		return fmt.Errorf("opening backup repository: %w", err)
	}
	var snapshotID string
	if len(args) > 0 {
		snapshotID = args[0]
	}
	// backup verify never proxies through the daemon (cliRunCommandAllowed
	// only admits "backup create"), so cmd.OutOrStdout() here is always the
	// real end-user process's own stdout: auto-detection is safe without a
	// --progress flag to route it through a subprocess boundary.
	renderer := backupcmd.NewVerifyProgressRenderer(cmd.OutOrStdout())
	// An error mid-stage leaves the in-place TTY line open; close it so the
	// error prints on its own row.
	defer renderer.Finish()
	result, err := backup.Verify(cmd.Context(), r, backupapp.New(Version), backup.VerifyOptions{
		SnapshotID:  snapshotID,
		All:         backupVerifyAll,
		Quick:       backupVerifyQuick,
		ForceUnlock: backupVerifyForceUnlock,
		Jobs:        backupVerifyJobs,
		Progress:    renderer.Handle,
	})
	if err != nil {
		return fmt.Errorf("verifying backup repository: %w", err)
	}
	for _, p := range result.Problems {
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "problem: snapshot %s: %s\n", p.SnapshotID, p.Detail)
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "verified %d snapshots, %d blobs; %d problems\n",
		len(result.Snapshots), result.BlobsChecked, len(result.Problems))
	if len(result.Problems) > 0 {
		return fmt.Errorf("backup verify: found %d problem(s)", len(result.Problems))
	}
	return nil
}

// runBackupRestore materializes a snapshot into --target and verifies the
// result. Like verify, it never proxies through the daemon: it reads only
// the repository and writes only the target, never the live archive.
func runBackupRestore(cmd *cobra.Command, args []string) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	repo, err := resolveBackupRepo(backupRestoreRepo, cfg)
	if err != nil {
		return err
	}
	r, err := backup.Open(repo)
	if err != nil {
		return fmt.Errorf("opening backup repository: %w", err)
	}
	if backupRestorePermissionsOnly {
		if backupRestoreTarget == "" {
			return errors.New("backup: restore target directory is required")
		}
		for _, name := range []string{"overwrite", "jobs", "integrity-check", "loose-attachments"} {
			if cmd.Flags().Changed(name) {
				return fmt.Errorf("--%s cannot be used with --permissions-only", name)
			}
		}
		if len(args) == 0 || args[0] == "" {
			return errors.New("--permissions-only requires an explicit snapshot ID")
		}
		if runtime.GOOS != "windows" {
			return errors.New("--permissions-only is available only on Windows")
		}
	}
	if err := refuseRestoreIntoLiveDaemonHome(backupRestoreTarget, cfg); err != nil {
		return err
	}
	if backupRestorePermissionsOnly {
		files, err := secureRestoredTokens(cmd.Context(), r, args[0], backupRestoreTarget, backupRestoreForceUnlock)
		if err != nil {
			return fmt.Errorf("securing restored credentials: %w", err)
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "secured credential files: %d\n", len(files))
		return nil
	}
	if backupRestoreAfterDaemonPreflight != nil {
		backupRestoreAfterDaemonPreflight()
	}
	targetCoordinator, coordinatedTarget, err := backupcmd.NewRestoreTargetCoordinator(
		backupRestoreTarget, backupRestoreOverwrite, cfg,
	)
	if err != nil {
		return err
	}
	var snapshotID string
	if len(args) > 0 {
		snapshotID = args[0]
	}
	renderer := backupcmd.NewProgressRenderer(cmd.OutOrStdout(), cliprogress.Auto)
	defer renderer.Finish()
	looseAttachments := backupRestoreLooseAttachments || cfg.Data.LooseAttachments
	res, err := backup.Restore(cmd.Context(), r, backupapp.New(Version), backup.RestoreOptions{
		SnapshotID:         snapshotID,
		TargetDir:          backupRestoreTarget,
		Overwrite:          backupRestoreOverwrite || coordinatedTarget,
		Jobs:               backupRestoreJobs,
		ForceUnlock:        backupRestoreForceUnlock,
		SkipIntegrityCheck: !backupRestoreIntegrityCheck,
		Progress:           renderer.Handle,
		PackedContent:      backupcmd.PackedContentTarget(looseAttachments),
		TargetCoordinator:  targetCoordinator,
		AuxiliaryTarget:    backupapp.NewDocumentAuxiliaryTarget(),
	})
	if err != nil {
		return fmt.Errorf("restoring snapshot: %w", err)
	}
	restored, err := secureRestoredTokens(cmd.Context(), r, res.SnapshotID, backupRestoreTarget, false)
	renderer.Finish()
	summaryErr := backupcmd.PrintRestoreSummary(cmd.OutOrStdout(), backupRestoreTarget, res, looseAttachments)
	if slices.Contains(restored, restoredConfigName) {
		summaryErr = errors.Join(summaryErr, printRestoredConfigNotice(cmd.OutOrStdout(), backupRestoreTarget))
	}
	if err != nil {
		permissionErr := fmt.Errorf("securing restored credentials failed: %w", err)
		if runtime.GOOS == "windows" {
			permissionErr = fmt.Errorf("%w; retry in PowerShell with: msgvault backup restore %s --repo %s --target %s --permissions-only", permissionErr, escapeRestoreArg(res.SnapshotID), escapeRestoreArg(repo), escapeRestoreArg(backupRestoreTarget))
		}
		if summaryErr != nil {
			permissionErr = fmt.Errorf("snapshot %s was restored to %s, but %w", res.SnapshotID, backupRestoreTarget, permissionErr)
		}
		return errors.Join(summaryErr, permissionErr)
	}
	return summaryErr
}

// refuseRestoreIntoLiveDaemonHome rejects a restore target while a daemon is
// running in that target or in the caller's configured archive home — the
// daemon owns that SQLite database, and writing under it would corrupt a live
// archive (docs/architecture/backup-format.md, Restore). Any responding daemon
// or held daemon ownership lease counts, including a daemon whose API version
// or process identity this client cannot verify — it owns the database all the
// same. A stopped daemon's home is still non-empty and so requires --overwrite
// like any other directory. Target and home are compared as filesystem
// objects, not path strings, so a case-variant or symlinked spelling of the
// home is refused too.
func refuseRestoreIntoLiveDaemonHome(target string, cfg *config.Config) error {
	configuredHome, err := backupcmd.RestoreTargetsConfiguredArchive(target, cfg)
	if err != nil {
		return err
	}
	// The restore caller may be configured for a different archive. The target
	// can still be a live home owned by another daemon, so inspect the target's
	// own runtime and ownership lease before allowing any publication there.
	if target != "" {
		if err := refuseRestoreIntoDaemonHome(target, target); err != nil {
			return err
		}
	}
	if !configuredHome {
		return nil
	}
	if cfg != nil && cfg.Data.DataDir != "" {
		sameDir, err := backupcmd.RestorePathsEquivalent(target, cfg.Data.DataDir)
		if err != nil {
			return fmt.Errorf("backup restore: compare target with configured data directory: %w", err)
		}
		if sameDir {
			return nil
		}
		if err := refuseRestoreIntoDaemonHome(target, cfg.Data.DataDir); err != nil {
			return err
		}
	}
	return nil
}

func refuseRestoreIntoDaemonHome(target, dataDir string) error {
	if dataDir == "" {
		return nil
	}
	if rt := findAnyDaemonRuntime(dataDir); rt != nil {
		return fmt.Errorf(
			"backup restore: target %s is the live archive home of a running daemon; stop the destination daemon first or restore elsewhere",
			target)
	}
	ownershipHeld, err := cliarchive.DaemonOwnerLockHeld(dataDir)
	if err != nil {
		return fmt.Errorf("backup restore: inspect daemon ownership: %w", err)
	}
	if ownershipHeld {
		return fmt.Errorf(
			"backup restore: target %s is the live archive home of a running daemon; stop the destination daemon first or restore elsewhere",
			target)
	}
	return nil
}

// runBackupCreate is dual-mode like verify.go's RunE: outside the daemon CLI
// subprocess it proxies the invocation through the daemon (which re-spawns
// this same command inside the subprocess, forwarding every set flag
// verbatim); inside the subprocess it runs the capture locally, bracketed by
// a freeze window held on the parent daemon.
func runBackupCreate(cmd *cobra.Command, args []string) error {
	if !isDaemonCLISubprocess() {
		// The subprocess's own stdout is a pipe back to the daemon, never a
		// real terminal, so its own auto-detection would always fall back to
		// plain. Resolve "auto" here, using the client's own terminal, and
		// forward the resolved value explicitly.
		if err := backupcmd.ResolveClientProgressFlag(cmd); err != nil {
			return err
		}
		return runDaemonCLICommandHTTPFromCobra(cmd, args)
	}
	return runBackupCreateLocal(cmd)
}

// backupExtrasSpec builds the msgvault extras selection for the generic
// backup engine: the deletions directory always rides along; config.toml and
// the tokens directory plus client-secret files are opt-in and marked
// sensitive. The flag-named plaintext guard lives here so users see their
// CLI flags in the error; the engine's own sensitive-source guard is the
// backstop.
func backupExtrasSpec(cfg *config.Config) (backup.ExtrasSpec, error) {
	if (backupCreateIncludeConfig || backupCreateIncludeTokens) && !backupCreateAllowPlaintextSecrets {
		var flag string
		switch {
		case backupCreateIncludeConfig && backupCreateIncludeTokens:
			flag = "--include-config/--include-tokens"
		case backupCreateIncludeConfig:
			flag = "--include-config"
		default:
			flag = "--include-tokens"
		}
		return backup.ExtrasSpec{}, fmt.Errorf(
			"%s requires an encrypted repository (use --allow-plaintext-secrets to override)", flag)
	}
	spec := backup.ExtrasSpec{Dirs: []backup.ExtrasDirSpec{{Name: "deletions"}}}
	if backupCreateIncludeConfig {
		if cfgPath := cfg.ConfigFilePath(); cfgPath != "" {
			spec.Files = append(spec.Files, backup.ExtrasFileSpec{
				Path: cfgPath, RecordAs: "config.toml", Sensitive: true,
			})
		}
	}
	if backupCreateIncludeTokens {
		spec.Dirs = append(spec.Dirs, backup.ExtrasDirSpec{Name: "tokens", Sensitive: true})
		spec.Globs = append(spec.Globs, backup.ExtrasGlobSpec{Pattern: "client_secret*.json", Sensitive: true})
	}
	return spec, nil
}

func runBackupCreateLocal(cmd *cobra.Command) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	repo, err := resolveBackupRepo(backupCreateRepo, cfg)
	if err != nil {
		return err
	}
	dbPath, err := cfg.DatabasePath()
	if err != nil {
		return err
	}
	r, err := backup.Open(repo)
	if err != nil {
		return fmt.Errorf("opening backup repository: %w", err)
	}

	// Capture reads attachment bytes through the production blob store
	// (packs + loose fallback) rather than the engine's own ContentDir
	// reads, so a packed vault backs up without any loose files. The
	// read-only SQLite connection alongside the daemon's writer is safe
	// under WAL. Kit releases the daemon's operation gate after pinning the
	// database snapshot, before attachment capture, so maintenance can run
	// concurrently; blob-store reads finish through an already-open pack,
	// follow a replacement mapping, or fail loudly and leave the backup
	// retryable.
	roStore, err := store.OpenReadOnly(dbPath)
	if err != nil {
		return fmt.Errorf("open archive for backup content reads: %w", err)
	}
	defer func() { _ = roStore.Close() }()
	blobs, err := attachmentstore.New(packcatalog.New(roStore), cfg.AttachmentsDir())
	if err != nil {
		return fmt.Errorf("open attachment content store for backup: %w", err)
	}
	defer func() { _ = blobs.Close() }()

	freezer, closeFreezer, err := newBackupFreezer(cmd.Context(), cfg)
	if err != nil {
		return err
	}
	defer closeFreezer()

	// By the time execution reaches here, the client-proxy branch of
	// runBackupCreate has already resolved "auto" to a concrete "bar" or
	// "plain" using its own terminal before forwarding this flag; "auto" only
	// reaches this local-mode fallback in a hypothetical direct (non-proxied)
	// invocation, in which case it resolves from this process's own stdout.
	mode, err := backupcmd.ProgressModeFromFlag(backupCreateProgress)
	if err != nil {
		return err
	}
	renderer := backupcmd.NewProgressRenderer(cmd.OutOrStdout(), mode)
	defer renderer.Finish()

	extras, err := backupExtrasSpec(cfg)
	if err != nil {
		return err
	}
	m, err := backup.Create(cmd.Context(), r, backupapp.New(Version), backup.CreateOptions{
		DBPath:                dbPath,
		ContentDir:            cfg.AttachmentsDir(),
		ContentSource:         backupapp.NewContentSource(blobs, cfg.AttachmentsDir()),
		DataDir:               cfg.Data.DataDir,
		Extras:                extras,
		IncludeConfig:         backupCreateIncludeConfig,
		IncludeTokens:         backupCreateIncludeTokens,
		AllowPlaintextSecrets: backupCreateAllowPlaintextSecrets,
		Tag:                   backupCreateTag,
		ZstdLevel:             cfg.Backup.ZstdLevel,
		CacheDir:              filepath.Join(cfg.HomeDir, "backup-cache"),
		Freezer:               freezer,
		ForceUnlock:           backupCreateForceUnlock,
		Jobs:                  backupCreateJobs,
		Progress:              renderer.Handle,
	})
	if err != nil {
		return fmt.Errorf("creating backup snapshot: %w", err)
	}

	parent := m.ParentID
	if parent == "" {
		parent = "initial"
	}
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Created snapshot %s (parent: %s)\n", m.SnapshotID, parent)
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Packs added: %d\n", len(m.NewPacks))
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Bytes added: %s\n", clioutput.FormatSize(m.BytesAdded))
	_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Duration: %.1fs\n", m.DurationSeconds)
	return nil
}

// newBackupFreezer resolves the parent daemon's runtime record and builds a
// freezeViaDaemon coordinator over it. backup create must never scan a
// live-daemon-owned SQLite file unfrozen, so a daemon that cannot be
// resolved here is a hard failure rather than a silent unfrozen fallback.
func newBackupFreezer(ctx context.Context, cfg *config.Config) (backup.FreezeCoordinator, func(), error) {
	if cfg == nil {
		return nil, func() {}, errors.New("configuration is unavailable")
	}
	if err := cfg.ResolveServerKey(); err != nil {
		return nil, func() {}, err
	}
	rt := findDaemonRuntime(ctx, cfg.Data.DataDir)
	if rt == nil {
		return nil, func() {}, errors.New(
			"backup create: no running msgvault daemon found; refusing to back up an unfrozen archive")
	}
	// Begin and End deliberately use separate per-call contexts. Keep command
	// values on the client root without letting command cancellation poison the
	// cleanup request that releases an already-open freeze window.
	client, err := newDaemonCLIClient(context.WithoutCancel(ctx), daemonclient.Config{
		URL:              urlFromDaemonRuntime(rt),
		APIKey:           cfg.Server.AuthenticationKey(),
		LocalDaemonToken: rt.Record.Metadata[runtimeShutdownToken],
		AllowInsecure:    true,
		HTTPClient:       provedDaemonHTTPClient(onlyDaemonRecord(rt.Record), currentDaemonRecords(cfg.Data.DataDir)),
	})
	if err != nil {
		return nil, func() {}, fmt.Errorf("backup create: connecting to daemon: %w", err)
	}
	return &freezeViaDaemon{client: client}, func() { _ = client.Close() }, nil
}

// freezeViaDaemon implements backup.FreezeCoordinator by brokering the
// freeze window through the parent daemon's HTTP API: Begin opens the
// window and holds the returned token, End closes it with that token.
type freezeViaDaemon struct {
	client *daemonclient.Client
	token  string
}

func (f *freezeViaDaemon) Begin(ctx context.Context) error {
	token, err := f.client.BackupFreezeBegin(ctx)
	if err != nil {
		return err
	}
	f.token = token
	return nil
}

func (f *freezeViaDaemon) End(ctx context.Context) error {
	return f.client.BackupFreezeEnd(ctx, f.token)
}

func init() {
	backupInitCmd.Flags().StringVar(&backupInitRepo, "repo", "", "Backup repository directory")

	backupCreateCmd.Flags().StringVar(&backupCreateRepo, "repo", "", "Backup repository directory")
	backupCreateCmd.Flags().BoolVar(&backupCreateIncludeConfig, "include-config", false, "Include config.toml verbatim (may contain API keys) in the snapshot")
	backupCreateCmd.Flags().BoolVar(&backupCreateIncludeTokens, "include-tokens", false, "Include the tokens directory in the snapshot")
	backupCreateCmd.Flags().BoolVar(&backupCreateAllowPlaintextSecrets, "allow-plaintext-secrets", false, "Allow capturing secrets in plaintext (required with --include-config/--include-tokens on an unencrypted repository)")
	backupCreateCmd.Flags().StringVar(&backupCreateTag, "tag", "", "Optional label recorded on the snapshot manifest")
	backupCreateCmd.Flags().BoolVar(&backupCreateForceUnlock, "force-unlock", false, "Break a stale exclusive repository lock before creating")
	backupCreateCmd.Flags().IntVar(&backupCreateJobs, "jobs", 0, "Concurrent attachment capture workers (default: one per CPU; use 1 for serial reads on spinning disks or NAS shares)")
	backupCreateCmd.Flags().StringVar(&backupCreateProgress, "progress", "auto", "Progress output mode: auto, bar, or plain")
	_ = backupCreateCmd.Flags().MarkHidden("progress")

	backupListCmd.Flags().StringVar(&backupListRepo, "repo", "", "Backup repository directory")

	backupVerifyCmd.Flags().StringVar(&backupVerifyRepo, "repo", "", "Backup repository directory")
	backupVerifyCmd.Flags().BoolVar(&backupVerifyAll, "all", false, "Verify every snapshot instead of only the latest")
	backupVerifyCmd.Flags().BoolVar(&backupVerifyQuick, "quick", false, "Skip reading and hash-verifying content blobs")
	backupVerifyCmd.Flags().BoolVar(&backupVerifyForceUnlock, "force-unlock", false, "Break a stale exclusive repository lock before verifying")
	backupVerifyCmd.Flags().IntVar(&backupVerifyJobs, "jobs", 0, "Concurrent pack readers for full verify (default: one per CPU; use 1 for serial reads on spinning disks or NAS shares)")

	backupRestoreCmd.Flags().StringVar(&backupRestoreRepo, "repo", "", "Backup repository directory")
	backupRestoreCmd.Flags().StringVar(&backupRestoreTarget, "target", "", "Directory to restore into (required)")
	_ = backupRestoreCmd.MarkFlagRequired("target")
	backupRestoreCmd.Flags().BoolVar(&backupRestorePermissionsOnly, "permissions-only", false, "Retry credential permissions for a snapshot and report the file count (Windows only)")
	backupRestoreCmd.Flags().BoolVar(&backupRestoreOverwrite, "overwrite", false, "Allow restoring into a non-empty target directory")
	backupRestoreCmd.Flags().BoolVar(&backupRestoreForceUnlock, "force-unlock", false, "Break a stale exclusive repository lock before restoring")
	backupRestoreCmd.Flags().IntVar(&backupRestoreJobs, "jobs", 0, "Concurrent pack readers (default: one per CPU; use 1 for serial reads on spinning disks or NAS shares)")
	backupRestoreCmd.Flags().BoolVar(&backupRestoreIntegrityCheck, "integrity-check", false,
		"Run SQLite's full integrity check after restoring (slow for large databases)")
	backupRestoreCmd.Flags().BoolVar(&backupRestoreLooseAttachments, "loose-attachments", false,
		"Restore attachments as loose files instead of installing compatible packs")

	backupCmd.AddCommand(backupInitCmd)
	backupCmd.AddCommand(backupCreateCmd)
	backupCmd.AddCommand(backupListCmd)
	backupCmd.AddCommand(backupVerifyCmd)
	backupCmd.AddCommand(backupRestoreCmd)
	rootCmd.AddCommand(backupCmd)
}
