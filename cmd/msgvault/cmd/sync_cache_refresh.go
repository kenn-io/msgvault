package cmd

import (
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/daemonanalytics"
	"go.kenn.io/msgvault/internal/store"
)

// addManualSyncCacheFlags is called by each archive-writing sync command.
// Cobra forwards changed local flags through the generic daemon CLI proxy.
func addManualSyncCacheFlags(cmd *cobra.Command) *cobra.Command {
	cmd.Flags().Bool("build-cache", false, "refresh analytics cache after this sync")
	cmd.Flags().Bool("no-build-cache", false, "skip analytics cache refresh after this sync")
	cmd.MarkFlagsMutuallyExclusive("build-cache", "no-build-cache")
	return cmd
}

func manualSyncCacheFlags(cmd *cobra.Command) (force, skip bool, err error) {
	if cmd == nil || cmd.Flags().Lookup("build-cache") == nil {
		return false, false, nil
	}
	force, err = cmd.Flags().GetBool("build-cache")
	if err != nil {
		return false, false, fmt.Errorf("read --build-cache: %w", err)
	}
	skip, err = cmd.Flags().GetBool("no-build-cache")
	if err != nil {
		return false, false, fmt.Errorf("read --no-build-cache: %w", err)
	}
	if force && skip {
		return false, false, errors.New("--build-cache and --no-build-cache are mutually exclusive")
	}
	return force, skip, nil
}

func manualSyncCLICommand(args []string) bool {
	if len(args) == 0 {
		return false
	}
	if args[0] == sourceCommandName {
		if len(args) < 3 {
			return false
		}
		switch args[1] {
		case "facebook-comments", "instagram-comments", "instagram-mentions", "facebook-messages", "instagram-messages":
			return args[2] == "sync"
		case "github", "parcel":
			return args[2] == "sync"
		case "feeds":
			// add archives the items a new feed lists now.
			return args[2] == "sync" || args[2] == "add"
		case "caldav":
			return args[2] == "sync"
		}
		return false
	}
	switch args[0] {
	case "import-tiktok", "import-linkedin", "import-pst":
		// The daemon refreshes the cache after the import, so --json output
		// stays free of cache progress.
		return true
	case "sync-slack", "sync-teams", syncBeeperCommandName, "sync-chatwoot", "sync-discord", "sync-matrix", "sync-telegram", "sync-inline", "backfill-inline-media", "sync-circleback", "sync-plaud",
		"sync-pocket", "sync-notion-meetings", "sync-twenty", "sync-muesli", "sync-hex", "sync-granola", "sync-omi", "sync-calendar", "sync-synctech-sms", "sync-twilio", "sync-bland":
		if args[0] == syncBeeperCommandName && len(args) > 1 && args[1] == "repair-merged" {
			yes, undo := false, false
			for _, arg := range args[2:] {
				if arg == "--yes" {
					yes = true
				}
				if arg == "--undo" || strings.HasPrefix(arg, "--undo=") {
					undo = true
				}
				if value, ok := strings.CutPrefix(arg, "--yes="); ok {
					enabled, err := strconv.ParseBool(value)
					if err == nil {
						yes = enabled
					}
				}
			}
			return yes || undo
		}
		if args[0] == syncBeeperCommandName && len(args) > 1 && args[1] == "reanchor" {
			return false
		}
		if args[0] == "sync-circleback" || args[0] == "sync-plaud" || args[0] == "sync-pocket" || args[0] == "sync-notion-meetings" || args[0] == "sync-twilio" || args[0] == "sync-bland" || args[0] == "sync-twenty" || args[0] == "sync-inline" {
			for _, arg := range args[1:] {
				if arg == "--probe" || arg == "--probe=true" {
					return false
				}
			}
		}
		return true
	default:
		return false
	}
}

// commentWriteCLICommand reports a comment command that can change messages
// in the analytics cache. A dry run and --clear-unknown change none.
func commentWriteCLICommand(args []string) bool {
	if len(args) < 2 || args[0] != "comment" || (args[1] != "moderate" && args[1] != "reply") {
		return false
	}
	for _, flag := range []string{"--dry-run", "--dry-run=true", "--clear-unknown", "--clear-unknown=true"} {
		if slices.Contains(args, flag) {
			return false
		}
	}
	return true
}

// deduplicateWriteCLICommand reports a deduplicate command that can hide or
// restore messages. Dry runs never write, even when combined with --yes.
func deduplicateWriteCLICommand(args []string) bool {
	if len(args) == 0 || (args[0] != deduplicateCommandName && args[0] != "dedup" && args[0] != "dedupe") {
		return false
	}
	var yes, undo, dryRun bool
	for _, arg := range args[1:] {
		if arg == "--" {
			break
		}
		switch {
		case arg == "--yes" || arg == "-y":
			yes = true
		case strings.HasPrefix(arg, "--yes="):
			if enabled, err := strconv.ParseBool(strings.TrimPrefix(arg, "--yes=")); err == nil {
				yes = enabled
			}
		case arg == "--undo" || strings.HasPrefix(arg, "--undo="):
			undo = true
		case arg == "--dry-run":
			dryRun = true
		case strings.HasPrefix(arg, "--dry-run="):
			if enabled, err := strconv.ParseBool(strings.TrimPrefix(arg, "--dry-run=")); err == nil {
				dryRun = enabled
			}
		}
	}
	return (yes || undo) && !dryRun
}

func manualSyncCacheFlagValues(args []string) (force, skip bool) {
	for _, arg := range args {
		switch arg {
		case "--build-cache", "--build-cache=true":
			force = true
		case "--no-build-cache", "--no-build-cache=true":
			skip = true
		case "--build-cache=false":
			force = false
		case "--no-build-cache=false":
			skip = false
		}
	}
	return force, skip
}

// queueCacheRefreshAfterManualSync runs after a manual write.
// The background builder validates files before applying the rebuild
// interval, so a recent marker cannot postpone repair of a damaged publication.
func (a *storeAPIAdapter) queueCacheRefreshAfterManualSync(force, skip bool) error {
	return a.queueCacheRefreshAfterWrite(force, skip, force)
}

func (a *storeAPIAdapter) queueCacheRefreshAfterWrite(force, skip, bypassInterval bool) error {
	if a == nil || a.cacheJobs == nil || skip {
		return nil
	}
	if a.config == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := a.config
	logger := repairLogger(a.logger)
	if !force && !cfg.Analytics.AutoBuildCache {
		return nil
	}
	if a.cacheJobs.Stopped() {
		return nil // Shutdown must not turn a completed sync into a failure.
	}
	if store.IsPostgresURL(cfg.DatabaseDSN()) {
		return nil
	}
	mode := daemonanalytics.RefreshScheduled
	if force || bypassInterval {
		mode = daemonanalytics.RefreshAuto
	}
	job, err := a.cacheJobs.AcceptAfterWrite(mode)
	if err != nil {
		if a.cacheJobs.Stopped() {
			return nil // Shutdown must not turn a completed sync into a failure.
		}
		return fmt.Errorf("queue analytics cache build after sync: %w", err)
	}
	if job.JobID != "" {
		logger.Info("queued analytics cache build after manual sync", "job_id", job.JobID)
	}
	return nil
}
