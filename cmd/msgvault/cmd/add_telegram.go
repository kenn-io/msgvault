package cmd

import (
	"context"
	"encoding/json/v2"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/gotd/td/tg"
	"github.com/mattn/go-isatty"
	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/telegramsync"
)

const envTelegramAPIHash = "MSGVAULT_TELEGRAM_API_HASH" // #nosec G101 -- environment variable name, not a credential value

var (
	addTelegramAPIID             int
	noDefaultIdentityAddTelegram bool
)

var (
	telegramLogin  = telegramsync.Login
	telegramLogOut = telegramsync.LogOut
)

var checkTelegramDaemon = func(ctx context.Context) error {
	st, _, err := OpenHTTPStore(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = st.Close() }()
	if _, err := st.GetCLIAccounts(ctx); err != nil {
		return fmt.Errorf("reach the msgvault daemon before Telegram sign-in: %w", err)
	}
	return nil
}

const telegramLoginTimeout = 10 * time.Minute

type telegramLoginHandoff struct {
	Credentials telegramsync.Credentials `json:"credentials"`
	DisplayName string                   `json:"display_name"`
}

func newAddTelegramCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "add-telegram",
		Short: "Add a Telegram account for read-only sync",
		Long: `Add your Telegram account as a source that sync-telegram reads.

Create an API ID and hash at https://my.telegram.org under "API development
tools". Pass the ID with --api-id. The hash is read from a hidden prompt,
from stdin, or from ` + envTelegramAPIHash + `.

Sign-in needs a second device that is already signed in to Telegram. Scan the
printed QR code there (Settings > Devices > Link Desktop Device), or open the
tg://login link printed under it. If the account has a cloud password
(Two-Step Verification), the command asks for it after the scan.

Each Telegram account becomes its own source, so you can add several. Signing
in again with the same account replaces its session and logs out the old one.
The session appears in Telegram as "msgvault". msgvault only reads with it.
remove-account logs it out.

Example:
  msgvault add-telegram --api-id 123456`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			if addTelegramAPIID <= 0 {
				return errors.New("--api-id is required")
			}
			if isDaemonCLISubprocess() {
				return addTelegramAccount(cmd, os.Getenv(clirun.EnvTelegramLogin))
			}
			if err := checkTelegramDaemon(cmd.Context()); err != nil {
				return err
			}
			payload, err := loginTelegram(cmd)
			if err != nil {
				return err
			}
			return runDaemonCLICommandHTTPFromCobraWithEnv(cmd, args, map[string]string{clirun.EnvTelegramLogin: payload})
		},
	}
	flags := cmd.Flags()
	flags.IntVar(&addTelegramAPIID, "api-id", 0, "API ID from my.telegram.org")
	flags.BoolVar(&noDefaultIdentityAddTelegram, "no-default-identity", false, noDefaultIdentityHelp)
	return cmd
}

func loginTelegram(cmd *cobra.Command) (string, error) {
	apiHash, err := readTelegramAPIHash(cmd)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), telegramLoginTimeout)
	defer cancel()
	creds, user, err := telegramLogin(ctx, telegramsync.LoginOptions{
		APIID: addTelegramAPIID, APIHash: apiHash, AppVersion: Version,
		Out: cmd.OutOrStdout(), Password: readTelegramCloudPassword,
	})
	if err != nil {
		return "", err
	}
	payload, err := json.Marshal(telegramLoginHandoff{Credentials: creds, DisplayName: telegramDisplayName(user)})
	if err != nil {
		return "", fmt.Errorf("encode Telegram login: %w", err)
	}
	return string(payload), nil
}

func addTelegramAccount(cmd *cobra.Command, payload string) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	if payload == "" {
		return errors.New("missing Telegram login in daemon subprocess; run add-telegram from the CLI")
	}
	var login telegramLoginHandoff
	if err := json.Unmarshal([]byte(payload), &login); err != nil {
		return fmt.Errorf("decode Telegram login: %w", err)
	}
	creds := login.Credentials
	ctx := cmd.Context()
	tokensDir := state.cfg.TokensDir()
	return telegramsync.WithSessionLock(ctx, tokensDir, func() error {
		previous, previousErr := telegramsync.LoadCredentials(tokensDir, creds.UserID)
		if err := telegramsync.SaveCredentials(tokensDir, creds); err != nil {
			// An unsaved session must still be ended after cancellation.
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			return errors.Join(err, telegramLogOut(cleanupCtx, creds, Version))
		}
		s, cleanup, err := openWritableStoreAndInitForIngestInvocation(ctx, state)
		if err != nil {
			return err
		}
		defer cleanup()
		identifier := telegramsync.Identifier(creds.UserID)
		source, err := s.GetOrCreateSource(telegramsync.SourceType, identifier)
		if err != nil {
			return fmt.Errorf("create Telegram source: %w", err)
		}
		if err := updateSourceDisplayNameForRegistration(s, source.ID, "Telegram "+login.DisplayName, state.logger); err != nil {
			return fmt.Errorf("set Telegram source name: %w", err)
		}
		if !noDefaultIdentityAddTelegram {
			confirmDefaultIdentity(ctx, cmd.OutOrStdout(), s, source.ID, identifier, identifier, "account-identifier", state.logger)
		}
		if err := runPostSourceCreateMigrationsForInvocation(ctx, s, state); err != nil {
			return fmt.Errorf("post-source-create migrations: %w", err)
		}
		switch {
		case previousErr == nil:
			// The old session must still be ended after cancellation.
			logoutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			if err := telegramLogOut(logoutCtx, previous, Version); err != nil {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: could not log out the previous msgvault session; end it in Telegram under Settings > Devices: %v\n", err)
			}
		case !errors.Is(previousErr, telegramsync.ErrNoCredentials):
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: could not read the previous msgvault session to log it out; check Telegram under Settings > Devices: %v\n", previousErr)
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Added Telegram account %s (%s)\n", identifier, login.DisplayName)
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Run: msgvault sync-telegram")
		return nil
	})
}

func telegramDisplayName(user *tg.User) string {
	name := strings.TrimSpace(user.FirstName + " " + user.LastName)
	switch {
	case name != "":
		return name
	case user.Username != "":
		return "@" + user.Username
	default:
		return telegramsync.Identifier(user.ID)
	}
}

func telegramPromptOutput() (passwordMethod, *os.File) {
	return choosePasswordStrategy(
		isatty.IsTerminal(os.Stdin.Fd()), isatty.IsCygwinTerminal(os.Stdin.Fd()),
		isatty.IsTerminal(os.Stderr.Fd()) || isatty.IsCygwinTerminal(os.Stderr.Fd()),
		isatty.IsTerminal(os.Stdout.Fd()) || isatty.IsCygwinTerminal(os.Stdout.Fd()),
	)
}

func readTelegramAPIHash(cmd *cobra.Command) (string, error) {
	if hash := strings.TrimSpace(os.Getenv(envTelegramAPIHash)); hash != "" {
		if _, err := fmt.Fprintf(cmd.ErrOrStderr(), "Using API hash from %s environment variable\n", envTelegramAPIHash); err != nil {
			return "", fmt.Errorf("write API hash source notice: %w", err)
		}
		return hash, nil
	}
	method, output := telegramPromptOutput()
	var hash string
	var err error
	switch method {
	case passwordInteractive:
		hash, err = readPasswordInteractive("Telegram API hash (from my.telegram.org):", output, false)
	case passwordPipe:
		hash, err = readPasswordFromPipe(os.Stdin)
		if err == nil {
			_, err = fmt.Fprintf(cmd.ErrOrStderr(), "The API hash came from stdin, so a cloud password cannot be asked. If the account has one, set %s instead and run add-telegram again.\n", envTelegramAPIHash)
		}
	default:
		return "", errors.New("cannot read the Telegram API hash: no terminal for the prompt (pipe it via stdin or set " + envTelegramAPIHash + ")")
	}
	if err != nil {
		return "", fmt.Errorf("read Telegram API hash: %w", err)
	}
	return strings.TrimSpace(hash), nil
}

func readTelegramCloudPassword(context.Context) (string, error) {
	method, output := telegramPromptOutput()
	if method != passwordInteractive {
		return "", errors.New("telegram asks for the cloud password (Two-Step Verification) of this account, but there is no terminal to type it in; run add-telegram in a terminal")
	}
	return readPasswordInteractive("Telegram cloud password:", output, false)
}

func init() { rootCmd.AddCommand(newAddTelegramCmd()) }
