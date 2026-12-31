package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/chatsync"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/enrichmentcmd"
	"go.kenn.io/msgvault/internal/importer"
	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/sqltrace"
	"go.kenn.io/msgvault/internal/synccmd"
	"go.kenn.io/msgvault/internal/syncerr"
)

// newSourceCommand returns a source command that the daemon runs on its open
// archive, or nil for any other command. Every request gets its own copy, so
// parsed flags are never shared.
func newSourceCommand(args []string) *cobra.Command {
	if len(args) == 0 {
		return nil
	}
	switch args[0] {
	case embeddingsCommandName:
		return newEmbeddingsManagementCmd()
	case "person":
		person := &cobra.Command{Use: "person"}
		person.AddCommand(newPersonCreateCommand(), newPersonSweepCommand(defaultPersonSweepCommandDeps()), personTierRuntime().Tiers(), enrichmentcmd.NewCommand(personEnrichmentRuntime()), newPersonProviderCommand(defaultPersonProviderCommandDeps()))
		return person
	case "activity":
		return newActivityCommand()
	case "logs":
		return newLogsCmd()
	case "doctor":
		doctor := &cobra.Command{Use: "doctor"}
		doctor.AddCommand(newDoctorFTSCmd())
		return doctor
	case "archive-remote-images":
		return newArchiveRemoteImagesCmd()
	case "create-subset":
		return newCreateSubsetCmd()
	case "export-messages":
		return newExportMessagesLocalCmd(exportMessagesDeps{openStore: requestStore})
	case "add-account":
		return newAddAccountCmd()
	case "add-imap":
		return newAddIMAPCmd()
	case "add-o365":
		return newAddO365Cmd()
	case "add-calendar":
		return newAddCalendarCmd()
	case "add-synctech-sms-drive":
		return newAddSynctechSMSDriveCmd()
	case "add-beeper":
		return newAddBeeperCmd()
	case "add-slack":
		return newAddSlackCmd()
	case "add-matrix":
		return newAddMatrixCmd()
	case "add-telegram":
		return newAddTelegramCmd()
	case "add-teams":
		return newAddTeamsCmd()
	case "add-circleback":
		return newAddCirclebackCmd()
	case "add-plaud":
		return newAddPlaudCmd()
	case "add-inline":
		return newAddInlineCmd()
	case "comment":
		return newCommentCmd()
	case "list-folders":
		return newListFoldersCmd()
	case "list-telegram-chats":
		return newListTelegramChatsCmd()
	case "add-discord":
		return newAddDiscordCmd(defaultDiscordCommandDeps())
	case "export-discord":
		return newExportDiscordCmd(defaultDiscordCommandDeps())
	case "diagnose-gmail-inventory":
		return newDiagnoseGmailInventoryCmd(defaultGmailInventoryDeps())
	case "sync-calendar":
		return newSyncCalendarCmd()
	case "add-chatwoot":
		return newAddChatwootCmd()
	case "sync-chatwoot":
		return newSyncChatwootCmd()
	case "add-twenty":
		return newAddTwentyCmd()
	case "sync-twenty":
		return newSyncTwentyCmd()
	case "sync-synctech-sms":
		return newSyncSynctechSMSCmd()
	case sourceCommandName:
		if len(args) < 2 {
			return nil
		}
		provider := &cobra.Command{Use: args[1]}
		switch args[1] {
		case "facebook-comments":
			provider.AddCommand(newAddFacebookCommentsCmd())
		case "instagram-comments":
			provider.AddCommand(newAddInstagramCommentsCmd())
		case "instagram-mentions":
			provider.AddCommand(newAddInstagramMentionsCmd())
		case chatsync.FacebookInbox.Name:
			provider.AddCommand(newAddFacebookInboxCmd())
		case chatsync.InstagramInbox.Name:
			provider.AddCommand(newAddInstagramInboxCmd())
		case "caldav":
			provider.AddCommand(newAddCalDAVCmd(), newSyncCalDAVCmd())
		case "feeds":
			provider.AddCommand(newAddFeedCmd(), newListFeedsCmd(), newRemoveFeedCmd(), newSyncFeedsCmd())
		case "github":
			provider.AddCommand(newSyncGitHubCmd())
		case "parcel":
			provider.AddCommand(newSyncParcelCmd())
		default:
			return nil
		}
		source := &cobra.Command{Use: sourceCommandName}
		source.AddCommand(provider)
		return source
	default:
		return nil
	}
}

// sourceRequest is one source command running in the daemon.
type sourceRequest struct {
	cfg          *config.Config
	cwd          string
	credentials  map[string]string
	runningSweep peoplesweep.Config
	grantDecided bool
	env          synccmd.SourceEnv
}

type sourceRequestKey struct{}

// sourceRequestFrom returns nil in the CLI, which sends the command to the daemon.
func sourceRequestFrom(cmd *cobra.Command) *sourceRequest {
	return sourceRequestIn(cmd.Context())
}

func sourceRequestIn(ctx context.Context) *sourceRequest {
	if ctx == nil {
		return nil
	}
	request, _ := ctx.Value(sourceRequestKey{}).(*sourceRequest)
	return request
}

// The caller can override only credentials allowed by the CLI endpoint.
// An explicitly empty value must mask the daemon environment.
func (r *sourceRequest) credential(name string) string {
	v, _ := r.lookup(name)
	return v
}

func (r *sourceRequest) lookup(name string) (string, bool) {
	if r != nil {
		if value, ok := r.credentials[name]; ok {
			return value, true
		}
	}
	return os.LookupEnv(name)
}

func inDaemon(ctx context.Context) bool {
	return sourceRequestIn(ctx) != nil
}

func requestStore(ctx context.Context) (*store.Store, func(), error) {
	request := sourceRequestIn(ctx)
	if request == nil || request.env.Store == nil {
		return nil, nil, errors.New("archive unavailable")
	}
	return request.env.Store, func() {}, nil
}

func registrationStore(ctx context.Context) (*store.Store, func(), error) {
	request := sourceRequestIn(ctx)
	if request == nil || request.env.Store == nil {
		return nil, nil, errors.New("archive unavailable")
	}
	env, finish, err := request.open(ctx)
	return env.Store, finish, err
}

// open prepares the archive for new messages. The returned function finishes
// derived cleanup, even after an interruption.
func (r *sourceRequest) open(ctx context.Context) (synccmd.SourceEnv, func(), error) {
	if err := initializeConversationPolicy(ctx, r.env.Store, r.cfg, time.Now()); err != nil {
		return r.env, nil, err
	}
	return r.env, func() {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
		defer cancel()
		if err := cleanupConversationPolicyRuntime(cleanupCtx, r.env.Store); err != nil {
			r.env.Logger.Warn("conversation policy derived cleanup pending", "error", err)
		}
	}, nil
}

// noteInterrupt tells a caller that is still connected why the command is
// stopping. The returned function waits for a note that has started.
func (r *sourceRequest) noteInterrupt(cmd *cobra.Command, note string) func() {
	noted := make(chan struct{})
	stop := context.AfterFunc(cmd.Context(), func() {
		defer close(noted)
		_, _ = fmt.Fprintln(cmd.ErrOrStderr(), note)
	})
	return func() {
		if !stop() {
			<-noted
		}
	}
}

// sourceEnv gives a source sync the configuration, logger and sync history of
// the current invocation.
func sourceEnv(ctx context.Context, st *store.Store) (synccmd.SourceEnv, error) {
	state := invocationFromContext(ctx)
	if state == nil || state.cfg == nil {
		return synccmd.SourceEnv{}, errors.New("configuration is unavailable")
	}
	return synccmd.SourceEnv{
		Store: st, Config: state.cfg, Logger: loggerFromContext(ctx), Record: state.recordSyncOutcome,
	}, nil
}

// runSourceCommand runs a source command on the open archive. It holds the
// attachment lease its caller took.
func (a *storeAPIAdapter) runSourceCommand(ctx context.Context, command *cobra.Command, req api.CLIRunRequest, emit func(api.CLIRunEvent) error) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	defer a.store.ReloadSQLitePlannerStatistics(ctx)
	var root *cobra.Command
	var streamErr error
	send := func(event api.CLIRunEvent) error {
		if emit != nil {
			streamErr = emit(event)
		}
		return streamErr
	}
	err := func() (err error) {
		defer func() { syncerr.Recovered(recover(), &err) }()
		return runManagedCLI(ctx, req, send, func(tree *cobra.Command) {
			root = tree
			root.AddCommand(command)
			root.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
				if err := cmd.ValidateFlagGroups(); err != nil {
					return usageErr(cmd, err)
				}
				return a.prepareSourceRequest(cmd, req)
			}
			silenceUsageInRunE(root)
		})
	}()
	if streamErr != nil {
		return streamErr
	}
	if err == nil || emit == nil {
		return err
	}
	if root != nil {
		if found, _, findErr := root.Find(req.Args); findErr == nil {
			command = found
		}
	}
	if command.SilenceErrors {
		return errors.New(cliSubprocessExitSentinel)
	}
	diagnostic := classifyCommandError(command, err, true)
	if ctx.Err() == context.Canceled && importer.OnlyErrorsOf(err, context.Canceled) {
		diagnostic.Message, diagnostic.Hint = "Interrupted", ""
	}
	var message strings.Builder
	renderCLIError(&message, diagnostic, cliJSONRequested(command, req.Args))
	if err := emit(api.CLIRunEvent{Type: cliStreamStderr, Data: message.String()}); err != nil {
		return err
	}
	// The caller already has the error, so the client must not print another.
	return errors.New(cliSubprocessExitSentinel)
}

// prepareSourceRequest gives the command the saved configuration, which can be
// newer than the daemon's, and a logger that writes to the caller.
func (a *storeAPIAdapter) prepareSourceRequest(cmd *cobra.Command, req api.CLIRunRequest) error {
	if a.config == nil {
		return errors.New("configuration is unavailable")
	}
	saved, err := savedRequestConfig(a.config)
	if err != nil {
		return err
	}
	cfg := *saved
	running := a.publishedConfig(cmd.Context()).Vector
	if parent := cmd.Parent(); parent != nil && parent.Name() == personProviderCommandName {
		// Consent and status describe the saved policy on the open archive.
		cfg.Vector.DBPath = running.DBPath
		cfg.Vector.Backend = running.Backend
		cfg.Vector.SkipExtensionCreate = running.SkipExtensionCreate
	} else {
		// Activation must use the same recipe as PlanCLIEmbeddings.
		cfg.Vector = running
	}
	state := newInvocationWithLogger(a.logger)
	state.cfg, state.options, state.command = &cfg, a.options, cmd
	state.archive = a.store
	// The caller's logging flags replace the daemon's.
	flags := cmd.Flags()
	if flags.Changed("log-level") {
		state.options.logLevel = invocationStringFlag(flags, "log-level")
		if err := logging.ValidateLevel(state.options.logLevel); err != nil {
			return withHint(validationErr(cmd, err), "choose one of: debug, info, warn, error")
		}
	}
	if flags.Changed("verbose") {
		state.options.verbose = invocationBoolFlag(flags, "verbose")
	}
	if flags.Changed("log-sql") {
		state.options.logSQL = invocationBoolFlag(flags, "log-sql")
	}
	if flags.Changed("log-sql-slow-ms") {
		state.options.logSQLSlow = invocationInt64Flag(flags, "log-sql-slow-ms")
	}
	// The request log only writes to the caller, so there is no file to close.
	logger, trace, _, err := requestLogger(state, cmd.ErrOrStderr())
	if err != nil {
		return err
	}
	state.logger = logger
	ctx := logging.WithLogger(withInvocation(cmd.Context(), state), logger)
	ctx = sqltrace.WithLogger(ctx, logger, trace)
	env, err := sourceEnv(ctx, a.store)
	if err != nil {
		return err
	}
	cmd.SetContext(context.WithValue(ctx, sourceRequestKey{}, &sourceRequest{cfg: &cfg, cwd: req.Cwd, env: env, credentials: req.Env, runningSweep: a.config.People.Sweep, grantDecided: req.GrantDecided}))
	return nil
}
