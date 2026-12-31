package chatsync

import (
	"context"
	"errors"
	"fmt"
	"io"
	"path/filepath"
	"strconv"
	"strings"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/inline"
	"go.kenn.io/msgvault/internal/jobctx"
	"go.kenn.io/msgvault/internal/scheduler/syncattempt"
	"go.kenn.io/msgvault/internal/store"
)

// InlineOptions selects Inline accounts and how much of them to sync.
type InlineOptions struct {
	Accounts []string // at most one identifier; empty means every account
	Limit    int
	Full     bool
	NoMedia  bool
	Probe    bool // check access without writing to the archive
}

// SyncInline syncs the selected accounts, or only probes them.
func (r Runner) SyncInline(ctx context.Context, options InlineOptions) error {
	if !options.Probe {
		return r.runInline(ctx, options, false)
	}
	accounts, err := resolveInlineAccounts(r.Config, options.Accounts)
	if err != nil {
		return err
	}
	var errs []error
	for _, account := range accounts {
		if err := r.probeInlineAccount(ctx, account); err != nil {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// BackfillInlineMedia retries eligible attachment downloads.
func (r Runner) BackfillInlineMedia(ctx context.Context, options InlineOptions) error {
	return r.runInline(ctx, options, true)
}

func (r Runner) runInline(ctx context.Context, options InlineOptions, backfill bool) error {
	accounts, err := resolveInlineAccounts(r.Config, options.Accounts)
	if err != nil {
		return err
	}
	var errs []error
	for _, account := range accounts {
		if ctx.Err() != nil {
			break
		}
		sum, err := r.runInlineAccount(ctx, account, options, backfill)
		if sum != nil {
			r.printf("%s: %d messages processed, %d added, %d updated; media %d stored, %d pending, %d skipped\n",
				account.Identifier, sum.MessagesProcessed, sum.MessagesAdded, sum.MessagesUpdated,
				sum.AttachmentsDownloaded, sum.AttachmentsPending, sum.AttachmentsSkipped)
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", account.Identifier, err))
		}
	}
	return errors.Join(ctx.Err(), errors.Join(errs...))
}

// SyncScheduledInline runs an incremental sync of every configured account and
// resumes an interrupted pass where it stopped.
func (r Runner) SyncScheduledInline(ctx context.Context, rotation *syncattempt.Rotation, rebuild func() error) error {
	accounts := r.Config.Inline.Accounts
	ids := make([]string, 0, len(accounts))
	byID := make(map[string]config.InlineAccount, len(accounts))
	for _, account := range accounts {
		ids = append(ids, account.Identifier)
		byID[account.Identifier] = account
	}
	return rotation.Run(ctx, inline.SourceType, syncattempt.Canceling, ids,
		func() bool { return jobctx.PreemptionRequested(ctx) },
		func(id string) (bool, error) {
			_, err := r.runInlineAccount(ctx, byID[id], InlineOptions{}, false)
			return false, err
		}, rebuild)
}

// ParseInlineChatIDs reads canonical chat IDs and drops duplicates.
func ParseInlineChatIDs(values []string) ([]int64, error) {
	if len(values) == 0 {
		return nil, nil
	}
	ids := make([]int64, 0, len(values))
	seen := make(map[int64]bool)
	for _, value := range values {
		id, err := strconv.ParseInt(value, 10, 64)
		if err != nil || id <= 0 || id > inline.MaxID || strconv.FormatInt(id, 10) != value {
			return nil, errors.New("chat IDs must be positive canonical decimal integers within Inline's supported range")
		}
		if !seen[id] {
			ids = append(ids, id)
			seen[id] = true
		}
	}
	return ids, nil
}

func resolveInlineAccounts(cfg *config.Config, args []string) ([]config.InlineAccount, error) {
	if len(args) > 0 {
		account := cfg.GetInlineAccount(args[0])
		if account == nil {
			return nil, errors.New("inline account is not configured; run add-inline")
		}
		return []config.InlineAccount{*account}, nil
	}
	if len(cfg.Inline.Accounts) == 0 {
		return nil, errors.New("no Inline accounts configured; run add-inline")
	}
	return cfg.Inline.Accounts, nil
}

func inlineImportOptions(cfg *config.Config, account config.InlineAccount) (inline.ImportOptions, error) {
	ids, err := ParseInlineChatIDs(account.ChatIDs)
	if err != nil {
		return inline.ImportOptions{}, err
	}
	prefix := inline.ProductionOrigin + ":user:"
	if !strings.HasPrefix(account.Identifier, prefix) {
		return inline.ImportOptions{}, errors.New("invalid Inline account identifier")
	}
	id, err := strconv.ParseInt(strings.TrimPrefix(account.Identifier, prefix), 10, 64)
	if err != nil || id <= 0 || id > inline.MaxID || prefix+strconv.FormatInt(id, 10) != account.Identifier {
		return inline.ImportOptions{}, errors.New("invalid Inline account identifier")
	}
	return inline.ImportOptions{Account: inline.Account{UserID: id, Origin: inline.ProductionOrigin}, ChatIDs: ids, AttachmentsDir: cfg.AttachmentsDir(), MediaPolicy: cfg.Inline.MediaPolicy(account.Identifier)}, nil
}

// InlineCLIPath resolves a relative path. Absolute paths, names found through
// PATH and the empty default stay as they are.
func InlineCLIPath(workDir, path string) string {
	if workDir == "" || filepath.IsAbs(path) || !strings.Contains(filepath.ToSlash(path), "/") {
		return path
	}
	return filepath.Join(workDir, path)
}

func (r Runner) connectInline(ctx context.Context, account config.InlineAccount) (inline.Client, error) {
	switch account.EffectiveTransport() {
	case "cli":
		return inline.NewCLIClient(InlineCLIPath(r.WorkDir, account.CLIPath)), nil
	case "mcp":
		mgr := inline.NewOAuthManager(account.EffectiveEndpoint(), r.Config.TokensDir(), r.Logger)
		httpClient, err := mgr.HTTPClient(ctx, account.Identifier)
		if err != nil {
			return nil, err
		}
		return inline.NewMCPClient(ctx, account.EffectiveEndpoint(), httpClient)
	default:
		return nil, errors.New("unsupported Inline transport")
	}
}

func (r Runner) runInlineAccount(ctx context.Context, account config.InlineAccount, options InlineOptions, backfill bool) (*inline.ImportSummary, error) {
	registered, err := r.Store.GetSourceByTypeAndIdentifier(ctx, inline.SourceType, account.Identifier)
	if errors.Is(err, store.ErrSourceNotFound) || registered == nil && err == nil {
		return nil, errors.New("inline account is not registered; run add-inline")
	}
	if err != nil {
		return nil, err
	}
	opts, err := inlineImportOptions(r.Config, account)
	if err != nil {
		return nil, err
	}
	opts.Full, opts.NoMedia, opts.Limit = options.Full, options.NoMedia, options.Limit
	client, err := r.connectInline(ctx, account)
	if err != nil {
		return nil, err
	}
	defer func() { _ = client.Close() }()
	imp := inline.NewImporter(r.Store, client)
	if backfill {
		return imp.BackfillMedia(ctx, opts)
	}
	return imp.Import(ctx, opts)
}

func (r Runner) probeInlineAccount(ctx context.Context, account config.InlineAccount) error {
	opts, err := inlineImportOptions(r.Config, account)
	if err != nil {
		return err
	}
	client, err := r.connectInline(ctx, account)
	if err != nil {
		return err
	}
	defer func() { _ = client.Close() }()
	return runInlineProbe(ctx, r.Out, client, opts)
}

func runInlineProbe(ctx context.Context, out io.Writer, client inline.Client, opts inline.ImportOptions) error {
	account, err := client.Me(ctx)
	if err != nil {
		return err
	}
	if account.UserID <= 0 || account.Origin != inline.ProductionOrigin || account.Identifier() != opts.Account.Identifier() {
		return errors.New("authenticated Inline account differs from configuration")
	}
	if len(opts.ChatIDs) == 0 {
		chats, err := client.Discover(ctx)
		if err != nil {
			return fmt.Errorf("verify complete Inline chat discovery: %w", err)
		}
		for _, chat := range chats {
			opts.ChatIDs = append(opts.ChatIDs, chat.ID)
		}
		if _, err := fmt.Fprintf(out, "Complete Inline catalog: %d accessible chats\n", len(chats)); err != nil {
			return fmt.Errorf("write Inline catalog probe: %w", err)
		}
	}
	for _, id := range opts.ChatIDs {
		chat, err := client.Conversation(ctx, id)
		if err != nil {
			return err
		}
		if chat.ID != id {
			return errors.New("inline returned a different chat than requested")
		}
		page, err := client.Messages(ctx, id, 0)
		if err != nil {
			return fmt.Errorf("validate Inline message schema: %w", err)
		}
		if _, err := fmt.Fprintf(out, "Inline chat %d: schema accepted, %d first-page messages, more=%t\n", id, len(page.Messages), page.HasMore); err != nil {
			return fmt.Errorf("write Inline chat probe: %w", err)
		}
	}
	return nil
}
