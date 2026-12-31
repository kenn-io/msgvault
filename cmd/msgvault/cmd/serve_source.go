package cmd

import (
	"context"
	"errors"
	"os"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/chatsync"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/enrichmentcmd"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/synccmd"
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

// sourceRequestFrom returns nil in the CLI, which sends the command to the daemon.
func sourceRequestFrom(cmd *cobra.Command) *sourceRequest {
	return sourceRequestIn(cmd.Context())
}

func sourceRequestIn(ctx context.Context) *sourceRequest {
	if ctx == nil {
		return nil
	}
	archive, ok := ctx.Value(openArchiveKey{}).(openArchive)
	if !ok {
		return nil
	}
	env, err := sourceEnv(ctx, archive.store)
	if err != nil {
		return nil
	}
	return &sourceRequest{cfg: env.Config, cwd: archive.Cwd, credentials: archive.Env, runningSweep: archive.runningSweep, grantDecided: archive.GrantDecided, env: env}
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
	finish, err := preparePolicyWrite(ctx, r.env.Store)
	return r.env, finish, err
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
