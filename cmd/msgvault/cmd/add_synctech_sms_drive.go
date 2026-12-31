package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/importcmd"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/synccmd"
	"go.kenn.io/msgvault/internal/synctechsms"
	"go.kenn.io/msgvault/internal/textimport"
	"google.golang.org/api/drive/v3"
	"google.golang.org/api/option"
)

func newAddSynctechSMSDriveCmd() *cobra.Command {
	var opts struct {
		OwnerPhone      string
		FolderID        string
		GoogleAccount   string
		Schedule        string
		OAuthApp        string
		SkipAuthForTest bool
	}
	cmd := &cobra.Command{
		Use:   "add-synctech-sms-drive <name>",
		Short: "Configure a Google Drive SMS Backup & Restore source",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			cfg := state.cfg
			if err := validateSynctechOwnerPhone(cmd, opts.OwnerPhone); err != nil {
				return err
			}
			if opts.FolderID == "" {
				return errors.New("--folder-id is required")
			}
			if opts.GoogleAccount == "" {
				return errors.New("--google-account is required")
			}
			if sourceRequestFrom(cmd) == nil {
				// Sign in here, where the browser is, before proxying. Other
				// numbers go to the daemon first, which refuses them unless
				// already archived and then signs in itself.
				if !opts.SkipAuthForTest && !IsRemoteMode(state) && textimport.IsE164(opts.OwnerPhone) {
					if err := ensureSynctechSMSDriveToken(cmd.Context(), cmd.OutOrStdout(), opts.GoogleAccount, opts.OAuthApp); err != nil {
						return err
					}
				}
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			name := args[0]
			if cfg.GetSynctechSMSSource(name) != nil {
				return fmt.Errorf("synctech-sms source %q already exists", name)
			}
			// Complete OAuth before persisting the source so a failed or
			// cancelled browser flow does not leave a half-configured
			// source in the config that blocks a retry.
			if !opts.SkipAuthForTest {
				if err := ensureSynctechSMSDriveToken(cmd.Context(), cmd.OutOrStdout(), opts.GoogleAccount, opts.OAuthApp); err != nil {
					return err
				}
			}
			source := config.SynctechSMSSource{
				Name:               name,
				Enabled:            true,
				Backend:            "drive",
				FolderID:           opts.FolderID,
				GoogleAccount:      opts.GoogleAccount,
				OwnerPhone:         opts.OwnerPhone,
				Schedule:           opts.Schedule,
				IncludeSMS:         true,
				IncludeMMS:         true,
				IncludeCalls:       true,
				IncludeAttachments: true,
				StableAfter:        "10m",
				OAuthApp:           opts.OAuthApp,
			}
			if err := config.AddSynctechSMSSource(cfg.ConfigFilePath(), source); err != nil {
				return fmt.Errorf("save config: %w", err)
			}
			if !opts.SkipAuthForTest {
				cmd.Println("Drive source configured.")
			}
			return nil
		},
	}
	cmd.Flags().StringVar(&opts.OwnerPhone, "owner-phone", "", "Owner phone number in E.164 format")
	cmd.Flags().StringVar(&opts.FolderID, "folder-id", "", "Google Drive folder ID")
	cmd.Flags().StringVar(&opts.GoogleAccount, "google-account", "", "Google account email used for Drive OAuth token lookup")
	cmd.Flags().StringVar(&opts.Schedule, "schedule", "30 4 * * *", "Cron schedule for Drive imports")
	cmd.Flags().StringVar(&opts.OAuthApp, "oauth-app", "", "Named OAuth app from config.toml")
	cmd.Flags().BoolVar(&opts.SkipAuthForTest, "skip-auth-for-test", false, "Skip OAuth setup in tests")
	_ = cmd.Flags().MarkHidden("skip-auth-for-test")
	return markStrictConfig(cmd)
}

func newSyncSynctechSMSCmd() *cobra.Command {
	return addManualSyncCacheFlags(&cobra.Command{
		Use:   "sync-synctech-sms <name>",
		Short: "Run one configured synctech-sms source now",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			request := sourceRequestFrom(cmd)
			if request == nil {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			src := request.cfg.GetSynctechSMSSource(args[0])
			if src == nil {
				return fmt.Errorf("synctech-sms source %q not found", args[0])
			}
			src.Path = importcmd.CallerPath(request.cwd, src.Path)
			env, cleanup, err := request.open(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			_, err = env.Synctech(cmd.Context(), *src, openSynctechDrive)
			return err
		},
	})
}

func runScheduledSynctechSMSSource(ctx context.Context, st *store.Store, src config.SynctechSMSSource) error {
	source, err := st.GetSourceByTypeAndIdentifier(ctx, synctechsms.SourceType, src.OwnerPhone)
	if err != nil && !errors.Is(err, store.ErrSourceNotFound) {
		return recordSyncAttempt(ctx, synctechsms.SourceType, src.OwnerPhone, err)
	}
	if source != nil && source.MergedIntoSourceID != 0 {
		return nil
	}
	env, err := sourceEnv(ctx, st)
	if err != nil {
		return err
	}
	_, err = env.Synctech(ctx, src, openSynctechDrive)
	return errors.Join(err, rebuildCacheAfterScheduledSync(context.WithoutCancel(ctx), "synctech-sms:"+src.Name))
}

// openSynctechDrive is a variable so tests can supply a Drive folder.
var openSynctechDrive synccmd.OpenDrive = newSynctechSMSDriveClient

func newSynctechSMSDriveClient(ctx context.Context, src config.SynctechSMSSource) (synctechsms.DriveClient, error) {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return nil, errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	clientSecrets, err := cfg.OAuth.CredentialsFor(src.OAuthApp)
	if err != nil {
		return nil, err
	}
	mgr, err := newSynctechSMSDriveOAuthManager(ctx, cfg, state.logger, clientSecrets)
	if err != nil {
		return nil, err
	}
	ts, err := mgr.TokenSource(ctx, src.GoogleAccount)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, fmt.Errorf("no Drive OAuth token for %s; run add-synctech-sms-drive on a machine with browser auth first: %w", src.GoogleAccount, err)
		}
		return nil, err
	}
	service, err := drive.NewService(ctx, option.WithTokenSource(ts))
	if err != nil {
		return nil, fmt.Errorf("create Drive service: %w", err)
	}
	return synctechsms.NewGoogleDriveClient(service), nil
}

func ensureSynctechSMSDriveToken(ctx context.Context, out io.Writer, googleAccount, oauthApp string) error {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	clientSecrets, err := cfg.OAuth.CredentialsFor(oauthApp)
	if err != nil {
		return err
	}
	mgr, err := newSynctechSMSDriveOAuthManager(ctx, cfg, state.logger, clientSecrets)
	if err != nil {
		return err
	}
	info, err := mgr.InspectToken(ctx, googleAccount)
	if err != nil && !errors.Is(err, oauth.ErrInvalidTokenJSON) {
		return err
	}
	if info.Exists {
		return nil
	}
	return mgr.WithAuthorizationOutput(out).Authorize(ctx, googleAccount)
}

func newSynctechSMSDriveOAuthManager(ctx context.Context, cfg *config.Config, logger *slog.Logger, clientSecrets config.OAuthApp) (*oauth.Manager, error) {
	// The current OAuth manager validates account identity through Gmail's
	// profile endpoint, so request a read-only Gmail scope alongside Drive.
	return oauth.NewManagerWithCredentials(ctx, clientSecrets, cfg.TokensDir(), cfg.OAuth.Tokens, logger, []string{
		drive.DriveReadonlyScope,
		"https://www.googleapis.com/auth/gmail.readonly",
	})
}

func init() {
	rootCmd.AddCommand(newAddSynctechSMSDriveCmd())
	rootCmd.AddCommand(newSyncSynctechSMSCmd())
}
