package synccmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/url"

	"go.kenn.io/msgvault/internal/caldav"
	"go.kenn.io/msgvault/internal/carddav"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/feeds"
	"go.kenn.io/msgvault/internal/githubsync"
	"go.kenn.io/msgvault/internal/parcelsync"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/twenty"
)

// SourceEnv is what one source sync borrows from the daemon. A manual request
// brings its own configuration and logger, so nothing it sets reaches a
// scheduled job on the same store.
type SourceEnv struct {
	Store  *store.Store
	Config *config.Config
	Logger *slog.Logger
	// Record adds one source's outcome to its sync history.
	Record func(ctx context.Context, sourceType, identifier string, err error)
	// Migrate finishes identity setup that waits for the first source.
	Migrate func(context.Context) error
}

func (e SourceEnv) record(ctx context.Context, sourceType, identifier string, err error) error {
	e.Record(ctx, sourceType, identifier, err)
	return err
}

// migrate runs even after an interruption, which can leave a new source and
// committed messages behind.
func (e SourceEnv) migrate(ctx context.Context, sourceID int64) error {
	if sourceID == 0 {
		return nil
	}
	if err := e.Migrate(context.WithoutCancel(ctx)); err != nil {
		return fmt.Errorf("post-source-create migrations: %w", err)
	}
	return nil
}

// OpenGitHub authenticates with the daemon's configured GitHub token
// ([github] token_file, token_env, or the default environment variable).
func OpenGitHub(cfg *config.Config) (*githubsync.Client, error) {
	token, err := cfg.GitHubToken()
	if err != nil {
		return nil, err
	}
	return githubsync.NewClient(token)
}

// GitHub archives the threads touched by the configured account. A summary
// without a source ID means the account was never identified.
func (e SourceEnv) GitHub(ctx context.Context) (githubsync.Summary, error) {
	client, err := OpenGitHub(e.Config)
	if err != nil {
		return githubsync.Summary{}, err
	}
	summary, err := githubsync.NewSyncer(e.Store, client).Sync(ctx)
	return summary, errors.Join(err, e.migrate(ctx, summary.SourceID))
}

// Parcel archives the deliveries of the configured account.
func (e SourceEnv) Parcel(ctx context.Context) (parcelsync.Summary, error) {
	if e.Config.Parcel.AccountEmail == "" {
		return parcelsync.Summary{}, errors.New("set [parcel].account_email and configure the Parcel API key first")
	}
	key, err := e.Config.ParcelAPIKey()
	if err != nil {
		return parcelsync.Summary{}, err
	}
	client, err := parcelsync.NewClient(key)
	if err != nil {
		return parcelsync.Summary{}, err
	}
	summary, err := parcelsync.NewSyncer(e.Store, client, e.Config.Parcel.AccountEmail).Sync(ctx)
	if errors.Is(err, store.ErrSyncAlreadyActive) {
		return summary, err
	}
	return summary, errors.Join(err, e.migrate(ctx, summary.SourceID))
}

// Feeds archives new items from followed feeds.
func (e SourceEnv) Feeds(ctx context.Context, fetcher *feeds.Fetcher, opts feeds.SyncOptions) (feeds.Summary, error) {
	summary, err := feeds.NewSyncer(e.Store, fetcher, e.Logger).Sync(ctx, opts)
	return summary, e.record(ctx, feeds.SourceType, feeds.SourceIdentifier, err)
}

// OpenCalDAV reads the password file and builds the read-only DAV client.
func OpenCalDAV(src config.CalDAVSource) (*carddav.Client, caldav.Account, error) {
	account := caldav.Account{Name: src.Name, URL: src.URL, Username: src.Username, TimeZone: src.TimeZone, Calendars: src.Calendars}
	password, err := providercredentials.ReadSecretFile(src.PasswordFile)
	if err != nil {
		return nil, account, fmt.Errorf("caldav %s password: %w", src.Name, err)
	}
	origin, err := url.Parse(src.URL)
	if err != nil {
		return nil, account, fmt.Errorf("caldav %s url: %w", src.Name, err)
	}
	trustedOrigin, trustedAddresses, err := src.TrustedDestination()
	if err != nil {
		return nil, account, fmt.Errorf("caldav %s: %w", src.Name, err)
	}
	client, err := carddav.NewClient(carddav.ClientOptions{
		CredentialOrigin: origin, Username: src.Username, Password: password,
		TrustedOrigin: trustedOrigin, TrustedAddresses: trustedAddresses,
	})
	if err != nil {
		return nil, account, fmt.Errorf("caldav %s: %w", src.Name, err)
	}
	return client, account, nil
}

// CalDAV archives every calendar of one account. The summary is nil when the
// account could not be read.
func (e SourceEnv) CalDAV(ctx context.Context, src config.CalDAVSource) (*caldav.Summary, error) {
	client, account, err := OpenCalDAV(src)
	var sum *caldav.Summary
	if err == nil {
		sum, err = caldav.Sync(ctx, e.Store, client, account, e.Logger)
	}
	// Sync history and failure alerts look sources up by identifier, so a
	// failure of the whole account, such as an unreadable password file,
	// counts against each of its calendars.
	calendars, listErr := caldav.Sources(ctx, e.Store, src.Name)
	for _, cal := range calendars {
		calErr := err
		if calErr == nil {
			calErr = sum.Failed[cal.Identifier]
		}
		e.Record(ctx, caldav.SourceType, cal.Identifier, calErr)
	}
	return sum, errors.Join(err, sum.Err(), listErr)
}

// Twenty archives one recorder's meetings. started runs once the source's
// settings are valid, before the first request. An error before that is a
// configuration problem.
func (e SourceEnv) Twenty(
	ctx context.Context, src config.TwentySource, opts twenty.ImportOptions,
	open func(baseURL, key string) (twenty.Source, error), started func(),
) (*twenty.ImportSummary, error) {
	email, err := src.EffectiveAccountEmail()
	if err != nil {
		return nil, e.record(ctx, twenty.SourceType, src.Identifier, err)
	}
	client, err := open(src.BaseURL, src.APIKey)
	if err != nil {
		return nil, e.record(ctx, twenty.SourceType, src.Identifier, err)
	}
	started()
	opts.Identifier, opts.AccountEmail = src.Identifier, email
	summary, err := twenty.NewImporter(e.Store, client).WithLocation(e.Config.DayLocation()).Import(ctx, opts)
	return summary, e.record(ctx, twenty.SourceType, src.Identifier, err)
}
