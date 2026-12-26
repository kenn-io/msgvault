package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/cligrammar"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonanalytics"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/store"
	"golang.org/x/oauth2"
	"golang.org/x/sync/singleflight"
)

var rootCmd = newRootCommand()

func newRootCommand() *cobra.Command {
	root := &cobra.Command{
		Use:           daemonService,
		Short:         "Offline email, chat, and meeting archive tool",
		SilenceErrors: true,
		SilenceUsage:  true,
		Long:          rootHelp,
		PersistentPreRunE: func(cmd *cobra.Command, args []string) error {
			inv := prepareInvocation(cmd)
			if inv == nil {
				return errors.New("missing invocation state")
			}
			// Check invocation contracts before configuration or daemon startup.
			// The final renderer owns concise diagnostics instead of usage dumps.
			if err := cmd.ValidateRequiredFlags(); err != nil {
				return usageErr(cmd, err)
			}
			if err := cmd.ValidateFlagGroups(); err != nil {
				return usageErr(cmd, err)
			}

			// Help-only groups and command discovery read no runtime state,
			// so they need neither config nor the delegated capability gate.
			if isHelpOnlyGroup(cmd) || isCLIDiscoveryCommand(cmd) || (cmd == importCmd && len(args) == 0) {
				cmd.SilenceUsage = true
				return nil
			}

			// Agent-delegated mode: detect before any local owner lifecycle.
			// Only commands in agentDelegatedCapable's set may run this way.
			// Reject flags that are meaningless in delegated mode, then skip
			// config.Load, EnsureHomeDir, and logging init entirely — a
			// delegated invocation must not depend on local configuration or
			// writable local storage.
			if isAgentMode(inv) {
				if !agentDelegatedCapable(cmd) {
					return &cliError{
						Kind:     cliUnavailableKind,
						Code:     "not_permitted",
						Message:  strings.TrimPrefix(cmd.CommandPath(), "msgvault ") + " is not available in agent-delegated mode",
						Hint:     "ask the archive owner to run it; delegated commands: " + agentDelegatedHelp(),
						ExitCode: 7,
					}
				}
				if inv.options.cfgFile != "" {
					return withHint(usageErr(cmd, errors.New("--config is not allowed in agent-delegated mode")), "remove --config; delegated mode does not read local configuration")
				}
				if inv.options.remoteName != "" {
					return withHint(usageErr(cmd, errors.New("--remote is not allowed in agent-delegated mode")), "remove --remote; delegated mode uses --agent-url")
				}
				if inv.options.homeDir != "" {
					return withHint(usageErr(cmd, errors.New("--home is not allowed in agent-delegated mode")), "remove --home; delegated mode does not read local archive storage")
				}
				inv.cfg = &config.Config{}
				inv.logger = slog.New(slog.DiscardHandler)
				cmd.SilenceUsage = true
				return nil
			}

			// Skip config loading (and therefore logging setup) for
			// commands that must run without touching disk or config.
			if skipsConfigLoad(cmd) {
				cmd.SilenceUsage = true
				return nil
			}

			// Load config first; logging options live under [log].
			var err error
			load := config.LoadClientWithOverrides
			if requiresStrictConfig(cmd) {
				load = config.LoadWithOverrides
			}
			inv.cfg, err = load(inv.options.cfgFile, inv.options.homeDir, serveRuntimeOverrides(cmd))
			if err != nil {
				return fmt.Errorf("load config: %w", err)
			}
			// Child processes get these flags and can run in another
			// directory, so pass on the paths that were loaded.
			if inv.options.cfgFile != "" {
				inv.options.cfgFile = inv.cfg.ConfigFilePath()
			}
			if inv.options.homeDir != "" {
				inv.options.homeDir = inv.cfg.HomeDir
			}
			if inv.options.remoteName != "" {
				if inv.options.useLocal {
					return withHint(usageErr(cmd, errors.New("--local and --remote are incompatible")), "drop --local to use the named remote, or drop --remote to use the local daemon")
				}
				if err := inv.cfg.SelectRemote(inv.options.remoteName); err != nil {
					return err
				}
			}
			if err := inv.cfg.EnsureHomeDir(); err != nil {
				return fmt.Errorf(
					"create data directory %s: %w",
					inv.cfg.HomeDir, err,
				)
			}

			// Resolve logging options. CLI flags override config;
			// --verbose forces debug level regardless of other
			// settings.
			var levelOverride *slog.Level
			if inv.options.verbose {
				lv := slog.LevelDebug
				levelOverride = &lv
			}
			levelString := inv.options.logLevel
			if levelString == "" {
				levelString = inv.cfg.Log.Level
			}
			if err := logging.ValidateLevel(levelString); err != nil {
				if inv.options.logLevel != "" {
					return withHint(validationErr(cmd, err), "choose one of: debug, info, warn, error")
				}
				return err
			}
			logsDir := inv.cfg.LogsDir()
			// File logging is opt-in: requires [log].enabled,
			// [log].dir, or --log-file. --no-log-file overrides.
			fileDisabled := inv.options.noLogFile || (inv.options.logFile == "" && !inv.cfg.Log.Enabled && inv.cfg.Log.Dir == "")

			// SQL tracing (--log-sql or [log].sql_trace) emits at INFO, so treat
			// it as an implicit request for info-level logging: skip the
			// interactive-terminal quieting below that would otherwise raise the
			// console level to WARN and suppress the very output the user asked for.
			sqlTrace := inv.options.logSQL || inv.cfg.Log.SQLTrace

			// When the stderr fallback is the only sink and the user
			// hasn't asked for a level, quiet routine INFO noise on an
			// interactive terminal. The terminal check preserves INFO
			// for the background daemon child (stderr → serve.log).
			// The same condition means a person is reading stderr, so
			// render records human-style (no timestamps or run_id)
			// instead of logfmt.
			humanConsole := false
			if levelOverride == nil && !sqlTrace {
				stderrIsTerminal := isatty.IsTerminal(os.Stderr.Fd()) ||
					isatty.IsCygwinTerminal(os.Stderr.Fd())
				if consoleLevel := logging.ResolveConsoleLevel(
					levelString, inv.options.verbose, fileDisabled, stderrIsTerminal, isDaemonConsoleSubprocess(),
				); consoleLevel != nil {
					levelOverride = consoleLevel
					humanConsole = true
				}
			}

			// Close a previous log handler if tests re-enter
			// PersistentPreRunE without going through ExecuteContext.
			if inv.logResult != nil {
				inv.logResult.Close()
				inv.logResult = nil
			}

			inv.logResult, err = logging.BuildHandler(logging.Options{
				LogsDir:       logsDir,
				FilePath:      inv.options.logFile,
				FileDisabled:  fileDisabled,
				LevelOverride: levelOverride,
				LevelString:   levelString,
				HumanConsole:  humanConsole,
			})
			if err != nil {
				return fmt.Errorf("build logger: %w", err)
			}
			inv.logger = slog.New(inv.logResult.Handler)
			// logResult.RunID is available for any command that needs it.
			slog.SetDefault(inv.logger)

			// Configure the store's SQL logging adapter now that
			// slog.Default is set. Flag overrides config; a zero
			// SlowMs falls back to the built-in default (100 ms).
			slowMs := inv.options.logSQLSlow
			if slowMs == 0 {
				slowMs = inv.cfg.Log.SQLSlowMs
			}
			store.ConfigureSQLLogging(store.SQLLogOptions{
				SlowMs:    slowMs,
				FullTrace: sqlTrace,
			})

			// Startup header: one structured line per run that
			// captures everything you'd want to correlate later.
			// Positional args may contain email addresses, search
			// queries, or other PII — log only the count at info
			// level and the full (sanitized) values at debug.
			inv.logger.Info("msgvault startup",
				"command", cmd.CommandPath(),
				"argc", len(args),
				"version", Version,
				"go_version", runtime.Version(),
				"os", runtime.GOOS,
				"arch", runtime.GOARCH,
				"config_path", inv.cfg.ConfigFilePath(),
				"data_dir", inv.cfg.Data.DataDir,
				"log_file", inv.logResult.FilePath,
				"level", inv.logResult.Level.String(),
			)
			inv.logger.Debug("msgvault startup args",
				"args", sanitizeArgs(args),
			)
			cmd.SilenceUsage = true
			return nil
		},
		// Note: log file closing is handled by ExecuteContext's deferred
		// shutdown, which runs after the exit record is written. Do not
		// close logResult in PersistentPostRunE — doing so drops the
		// "msgvault exit" log line on successful runs.
	}
	registerRootFlags(root)
	registerAgentFlags(root)
	return root
}

// strictConfigAnnotation marks the commands that start or replace a daemon,
// and setup commands that must fail before an OAuth browser flow.
const strictConfigAnnotation = "msgvault/strict-config"

// requiresStrictConfig reports whether cmd must fail on invalid settings that
// only the daemon reads. Every other command loads them leniently and warns,
// so it can still reach a running daemon.
func requiresStrictConfig(cmd *cobra.Command) bool {
	return cmd.Annotations[strictConfigAnnotation] != ""
}

// markStrictConfig makes cmd fail at load on an invalid daemon-only setting.
func markStrictConfig(cmd *cobra.Command) *cobra.Command {
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	cmd.Annotations[strictConfigAnnotation] = "required"
	return cmd
}

// warnDaemonConfigError prints each invalid daemon-only setting once, after
// the command ran, unless runErr or the stderr a proxied child streamed
// already reports it. The daemon's own CLI
// children stay quiet; their parent warned.
func warnDaemonConfigError(root *cobra.Command, cfg *config.Config, runErr error) {
	if cfg == nil || isDaemonConsoleSubprocess() {
		return
	}
	err := cfg.DaemonConfigError()
	if err == nil {
		return
	}
	errs := []error{err}
	if joined, ok := err.(interface{ Unwrap() []error }); ok {
		errs = joined.Unwrap()
	}
	for _, e := range errs {
		if alreadyReported(runErr, e) {
			continue
		}
		_, _ = fmt.Fprintf(root.ErrOrStderr(), "Warning: invalid daemon config: %v\n", e)
	}
}

// alreadyReported reports whether runErr, or the stderr a failed proxied child
// streamed, already shows err.
func alreadyReported(runErr, err error) bool {
	if child, ok := errors.AsType[proxiedChildError](runErr); ok {
		return child.reported(err)
	}
	return runErr != nil && (errors.Is(runErr, err) || strings.Contains(runErr.Error(), err.Error()))
}

// skipsConfigLoad reports whether cmd must run without loading config
// or touching the msgvault home directory (e.g. version, completion,
// and the skills group, which only writes agent skill files).
func skipsConfigLoad(cmd *cobra.Command) bool {
	switch stableCommandPath(cmd) {
	case "schema-version":
		database, _ := cmd.Flags().GetBool("database")
		return !database
	case "version", "update", "quickstart", "openapi", "completion",
		"embeddings " + embeddingsOptimizeWorkerName,
		cobra.ShellCompRequestCmd, cobra.ShellCompNoDescRequestCmd:
		return true
	}
	for c := cmd; c != nil; c = c.Parent() {
		if c == skillsCmd || c == agentCmd {
			return true
		}
	}
	return false
}

// agentDelegatedCapable reports whether cmd may be invoked in agent-delegated
// mode (i.e. with --agent-url and --agent-token-file). Only commands that
// work without local configuration or a local daemon are permitted; all others
// must be run by the owner.
func agentDelegatedCapable(cmd *cobra.Command) bool {
	path := stableCommandPath(cmd)
	if path == "calendar" || strings.HasPrefix(path, "calendar ") {
		return true
	}
	return agentDelegatedCommand(path)
}

// agentDelegatedCommand owns the command set offered to an agent grant.
var agentDelegatedCommands = []string{
	"search", "show-message", "show-thread", "stats", "timeline",
	"draft-reply", "draft-compose", "draft-get", "draft-edit", "draft-delete", "draft-recover",
	"archive", "unarchive", "mcp",
}

func agentDelegatedCommand(name string) bool {
	return slices.Contains(agentDelegatedCommands, name)
}

func agentDelegatedHelp() string {
	paths := make([]string, 0, len(agentDelegatedCommands)+1)
	for _, name := range agentDelegatedCommands {
		paths = append(paths, strings.Join(cligrammar.Canonical([]string{name}), " "))
	}
	return strings.Join(append(paths, "calendar commands"), ", ")
}

// sanitizeArgs removes anything that might carry a secret before
// the argv hits the log file. Values for flags known to contain
// credentials (--password, --token, --client-secret, ...) are
// replaced with "<redacted>". Unknown flags pass through so the
// log still captures the user's intent.
func sanitizeArgs(args []string) []string {
	out := make([]string, 0, len(args))
	redactNext := false
	sensitive := map[string]bool{
		"--password":       true,
		"--key-file":       true,
		"--token":          true,
		"--client-secret":  true,
		"--access-token":   true,
		"--refresh-token":  true,
		"--client-secrets": true,
		"--body":           true,
	}
	for _, a := range args {
		if redactNext {
			out = append(out, "<redacted>")
			redactNext = false
			continue
		}
		if before, _, ok := strings.Cut(a, "="); ok {
			key := before
			if sensitive[key] {
				out = append(out, key+"=<redacted>")
				continue
			}
		}
		if sensitive[a] {
			out = append(out, a)
			redactNext = true
			continue
		}
		out = append(out, a)
	}
	return out
}

// ExecuteContext runs the root command with the given context,
// enabling graceful shutdown when the context is cancelled.
// Installs a panic recovery and closes the log file handler on
// return so every run ends cleanly in the log.
func ExecuteContext(ctx context.Context) error {
	stopPipe := isDaemonCLISubprocess() && os.Getenv(daemonCLIImportCancelEnv) == "1"
	if stopPipe {
		var cancel context.CancelFunc
		ctx, cancel = context.WithCancel(ctx)
		defer cancel()
		go waitForDaemonImportCancellation(os.Stdin, cancel)
	}
	ensureHelpLayout(rootCmd)
	ensureSilenceUsageWrapped(rootCmd)
	inv := invocationFromContext(ctx)
	if inv == nil {
		inv = newInvocation()
		ctx = withInvocation(ctx, inv)
	}
	inv.rawArgs = os.Args[1:]
	err := executeAndRestart(ctx, rootCmd)
	if stopPipe && ctx.Err() == context.Canceled && importer.OnlyErrorsOf(err, context.Canceled) {
		return errors.Join(err, ErrSyncInterrupted)
	}
	return err
}

// A requested restart must finish starting its replacement after shutdown cancels ctx.
func executeAndRestart(ctx context.Context, root *cobra.Command) error {
	err := executeRootContext(ctx, root)
	if restart, ok := errors.AsType[*restartError](err); ok {
		args := append([]string(nil), os.Args...)
		env := withStartupCacheBuildIntent(os.Environ(), daemonanalytics.IntentNone)
		env = append(env, restartPortEnv+"="+strconv.Itoa(restart.port))
		return reexecServe(context.WithoutCancel(ctx), args, env)
	}
	return err
}

// executeRootContext gives one root execution a private owner for parsed
// options, loaded configuration and cleanup resources. The Cobra registry is
// shared by the process, so callers still serialize full tree executions.
func executeRootContext(ctx context.Context, root *cobra.Command) (result error) {
	if root == nil {
		return errors.New("nil root command")
	}
	ensureSilenceUsageWrapped(root)
	inv := invocationFromContext(ctx)
	if inv == nil {
		inv = newInvocation()
		ctx = withInvocation(ctx, inv)
	}
	root.SetContext(ctx)

	// Recover and render before closing invocation resources.
	defer func() {
		inv.sends.Wait(50 * time.Millisecond)
		if inv.logResult != nil {
			inv.logResult.Close()
			inv.logResult = nil
		}
		inv.cfg = nil
		clearInvocationFlags(root)
	}()
	var executingCommand *cobra.Command
	defer func() {
		if recovered := recover(); recovered != nil {
			if inv.logger != nil {
				inv.logger.Error("msgvault panic", "panic", fmt.Sprint(recovered), "stack", string(debug.Stack()))
			} else {
				_, _ = fmt.Fprintf(os.Stderr, "msgvault panic: %v\n%s\n", recovered, debug.Stack())
			}
			result = &cliError{
				Kind:     "internal",
				Code:     "internal",
				Message:  "unexpected internal failure",
				Hint:     "check 'msgvault version' and report this failure with the CLI log",
				ExitCode: 1,
			}
			command := inv.command
			if command == nil {
				command = executingCommand
			}
			if command == nil {
				command = root
			}
			renderCLIError(command.ErrOrStderr(), classifyCLIError(command, result), cliJSONRequested(command, inv.rawArgs))
		}
	}()

	root.SilenceErrors, root.SilenceUsage = true, true
	command, err := root.ExecuteContextC(root.Context())
	executingCommand = command
	if command == nil {
		command = root
	}
	if err != nil && inv.command == nil {
		// ExecuteC failed during discovery/argument parsing, before any pre-run.
		// Runtime text is never guessed to be a usage error by its wording.
		err = usageErr(command, err)
	}
	warnDaemonConfigError(root, inv.cfg, err)

	exitLogged := false
	if err != nil {
		_, isProxy := errors.AsType[proxiedChildError](err)
		if isProxy || (command != root && command.SilenceErrors) {
			// The proxied child or draft handler already streamed its diagnostic.
			exitLogged = true
		} else {
			diagnostic := classifyCLIError(command, err)
			_, mailInterrupted := errors.AsType[*mailImportInterruptedError](err)
			// A canceled request can also carry an independent import failure.
			if (mailInterrupted || ctx.Err() == context.Canceled) && importer.OnlyErrorsOf(err, context.Canceled) {
				diagnostic.Kind, diagnostic.Code, diagnostic.ExitCode = "interrupted", "interrupted", ExitCodeInterrupted
				diagnostic.Message, diagnostic.Hint = "Interrupted", ""
			}
			jsonMode := cliJSONRequested(command, inv.rawArgs)
			// Log the exit outcome before the terminal diagnostic so log
			// records never follow the final JSON error or hint line.
			if inv.logResult != nil && inv.logger != nil {
				inv.logger.Info("msgvault exit",
					"outcome", "error", "error", diagnostic.Error(),
				)
			}
			exitLogged = true
			if !mailInterrupted || jsonMode {
				renderCLIError(command.ErrOrStderr(), diagnostic, jsonMode)
			}
			err = diagnostic
		}
	}

	// Record the exit outcome so users can see the per-run
	// result in the log without parsing error messages.
	if inv.logResult != nil && inv.logger != nil && !exitLogged {
		if err != nil {
			inv.logger.Info("msgvault exit",
				"outcome", "error", "error", err.Error(),
			)
		} else {
			inv.logger.Info("msgvault exit", "outcome", "ok")
		}
	}
	if err != nil {
		return fmt.Errorf("execute command: %w", err)
	}
	if restart := inv.restart.Load(); restart != nil {
		return restart
	}
	return nil
}

var silencedRoots sync.Map

func ensureSilenceUsageWrapped(root *cobra.Command) {
	ensureCommandGrammar(root)
	if root == nil {
		return
	}
	if _, loaded := silencedRoots.LoadOrStore(root, struct{}{}); !loaded {
		silenceUsageInRunE(root)
	}
}

// silenceUsageInRunE installs error classification at Cobra's validation boundaries.
func silenceUsageInRunE(cmd *cobra.Command) {
	previousFlagError := cmd.FlagErrorFunc()
	cmd.SetFlagErrorFunc(func(command *cobra.Command, err error) error {
		if previousFlagError != nil {
			err = previousFlagError(command, err)
		}
		return cliFlagError(command, err)
	})
	if cmd.Args != nil {
		original := cmd.Args
		cmd.Args = func(command *cobra.Command, args []string) error {
			if err := original(command, args); err != nil {
				if _, ok := errors.AsType[*cliError](err); ok {
					return err
				}
				if _, ok := errors.AsType[interface {
					error
					Hint() string
				}](err); ok {
					return err
				}
				// A group has no use line of its own to show.
				if isHelpOnlyGroup(command) {
					return usageErr(command, err)
				}
				return withHint(usageErr(command, err), "usage: "+command.UseLine()+"; "+commandHelpHint(command))
			}
			return nil
		}
	}
	if cmd.RunE != nil {
		original := cmd.RunE
		cmd.RunE = func(command *cobra.Command, args []string) error {
			command.SilenceUsage = true
			return original(command, args)
		}
	}
	for _, child := range cmd.Commands() {
		silenceUsageInRunE(child)
	}
}

// oauthSetupHint returns help text for OAuth configuration issues,
// using the actual config file path so it's clear on all platforms.
func oauthSetupHint(cfg *config.Config) string {
	configPath := "<config file>"
	if cfg != nil {
		configPath = cfg.ConfigFilePath()
	}
	hint := fmt.Sprintf(`
Gmail and Google Calendar need a Google Cloud OAuth credential:
  1. Follow the setup guide: https://msgvault.io/guides/oauth-setup/
  2. Download the client_secret.json file
  3. Create or edit %s:
       [oauth]
       client_secrets = "/path/to/client_secret.json"`, configPath)
	if cfg != nil && len(cfg.OAuth.Apps) > 0 {
		hint += "\n\nNamed OAuth apps are configured. " +
			"Use 'add-account <email> --oauth-app <name>' to bind an account."
	}
	return hint
}

// errOAuthNotConfigured returns a helpful error when OAuth client secrets are missing.
// It also searches for client_secret*.json files in common locations.
func errOAuthNotConfigured(cfg *config.Config) error {
	// Check common locations for client_secret*.json
	hint := tryFindClientSecrets(cfg)
	if hint != "" {
		return fmt.Errorf("OAuth client secrets not configured.%s", hint)
	}
	return fmt.Errorf("OAuth client secrets not configured.%s", oauthSetupHint(cfg))
}

// tryFindClientSecrets looks for client_secret*.json in common locations
// and returns a hint if found.
func tryFindClientSecrets(cfg *config.Config) string {
	home, _ := os.UserHomeDir()
	candidates := []string{
		filepath.Join(home, "Downloads", "client_secret*.json"),
		"client_secret*.json",
	}
	if cfg != nil {
		candidates = append(candidates, filepath.Join(cfg.HomeDir, "client_secret*.json"))
	}

	for _, pattern := range candidates {
		matches, _ := filepath.Glob(pattern)
		if len(matches) > 0 {
			configPath := "<config file>"
			if cfg != nil {
				configPath = cfg.ConfigFilePath()
			}
			return fmt.Sprintf(`

Found OAuth credentials at: %s

To use this file, add to %s:
  [oauth]
  client_secrets = %q

Or copy the file to your msgvault home directory:
  cp %q ~/.msgvault/client_secret.json`, matches[0], configPath, matches[0], matches[0])
		}
	}
	return ""
}

// wrapOAuthError wraps an oauth/client-secrets error with setup instructions
// if the root cause is a missing or unreadable secrets file.
func wrapOAuthError(err error, cfg *config.Config) error {
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, os.ErrPermission) {
		return fmt.Errorf("OAuth client secrets file not accessible: %w%s", errors.Join(oauth.ErrClientConfig, err), oauthSetupHint(cfg))
	}
	return err
}

// isAuthInvalidError returns true if the error indicates the OAuth token is
// permanently invalid (expired or revoked), as opposed to a transient failure
// like a network error or context cancellation.
func isAuthInvalidError(err error) bool {
	if retrieveErr, ok := errors.AsType[*oauth2.RetrieveError](err); ok {
		// Google returns "invalid_grant" when refresh tokens are expired or revoked
		return retrieveErr.ErrorCode == "invalid_grant"
	}
	return false
}

// tokenReauthorizer abstracts the oauth.Manager methods used by
// getTokenSourceWithReauth, making the function testable without real OAuth.
type tokenReauthorizer interface {
	TokenSource(ctx context.Context, email string) (oauth2.TokenSource, error)
	Authorize(ctx context.Context, email string) error
	AuthorizeManual(ctx context.Context, email string) error
}

type scopePreservingReauthorizer interface {
	AuthorizeManualPreservingGrantedScopes(ctx context.Context, email string) error
}

// grantInspector is implemented by managers that record which scopes a token
// was granted. Remediation guidance uses it to stay faithful to the account's
// current grant: an account deliberately narrowed to read-only must not be
// handed a command that would widen it again.
type grantInspector interface {
	GrantedScopes(ctx context.Context, email string) []string
}

// accountIsNarrowed reports whether the account's recorded grant is Gmail
// read-only. A manager that cannot report scopes, or a grant with no Gmail
// scopes at all, is treated as not narrowed, so guidance is unchanged for
// every pre-existing case.
func accountIsNarrowed(ctx context.Context, mgr tokenReauthorizer, email string) bool {
	inspector, ok := mgr.(grantInspector)
	if !ok {
		return false
	}
	return oauth.IsNarrowedGmailGrant(inspector.GrantedScopes(ctx, email))
}

// readonlyFlagSuffix renders the grant-affecting flag for inclusion in
// remediation commands.
func readonlyFlagSuffix(readonly bool) string {
	if readonly {
		return " --readonly"
	}
	return ""
}

// reauthHint returns caller-specific, out-of-band re-authorization guidance for
// an expired/revoked token in a non-interactive session. Gmail and Calendar use
// different commands (add-account vs add-calendar), so the shared reauth helper
// must be told which one to point the user at.
//
// readonly reports whether the account's current grant is Gmail read-only, so
// the suggested command preserves that rather than silently widening it.
type reauthHint func(email string, readonly bool) string

// gmailReauthHint points at add-account, the Gmail authorization command.
//
// For a narrowed account this suggests `--readonly --force`, which looks like
// the combination add-account refuses. It is not: that refusal fires only when
// the account holds a Gmail write scope, and a narrowed account by definition
// holds none. Here --force is doing its ordinary job — discard a dead token and
// authorize again — at the same scope the account already has, which neither
// narrows nor widens anything.
func gmailReauthHint(email string, readonly bool) string {
	flags := readonlyFlagSuffix(readonly)
	return fmt.Sprintf(
		"re-authorize with 'msgvault add-account %s%s --force' (or "+
			"'msgvault add-account %s%s --headless' on a server without a browser)",
		email, flags, email, flags,
	)
}

// calendarReauthHint points at add-calendar, the Calendar authorization
// command. Calendar has a single read-only scope, so there is no grant mode to
// preserve.
func calendarReauthHint(email string, _ bool) string {
	return fmt.Sprintf(
		"re-authorize with 'msgvault add-calendar %s' (or "+
			"'msgvault add-calendar %s --headless' on a server without a browser)",
		email, email,
	)
}

// getTokenSourceWithReauth tries to get a token source for the given email.
// If the token exists but is expired/revoked (invalid_grant), it automatically
// deletes the old token and re-initiates the OAuth browser flow.
// Transient errors (network, context cancellation) are returned as-is without
// deleting the token.
// The interactive parameter controls whether the function can open a browser
// for re-authorization. Callers should pass the result of an isatty check.
// The recovery hint supplies the caller-specific out-of-band re-authorization
// guidance printed when a non-interactive session cannot open a browser.
func getTokenSourceWithReauth(
	ctx context.Context,
	mgr tokenReauthorizer,
	email string,
	interactive bool,
	recovery reauthHint,
) (oauth2.TokenSource, error) {
	tokenSource, err := mgr.TokenSource(ctx, email)
	if err == nil {
		return tokenSource, nil
	}

	// Missing or malformed token files need a new sign-in.
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, oauth.ErrInvalidTokenJSON) {
		return nil, fmt.Errorf("get token source: %w (run 'add-account %s' first)", err, email)
	}

	// Token exists but failed — only auto-reauth for auth-invalid errors
	if !isAuthInvalidError(err) {
		return nil, fmt.Errorf("get token source for %s: %w", email, err)
	}

	// Non-interactive session cannot open a browser for reauth.
	// This runs inside the daemon's non-TTY CLI subprocess, where the
	// remedy is to re-authorize out of band. On a desktop, add-account's
	// --force browser flow works even from here (it opens its own loopback
	// callback). On a headless server with no browser, --headless prints
	// device-code instructions instead (--force is browser-only).
	// Read the recorded grant before any reauthorization replaces it, so the
	// guidance reflects what the account holds now.
	narrowed := accountIsNarrowed(ctx, mgr, email)

	if !interactive {
		return nil, fmt.Errorf(
			"token for %s is expired or revoked; %s",
			email, recovery(email, narrowed),
		)
	}

	fmt.Printf("Token for %s is expired or revoked. Re-authorizing...\n", email)

	// Use manual flow (no browser auto-launch) so the user sees which
	// account needs authorization and can select the correct one.
	// AuthorizeManual validates the token and atomically saves it,
	// so the old token is only overwritten after validation succeeds.
	if authErr := authorizeManualForReauth(ctx, mgr, email); authErr != nil {
		if mismatch, ok := errors.AsType[*oauth.TokenMismatchError](authErr); ok {
			return nil, fmt.Errorf(
				"re-authorize %s: %w\n"+
					"If this account uses an alias, remove "+
					"and re-add with the primary address:\n"+
					"  msgvault remove-account %s --type gmail\n"+
					"  msgvault add-account %s%s",
				email, authErr,
				mismatch.Expected, mismatch.Actual,
				readonlyFlagSuffix(narrowed),
			)
		}
		return nil, fmt.Errorf("re-authorize %s: %w", email, authErr)
	}

	// Retry with the new token
	tokenSource, err = mgr.TokenSource(ctx, email)
	if err != nil {
		return nil, fmt.Errorf("get token source after re-authorization: %w", err)
	}

	return tokenSource, nil
}

func authorizeManualForReauth(ctx context.Context, mgr tokenReauthorizer, email string) error {
	if preserving, ok := mgr.(scopePreservingReauthorizer); ok {
		return preserving.AuthorizeManualPreservingGrantedScopes(ctx, email)
	}
	return mgr.AuthorizeManual(ctx, email)
}

// oauthManagerCache returns a resolver function that lazily creates and
// caches oauth.Manager instances keyed by app name. The cache is safe
// for concurrent use (serve runs scheduled syncs in goroutines).
func oauthManagerCache(state *invocation) func(ctx context.Context, appName string) (*oauth.Manager, error) {
	cache := &oauthManagers{state: state, managers: map[string]*oauth.Manager{}}
	return cache.get
}

// oauthManagers creates a manager per app. Creating one can run
// client_secrets_command, so the mutex guards only the map. Concurrent callers
// for one app share a single load, and each caller stops waiting when its own
// context ends.
type oauthManagers struct {
	state    *invocation
	mu       sync.Mutex
	loads    singleflight.Group
	managers map[string]*oauth.Manager
	// joined lets tests wait until a caller is attached to the in-flight load.
	joined func(appName string)
}

// loaderContextEndedError marks a shared load that stopped because the caller
// that started it was cancelled or ran out of time, not because loading failed.
type loaderContextEndedError struct{ err error }

func (e *loaderContextEndedError) Error() string { return e.err.Error() }
func (e *loaderContextEndedError) Unwrap() error { return e.err }

func (c *oauthManagers) cached(appName string) (*oauth.Manager, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	mgr, ok := c.managers[appName]
	return mgr, ok
}

func (c *oauthManagers) get(ctx context.Context, appName string) (*oauth.Manager, error) {
	for {
		if mgr, ok := c.cached(appName); ok {
			return mgr, nil
		}
		result := c.loads.DoChan(appName, func() (any, error) { return c.load(ctx, appName) })
		if c.joined != nil {
			c.joined(appName)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case loaded := <-result:
			// The load ran under another caller's context. If that context
			// ended, this caller loads again under its own.
			if _, ended := errors.AsType[*loaderContextEndedError](loaded.Err); ended && ctx.Err() == nil {
				continue
			}
			if loaded.Err != nil {
				return nil, loaded.Err
			}
			mgr, ok := loaded.Val.(*oauth.Manager)
			if !ok {
				return nil, fmt.Errorf("load OAuth manager for %q: unexpected result %T", appName, loaded.Val)
			}
			return mgr, nil
		}
	}
}

// load runs once per app at a time. It checks the map again because a load
// that finished just before this one began may already have published.
func (c *oauthManagers) load(ctx context.Context, appName string) (*oauth.Manager, error) {
	if mgr, ok := c.cached(appName); ok {
		return mgr, nil
	}
	mgr, err := loadOAuthManager(ctx, liveMailInvocation(c.state), appName)
	if err != nil {
		if ctx.Err() != nil {
			return nil, &loaderContextEndedError{err: err}
		}
		return nil, err
	}
	c.mu.Lock()
	c.managers[appName] = mgr
	c.mu.Unlock()
	return mgr, nil
}

func loadOAuthManager(ctx context.Context, state *invocation, appName string) (*oauth.Manager, error) {
	if state == nil || state.cfg == nil || state.logger == nil {
		return nil, errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	credentials, err := cfg.OAuth.CredentialsFor(appName)
	if err != nil {
		return nil, errors.Join(oauth.ErrClientConfig, err)
	}
	mgr, err := oauth.NewManagerWithCredentials(ctx, credentials, cfg.TokensDir(), cfg.OAuth.Tokens,
		state.logger, oauth.Scopes)
	if err != nil {
		return nil, wrapOAuthError(fmt.Errorf("create oauth manager: %w", err), cfg)
	}
	return mgr, nil
}

// sourceOAuthApp extracts the oauth app name from a Source, returning ""
// for the default app.
func sourceOAuthApp(src *store.Source) string {
	if src != nil && src.OAuthApp.Valid {
		return src.OAuthApp.String
	}
	return ""
}

func registerRootFlags(root *cobra.Command) {
	flags := root.PersistentFlags()
	flags.String("config", "", "config file (default: ~/.msgvault/config.toml)")
	flags.String("home", "", "home directory (overrides MSGVAULT_HOME)")
	flags.Bool(localValue, false, "use local daemon instead of configured remote")
	flags.String(remoteFlag, "", "use the named remote from a [remotes.<name>] config table")
	flags.String("log-file", "",
		"override log file path (default: <data dir>/logs/msgvault-YYYY-MM-DD.log)")
	flags.Bool("no-log-file", false,
		"disable the log file for this run (stderr output stays on)")
	clirun.AddLoggingFlags(flags)
}
