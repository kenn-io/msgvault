package cmd

import (
	"bytes"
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
	"go.kenn.io/kit/atomicfile"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/telegramsync"
)

const envTelegramAPIHash = "MSGVAULT_TELEGRAM_API_HASH" // #nosec G101 -- environment variable name, not a credential value

const telegramLoginTimeout = 10 * time.Minute

type addTelegramDeps struct {
	login                  func(context.Context, telegramsync.LoginOptions) (telegramsync.Credentials, *tg.User, error)
	logOut                 func(context.Context, telegramsync.Credentials, string) error
	checkDaemon            func(context.Context) error
	saveCredentials        func(string, telegramsync.Credentials) error
	savePendingCredentials func(string, telegramsync.Credentials) error
}

func defaultAddTelegramDeps() addTelegramDeps {
	return addTelegramDeps{
		login:                  telegramsync.Login,
		logOut:                 telegramsync.LogOut,
		checkDaemon:            checkTelegramDaemonReachable,
		saveCredentials:        telegramsync.SaveCredentials,
		savePendingCredentials: telegramsync.SavePendingCredentials,
	}
}

func checkTelegramDaemonReachable(ctx context.Context) error {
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

type telegramLoginHandoff struct {
	Credentials telegramsync.Credentials `json:"credentials"`
	DisplayName string                   `json:"display_name"`
}

func newAddTelegramCmd() *cobra.Command {
	return newAddTelegramCmdWithDeps(defaultAddTelegramDeps())
}

func newAddTelegramCmdWithDeps(deps addTelegramDeps) *cobra.Command {
	var apiID int
	var noDefaultIdentity bool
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
			if apiID <= 0 {
				return errors.New("--api-id is required")
			}
			if sourceRequestFrom(cmd) != nil {
				return addTelegramAccount(cmd, sourceRequestFrom(cmd).credential(clirun.EnvTelegramLogin), noDefaultIdentity, deps)
			}
			if err := deps.checkDaemon(cmd.Context()); err != nil {
				return err
			}
			payload, err := loginTelegram(cmd, apiID, deps.login)
			if err != nil {
				return err
			}
			return runDaemonCLICommandHTTPFromCobraWithEnv(cmd, args, map[string]string{clirun.EnvTelegramLogin: payload})
		},
	}
	flags := cmd.Flags()
	flags.IntVar(&apiID, "api-id", 0, "API ID from my.telegram.org")
	flags.BoolVar(&noDefaultIdentity, "no-default-identity", false, noDefaultIdentityHelp)
	return cmd
}

func loginTelegram(cmd *cobra.Command, apiID int, loginFn func(context.Context, telegramsync.LoginOptions) (telegramsync.Credentials, *tg.User, error)) (string, error) {
	apiHash, err := readTelegramAPIHash(cmd)
	if err != nil {
		return "", err
	}
	ctx, cancel := context.WithTimeout(cmd.Context(), telegramLoginTimeout)
	defer cancel()
	creds, user, err := loginFn(ctx, telegramsync.LoginOptions{
		APIID: apiID, APIHash: apiHash, AppVersion: Version,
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

func addTelegramAccount(cmd *cobra.Command, payload string, noDefaultIdentity bool, deps addTelegramDeps) error {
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
	return telegramsync.WithSessionLock(ctx, tokensDir, creds.UserID, func() error {
		previous, previousErr := telegramsync.LoadCredentials(tokensDir, creds.UserID)
		stalePending, hasPending, pendingErr := telegramsync.LoadPendingCredentials(tokensDir, creds.UserID)
		sameSession := previousErr == nil && sameTelegramCredentials(previous, creds)
		samePending := pendingErr == nil && hasPending && sameTelegramCredentials(stalePending, creds)
		keepSession := sameSession || samePending
		staged := samePending
		defer func() {
			if keepSession {
				return
			}
			// An unsaved session must still be ended after cancellation.
			cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			defer cancel()
			_ = deps.logOut(cleanupCtx, creds, Version)
		}()

		s, cleanup, err := registrationStore(ctx)
		if err != nil {
			return err
		}
		defer cleanup()
		identifier := telegramsync.Identifier(creds.UserID)
		source, err := s.GetOrCreateSourceContext(cmd.Context(), telegramsync.SourceType, identifier)
		if err != nil {
			return fmt.Errorf("create Telegram source: %w", err)
		}
		if err := updateSourceDisplayNameForRegistration(cmd.Context(), s, source.ID, "Telegram "+login.DisplayName, state.logger); err != nil {
			return fmt.Errorf("set Telegram source name: %w", err)
		}
		if !noDefaultIdentity {
			identityops.ConfirmDefaultIdentity(ctx, cmd.OutOrStdout(), s, source.ID, identifier, identifier, "account-identifier", state.logger)
		}
		if err := runPostSourceCreateMigrationsForInvocation(ctx, s, state); err != nil {
			return fmt.Errorf("post-source-create migrations: %w", err)
		}

		if sameSession {
			if samePending {
				if err := telegramsync.DeletePendingCredentials(tokensDir, creds.UserID); err != nil {
					_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: could not remove the pending Telegram login file: %v\n", err)
				}
			}
			_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Added Telegram account %s (%s)\n", identifier, login.DisplayName)
			_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Run: msgvault sync-telegram")
			return nil
		}

		if pendingErr != nil {
			return fmt.Errorf("%w (fix or remove that file, then retry)", pendingErr)
		}
		if hasPending && !samePending && (previousErr != nil || !sameTelegramCredentials(stalePending, previous)) {
			logoutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			err := deps.logOut(logoutCtx, stalePending, Version)
			cancel()
			if err != nil {
				return fmt.Errorf("log out prior unfinished Telegram session (existing login unchanged, retry add-telegram): %w", err)
			}
			if err := telegramsync.DeletePendingCredentials(tokensDir, creds.UserID); err != nil {
				return fmt.Errorf("remove prior pending Telegram login: %w", err)
			}
		}

		if previousErr == nil {
			if err := deps.savePendingCredentials(tokensDir, creds); err != nil {
				// A published pending file can still be recovered on retry, so keep its session.
				keepSession = keepSession || errors.Is(err, atomicfile.ErrPublished)
				return fmt.Errorf("save the new Telegram login (existing login unchanged, retry add-telegram): %w", err)
			}
			keepSession, staged = true, true
			// The old session must still be ended after cancellation.
			logoutCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
			err := deps.logOut(logoutCtx, previous, Version)
			cancel()
			if err != nil {
				return fmt.Errorf("log out previous Telegram session (existing login unchanged, retry add-telegram to finish): %w", err)
			}
		}

		if err := deps.saveCredentials(tokensDir, creds); err != nil {
			// A published file already replaced the active login, so never log out the session now on disk.
			keepSession = keepSession || errors.Is(err, atomicfile.ErrPublished)
			if staged {
				return fmt.Errorf("%w (the new login is saved; retry add-telegram to finish)", err)
			}
			return err
		}
		keepSession = true
		if staged {
			if err := telegramsync.DeletePendingCredentials(tokensDir, creds.UserID); err != nil {
				_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: could not remove the pending Telegram login file: %v\n", err)
			}
		}
		if previousErr != nil && !errors.Is(previousErr, telegramsync.ErrNoCredentials) {
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "Warning: could not read the previous msgvault session to log it out; check Telegram under Settings > Devices: %v\n", previousErr)
		}
		_, _ = fmt.Fprintf(cmd.OutOrStdout(), "Added Telegram account %s (%s)\n", identifier, login.DisplayName)
		_, _ = fmt.Fprintln(cmd.OutOrStdout(), "Run: msgvault sync-telegram")
		return nil
	})
}

func sameTelegramCredentials(a, b telegramsync.Credentials) bool {
	return a.UserID == b.UserID && a.APIID == b.APIID && a.APIHash == b.APIHash && bytes.Equal(a.Session, b.Session)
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
