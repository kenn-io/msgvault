package cmd

import (
	"context"
	"errors"

	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/emailtags"
	"go.kenn.io/msgvault/internal/gmail"
	imaplib "go.kenn.io/msgvault/internal/imap"
	"go.kenn.io/msgvault/internal/msmail"
	"go.kenn.io/msgvault/internal/oauth"
	"go.kenn.io/msgvault/internal/provideridentity"
	"go.kenn.io/msgvault/internal/store"
)

var _ api.MessageTagStore = (*storeAPIAdapter)(nil)

func (a *storeAPIAdapter) MessageTags(ctx context.Context, id int64, change *emailtags.MessageTagChange, mailbox string, acquireWrite func(context.Context) (func(), error)) (*emailtags.MessageTagResult, error) {
	return a.messageTags(ctx, id, change, mailbox, acquireWrite, nil, nil)
}

func (a *storeAPIAdapter) messageTags(ctx context.Context, id int64, change *emailtags.MessageTagChange, mailbox string, acquireWrite func(context.Context) (func(), error), archive *emailtags.ArchiveChange, authorizeArchive func(context.Context, store.EmailTagTarget) error) (*emailtags.MessageTagResult, error) {
	ctx = a.invocationContext(ctx)
	resolve := func() (store.EmailTagTarget, error) {
		if authorizeArchive == nil && change == nil && archive == nil {
			return a.store.EmailTagReadTargetContext(ctx, id, mailbox)
		}
		target, err := a.store.EmailTagTargetContext(ctx, id, mailbox)
		if authorizeArchive != nil && target.SourceID != 0 {
			// Authorize the captured provider identity, even for previews. Preserve
			// archive denial precedence before returning provider eligibility errors.
			if authErr := authorizeArchive(ctx, target); authErr != nil {
				return store.EmailTagTarget{}, authErr
			}
		}
		return target, err
	}
	target, err := resolve()
	if err != nil {
		return nil, err
	}
	if change != nil {
		normalized, err := emailtags.Normalize(*change, target.Provider)
		if err != nil {
			return nil, err
		}
		change = &normalized
	}
	write := (change != nil && !change.DryRun) || (archive != nil && !archive.DryRun)
	if write && acquireWrite != nil {
		release, err := acquireWrite(ctx)
		if err != nil {
			return nil, err
		}
		defer release()
	}
	source, err := a.store.GetSourceByIDContext(ctx, target.SourceID)
	if err != nil {
		return nil, emailtags.Failure("local_failed", "Cannot resolve tag source", nil, err)
	}
	if !write {
		// Reads and previews change nothing, so they run alongside sync.
		result, err := a.providerMessageTags(ctx, source, target, change, archive, write)
		if result != nil {
			result.MessageID, result.SourceID = id, target.SourceID
		}
		return result, err
	}
	execution, err := a.store.AcquireSyncExecutionContext(ctx, target.SourceID)
	if err != nil {
		code := "local_failed"
		if errors.Is(err, store.ErrSyncAlreadyActive) {
			code = "sync_active"
		}
		return nil, emailtags.Failure(code, "Cannot acquire source ownership for tag editing", nil, err)
	}
	defer func() {
		if err := execution.Release(); err != nil && a.logger != nil {
			a.logger.Error("release source after tag editing", "source_id", source.ID, "error", err)
		}
	}()
	// Resolve again under source ownership; never substitute a newly mapped source.
	locked, err := resolve()
	if err != nil {
		return nil, err
	}
	if locked != target {
		return nil, emailtags.Failure("stale_identity", "Message identity changed; sync and retry", nil, nil)
	}
	result, err := a.providerMessageTags(ctx, source, target, change, archive, write)
	if result != nil {
		result.MessageID, result.SourceID = id, target.SourceID
	}
	if err != nil {
		return result, err
	}
	evidenceCtx, cancel := localDraftEvidenceContext(ctx)
	defer cancel()
	if err := a.store.SaveEmailTagsContext(evidenceCtx, target, result); err != nil {
		return result, emailtags.Failure("remote_accepted_local_failed", "Provider tags were verified but could not be saved locally; sync the account", result, err)
	}
	if target.Provider == "gmail" || target.Provider == sourceTypeMSMail {
		a.releaseDraftSourceAndRefreshCache(ctx, source, execution)
	}
	return result, nil
}

// refreshMailKindCache publishes a durable local mail-kind label. It runs after
// the store call returns, so no archive gate is held, and it ignores client
// cancellation. Unchanged or failed writes need no refresh.
func (a *storeAPIAdapter) refreshMailKindCache(ctx context.Context, changed bool, err error) {
	if err != nil || !changed {
		return
	}
	refreshCtx, cancel := localDraftEvidenceContext(ctx)
	defer cancel()
	a.refreshAnalyticsCache(refreshCtx, "mail kind label changed", "label", "mail_kind")
}

func (a *storeAPIAdapter) providerMessageTags(ctx context.Context, source *store.Source, target store.EmailTagTarget, change *emailtags.MessageTagChange, archive *emailtags.ArchiveChange, write bool) (*emailtags.MessageTagResult, error) {
	if target.Provider == sourceTypeMSMail {
		state := invocationFromContext(ctx)
		if write {
			manager, err := newGraphMailWriteManager(state, source)
			if err != nil {
				return nil, emailtags.Failure("provider_unavailable", "Cannot connect to the Microsoft mailbox", nil, err)
			}
			granted, err := manager.HasScopes(source.Identifier)
			if err != nil || !granted {
				return nil, emailtags.Failure("insufficient_scope", "Microsoft category editing requires Mail.ReadWrite; reauthorize with add-o365 --graph --mail-write", nil, err)
			}
		}
		factory := a.microsoftTagClientFactory
		if factory == nil {
			factory = func(ctx context.Context, source *store.Source, write bool) (*msmail.Client, error) {
				manager, err := newGraphMailManager(state, source)
				if write {
					manager, err = newGraphMailWriteManager(state, source)
				}
				if err != nil {
					return nil, err
				}
				token, err := manager.TokenSource(ctx, source.Identifier)
				if err != nil {
					return nil, err
				}
				return msmail.NewClient(msmail.GraphBaseURL, token, msmailQPS), nil
			}
		}
		client, err := factory(ctx, source, write)
		if err != nil {
			return nil, emailtags.Failure("provider_unavailable", "Cannot connect to the Microsoft mailbox", nil, err)
		}
		return client.MessageTags(ctx, target.SourceMessageID, change)
	}
	scopes := []string{oauth.ScopeGmailModify, oauth.ScopeGmailFull}
	if target.Provider == "gmail" && write {
		if err := gmailDraftScopeGate(ctx, a.config, source, scopes); err != nil {
			return nil, emailtags.Failure("insufficient_scope", "Gmail tag editing requires gmail.modify; reauthorize the account with add-account --force", nil, err)
		}
	}
	factory := a.emailTagClientFactory
	if factory == nil {
		factory = func(ctx context.Context, source *store.Source) (gmail.API, error) {
			requestedScopes := oauth.ScopesGmailReadonly
			if write {
				requestedScopes = []string{oauth.ScopeGmailModify}
			}
			state := invocationFromContext(ctx)
			if source.SourceType == sourceTypeIMAP {
				return buildAPIClient(ctx, source, oauthManagerCache(state), requestedScopes)
			}
			client, _, err := newDaemonGmailClient(
				ctx, source.Identifier, source, oauthManagerCache(state), state, requestedScopes,
			)
			return client, err
		}
	}
	client, err := factory(ctx, source)
	if err != nil {
		if credentialErr, ok := errors.AsType[*provideridentity.GmailCredentialError](err); ok {
			if remediation := credentialErr.Remediation(); remediation != "" {
				return nil, emailtags.Failure("provider_unavailable", remediation, nil, err)
			}
		}
		return nil, emailtags.Failure("provider_unavailable", "Cannot connect to the message provider", nil, err)
	}
	defer func() { _ = client.Close() }()
	if target.Provider == "imap" {
		imapClient, ok := client.(*imaplib.Client)
		if !ok {
			return nil, emailtags.Failure("unsupported_provider", "Source does not support IMAP keyword editing", nil, nil)
		}
		return imapClient.MessageKeywords(ctx, imaplib.DraftReceipt{Mailbox: target.Mailbox, UIDValidity: target.UIDValidity, UID: target.UID}, change)
	}
	if archive != nil {
		archiveClient, ok := client.(gmail.MessageArchiveClient)
		if !ok {
			return nil, emailtags.Failure("archive_unsupported", "Source does not support Gmail archiving", nil, nil)
		}
		return archiveClient.ArchiveMessage(ctx, target.SourceMessageID, *archive.Archived, archive.DryRun)
	}
	tagClient, ok := client.(gmail.MessageTagClient)
	if !ok {
		return nil, emailtags.Failure("unsupported_provider", "Source does not support Gmail label editing", nil, nil)
	}
	return tagClient.MessageTags(ctx, target.SourceMessageID, change)
}
