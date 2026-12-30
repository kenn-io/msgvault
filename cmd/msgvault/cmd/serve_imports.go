package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/importcmd"
	"go.kenn.io/msgvault/internal/store"
)

// importRunner carries out an import command once its flags are valid. The CLI
// forwards the command to the daemon, and the daemon runs operation.
type importRunner func(cmd *cobra.Command, args []string, operation func(context.Context, importcmd.Archive) error) error

func forwardImport(cmd *cobra.Command, args []string, _ func(context.Context, importcmd.Archive) error) error {
	return runDaemonCLICommandHTTPFromCobraWithLocalFiles(cmd, args)
}

// bindImportResult gives an import --json through clioutput.BindResult. Only the
// daemon has a result to print; the CLI relays what the daemon printed.
func bindImportResult[T any](
	command *cobra.Command, run importRunner,
	operation func(context.Context, importcmd.Archive, []string) (T, error),
	writeText func(io.Writer, T) error,
) {
	var archive importcmd.Archive
	clioutput.BindResult(command, func(cmd *cobra.Command, args []string) (T, error) {
		return operation(cmd.Context(), archive, args)
	}, clioutput.WriteIndentedJSON, writeText)
	command.Flags().Lookup(flagJSON).Usage = "Output structured JSON"
	printResult := command.RunE
	command.RunE = func(cmd *cobra.Command, args []string) error {
		return run(cmd, args, func(ctx context.Context, open importcmd.Archive) error {
			archive = open
			cmd.SetContext(ctx)
			return printResult(cmd, args)
		})
	}
}

// importCommand reports a file import, which the daemon runs itself.
func importCommand(args []string) bool {
	return len(args) > 0 && (args[0] == "import" || strings.HasPrefix(args[0], "import-"))
}

func (a *storeAPIAdapter) runCLIImport(ctx context.Context, request commandRequest) error {
	dir := request.cwd
	if dir != "" && filepath.Separator != '\\' {
		// Checkpoints record the directory as a process running in it sees it:
		// without symbolic links, except on Windows.
		var err error
		if dir, err = filepath.EvalSymlinks(dir); err != nil {
			return fmt.Errorf("open the import's working directory: %w", err)
		}
	}
	run := func(cmd *cobra.Command, _ []string, operation func(context.Context, importcmd.Archive) error) error {
		return a.runImport(cmd, dir, operation)
	}
	group := &cobra.Command{Use: "import", RunE: func(*cobra.Command, []string) error {
		return errors.New("choose an import format")
	}}
	group.AddCommand(newImportGoogleChatCmd(run), newImportInstagramCmd(run),
		newImportSignalExportCmd(run), newImportWeechatCmd(run))
	// The CLI and the import endpoint report an interruption themselves.
	request.interrupted = func(_ *commandOutput, err error) error { return err }
	return a.runRequest(ctx, request, group, newImportDiscordPackageCmd(run), newImportEMLCommand(run), newImportEmlxCmd(run),
		newImportGvoiceCmd(run), newImportICSCommand(run),
		newImportIMazingCSVCmd(run), newImportImessageCmd(run), newImportLineCmd(run), newImportLinkedInCmd(run),
		newImportMaildirCommand(run), newImportMboxCmd(run), newImportMessagesCmd(run), newImportMessengerCmd(run),
		newImportPstCmd(run), newImportRedditCmd(run), newImportSignalCmd(run),
		newImportSlackdumpCmd(run), newImportSynctechSMSCmd(run), newImportTelegramCmd(run),
		newImportTikTokCmd(run), newImportWhatsAppCmd(run), newImportXCmd(run))
}

func (a *storeAPIAdapter) runImport(cmd *cobra.Command, dir string, operation func(context.Context, importcmd.Archive) error) error {
	ctx := cmd.Context()
	state := invocationFromContext(ctx)
	cfg, logger, errOut := state.cfg, state.logger, cmd.ErrOrStderr()
	settlePolicy := func(ctx context.Context) error {
		// The settings can change during a long import, so read them each time.
		if file, err := config.ReadConfigFile(cfg.ConfigFilePath()); err == nil && file.Exists {
			if saved, err := cfg.ReloadClientConfigFile(file); err == nil {
				return initializeConversationPolicy(ctx, a.store, saved, time.Now())
			}
		}
		// Without a readable configuration file, the archive keeps its policy.
		settings, err := a.store.ConversationPolicySettingsContext(ctx)
		if err != nil {
			return fmt.Errorf("read retained conversation policy: %w", err)
		}
		return initializeConversationPolicySettings(ctx, a.store, settings, time.Now())
	}
	if err := settlePolicy(ctx); err != nil {
		return err
	}
	return operation(ctx, importcmd.Archive{
		Store: a.store, Config: cfg, Dir: dir,
		Logger: logger, Out: cmd.OutOrStdout(), Err: errOut, RemoteImages: configuredRemoteImageFetcher(cfg),
		Migrate: func(ctx context.Context) error {
			return runStartupMigrationsWithNotice(ctx, a.store, state, errOut)
		},
		// An import can pass a context that outlives the request.
		RefreshCache: func(context.Context) error { return refreshRequestCache(ctx) },
		RebuildCache: func(context.Context) error {
			if store.IsPostgresURL(cfg.DatabaseDSN()) {
				return nil
			}
			build, cancel := withCancelGrace(ctx, canceledRefreshGrace)
			defer cancel()
			if err := buildRequestCache(build, cmd, buildCacheModeMessages); err != nil {
				return fmt.Errorf("refresh analytics cache: %w", err)
			}
			return nil
		},
		SettlePolicy: settlePolicy,
	})
}
