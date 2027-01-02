package chatsync

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/meta"
	"go.kenn.io/msgvault/internal/opserr"
	"go.kenn.io/msgvault/internal/sourceops"
)

// MetaOptions selects Facebook or Instagram profiles and limits their sync.
type MetaOptions struct {
	Profiles    []string // at most one identifier; empty means every profile
	MaxRequests int
	Full        bool
}

const metaPartialInbox = "Partial coverage; the next sync resumes where this one stopped."

// SyncFacebookComments syncs Page comments.
func (r Runner) SyncFacebookComments(ctx context.Context, options MetaOptions) error {
	profiles, err := FacebookCommentsProfiles(options.Profiles, r.Config)
	if err != nil {
		return err
	}
	return syncMetaProfiles(ctx, r, options, profiles, metaProfileSync[config.FacebookCommentsSource]{
		name: func(p config.FacebookCommentsSource) string { return "facebook profile " + p.Identifier },
		sync: r.ImportFacebookComments,
		report: func(p config.FacebookCommentsSource, sum *meta.ImportSummary) string {
			return "Facebook " + p.Identifier + ": " + metaCounts(sum)
		},
		partial: "Some comments weren't synced. The next sync will continue.",
	})
}

// SyncInstagramComments syncs comments on the linked accounts' media.
func (r Runner) SyncInstagramComments(ctx context.Context, options MetaOptions) error {
	profiles, err := InstagramCommentsProfiles(options.Profiles, r.Config)
	if err != nil {
		return err
	}
	return syncMetaProfiles(ctx, r, options, profiles, metaProfileSync[config.InstagramCommentsSource]{
		name: instagramProfileName,
		sync: r.ImportInstagramComments,
		report: func(p config.InstagramCommentsSource, sum *meta.ImportSummary) string {
			line := "Instagram " + p.Identifier + ": " + metaCounts(sum)
			if sum.AdMediaSkipped > 0 {
				line += fmt.Sprintf(", %d ad media skipped", sum.AdMediaSkipped)
			}
			return line
		},
		partial: "Some comments weren't synced. The next sync will continue.",
	})
}

// SyncInstagramMentions syncs media that tags the linked accounts.
func (r Runner) SyncInstagramMentions(ctx context.Context, options MetaOptions) error {
	profiles, err := InstagramMentionsProfiles(options.Profiles, r.Config)
	if err != nil {
		return err
	}
	return syncMetaProfiles(ctx, r, options, profiles, metaProfileSync[config.InstagramCommentsSource]{
		name: instagramProfileName,
		sync: r.ImportInstagramMentions,
		report: func(p config.InstagramCommentsSource, sum *meta.ImportSummary) string {
			return "Instagram mentions " + p.Identifier + ": " + metaCounts(sum)
		},
		partial: metaPartialInbox,
	})
}

// SyncInbox syncs Messenger or Instagram conversations.
func (r Runner) SyncInbox(ctx context.Context, provider InboxProvider, options MetaOptions) error {
	profiles, err := provider.Resolve(options.Profiles, r.Config)
	if err != nil {
		return err
	}
	return syncMetaProfiles(ctx, r, options, profiles, metaProfileSync[InboxProfile]{
		name: func(p InboxProfile) string { return "profile " + p.Identifier },
		sync: func(ctx context.Context, p InboxProfile, opts meta.ImportOptions) (*meta.ImportSummary, error) {
			return r.ImportInbox(ctx, provider, p, opts)
		},
		report: func(p InboxProfile, sum *meta.ImportSummary) string {
			line := p.Identifier + ": " + metaCounts(sum)
			if sum.ConversationsSkipped > 0 {
				line += fmt.Sprintf(", %d conversations skipped (not a one-to-one chat)", sum.ConversationsSkipped)
			}
			return line
		},
		partial: metaPartialInbox,
	})
}

// metaProfileSync is what differs between the Facebook and Instagram syncs.
type metaProfileSync[P any] struct {
	name    func(P) string
	sync    func(context.Context, P, meta.ImportOptions) (*meta.ImportSummary, error)
	report  func(P, *meta.ImportSummary) string
	partial string
}

func syncMetaProfiles[P any](ctx context.Context, r Runner, options MetaOptions, profiles []P, kind metaProfileSync[P]) error {
	var errs []error
	for _, profile := range profiles {
		if ctx.Err() != nil {
			errs = append(errs, ctx.Err())
			break
		}
		sum, err := kind.sync(ctx, profile, meta.ImportOptions{MaxRequests: options.MaxRequests, Full: options.Full})
		if sum != nil {
			r.printf("%s\n", kind.report(profile, sum))
			if sum.Partial {
				r.printf("%s\n", kind.partial)
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", kind.name(profile), err))
		}
	}
	return errors.Join(errs...)
}

func metaCounts(sum *meta.ImportSummary) string {
	return fmt.Sprintf("%d messages processed (%d added, %d updated), %d requests",
		sum.MessagesProcessed, sum.MessagesAdded, sum.MessagesUpdated, sum.Requests)
}

func instagramProfileName(p config.InstagramCommentsSource) string {
	return "instagram profile " + p.Identifier
}

func FacebookCommentsProfiles(args []string, cfg *config.Config) ([]config.FacebookCommentsSource, error) {
	if len(args) > 0 {
		source := cfg.GetFacebookCommentsSource(args[0])
		if source == nil {
			return nil, opserr.NotFound(fmt.Errorf("no [[facebook_comments]] profile with identifier %q", args[0]))
		}
		return []config.FacebookCommentsSource{*source}, nil
	}
	if len(cfg.FacebookComments) == 0 {
		return nil, opserr.WithExit(errors.New("configure [[facebook_comments]] with identifier, app_id, page_id and token_env first"), 5, "configure a profile, then run 'msgvault source facebook-comments add <identifier>'")
	}
	return cfg.FacebookComments, nil
}

func FacebookCommentsClient(source config.FacebookCommentsSource) (*meta.Client, error) {
	token := os.Getenv(source.TokenEnv)
	if strings.TrimSpace(token) == "" {
		return nil, opserr.WithExit(fmt.Errorf("facebook profile %q needs %s in the daemon environment", source.Identifier, source.TokenEnv), 7, "set the named credential in the daemon environment and restart the daemon")
	}
	client, err := meta.NewClient(token)
	if err != nil {
		return nil, opserr.WithExit(err, 7, "check the named credential in the daemon environment and restart the daemon")
	}
	return client, nil
}

func InstagramCommentsProfiles(args []string, cfg *config.Config) ([]config.InstagramCommentsSource, error) {
	if len(args) > 0 {
		source := cfg.GetInstagramCommentsSource(args[0])
		if source == nil {
			return nil, opserr.NotFound(fmt.Errorf("no [[instagram_comments]] profile with identifier %q", args[0]))
		}
		return []config.InstagramCommentsSource{*source}, nil
	}
	if len(cfg.InstagramComments) == 0 {
		return nil, opserr.WithExit(errors.New("configure [[instagram_comments]] with identifier, app_id, page_id, instagram_account_id and token_env first"), 5, "configure a profile, then run 'msgvault source instagram-comments add <identifier>'")
	}
	return cfg.InstagramComments, nil
}

func InstagramCommentsClient(source config.InstagramCommentsSource) (*meta.Client, error) {
	return instagramProfileClient(source.TokenEnv)
}

func instagramProfileClient(env string) (*meta.Client, error) {
	token := os.Getenv(env)
	if strings.TrimSpace(token) == "" {
		return nil, opserr.WithExit(fmt.Errorf("needs %s in the daemon environment", env), 7, "set the named credential in the daemon environment and restart the daemon")
	}
	client, err := meta.NewClient(token)
	if err != nil {
		return nil, opserr.WithExit(fmt.Errorf("has an invalid token in %s", env), 7, "check the named credential in the daemon environment and restart the daemon")
	}
	return client, nil
}

// InstagramMentionsProfiles selects [[instagram_comments]] profiles
// that set mentions = true.
func InstagramMentionsProfiles(args []string, cfg *config.Config) ([]config.InstagramCommentsSource, error) {
	profiles, err := InstagramCommentsProfiles(args, cfg)
	if err != nil {
		return nil, err
	}
	var selected []config.InstagramCommentsSource
	for _, profile := range profiles {
		if profile.Mentions {
			selected = append(selected, profile)
		}
	}
	if len(selected) == 0 {
		return nil, opserr.WithExit(errors.New("no selected [[instagram_comments]] profile sets mentions = true"), 5, "set mentions = true on the profile and restart the daemon")
	}
	return selected, nil
}

// ImportFacebookComments syncs one Page.
func (r Runner) ImportFacebookComments(ctx context.Context, source config.FacebookCommentsSource, options meta.ImportOptions) (sum *meta.ImportSummary, err error) {
	defer func() {
		_ = r.RecordAttempt(ctx, meta.SourceType, meta.SourceIdentifier(source.AppID, source.PageID), err)
	}()
	client, err := FacebookCommentsClient(source)
	if err != nil {
		return nil, err
	}
	sum, err = meta.NewImporter(r.Store, client).Import(ctx, source.AppID, source.PageID, options)
	return sum, sourceops.StateError(err, "facebook-comments")
}

// ImportInstagramComments syncs one account, with its ad media when configured.
func (r Runner) ImportInstagramComments(ctx context.Context, source config.InstagramCommentsSource, options meta.ImportOptions) (sum *meta.ImportSummary, err error) {
	defer func() {
		_ = r.RecordAttempt(ctx, meta.InstagramSourceType, meta.InstagramSourceIdentifier(source.AppID, source.PageID, source.InstagramAccountID), err)
	}()
	client, err := InstagramCommentsClient(source)
	if err != nil {
		return nil, err
	}
	importer := meta.NewImporter(r.Store, client)
	if source.AdAccountID == "" {
		sum, err = importer.ImportInstagram(ctx, source.AppID, source.PageID, source.InstagramAccountID, options)
		return sum, sourceops.StateError(err, "instagram-comments")
	}
	ads, err := instagramProfileClient(source.AdTokenEnv)
	if err != nil {
		return nil, err
	}
	sum, err = importer.ImportInstagramAds(ctx, source.AppID, source.PageID, source.InstagramAccountID, source.AdAccountID, ads, options)
	return sum, sourceops.StateError(err, "instagram-comments")
}

// ImportInstagramMentions syncs the media that tags one account.
func (r Runner) ImportInstagramMentions(ctx context.Context, source config.InstagramCommentsSource, options meta.ImportOptions) (sum *meta.ImportSummary, err error) {
	defer func() {
		_ = r.RecordAttempt(ctx, meta.MentionsSourceType, meta.InstagramSourceIdentifier(source.AppID, source.PageID, source.InstagramAccountID), err)
	}()
	client, err := InstagramCommentsClient(source)
	if err != nil {
		return nil, err
	}
	sum, err = meta.NewMentionImporter(r.Store, client).ImportTags(ctx, source.AppID, source.PageID, source.InstagramAccountID, options)
	return sum, sourceops.StateError(err, "instagram-mentions")
}

// InboxProfile is a [[facebook_messages]] or [[instagram_messages]] profile.
type InboxProfile struct {
	Identifier, TokenEnv, Schedule string
	Enabled                        bool
	Inbox                          meta.Inbox
}

func facebookInboxProfiles(cfg *config.Config) []InboxProfile {
	var out []InboxProfile
	for _, p := range cfg.FacebookMessages {
		out = append(out, InboxProfile{p.Identifier, p.TokenEnv, p.Schedule, p.Enabled, meta.Inbox{App: p.AppID, Page: p.PageID}})
	}
	return out
}

func instagramInboxProfiles(cfg *config.Config) []InboxProfile {
	var out []InboxProfile
	for _, p := range cfg.InstagramMessages {
		out = append(out, InboxProfile{p.Identifier, p.TokenEnv, p.Schedule, p.Enabled, meta.Inbox{App: p.AppID, Page: p.PageID, Account: p.InstagramAccountID}})
	}
	return out
}

// InboxProvider is one inbox source command group.
type InboxProvider struct {
	Name, Section string
	Profiles      func(*config.Config) []InboxProfile
}

// The two inbox sources.
var (
	FacebookInbox  = InboxProvider{"facebook-messages", "facebook_messages", facebookInboxProfiles}
	InstagramInbox = InboxProvider{"instagram-messages", "instagram_messages", instagramInboxProfiles}
)

// Resolve returns the profile args name, or every configured profile.
func (p InboxProvider) Resolve(args []string, cfg *config.Config) ([]InboxProfile, error) {
	profiles := p.Profiles(cfg)
	if len(args) == 0 {
		if len(profiles) == 0 {
			return nil, opserr.WithExit(fmt.Errorf("configure [[%s]] first", p.Section), 5, fmt.Sprintf("configure a profile, then run 'msgvault source %s add <identifier>'", p.Name))
		}
		return profiles, nil
	}
	for _, profile := range profiles {
		if strings.EqualFold(profile.Identifier, args[0]) {
			return []InboxProfile{profile}, nil
		}
	}
	return nil, opserr.NotFound(fmt.Errorf("no [[%s]] profile with identifier %q", p.Section, args[0]))
}

// Client reads the profile's token from the daemon environment.
func (profile InboxProfile) Client() (*meta.Client, error) {
	token := os.Getenv(profile.TokenEnv)
	if strings.TrimSpace(token) == "" {
		return nil, opserr.WithExit(fmt.Errorf("profile %q needs %s in the daemon environment", profile.Identifier, profile.TokenEnv), 7, "set the named credential in the daemon environment and restart the daemon")
	}
	client, err := meta.NewClient(token)
	if err != nil {
		return nil, opserr.WithExit(err, 7, "check the named credential in the daemon environment and restart the daemon")
	}
	return client, nil
}

// ImportInbox syncs one inbox.
func (r Runner) ImportInbox(ctx context.Context, p InboxProvider, profile InboxProfile, options meta.ImportOptions) (sum *meta.ImportSummary, err error) {
	defer func() { _ = r.RecordAttempt(ctx, profile.Inbox.SourceType(), profile.Inbox.Identifier(), err) }()
	client, err := profile.Client()
	if err != nil {
		return nil, err
	}
	sum, err = meta.NewInboxImporter(r.Store, client).Import(ctx, profile.Inbox, options)
	return sum, sourceops.StateError(err, p.Name)
}
