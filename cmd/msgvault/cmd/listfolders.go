package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/config"
	imapclient "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/textutil"
)

func newListFoldersCmd() *cobra.Command {
	cmd := &cobra.Command{
		Use:   "list-folders [name]",
		Short: "List IMAP folders (mailboxes) available for an account",
		Long: `List all IMAP folders (mailboxes) available for one or all
IMAP accounts, along with message count. This helps you
  choose which folders to include or exclude via --folder or
  --skip-folder on the sync command.`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if sourceRequestFrom(cmd) == nil {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			return runListFoldersLocal(cmd, args)
		},
	}
	return cmd
}

func runListFoldersLocal(cmd *cobra.Command, args []string) error {
	state := invocationFromCommand(cmd)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	cfg := state.cfg
	logger := state.logger
	s := sourceRequestFrom(cmd).env.Store

	ctx := cmd.Context()

	var sources []*store.Source
	if len(args) == 1 {
		matches, err := s.GetSourcesByIdentifierOrDisplayNameContext(ctx, args[0])
		if err != nil {
			return fmt.Errorf("lookup source: %w", err)
		}
		for _, src := range matches {
			if src.SourceType == sourceTypeIMAP {
				sources = append(sources, src)
			}
		}
		if len(sources) == 0 && len(matches) > 0 {
			return fmt.Errorf("account %q is not an IMAP source (type: %s)", args[0], matches[0].SourceType)
		}
	} else {
		all, err := s.ListSourcesContext(ctx, sourceTypeIMAP)
		if err != nil {
			return fmt.Errorf("list IMAP sources: %w", err)
		}
		sources = all
	}
	if len(sources) == 0 {
		return errors.New("no IMAP accounts configured")
	}

	for i, src := range sources {
		if i > 0 {
			_, _ = fmt.Fprintln(cmd.OutOrStdout())
		}
		if err := listFolders(ctx, cmd.OutOrStdout(), src, cfg, logger); err != nil {
			return err
		}
	}
	return nil
}

func listFolders(ctx context.Context, out io.Writer, src *store.Source, cfg *config.Config, logger *slog.Logger) error {
	if cfg == nil {
		return errors.New("configuration not loaded")
	}
	displayID := src.Identifier
	if src.DisplayName.Valid && src.DisplayName.String != "" {
		displayID = src.DisplayName.String
	}
	_, _ = fmt.Fprintf(out, "Account: %s\n", displayID)

	skip, err := imapSkipReason(src, cfg, logger)
	if err != nil {
		return err
	}
	if skip != "" {
		_, _ = fmt.Fprintln(out, skip)
		return nil
	}

	imapCfg, err := imapclient.ConfigFromJSON(src.SyncConfig.String)
	if err != nil {
		return fmt.Errorf("malformed IMAP config: %w", err)
	}

	var password string
	var tokenFn func(ctx context.Context) (string, error)
	switch imapCfg.EffectiveAuthMethod() {
	case imapclient.AuthXOAuth2:
		msMgr, err := newMicrosoftIMAPManager(cfg, logger, src)
		if err != nil {
			return err
		}
		if !msMgr.HasToken(imapCfg.Username) {
			_, _ = fmt.Fprintln(out, "  Microsoft token not found — run 'add-o365' first")
			return fmt.Errorf("no Microsoft token for %s", imapCfg.Username)
		}
		tokenFn, err = msMgr.TokenSource(ctx, imapCfg.Username)
		if err != nil {
			_, _ = fmt.Fprintf(out, "  Failed to load token: %v (run 'add-o365' first)\n", err)
			return fmt.Errorf("load Microsoft token: %w", err)
		}
	default:
		password, err = imapclient.LoadCredentials(cfg.TokensDir(), src.Identifier)
		if err != nil {
			_, _ = fmt.Fprintln(out, "  Credentials not found — run 'add-imap' first")
			return fmt.Errorf("load credentials: %w", err)
		}
	}

	client := imapclient.NewClient(imapCfg, password, imapclient.WithTokenSource(tokenFn), imapclient.WithLogger(logger))
	defer func() { _ = client.Close() }()
	folders, err := client.ListMailboxes(ctx)
	if err != nil {
		return fmt.Errorf("list mailboxes: %w", err)
	}

	_, _ = fmt.Fprintf(out, "\n  %-35s %10s\n", "Folder", "Messages")
	_, _ = fmt.Fprintln(out, "  "+strings.Repeat("-", 46))
	for _, f := range folders {
		if err := ctx.Err(); err != nil {
			return err
		}
		if f.NumMessages == -1 {
			_, _ = fmt.Fprintf(out, "  %s %10s\n", padRight(textutil.SanitizeTerminal(f.Mailbox), 35), "??")
		} else {
			_, _ = fmt.Fprintf(out, "  %s %10d\n", padRight(textutil.SanitizeTerminal(f.Mailbox), 35), f.NumMessages)
		}
	}
	_, _ = fmt.Fprintln(out)
	return nil
}

func init() {
	rootCmd.AddCommand(newListFoldersCmd())
}
