package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/chatsync"
	"go.kenn.io/msgvault/internal/clirun"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/inline"
	"go.kenn.io/msgvault/internal/scheduler/syncattempt"
	"go.kenn.io/msgvault/internal/store"
)

const inlineMCPEndpoint = config.DefaultInlineMCPEndpoint

func newAddInlineCmd() *cobra.Command {
	var chatIDs []string
	var transport, cliPath string
	var noDefaultIdentity bool
	cmd := &cobra.Command{
		Use:   "add-inline",
		Short: "Authorize an Inline account",
		Long: `Authorize Inline with read-only OAuth, or use an authenticated Inline CLI
on the daemon host. All accessible chats are included by default, including
child threads. Optional --chat-id flags restrict capture to those chats.
Re-running with IDs merges an existing filter; omitting IDs restores all chats.

Examples:
  msgvault add-inline
  msgvault add-inline --transport cli
  msgvault add-inline --chat-id 123 --chat-id 456`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, args []string) error {
			state := invocationFromCommand(cmd)
			if state == nil || state.cfg == nil {
				return errors.New("configuration is unavailable")
			}
			ids, err := chatsync.ParseInlineChatIDs(chatIDs)
			if err != nil {
				return usageErr(cmd, err)
			}
			if transport != "mcp" && transport != "cli" {
				return usageErr(cmd, errors.New("--transport must be mcp or cli"))
			}
			if transport != "cli" && cliPath != "" {
				return usageErr(cmd, errors.New("--cli-path requires --transport cli"))
			}
			mgr := inline.NewOAuthManager(inlineMCPEndpoint, state.cfg.TokensDir(), state.logger)
			if sourceRequestFrom(cmd) == nil {
				if transport == "cli" {
					return runDaemonCLICommandHTTPFromCobra(cmd, args)
				}
				payload, err := mgr.AuthorizePayload(cmd.Context())
				if err != nil {
					return fmt.Errorf("authorize Inline: %w", err)
				}
				// Browser consent belongs to this process; only the daemon persists
				// credentials and archive/config state. Never place tokens in argv.
				return runDaemonCLICommandHTTPFromCobraWithEnv(cmd, args, map[string]string{clirun.EnvInlineOAuth: string(payload)})
			}
			var client inline.Client
			payload := []byte(sourceRequestFrom(cmd).credential(clirun.EnvInlineOAuth))
			if transport == "cli" {
				client = inline.NewCLIClient(chatsync.InlineCLIPath(sourceRequestFrom(cmd).cwd, cliPath))
			} else {
				if len(payload) == 0 {
					return errors.New("missing Inline OAuth handoff; run add-inline from the CLI")
				}
				httpClient, err := mgr.HTTPClientFromPayload(cmd.Context(), payload)
				if err != nil {
					return err
				}
				client, err = inline.NewMCPClient(cmd.Context(), inlineMCPEndpoint, httpClient)
				if err != nil {
					return err
				}
			}
			defer func() { _ = client.Close() }()
			account, err := verifyInlineSelection(cmd.Context(), client, ids)
			if err != nil {
				return err
			}
			canonicalIDs := make([]string, len(ids))
			for index, id := range ids {
				canonicalIDs[index] = strconv.FormatInt(id, 10)
			}
			entry := config.InlineAccount{Identifier: account.Identifier(), Transport: transport, ChatIDs: canonicalIDs, CLIPath: cliPath}
			snapshot, err := config.ReadConfigFile(state.cfg.ConfigFilePath())
			if err != nil {
				return err
			}
			if transport == "mcp" {
				if err := mgr.ImportCredentials(account.Identifier(), payload); err != nil {
					return fmt.Errorf("save Inline credentials: %w", err)
				}
			}
			if _, err := config.EditInlineAccount(state.cfg.ConfigFilePath(), snapshot.ETag, entry); err != nil {
				return fmt.Errorf("save Inline selection: %w", err)
			}
			s, cleanup, err := registrationStore(cmd.Context())
			if err != nil {
				return err
			}
			defer cleanup()
			src, err := s.GetOrCreateSourceContext(cmd.Context(), sourceTypeInline, account.Identifier())
			if err != nil {
				return err
			}
			if err := updateSourceDisplayNameForRegistration(cmd.Context(), s, src.ID, "Inline", state.logger); err != nil {
				return err
			}
			if !noDefaultIdentity {
				identityops.ConfirmDefaultIdentity(cmd.Context(), cmd.OutOrStdout(), s, src.ID, account.Identifier(), account.Identifier(), "account-identifier", state.logger)
			}
			if err := runPostSourceCreateMigrationsForInvocation(cmd.Context(), s, state); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(cmd.OutOrStdout(), "Added Inline account %s. Run msgvault sync-inline %s. Restart the daemon after changing scheduled accounts.\n", account.Identifier(), account.Identifier()); err != nil {
				return fmt.Errorf("write Inline account confirmation: %w", err)
			}
			return nil
		},
	}
	cmd.Flags().StringArrayVar(&chatIDs, "chat-id", nil, "canonical chat ID to archive (repeat for each selected chat)")
	cmd.Flags().StringVar(&transport, "transport", "mcp", "read transport: mcp (OAuth) or cli (daemon-host Inline CLI)")
	cmd.Flags().StringVar(&cliPath, clirun.InlineCLIPathFlag, "", "Inline executable on the daemon host (default: inline)")
	cmd.Flags().BoolVar(&noDefaultIdentity, "no-default-identity", false, noDefaultIdentityHelp)
	return cmd
}

func verifyInlineSelection(ctx context.Context, client inline.Client, ids []int64) (inline.Account, error) {
	account, err := client.Me(ctx)
	if err != nil {
		return inline.Account{}, fmt.Errorf("verify Inline account: %w", err)
	}
	if account.UserID <= 0 || account.Origin != inline.ProductionOrigin {
		return inline.Account{}, errors.New("inline authentication does not identify a production account")
	}
	if len(ids) == 0 {
		if _, err := client.Discover(ctx); err != nil {
			return inline.Account{}, fmt.Errorf("verify complete Inline chat discovery: %w", err)
		}
		return account, nil
	}
	for _, id := range ids {
		chat, err := client.Conversation(ctx, id)
		if err != nil {
			return inline.Account{}, fmt.Errorf("verify selected Inline chat: %w", err)
		}
		if chat.ID != id {
			return inline.Account{}, errors.New("inline returned a different chat than requested")
		}
	}
	return account, nil
}

func newInlineReadCommand(backfill bool, run func(*cobra.Command, chatsync.InlineOptions) error) *cobra.Command {
	var opts chatsync.InlineOptions
	use, short := "sync-inline [identifier]", "Archive Inline chats"
	if backfill {
		use, short = "backfill-inline-media [identifier]", "Retry eligible Inline attachment downloads"
	}
	cmd := &cobra.Command{
		Use: use, Short: short, Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if opts.Limit < 0 {
				return usageErr(cmd, errors.New("--limit must not be negative"))
			}
			if opts.Probe && (opts.Full || opts.NoMedia || opts.Limit != 0) {
				return usageErr(cmd, errors.New("--probe cannot be combined with sync options"))
			}
			if run == nil {
				return runDaemonCLICommandHTTPFromCobra(cmd, args)
			}
			opts.Accounts = args
			return run(cmd, opts)
		},
	}
	if !backfill {
		cmd.Long = "Discover all accessible chats and archive their history by default; chat_ids can restrict an account. Archive new messages and resume interrupted history capture. Use --full to refresh surviving messages, including older edits. Previously captured deletions remain in the archive."
		cmd.Flags().BoolVar(&opts.Full, "full", false, "start or resume a full refresh of selected chats")
		cmd.Flags().BoolVar(&opts.Probe, "probe", false, "verify account and selected-chat schemas without archive writes or printing message text")
		cmd.Flags().BoolVar(&opts.NoMedia, "no-media", false, "archive attachment metadata without downloading bytes")
		cmd.Flags().IntVar(&opts.Limit, "limit", 0, "messages of work per account this run across selected chats (0 = unlimited; interrupted work resumes)")
	}
	return addManualSyncCacheFlags(cmd)
}

func runConfiguredInlineSync(ctx context.Context, s *store.Store) error {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return errors.New("configuration is unavailable")
	}
	return newChatRunner(state, s, io.Discard).SyncScheduledInline(ctx, scheduledInlineRotation, func() error {
		// Publish partial writes even when the scheduled run was cancelled.
		return rebuildCacheAfterScheduledSync(context.WithoutCancel(ctx), "inline")
	})
}

// Keep completed accounts across yield continuations; interrupted importers
// retain their own durable history checkpoints.
var scheduledInlineRotation = &syncattempt.Rotation{Record: recordSyncAttempt}

func init() {
	rootCmd.AddCommand(newAddInlineCmd(), newInlineReadCommand(false, nil), newInlineReadCommand(true, nil))
}
