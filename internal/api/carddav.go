package api

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/api/apiwire"
	"go.kenn.io/msgvault/internal/carddav"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/operations"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
)

var (
	errCardDAVValidation  = errors.New("invalid CardDAV request")
	errCardDAVUpstream    = errors.New("CardDAV upstream failure")
	errCardDAVStorage     = errors.New("CardDAV storage failure")
	errCardDAVUnavailable = errors.New("CardDAV status unavailable")
)

type CardDAVOperations interface {
	Sync(ctx context.Context, options carddav.SyncOptions) (carddav.SyncResult, error)
	ListBooks(ctx context.Context) ([]carddavrecord.AddressBook, error)
	SetBookRoles(ctx context.Context, bookID int64, roles carddav.BookRoles) error
	PublicationView(ctx context.Context, personID int64) (*carddav.PublicationView, error)
	PublishPerson(ctx context.Context, personID int64) error
	PreviewPublication(ctx context.Context, personID int64) (*carddav.PublicationPreview, error)
	PublishReviewedPerson(ctx context.Context, personID int64, approvalToken string) error
	UnpublishPersonWithOptions(ctx context.Context, personID int64, options carddav.UnpublishOptions) error
	ListConflictViews(ctx context.Context) ([]carddav.ConflictListItem, error)
	GetConflictView(ctx context.Context, conflictID int64) (*carddav.ConflictDetail, error)
	ResolveConflictWithOptions(ctx context.Context, conflictID int64, choice carddav.ResolutionChoice, options carddav.ResolveConflictOptions) error
}

type cardDAVCandidate interface {
	CardDAVOperations
	DiscoverConnection(ctx context.Context, baseURL string) (carddav.Discovery, error)
	PersistDiscovery(ctx context.Context, baseURL, username string, discovery carddav.Discovery, credentialsChanged bool) error
}

type cardDAVServiceFactory func(*store.Store, config.CardDAVConfig, string) (cardDAVCandidate, error)

const cardDAVProviderGoogle = "google"

// CardDAVController owns the connection services and their discovery-first
// account setup transactions.
type CardDAVController struct {
	manager                     *CardDAVController
	connectionName              string
	connections                 map[string]*CardDAVController
	createdConfigTable          bool
	mu                          sync.RWMutex
	microsoftGraphBaseURL       string
	microsoftAuthMu             sync.Mutex
	microsoftAuthorizations     map[string]*cardDAVMicrosoftAuthorization
	microsoftAuthorize          func(context.Context, string, func(string, string, time.Time)) error
	googleAuthMu                sync.Mutex
	googleAuthorizations        map[string]cardDAVGoogleAuthorization
	googleTokens                googleAccessTokens
	saveMu                      sync.Mutex
	iCloudSyncMu                sync.Mutex
	cfg                         *config.Config
	store                       *store.Store
	service                     CardDAVOperations
	factory                     cardDAVServiceFactory
	persistDiscovery            func(context.Context, cardDAVCandidate, string, string, carddav.Discovery, bool) error
	saveConfig                  func(*config.CardDAVConfig, config.CardDAVConfig) (config.CardDAVConfig, error)
	saveCredential              func(string, carddav.Credential) error
	loadCredential              func(string) (carddav.Credential, error)
	removeCredential            func(string) error
	reconcileSchedule           func(config.CardDAVConfig, CardDAVOperations) error
	reconcileConnectionSchedule func(string, config.CardDAVConfig, CardDAVOperations) error
}

func (c *CardDAVController) repo() *carddavrepo.Repository {
	return carddavrepo.New(c.store.Core())
}

// SetScheduleReconciler wires the daemon's live scheduler into account saves
// and authorization changes. A nil service means scheduling is unavailable.
func (c *CardDAVController) SetScheduleReconciler(reconcile func(config.CardDAVConfig, CardDAVOperations) error) {
	c.configLock().Lock()
	defer c.configLock().Unlock()
	c.reconcileSchedule = reconcile
}

// ReconcileSchedule updates scheduling from the saved connection and current
// credentials without contacting the CardDAV server.
func (c *CardDAVController) ReconcileSchedule(ctx context.Context) error {
	c.saveLock().Lock()
	defer c.saveLock().Unlock()
	if c.manager != nil {
		return c.reconcileCurrentSchedule(ctx)
	}
	names := c.connectionNames()
	if !slices.Contains(names, config.DefaultCardDAVConnection) {
		names = append(names, config.DefaultCardDAVConnection)
	}
	var failures []error
	for _, name := range names {
		selected, err := c.Select(name, false)
		if err == nil {
			err = selected.reconcileCurrentSchedule(ctx)
		}
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

// reconcileCurrentSchedule runs while saveMu is held so an authorization
// callback cannot schedule a connection that an account save is replacing.
// Checking a Google grant can run credential commands, so callers pass the
// context that bounds the save or authorization holding the lock.
func (c *CardDAVController) reconcileCurrentSchedule(ctx context.Context) error {
	c.configLock().RLock()
	service, reconcile := c.service, c.reconcileSchedule
	reconcileConnection := c.root().reconcileConnectionSchedule
	c.configLock().RUnlock()
	if reconcile == nil && reconcileConnection == nil {
		return nil
	}
	configured := c.cardDAVConfigSnapshot()
	if service != nil && configured.Provider == cardDAVProviderGoogle {
		credential := carddav.Credential{Username: configured.Username, OAuthApp: configured.OAuthApp}
		// A save or authorization may have changed the grant; read it again.
		c.root().googleTokens.forget(googleTokenKeyFor(credential))
		// Only a missing or rejected grant stops the schedule; other failures
		// retry on the next run.
		_, err := c.googleOAuthManager(ctx, credential)
		if errors.Is(err, carddav.ErrGoogleAuthorizationRequired) {
			service = nil
		}
	}
	// A Microsoft connection keeps its schedule without a token. The service
	// reads the token on each request, so a sign-in through carddav
	// authorize-microsoft takes effect without the daemon, and a run before
	// it reports microsoft_authorization_required.
	if reconcileConnection != nil {
		return reconcileConnection(c.connection(), configured, service)
	}
	return reconcile(configured, service)
}

// NewCardDAVController loads the saved account and credential. A credential
// that cannot be read leaves CardDAV unavailable for repair rather than
// failing daemon startup; the cause is logged so the operator can see why.
func NewCardDAVController(cfg *config.Config, st *store.Store, logger *slog.Logger) (*CardDAVController, error) {
	if logger == nil {
		return nil, errors.New("CardDAV controller requires a logger")
	}
	c := &CardDAVController{cfg: cfg, store: st, factory: newCardDAVService}
	c.saveCredential = carddav.SaveCredential
	c.loadCredential = carddav.LoadCredential
	c.removeCredential = carddav.RemoveCredential
	c.persistDiscovery = func(ctx context.Context, service cardDAVCandidate, baseURL, username string, discovery carddav.Discovery, credentialsChanged bool) error {
		return service.PersistDiscovery(ctx, baseURL, username, discovery, credentialsChanged)
	}
	if cfg != nil {
		c.saveConfig = c.saveCardDAVConfig
	}
	if err := c.loadStartupService(logger); err != nil {
		return nil, err
	}
	for _, name := range c.connectionNames() {
		if name == config.DefaultCardDAVConnection {
			continue
		}
		child, err := c.Select(name, false)
		if err != nil {
			return nil, err
		}
		if err := child.loadStartupService(logger); err != nil {
			return nil, err
		}
	}
	return c, nil
}

func (c *CardDAVController) loadStartupService(logger *slog.Logger) error {
	configured := c.cardDAVConfigSnapshot()
	if c.cfg == nil || c.store == nil || strings.TrimSpace(configured.BaseURL) == "" {
		return nil
	}
	account, err := c.repo().GetAccountByName(context.Background(), c.connection())
	if err != nil {
		return err
	}
	tokenDir, err := c.bindingTokenDir()
	if err != nil {
		return err
	}
	credential, err := c.loadCredential(tokenDir)
	if errors.Is(err, carddav.ErrCredentialNotBound) {
		if c.connection() != config.DefaultCardDAVConnection {
			return nil
		}
		legacyPassword, legacyErr := carddav.LoadLegacyPassword(tokenDir)
		if errors.Is(legacyErr, os.ErrNotExist) {
			return nil
		}
		if legacyErr != nil {
			logger.Warn("CardDAV legacy credential is unreadable; CardDAV stays unavailable until the account is repaired",
				"error", legacyErr)
			return nil
		}
		if account == nil || account.ConnectionGeneration <= 0 ||
			configured.BaseURL != account.BaseURL || configured.Username != account.Username {
			return nil
		}
		credential = carddav.Credential{
			Password: legacyPassword, BaseURL: account.BaseURL, Username: account.Username,
			ConnectionGeneration: account.ConnectionGeneration,
		}
		if err := c.saveCredential(tokenDir, credential); err != nil {
			return err
		}
	} else if errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		logger.Warn("CardDAV credential is unreadable; CardDAV stays unavailable until the account is repaired",
			"error", err)
		return nil
	}
	if account == nil || credential.BaseURL != configured.BaseURL || credential.Username != configured.Username ||
		credential.BaseURL != account.BaseURL || credential.Username != account.Username ||
		credential.ConnectionGeneration != account.ConnectionGeneration || !cardDAVCredentialMatchesConfig(credential, configured) {
		return nil
	}
	service, err := c.serviceForCredential(credential, configured)
	if err != nil {
		if !credential.OAuth() {
			return err
		}
		logger.Warn("CardDAV authorization configuration is unavailable; repair the account settings", "error", err)
		return nil
	}
	c.service = c.runtimeForCredential(service, credential, configured)
	return nil
}

func newCardDAVService(st *store.Store, configured config.CardDAVConfig, password string) (cardDAVCandidate, error) {
	origin, err := url.Parse(strings.TrimSpace(configured.BaseURL))
	if err != nil || origin.Scheme == "" || origin.Host == "" {
		return nil, errors.New("CardDAV base URL must be an absolute HTTP(S) URL")
	}
	options := carddav.ClientOptions{CredentialOrigin: origin, Username: configured.Username, Password: password}
	options.TrustedOrigin, options.TrustedAddresses, err = configured.TrustedDestination()
	if err != nil {
		return nil, err
	}
	client, err := carddav.NewClient(options)
	if err != nil {
		return nil, err
	}
	if _, partition := carddav.ICloudPartitionOrigin(configured.BaseURL); partition || carddav.IsICloudDiscoveryURL(configured.BaseURL) {
		return carddav.NewICloudService(st, client), nil
	}
	return carddav.NewService(st, client), nil
}

func (c *CardDAVController) Current() CardDAVOperations {
	c.configLock().RLock()
	defer c.configLock().RUnlock()
	return c.service
}

func (c *CardDAVController) cardDAVConfigSnapshot() config.CardDAVConfig {
	c.configLock().RLock()
	defer c.configLock().RUnlock()
	if c.cfg == nil {
		return config.CardDAVConfig{}
	}
	configured := c.configFrom(c.cfg)
	configured.TrustedAddresses = slices.Clone(configured.TrustedAddresses)
	return configured
}

func (c *CardDAVController) currentCardDAVConfig() (config.CardDAVConfig, error) {
	configured := c.cardDAVConfigSnapshot()
	if c.cfg == nil {
		return configured, nil
	}
	file, err := config.ReadConfigFile(c.cfg.ConfigFilePath())
	if err != nil || !file.Exists {
		return configured, err
	}
	latest, err := config.LoadConfigFile(file, "")
	if err != nil {
		return configured, err
	}
	return c.configFrom(latest), nil
}

func (c *CardDAVController) publishCardDAVConfig(next config.CardDAVConfig) {
	c.configLock().Lock()
	defer c.configLock().Unlock()
	if c.cfg != nil {
		next.TrustedAddresses = slices.Clone(next.TrustedAddresses)
		if c.connection() == config.DefaultCardDAVConnection {
			c.cfg.CardDAV = next
		} else {
			if c.cfg.CardDAVConnections == nil {
				c.cfg.CardDAVConnections = make(map[string]config.CardDAVConfig)
			}
			c.cfg.CardDAVConnections[c.connection()] = next
		}
	}
}

func (c *CardDAVController) ensureDependencies() {
	c.configLock().Lock()
	defer c.configLock().Unlock()
	if c.factory == nil {
		c.factory = newCardDAVService
	}
	if c.persistDiscovery == nil {
		c.persistDiscovery = func(ctx context.Context, service cardDAVCandidate, baseURL, username string, discovery carddav.Discovery, credentialsChanged bool) error {
			return service.PersistDiscovery(ctx, baseURL, username, discovery, credentialsChanged)
		}
	}
	if c.cfg != nil && c.saveConfig == nil {
		c.saveConfig = c.saveCardDAVConfig
	}
	if c.saveCredential == nil {
		c.saveCredential = carddav.SaveCredential
	}
	if c.loadCredential == nil {
		c.loadCredential = carddav.LoadCredential
	}
	if c.removeCredential == nil {
		c.removeCredential = carddav.RemoveCredential
	}
}

func (c *CardDAVController) saveCardDAVConfig(
	expected *config.CardDAVConfig, next config.CardDAVConfig,
) (config.CardDAVConfig, error) {
	path := c.cfg.ConfigFilePath()
	before, err := config.ReadConfigFile(path)
	if err != nil {
		return config.CardDAVConfig{}, err
	}
	latest, err := config.LoadConfigFile(before, "")
	if err != nil {
		return config.CardDAVConfig{}, err
	}
	previous := c.configFrom(latest)
	if expected != nil && !cardDAVConfigEqual(previous, *expected) {
		return previous, fmt.Errorf("%w: CardDAV settings changed", config.ErrConfigConflict)
	}
	var after config.ConfigFile
	if c.connection() == config.DefaultCardDAVConnection {
		after, err = config.EditConfigFile(path, before.ETag, []config.Edit{
			{Key: "carddav.provider", Value: next.Provider},
			{Key: "carddav.oauth_app", Value: next.OAuthApp},
			{Key: "carddav.base_url", Value: next.BaseURL},
			{Key: "carddav.username", Value: next.Username},
			{Key: "carddav.schedule", Value: next.Schedule},
			{Key: "carddav.enabled", Value: next.Enabled},
		})
	} else {
		_, exists := latest.CardDAVConnections[c.connection()]
		remove := c.createdConfigTable && cardDAVConfigEqual(next, config.CardDAVConfig{})
		values := map[string]any{"provider": next.Provider, "oauth_app": next.OAuthApp, "base_url": next.BaseURL,
			"username": next.Username, "schedule": next.Schedule, "enabled": next.Enabled}
		if remove {
			values = nil
		}
		after, err = config.EditConfigTables(path, before.ETag, []config.TableEdit{{
			Path: []string{"carddav_connections", c.connection()}, Remove: remove, InsertOnly: !exists && !remove,
			Values: values,
		}})
		if err == nil && !exists && !remove {
			c.createdConfigTable = true
		}
	}

	if err != nil {
		return previous, err
	}
	published, err := config.LoadConfigFile(after, "")
	if err != nil {
		return previous, err
	}
	if c.connection() != config.DefaultCardDAVConnection && c.createdConfigTable && cardDAVConfigEqual(next, config.CardDAVConfig{}) {
		c.configLock().Lock()
		delete(c.cfg.CardDAVConnections, c.connection())
		c.configLock().Unlock()
	} else {
		c.publishCardDAVConfig(c.configFrom(published))
	}
	return previous, nil
}

func cardDAVConfigEqual(a, b config.CardDAVConfig) bool {
	return a.Provider == b.Provider && a.OAuthApp == b.OAuthApp && a.BaseURL == b.BaseURL &&
		a.Username == b.Username && a.Schedule == b.Schedule && a.Enabled == b.Enabled &&
		a.TrustedOrigin == b.TrustedOrigin && slices.Equal(a.TrustedAddresses, b.TrustedAddresses)
}

func (c *CardDAVController) Test(ctx context.Context, req CardDAVAccountRequest) (CardDAVAccountResponse, error) {
	if req.Connection != "" && req.Connection != c.connection() {
		selected, err := c.Select(req.Connection, true)
		if err != nil {
			return CardDAVAccountResponse{}, err
		}
		return selected.Test(ctx, req)
	}
	c.ensureDependencies()
	req.Schedule = scheduler.NormalizeCronExpr(req.Schedule)
	req = normalizeCardDAVAccountRequest(req)
	if err := validateCardDAVAccountRequest(req); err != nil {
		return CardDAVAccountResponse{}, err
	}
	configured, err := c.currentCardDAVConfig()
	if err != nil {
		return CardDAVAccountResponse{}, errors.Join(errCardDAVStorage, err)
	}
	req, prepared, err := c.prepareICloudRequest(ctx, req, configured, 0, 0)
	if err != nil {
		return CardDAVAccountResponse{}, err
	}
	credential, err := c.credentialForRequest(ctx, req)
	if err != nil {
		return CardDAVAccountResponse{}, err
	}
	configured.BaseURL, configured.Username = req.BaseURL, req.Username
	service, err := c.serviceForCredential(credential, configured)
	if err != nil {
		return CardDAVAccountResponse{}, errors.Join(errCardDAVValidation, err)
	}
	// Testing is deliberately non-persistent.
	var discovery carddav.Discovery
	if prepared != nil {
		discovery = *prepared
	} else {
		discovery, err = service.DiscoverConnection(ctx, req.BaseURL)
	}
	if err != nil {
		return CardDAVAccountResponse{}, errors.Join(errCardDAVUpstream, err)
	}
	return CardDAVAccountResponse{Provider: req.Provider, OAuthApp: req.OAuthApp, BaseURL: req.BaseURL, Username: req.Username, Enabled: *req.Enabled, Schedule: req.Schedule, Books: len(discovery.Books)}, nil
}

func (c *CardDAVController) Save(ctx context.Context, req CardDAVAccountRequest) (CardDAVAccountResponse, error) {
	if req.Connection != "" && req.Connection != c.connection() {
		selected, err := c.Select(req.Connection, true)
		if err != nil {
			return CardDAVAccountResponse{}, err
		}
		return selected.Save(ctx, req)
	}
	return c.save(ctx, req)
}

func (c *CardDAVController) save(ctx context.Context, req CardDAVAccountRequest) (CardDAVAccountResponse, error) {
	c.saveLock().Lock()
	defer c.saveLock().Unlock()
	defer func() { c.createdConfigTable = false }()
	c.ensureDependencies()
	req.Schedule = scheduler.NormalizeCronExpr(req.Schedule)
	req = normalizeCardDAVAccountRequest(req)
	if err := validateCardDAVAccountRequest(req); err != nil {
		return CardDAVAccountResponse{}, err
	}
	current, err := c.currentCardDAVConfig()
	if err != nil {
		return CardDAVAccountResponse{}, errors.Join(errCardDAVStorage, err)
	}
	req, prepared, err := c.prepareICloudRequest(ctx, req, current, 0, 0)
	if err != nil {
		return CardDAVAccountResponse{}, err
	}
	next := config.CardDAVConfig{
		Provider: req.Provider, OAuthApp: req.OAuthApp, BaseURL: req.BaseURL, Username: req.Username, Enabled: *req.Enabled, Schedule: req.Schedule,
		TrustedOrigin: current.TrustedOrigin, TrustedAddresses: slices.Clone(current.TrustedAddresses),
	}
	if err := c.validateUniqueAccount(ctx, next); err != nil {
		return CardDAVAccountResponse{}, err
	}
	identityChanged := current.BaseURL != next.BaseURL || current.Username != next.Username || current.Provider != next.Provider || current.OAuthApp != next.OAuthApp
	enabling := !current.Enabled && next.Enabled
	previousSnapshot := c.cardDAVConfigSnapshot()
	policyChanged := current.TrustedOrigin != previousSnapshot.TrustedOrigin ||
		!slices.Equal(current.TrustedAddresses, previousSnapshot.TrustedAddresses)
	// An unchanged Google save refreshes discovery; schedule edits stay offline.
	if req.Password == "" && !identityChanged && !enabling && !policyChanged &&
		(!cardDAVOAuthProvider(req.Provider) || !next.Enabled || (c.Current() != nil && current.Schedule != next.Schedule)) {
		return c.saveCardDAVConfigOnly(ctx, current, next)
	}
	credential, err := c.credentialForRequest(ctx, req)
	if err != nil {
		return CardDAVAccountResponse{}, err
	}
	if prepared != nil {
		credential.ICloud = true
	}
	account, err := c.repo().GetAccountByName(ctx, c.connection())
	if err != nil {
		return CardDAVAccountResponse{}, errors.Join(errCardDAVStorage, err)
	}
	tokenDir, err := c.bindingTokenDir()
	if err != nil {
		return CardDAVAccountResponse{}, err
	}
	previousCredential, previousCredentialErr := c.loadCredential(tokenDir)
	hadPreviousCredential := previousCredentialErr == nil
	var previousCredentialFile carddav.CredentialFileSnapshot
	hadPreviousCredentialFile := false
	if (req.Password != "" || cardDAVOAuthProvider(req.Provider)) && previousCredentialErr != nil {
		previousCredentialFile, err = carddav.CaptureCredentialFile(tokenDir)
		if err != nil {
			return CardDAVAccountResponse{}, errors.Join(errCardDAVStorage, err)
		}
		hadPreviousCredentialFile = true
	} else if previousCredentialErr != nil && !errors.Is(previousCredentialErr, os.ErrNotExist) {
		return CardDAVAccountResponse{}, errors.Join(errCardDAVStorage, previousCredentialErr)
	}
	credentialsChanged := !hadPreviousCredential || previousCredential.Password != credential.Password || previousCredential.Google != credential.Google || previousCredential.Microsoft != credential.Microsoft || previousCredential.ICloud != credential.ICloud || previousCredential.OAuthApp != credential.OAuthApp ||
		previousCredential.BaseURL != req.BaseURL || previousCredential.Username != req.Username
	if err := c.repo().ValidateConnectionChange(
		ctx, req.BaseURL, req.Username, credentialsChanged, c.connection(),
	); err != nil {
		return CardDAVAccountResponse{}, errors.Join(errCardDAVStorage, err)
	}
	if credential.Google {
		// Discovery must use the stored grant, not a token cached before a
		// re-authorization that this save is meant to pick up.
		c.root().googleTokens.forget(googleTokenKeyFor(credential))
	}
	service, err := c.serviceForCredential(credential, next)
	if err != nil {
		return CardDAVAccountResponse{}, errors.Join(errCardDAVValidation, err)
	}
	var discovery carddav.Discovery
	if prepared != nil {
		discovery = *prepared
	} else {
		discovery, err = service.DiscoverConnection(ctx, req.BaseURL)
	}
	if err != nil {
		return CardDAVAccountResponse{}, errors.Join(errCardDAVUpstream, err)
	}
	generation := int64(1)
	if account != nil {
		generation = account.ConnectionGeneration
		if account.BaseURL != req.BaseURL || account.Username != req.Username || credentialsChanged {
			generation++
		}
	}
	rollbackCredential := func() error {
		if hadPreviousCredential {
			return c.saveCredential(tokenDir, previousCredential)
		}
		if hadPreviousCredentialFile {
			return previousCredentialFile.Restore(tokenDir)
		}
		return c.removeCredential(tokenDir)
	}
	credential.ConnectionGeneration = generation
	if err := c.saveCredential(tokenDir, credential); err != nil {
		return CardDAVAccountResponse{}, errors.Join(errCardDAVStorage, err)
	}
	previous, err := c.saveConfig(&current, next)
	if err != nil {
		var rollbackConfigErr error
		if errors.Is(err, config.ErrConfigChanged) {
			_, rollbackConfigErr = c.saveConfig(&next, previous)
		}
		return CardDAVAccountResponse{}, errors.Join(errCardDAVStorage, err, rollbackConfigErr, rollbackCredential())
	}
	if err := c.persistDiscovery(ctx, service, req.BaseURL, req.Username, discovery, credentialsChanged); err != nil {
		_, rollbackConfigErr := c.saveConfig(&next, previous)
		return CardDAVAccountResponse{}, errors.Join(errCardDAVStorage, err, rollbackConfigErr, rollbackCredential())
	}
	confirmed, err := c.currentCardDAVConfig()
	if err != nil {
		c.configLock().Lock()
		c.service = nil
		c.configLock().Unlock()
		return CardDAVAccountResponse{}, errors.Join(errCardDAVStorage, err, c.reconcileCurrentSchedule(ctx))
	}
	if !cardDAVConfigEqual(confirmed, next) {
		c.publishCardDAVConfig(confirmed)
		c.configLock().Lock()
		c.service = nil
		c.configLock().Unlock()
		reconcileErr := c.reconcileCurrentSchedule(ctx)
		return CardDAVAccountResponse{}, errors.Join(
			fmt.Errorf("%w: CardDAV settings changed after discovery", config.ErrConfigConflict), reconcileErr,
		)
	}
	c.configLock().Lock()
	c.service = c.runtimeForCredential(service, credential, next)
	c.configLock().Unlock()
	if err := c.reconcileCurrentSchedule(ctx); err != nil {
		return CardDAVAccountResponse{}, errors.Join(errCardDAVStorage, fmt.Errorf("reconcile CardDAV schedule: %w", err))
	}
	return CardDAVAccountResponse{Provider: req.Provider, OAuthApp: req.OAuthApp, BaseURL: req.BaseURL, Username: req.Username, Enabled: *req.Enabled, Schedule: req.Schedule, Books: len(discovery.Books)}, nil
}

func (c *CardDAVController) saveCardDAVConfigOnly(
	ctx context.Context, current, next config.CardDAVConfig,
) (CardDAVAccountResponse, error) {
	books, err := c.scopedStoredBooks(ctx)
	if err != nil {
		return CardDAVAccountResponse{}, errors.Join(errCardDAVStorage, err)
	}
	previous, err := c.saveConfig(&current, next)
	if err != nil {
		var rollbackConfigErr error
		if errors.Is(err, config.ErrConfigChanged) {
			_, rollbackConfigErr = c.saveConfig(&next, previous)
		}
		return CardDAVAccountResponse{}, errors.Join(errCardDAVStorage, err, rollbackConfigErr)
	}
	c.refreshICloudRuntimeSnapshot(next)
	if err := c.reconcileCurrentSchedule(ctx); err != nil {
		return CardDAVAccountResponse{}, errors.Join(errCardDAVStorage,
			fmt.Errorf("reconcile CardDAV schedule: %w", err))
	}
	return CardDAVAccountResponse{
		Provider: next.Provider, OAuthApp: next.OAuthApp, BaseURL: next.BaseURL, Username: next.Username, Enabled: next.Enabled,
		Schedule: next.Schedule, Books: len(books),
	}, nil
}

func (c *CardDAVController) passwordForRequest(ctx context.Context, req CardDAVAccountRequest) (string, error) {
	if req.Password != "" {
		return req.Password, nil
	}
	credential, err := c.reusableCredential(ctx, req.BaseURL, req.Username)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", fmt.Errorf("%w: CardDAV password is required for a new connection", errCardDAVValidation)
		}
		if errors.Is(err, carddav.ErrCredentialNotBound) {
			return "", fmt.Errorf("%w: CardDAV password is required because the saved connection identity does not match", errCardDAVValidation)
		}
		return "", errors.Join(errCardDAVStorage, err)
	}
	if credential.Google {
		return "", fmt.Errorf("%w: select Google Contacts to reuse Google authorization", errCardDAVValidation)
	}
	if credential.Microsoft {
		return "", fmt.Errorf("%w: select Microsoft contacts to reuse Microsoft authorization", errCardDAVValidation)
	}
	return credential.Password, nil
}

func (c *CardDAVController) reusableCredential(
	ctx context.Context, baseURL, username string,
) (carddav.Credential, error) {
	if c == nil {
		return carddav.Credential{}, carddav.ErrCredentialNotBound
	}
	configured := c.cardDAVConfigSnapshot()
	if c.cfg == nil || c.store == nil || configured.BaseURL != baseURL || configured.Username != username {
		return carddav.Credential{}, carddav.ErrCredentialNotBound
	}
	loadCredential := c.loadCredential
	if loadCredential == nil {
		loadCredential = carddav.LoadCredential
	}
	tokenDir, err := c.bindingTokenDir()
	if err != nil {
		return carddav.Credential{}, err
	}
	credential, err := loadCredential(tokenDir)
	if err != nil {
		return carddav.Credential{}, err
	}
	account, err := c.repo().GetAccountByName(ctx, c.connection())
	if err != nil {
		return carddav.Credential{}, err
	}
	if account == nil || credential.BaseURL != baseURL || credential.Username != username ||
		account.BaseURL != baseURL || account.Username != username ||
		credential.ConnectionGeneration != account.ConnectionGeneration || !cardDAVCredentialMatchesConfig(credential, configured) {
		return carddav.Credential{}, carddav.ErrCredentialNotBound
	}
	return credential, nil
}

func (c *CardDAVController) passwordConfigured(ctx context.Context, baseURL, username string) bool {
	credential, err := c.reusableCredential(ctx, baseURL, username)
	return err == nil && credential.Password != ""
}

func validateCardDAVAccountRequest(req CardDAVAccountRequest) error {
	if !config.ValidCardDAVProvider(req.Provider) {
		return fmt.Errorf("%w: unknown CardDAV provider", errCardDAVValidation)
	}
	if req.Provider == cardDAVProviderGoogle && req.Password != "" {
		return fmt.Errorf("%w: Google Contacts uses OAuth, not a password", errCardDAVValidation)
	}
	if req.Provider == cardDAVProviderMicrosoft && req.Password != "" {
		return fmt.Errorf("%w: Microsoft contacts use OAuth, not a password", errCardDAVValidation)
	}
	if req.Provider != cardDAVProviderGoogle && req.OAuthApp != "" {
		return fmt.Errorf("%w: OAuth app requires Google Contacts", errCardDAVValidation)
	}
	if strings.TrimSpace(req.BaseURL) == "" || strings.TrimSpace(req.Username) == "" {
		return fmt.Errorf("%w: CardDAV base URL and username are required", errCardDAVValidation)
	}
	if req.Enabled == nil {
		return fmt.Errorf("%w: CardDAV enabled is required", errCardDAVValidation)
	}
	origin, err := url.Parse(strings.TrimSpace(req.BaseURL))
	if err != nil || origin.User != nil || origin.Host == "" || (origin.Scheme != "http" && origin.Scheme != "https") {
		return fmt.Errorf("%w: CardDAV base URL must be an absolute HTTP(S) URL", errCardDAVValidation)
	}
	if req.Schedule != "" {
		if err := scheduler.ValidateCronExpr(req.Schedule); err != nil {
			return errors.Join(errCardDAVValidation, fmt.Errorf("invalid CardDAV schedule: %w", err))
		}
	}
	return nil
}

type CardDAVAccountRequest struct {
	Connection string `json:"connection,omitempty"`
	Provider   string `json:"provider,omitempty" enum:",google,microsoft"`
	OAuthApp   string `json:"oauth_app,omitempty"`
	BaseURL    string `json:"base_url"`
	Username   string `json:"username"`
	Password   string `json:"password,omitempty" writeOnly:"true"`
	Schedule   string `json:"schedule,omitempty"`
	Enabled    *bool  `json:"enabled" nullable:"false"`
}
type CardDAVAccountResponse struct {
	Provider string `json:"provider,omitempty"`
	OAuthApp string `json:"oauth_app,omitempty"`
	BaseURL  string `json:"base_url"`
	Username string `json:"username"`
	Schedule string `json:"schedule,omitempty"`
	Enabled  bool   `json:"enabled"`
	Books    int    `json:"books"`
}
type CardDAVBookResponse struct {
	AccountID          int64  `json:"account_id,omitzero"`
	Connection         string `json:"connection,omitempty"`
	ID                 int64  `json:"id"`
	Name               string `json:"name"`
	URL                string `json:"url"`
	WriteTarget        bool   `json:"write_target"`
	Subscribed         bool   `json:"subscribed"`
	LookupSource       bool   `json:"lookup_source"`
	ChatHandles        bool   `json:"chat_handles,omitzero"`
	NeedsFullReconcile bool   `json:"needs_full_reconcile"`
	PublishPolicy      string `json:"publish_policy" enum:"manual,all"`
}
type CardDAVBooksResponse struct {
	Books []CardDAVBookResponse `json:"books"`
}
type CardDAVBookRolesRequest struct {
	PublishPolicy *string `json:"publish_policy,omitempty" nullable:"false" enum:"manual,all" doc:"all publishes every eligible saved person on each sync and requires write_target; manual publishes only people you choose. Omit to keep the current write target’s policy. A book that stops being the write target returns to manual."`
	ChatHandles   *bool   `json:"chat_handles,omitzero" nullable:"false" doc:"Include linked public chat handles on the write target. Omit to keep the setting while this book remains the target. Other books always store false."`
	WriteTarget   *bool   `json:"write_target" nullable:"false"`
	Subscribed    *bool   `json:"subscribed" nullable:"false"`
	LookupSource  *bool   `json:"lookup_source" nullable:"false"`
	// Expected refuses the change with carddav_roles_changed unless the
	// book's roles and the write target still match what the caller read.
	Expected *CardDAVBookRolesExpectation `json:"expected,omitempty" nullable:"false"`
}
type CardDAVBookRolesExpectation struct {
	Subscribed        *bool  `json:"subscribed" nullable:"false"`
	LookupSource      *bool  `json:"lookup_source" nullable:"false"`
	WriteTargetBookID *int64 `json:"write_target_book_id" nullable:"false" minimum:"0" doc:"Current write-target book ID, or 0 when there is none"`
}
type CardDAVPublicationResponse struct {
	PersonID         int64                               `json:"person_id" minimum:"1"`
	State            carddav.PublicationState            `json:"state" enum:"unpublished,published,pending,conflict"`
	Desired          bool                                `json:"desired"`
	PendingOperation carddavrecord.MutationOperation     `json:"pending_operation,omitempty" enum:"create,update,delete"`
	AddressBook      *CardDAVAddressBookIdentityResponse `json:"address_book,omitzero" nullable:"false"`
	ConflictID       *int64                              `json:"conflict_id,omitzero" nullable:"false" minimum:"1"`
	// InferenceReviewRequired reports that inferred profile facts changed since
	// the last approved export, so publishing needs a reviewed approval token.
	InferenceReviewRequired bool `json:"inference_review_required,omitzero"`
	// UnsavedCardDetails lists non-empty details on the synced card that
	// msgvault does not store in the person profile and would lose on unpublish.
	UnsavedCardDetails []string `json:"unsaved_card_details,omitempty" nullable:"false"`
	// UnsavedCardDetailsETag identifies the exact synced card version that
	// UnsavedCardDetails came from; send it as expected_card_etag with
	// discard_unsaved_details=true when confirming unpublish.
	UnsavedCardDetailsETag string `json:"unsaved_card_details_etag,omitempty"`
}
type CardDAVAddressBookIdentityResponse struct {
	ID   int64  `json:"id" minimum:"1"`
	Name string `json:"name"`
}
type CardDAVPublicationPreviewResponse struct {
	PersonID       int64                              `json:"person_id" minimum:"1"`
	AddressBook    CardDAVAddressBookIdentityResponse `json:"address_book"`
	Kind           carddav.PublicationReviewKind      `json:"kind" enum:"current,pending,conflict"`
	VCard          string                             `json:"vcard"`
	ApprovalToken  string                             `json:"approval_token"`
	ReviewRequired bool                               `json:"review_required"`
	ConflictID     *int64                             `json:"conflict_id,omitzero" nullable:"false" minimum:"1"`
}
type CardDAVPublicationApprovalRequest struct {
	ApprovalToken string `json:"approval_token" minLength:"1"`
}
type CardDAVContactSummaryResponse struct {
	State       carddav.ConflictSideState `json:"state" enum:"present,deleted,unavailable"`
	DisplayName string                    `json:"display_name,omitempty"`
	Emails      []string                  `json:"emails"`
	Phones      []string                  `json:"phones"`
	Truncated   bool                      `json:"truncated,omitzero"`
}
type CardDAVConflictResponse struct {
	ID                 int64                              `json:"id" minimum:"1"`
	AddressBook        CardDAVAddressBookIdentityResponse `json:"address_book"`
	Status             carddavrecord.ConflictStatus       `json:"status" enum:"unresolved,resolved"`
	LocalState         carddav.ConflictSideState          `json:"local_state" enum:"present,deleted,unavailable"`
	RemoteState        carddav.ConflictSideState          `json:"remote_state" enum:"present,deleted,unavailable"`
	AllowedResolutions []carddav.ResolutionChoice         `json:"allowed_resolutions" enum:"keep_local,keep_remote"`
	UpdatedAt          time.Time                          `json:"updated_at"`
}
type CardDAVConflictDetailResponse struct {
	ID                 int64                              `json:"id" minimum:"1"`
	AddressBook        CardDAVAddressBookIdentityResponse `json:"address_book"`
	ReviewRevision     int64                              `json:"review_revision" minimum:"0" doc:"Advances when a sync replaces this conflict's contents; send it as expected_review_revision when resolving"`
	Status             carddavrecord.ConflictStatus       `json:"status" enum:"unresolved,resolved"`
	Resolution         carddavrecord.ConflictResolution   `json:"resolution,omitempty" enum:"keep_local,keep_remote"`
	Base               CardDAVContactSummaryResponse      `json:"base"`
	Local              CardDAVContactSummaryResponse      `json:"local"`
	Remote             CardDAVContactSummaryResponse      `json:"remote"`
	AllowedResolutions []carddav.ResolutionChoice         `json:"allowed_resolutions" enum:"keep_local,keep_remote"`
	// UnsavedCardDetails lists non-empty details on the remote card that
	// msgvault does not preserve and would lose if resolved with keep_local.
	UnsavedCardDetails []string   `json:"unsaved_card_details,omitempty" nullable:"false"`
	CreatedAt          time.Time  `json:"created_at"`
	UpdatedAt          time.Time  `json:"updated_at"`
	ResolvedAt         *time.Time `json:"resolved_at,omitempty"`
}
type CardDAVConflictResolutionResponse struct {
	ID         int64                        `json:"id" minimum:"1"`
	Status     carddavrecord.ConflictStatus `json:"status" enum:"resolved"`
	Resolution carddav.ResolutionChoice     `json:"resolution" enum:"keep_local,keep_remote"`
}
type CardDAVConflictsResponse struct {
	Conflicts []CardDAVConflictResponse `json:"conflicts"`
}
type CardDAVResolveRequest struct {
	Choice carddav.ResolutionChoice `json:"choice" enum:"keep_local,keep_remote"`
	// ExpectedReviewRevision refuses with carddav_conflict_stale unless the
	// conflict still has the contents the caller read.
	ExpectedReviewRevision *int64 `json:"expected_review_revision,omitempty" nullable:"false" minimum:"0"`
	// DiscardUnsavedDetails confirms deleting unsaved remote card details when
	// resolving with keep_local (also requires expected_review_revision).
	DiscardUnsavedDetails bool `json:"discard_unsaved_details,omitzero"`
}
type CardDAVSyncRequest struct {
	Connection string `json:"connection,omitempty"`
	Full       bool   `json:"full,omitzero"`
}

type CardDAVRunResponse struct {
	AccountID        int64      `json:"account_id"`
	Connection       string     `json:"connection,omitempty"`
	ID               int64      `json:"id"`
	Trigger          string     `json:"trigger" enum:"manual,scheduled"`
	Full             bool       `json:"full"`
	State            string     `json:"state" enum:"running,succeeded,failed,cancelled,partial"`
	StartedAt        time.Time  `json:"started_at"`
	FinishedAt       *time.Time `json:"finished_at,omitempty"`
	Books            int64      `json:"books"`
	Created          int64      `json:"created"`
	Updated          int64      `json:"updated"`
	Removed          int64      `json:"removed"`
	BindingConflicts *int64     `json:"binding_conflicts,omitempty" doc:"CardDAV binding conflicts archive-wide at this run."`
	ErrorCode        string     `json:"error_code,omitempty" enum:"cancelled,retry_after,authentication_failed,google_authorization_required,microsoft_authorization_required,microsoft_contact_too_large,upstream_failed,safety_limit,sync_failed,unsafe_error_redacted,daemon_restarted"`
	ErrorMessage     string     `json:"error_message,omitempty"`
}

type CardDAVStatusAccount struct {
	BaseURL  string `json:"base_url"`
	Username string `json:"username"`
}

type CardDAVStatusResponse struct {
	Configured           bool                  `json:"configured"`
	Available            bool                  `json:"available"`
	CredentialConfigured bool                  `json:"credential_configured"`
	Enabled              bool                  `json:"enabled"`
	Scheduled            bool                  `json:"scheduled"`
	Schedule             string                `json:"schedule"`
	SchedulerRunning     bool                  `json:"scheduler_running"`
	QueuedAt             *time.Time            `json:"queued_at,omitempty"`
	NextScheduledAt      *time.Time            `json:"next_scheduled_at,omitempty"`
	RepairReason         string                `json:"repair_reason,omitempty" enum:"account_missing,credential_missing,credential_mismatch,credential_unavailable,google_authorization_required,microsoft_authorization_required,runtime_unavailable"`
	Account              *CardDAVStatusAccount `json:"account,omitzero" nullable:"false"`
	Active               *CardDAVRunResponse   `json:"active,omitzero" nullable:"false"`
	Latest               *CardDAVRunResponse   `json:"latest,omitzero" nullable:"false"`
	LatestSuccessful     *CardDAVRunResponse   `json:"latest_successful,omitzero" nullable:"false"`
}

type CardDAVRunsResponse struct {
	Runs         []CardDAVRunResponse `json:"runs"`
	NextBeforeID *int64               `json:"next_before_id,omitzero" nullable:"false"`
}

func cardDAVRunResponse(run *carddavrepo.SyncRun) *CardDAVRunResponse {
	if run == nil {
		return nil
	}
	errorCode, errorMessage := cardDAVRunPublicFailure(run.ErrorCode)
	return &CardDAVRunResponse{
		ID: run.ID, AccountID: run.AccountID, Trigger: string(run.Trigger), Full: run.Full, State: string(run.State),
		StartedAt: run.StartedAt, FinishedAt: run.FinishedAt,
		Books: run.Books, Created: run.Created, Updated: run.Updated, Removed: run.Removed,
		BindingConflicts: run.BindingConflicts,
		ErrorCode:        errorCode, ErrorMessage: errorMessage,
	}
}

func cardDAVRunPublicFailure(code string) (string, string) {
	switch code {
	case "":
		return "", ""
	case "cancelled":
		return code, "CardDAV sync was cancelled."
	case "retry_after":
		return code, "CardDAV sync is temporarily paused."
	case "authentication_failed":
		return code, "CardDAV authentication failed."
	case "google_authorization_required":
		return code, "Google Contacts authorization is required. Check the selected OAuth app's client settings. Connect Google in CardDAV account settings."
	case "microsoft_authorization_required":
		return code, "Microsoft Contacts authorization is required. Sign in with Microsoft in CardDAV account settings, then test the connection."
	case "microsoft_contact_too_large":
		return code, operations.FixedPublicError(operations.PublicErrorMicrosoftContactTooLarge).Message
	case "upstream_failed":
		return code, "CardDAV server request failed."
	case "safety_limit":
		return code, "CardDAV sync exceeded its safety limits."
	case "sync_failed":
		return code, "CardDAV sync failed."
	case "unsafe_error_redacted":
		return code, "CardDAV sync failed; sensitive details were removed."
	case "daemon_restarted":
		return code, "CardDAV sync stopped because the daemon restarted."
	default:
		return "sync_failed", "CardDAV sync failed."
	}
}

func (c *CardDAVController) scopedStatus(ctx context.Context) (CardDAVStatusResponse, error) {
	if c == nil || c.store == nil || c.cfg == nil {
		return CardDAVStatusResponse{}, errCardDAVUnavailable
	}
	c.configLock().RLock()
	cfg := c.configFrom(c.cfg)
	service := c.service
	loadCredential := c.loadCredential
	c.configLock().RUnlock()
	status := CardDAVStatusResponse{Schedule: cfg.Schedule}
	status.Enabled = cfg.Enabled
	status.Available = service != nil
	status.Configured = strings.TrimSpace(cfg.BaseURL) != "" && strings.TrimSpace(cfg.Username) != ""
	if status.Configured {
		status.Account = &CardDAVStatusAccount{BaseURL: cardDAVStatusBaseURL(cfg.BaseURL), Username: cfg.Username}
	}
	accountID, err := c.storedAccountID(ctx)
	if err != nil {
		return CardDAVStatusResponse{}, errors.Join(errCardDAVStorage, err)
	}
	var runs carddavrepo.SyncStatus
	if accountID > 0 {
		runs, err = c.repo().SyncStatus(ctx, accountID)
	}
	if err != nil {
		return CardDAVStatusResponse{}, errors.Join(errCardDAVStorage, err)
	}
	status.Active = cardDAVRunResponse(runs.Active)
	status.Latest = cardDAVRunResponse(runs.Latest)
	status.LatestSuccessful = cardDAVRunResponse(runs.LatestSuccessful)
	if err := c.attributeStatusRuns(ctx, &status); err != nil {
		return status, err
	}
	if !status.Configured {
		return status, nil
	}
	account, err := c.repo().GetAccountByName(ctx, c.connection())
	if err != nil {
		return CardDAVStatusResponse{}, errors.Join(errCardDAVStorage, err)
	}
	if account == nil {
		status.RepairReason = "account_missing"
		return status, nil
	}
	if loadCredential == nil {
		loadCredential = carddav.LoadCredential
	}
	tokenDir, err := c.bindingTokenDir()
	if err != nil {
		return status, err
	}
	credential, err := loadCredential(tokenDir)
	if errors.Is(err, os.ErrNotExist) || errors.Is(err, carddav.ErrCredentialNotBound) {
		status.RepairReason = "credential_missing"
		return status, nil
	}
	if err != nil {
		status.RepairReason = "credential_unavailable"
		return status, nil //nolint:nilerr // Status reports the recoverable credential condition.
	}
	status.CredentialConfigured = credential.BaseURL == cfg.BaseURL && credential.Username == cfg.Username &&
		credential.BaseURL == account.BaseURL && credential.Username == account.Username &&
		credential.ConnectionGeneration == account.ConnectionGeneration && cardDAVCredentialMatchesConfig(credential, cfg)
	if !status.CredentialConfigured {
		status.RepairReason = "credential_mismatch"
		return status, nil
	}
	if credential.Google {
		if err := c.googleCredentialUsable(ctx, credential); err != nil {
			status.CredentialConfigured = false
			status.RepairReason = "credential_unavailable"
			if errors.Is(err, carddav.ErrGoogleAuthorizationRequired) {
				status.RepairReason = "google_authorization_required"
			}
			return status, nil
		}
	}
	if credential.Microsoft {
		if _, err := c.microsoftContactsManager(credential.Username); err != nil {
			status.CredentialConfigured = false
			status.RepairReason = "microsoft_authorization_required"
			return status, nil //nolint:nilerr // Status reports missing Microsoft authorization without contacting Microsoft.
		}
	}
	if !status.Available {
		status.RepairReason = "runtime_unavailable"
	}
	return status, nil
}

func cardDAVStatusBaseURL(raw string) string {
	parsed, err := url.Parse(strings.TrimSpace(raw))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return ""
	}
	parsed.User = nil
	parsed.RawQuery = ""
	parsed.ForceQuery = false
	parsed.Fragment = ""
	parsed.RawFragment = ""
	return parsed.String()
}

func (c *CardDAVController) Runs(ctx context.Context, limit int, beforeID *int64, name string) (CardDAVRunsResponse, error) {
	if c == nil || c.store == nil {
		return CardDAVRunsResponse{}, errCardDAVUnavailable
	}
	accountID := carddavrecord.AllAccounts
	if name != "" {
		if err := config.ValidateCardDAVConnectionName(name); err != nil {
			return CardDAVRunsResponse{}, errCardDAVValidation
		}
		if name == config.DefaultCardDAVConnection {
			accountID = carddavrecord.DefaultAccountID
		} else {
			// Accept configured connections before discovery and saved accounts
			// after configuration removal; reject unknown connection names.
			account, err := c.repo().GetAccountByName(ctx, name)
			if err != nil {
				return CardDAVRunsResponse{}, errors.Join(errCardDAVStorage, err)
			}
			if account == nil {
				if c.hasConfiguredConnection(name) {
					return CardDAVRunsResponse{Runs: []CardDAVRunResponse{}}, nil
				}
				return CardDAVRunsResponse{}, errCardDAVValidation
			}
			accountID = account.ID
		}
	}
	runs, err := c.repo().ListSyncRuns(ctx, limit, beforeID, accountID)
	if err != nil {
		return CardDAVRunsResponse{}, errors.Join(errCardDAVStorage, err)
	}
	accountNames, err := c.accountNames(ctx)
	if err != nil {
		return CardDAVRunsResponse{}, err
	}
	result := CardDAVRunsResponse{Runs: make([]CardDAVRunResponse, 0, len(runs))}
	for i := range runs {
		run := cardDAVRunResponse(&runs[i])
		run.Connection = accountNames[run.AccountID]
		result.Runs = append(result.Runs, *run)
	}
	if len(runs) == limit && len(runs) > 0 {
		next := runs[len(runs)-1].ID
		result.NextBeforeID = &next
	}
	return result, nil
}

func registerCardDAVRoutes(api huma.API) {
	registerCardDAVParticipantBindingRoutes(api)
	registerMicrosoftCardDAVAuthorization(api)
	authorize := rawAPIV1Operation("beginGoogleCardDAVAuthorization", http.MethodPost, "/carddav/google/authorize", "Start Google Contacts authorization in a browser")
	authorize.Description = "Start sign-in from the msgvault Web UI. The Origin header must match the redirect_uri origin, and redirect_uri must be the Web UI's root URL. For terminal authorization, use msgvault carddav authorize-google."
	authorize.Parameters = append(authorize.Parameters, &huma.Param{Name: "Origin", In: "header", Required: true,
		Description: "Origin of the msgvault Web UI, matching redirect_uri", Schema: &huma.Schema{Type: huma.TypeString}})
	authorize.RequestBody = apiwire.JSONRequestBodyFor[CardDAVGoogleAuthorizeRequest](api)
	authorize.Responses = apiwire.JSONResponsesFor[CardDAVGoogleAuthorizeResponse](api)
	apiwire.AddErrorResponses(api, authorize.Responses, http.StatusBadRequest, http.StatusServiceUnavailable)
	addCardDAVRetryAfterHeader(authorize.Responses)
	apiwire.RegisterRawRoute(api, authorize, withServer((*Server).handleGoogleCardDAVAuthorize))
	registerAPIV1RawHumaNDJSONRouteWithRequest[CardDAVGoogleSignInRequest, mailSignInEvent](api, "startGoogleCardDAVSignIn", http.MethodPost, "/carddav/google/sign-in", "Sign in to Google Contacts through the daemon's loopback callback", withServer((*Server).handleGoogleCardDAVSignIn))
	registerCardDAVJSONRouteWithRequest[CardDAVGoogleCallbackRequest, StatusMessageResponse](api, "completeGoogleCardDAVAuthorization", http.MethodPost, "/carddav/google/callback", "Complete Google Contacts authorization", withServer((*Server).handleGoogleCardDAVCallback), http.StatusBadRequest, http.StatusServiceUnavailable)
	registerCardDAVJSONRoute[CardDAVConnectionsResponse](api, "listCardDAVConnections", http.MethodGet, "/carddav/connections", "List saved CardDAV connections", withServer((*Server).handleCardDAVConnections), http.StatusInternalServerError, http.StatusServiceUnavailable)
	registerCardDAVJSONRoute[CardDAVStatusResponse](api, "getCardDAVStatus", http.MethodGet, "/carddav/status", "Get CardDAV synchronization status", withServer((*Server).handleCardDAVStatus), http.StatusInternalServerError, http.StatusServiceUnavailable)
	runs := rawAPIV1Operation("listCardDAVRuns", http.MethodGet, "/carddav/runs", "List CardDAV synchronization runs")
	limit := apiwire.QueryIntegerParam("limit", "Maximum runs to return (default 25, max 100)")
	minimum, maximum := float64(1), float64(100)
	limit.Schema.Minimum, limit.Schema.Maximum = &minimum, &maximum
	before := apiwire.QueryIntegerParam("before_id", "Return runs with IDs lower than this cursor")
	before.Schema.Minimum = &minimum
	runs.Parameters = append(runs.Parameters, limit, before, cardDAVConnectionParam())
	runs.Responses = apiwire.JSONResponsesFor[CardDAVRunsResponse](api)
	apiwire.AddErrorResponses(api, runs.Responses, http.StatusBadRequest, http.StatusInternalServerError, http.StatusServiceUnavailable)
	apiwire.RegisterRawRoute(api, runs, withServer((*Server).handleCardDAVRuns))
	registerCardDAVJSONRouteWithRequest[CardDAVAccountRequest, CardDAVAccountResponse](api, "testCardDAVAccount", http.MethodPost, "/carddav/account/test", "Test a CardDAV account", withServer((*Server).handleCardDAVAccountTest), http.StatusBadRequest, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable)
	registerCardDAVJSONRouteWithRequest[CardDAVAccountRequest, CardDAVAccountResponse](api, "saveCardDAVAccount", http.MethodPut, "/carddav/account", "Discover and save a CardDAV account", withServer((*Server).handleCardDAVAccountSave), http.StatusBadRequest, http.StatusConflict, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable)
	registerCardDAVJSONRoute[CardDAVBooksResponse](api, "listCardDAVBooks", http.MethodGet, "/carddav/books", "List CardDAV address books", withServer((*Server).handleCardDAVBooks), http.StatusInternalServerError, http.StatusServiceUnavailable)
	registerCardDAVIDJSONRouteWithRequest[CardDAVBookRolesRequest, CardDAVBookResponse](api, "updateCardDAVBookRoles", http.MethodPatch, "/carddav/books/{id}", "id", "Update CardDAV address book roles", withServer((*Server).handleCardDAVBookRoles), http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusInternalServerError, http.StatusServiceUnavailable)
	registerCardDAVIDJSONRoute[CardDAVPublicationResponse](api, "getCardDAVPublication", http.MethodGet, "/carddav/publications/{person_id}", "person_id", "Get CardDAV publication state", withServer((*Server).handleCardDAVPublication), http.StatusBadRequest, http.StatusNotFound, http.StatusInternalServerError, http.StatusServiceUnavailable)
	registerCardDAVIDJSONRoute[CardDAVPublicationResponse](api, "publishCardDAVPerson", http.MethodPost, "/carddav/publications/{person_id}", "person_id", "Publish a person to CardDAV", withServer((*Server).handleCardDAVPublish), http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusRequestEntityTooLarge, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable)
	registerCardDAVIDJSONRoute[CardDAVPublicationPreviewResponse](api, "previewCardDAVPublication", http.MethodGet, "/carddav/publications/{person_id}/preview", "person_id", "Preview the exact vCard and approval token for a person's publication", withServer((*Server).handleCardDAVPublicationPreview), http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusRequestEntityTooLarge, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable)
	registerCardDAVIDJSONRouteWithRequest[CardDAVPublicationApprovalRequest, CardDAVPublicationResponse](api, "approveCardDAVPublication", http.MethodPost, "/carddav/publications/{person_id}/approve", "person_id", "Approve a publication preview; conflicts require explicit resolution", withServer((*Server).handleCardDAVPublicationApprove), http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusRequestEntityTooLarge, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable)
	registerCardDAVIDJSONRoute[CardDAVPublicationResponse](api, "unpublishCardDAVPerson", http.MethodDelete, "/carddav/publications/{person_id}", "person_id", "Unpublish a person from CardDAV", withServer((*Server).handleCardDAVUnpublish), http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable)
	registerCardDAVJSONRoute[CardDAVConflictsResponse](api, "listCardDAVConflicts", http.MethodGet, "/carddav/conflicts", "List unresolved CardDAV conflicts", withServer((*Server).handleCardDAVConflicts), http.StatusInternalServerError, http.StatusServiceUnavailable)
	registerCardDAVIDJSONRoute[CardDAVConflictDetailResponse](api, "getCardDAVConflict", http.MethodGet, "/carddav/conflicts/{id}", "id", "Inspect a CardDAV conflict", withServer((*Server).handleCardDAVConflict), http.StatusBadRequest, http.StatusNotFound, http.StatusInternalServerError, http.StatusServiceUnavailable)
	registerCardDAVIDJSONRouteWithRequest[CardDAVResolveRequest, CardDAVConflictResolutionResponse](api, "resolveCardDAVConflict", http.MethodPost, "/carddav/conflicts/{id}/resolve", "id", "Resolve a CardDAV conflict", withServer((*Server).handleCardDAVResolve), http.StatusBadRequest, http.StatusNotFound, http.StatusConflict, http.StatusRequestEntityTooLarge, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable)
	registerCardDAVJSONRouteWithRequest[CardDAVSyncRequest, carddav.SyncResult](api, "syncCardDAV", http.MethodPost, "/carddav/sync", "Trigger CardDAV synchronization", withServer((*Server).handleCardDAVSync), http.StatusBadRequest, http.StatusConflict, http.StatusRequestEntityTooLarge, http.StatusInternalServerError, http.StatusBadGateway, http.StatusServiceUnavailable)
}

func (s *Server) handleCardDAVStatus(w http.ResponseWriter, r *http.Request) {
	if s.cardDAV == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "carddav_unavailable", "CardDAV status is unavailable")
		return
	}
	name, present, err := cardDAVQueryConnection(r)
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid connection selector")
		return
	}
	status, err := s.cardDAV.Status(r.Context(), name)
	if err != nil {
		if errors.Is(err, errCardDAVValidation) {
			apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid connection selector")
		} else if errors.Is(err, errCardDAVUnavailable) {
			apiwire.WriteError(w, http.StatusServiceUnavailable, "carddav_unavailable", "CardDAV status is unavailable")
		} else {
			apiwire.WriteError(w, http.StatusInternalServerError, "carddav_storage_failed", "CardDAV status lookup failed")
		}
		return
	}
	statuses := map[string]*CardDAVStatusResponse{}
	if present {
		statuses[CardDAVJobNameForConnection(name)] = &status
	} else {
		statuses[CardDAVJobName] = &status
		for _, connection := range s.cardDAV.connectionNames() {
			statuses[CardDAVJobNameForConnection(connection)] = &status
		}
	}
	s.applyCardDAVSchedules(statuses)
	apiwire.WriteJSON(w, http.StatusOK, status)
}

func (s *Server) applyCardDAVSchedules(statuses map[string]*CardDAVStatusResponse) {
	if s.scheduler == nil || !s.scheduler.IsRunning() {
		return
	}
	for _, job := range s.scheduler.JobStatus() {
		status := statuses[job.Name]
		if status == nil {
			continue
		}
		status.Scheduled = true
		status.SchedulerRunning = status.SchedulerRunning || job.Running
		if job.Queued && !job.QueuedAt.IsZero() && (status.QueuedAt == nil || job.QueuedAt.Before(*status.QueuedAt)) {
			status.QueuedAt = new(job.QueuedAt)
		}
		if !job.NextRun.IsZero() && (status.NextScheduledAt == nil || job.NextRun.Before(*status.NextScheduledAt)) {
			next := job.NextRun
			status.NextScheduledAt = &next
		}
	}
}

func (s *Server) handleCardDAVRuns(w http.ResponseWriter, r *http.Request) {
	if s.cardDAV == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "carddav_unavailable", "CardDAV run history is unavailable")
		return
	}
	limit := 25
	if parsed, present, err := apiwire.QueryInt(r, "limit"); err != nil {
		apiwire.RejectBadParam(w, err)
		return
	} else if present {
		if parsed < 1 || parsed > 100 {
			apiwire.RejectBadParam(w, apiwire.NewParamError("limit", "query parameter \"limit\" must be between 1 and 100"))
			return
		}
		limit = parsed
	}
	var beforeID *int64
	if parsed, present, err := apiwire.QueryInt64(r, "before_id"); err != nil {
		apiwire.RejectBadParam(w, err)
		return
	} else if present {
		if parsed <= 0 {
			apiwire.RejectBadParam(w, apiwire.NewParamError("before_id", "query parameter \"before_id\" must be positive"))
			return
		}
		beforeID = &parsed
	}
	name, _, err := cardDAVQueryConnection(r)
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid connection selector")
		return
	}
	result, err := s.cardDAV.Runs(r.Context(), limit, beforeID, name)
	if err != nil {
		if errors.Is(err, errCardDAVValidation) {
			apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid connection selector")
		} else if errors.Is(err, errCardDAVUnavailable) {
			apiwire.WriteError(w, http.StatusServiceUnavailable, "carddav_unavailable", "CardDAV run history is unavailable")
		} else {
			apiwire.WriteError(w, http.StatusInternalServerError, "carddav_storage_failed", "CardDAV run history lookup failed")
		}
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, result)
}

func registerCardDAVJSONRoute[Resp any](api huma.API, operationID, method, path, summary string, handler http.HandlerFunc, errorStatuses ...int) {
	op := rawAPIV1Operation(operationID, method, path, summary)
	if path == "/carddav/status" || path == "/carddav/books" {
		op.Parameters = append(op.Parameters, cardDAVConnectionParam())
		errorStatuses = append(errorStatuses, http.StatusBadRequest)
	}
	op.Responses = apiwire.JSONResponsesFor[Resp](api)
	apiwire.AddErrorResponses(api, op.Responses, errorStatuses...)
	addCardDAVRetryAfterHeader(op.Responses)
	apiwire.RegisterRawRoute(api, op, handler)
}

func registerCardDAVJSONRouteWithRequest[Req, Resp any](api huma.API, operationID, method, path, summary string, handler http.HandlerFunc, errorStatuses ...int) {
	op := rawAPIV1Operation(operationID, method, path, summary)
	op.RequestBody = apiwire.JSONRequestBodyFor[Req](api)
	op.Responses = apiwire.JSONResponsesFor[Resp](api)
	apiwire.AddErrorResponses(api, op.Responses, errorStatuses...)
	addCardDAVRetryAfterHeader(op.Responses)
	apiwire.RegisterRawRoute(api, op, handler)
}

func cardDAVIDOperation(operationID, method, path, parameter, summary string) huma.Operation {
	op := rawAPIV1Operation(operationID, method, path, summary)
	minimum := float64(1)
	op.Parameters = append(op.Parameters, &huma.Param{Name: parameter, In: apiwire.PathKey, Required: true,
		Schema: &huma.Schema{Type: huma.TypeInteger, Format: apiwire.FormatInt64, Minimum: &minimum}})
	return op
}

func registerCardDAVIDJSONRoute[Resp any](api huma.API, operationID, method, path, parameter, summary string, handler http.HandlerFunc, errorStatuses ...int) {
	op := cardDAVIDOperation(operationID, method, path, parameter, summary)
	if operationID == "unpublishCardDAVPerson" {
		minimum := float64(1)
		op.Parameters = append(op.Parameters,
			&huma.Param{Name: "expected_address_book_id", In: apiwire.QueryParamLocation,
				Description: "Require the current write target and any existing publication to match this book or return carddav_publication_changed. For an unpublished person, record an exclusion from automatic publication.",
				Schema:      &huma.Schema{Type: huma.TypeInteger, Format: apiwire.FormatInt64, Minimum: &minimum}},
			apiwire.QueryBooleanParam("discard_unsaved_details",
				"Confirm deleting synced card details that msgvault does not store in the person profile (required with expected_card_etag when unsaved_card_details is non-empty)."),
			&huma.Param{Name: "expected_card_etag", In: apiwire.QueryParamLocation,
				Description: "Exact card version token from unsaved_card_details_etag (required with discard_unsaved_details=true when unsaved_card_details is non-empty).",
				Schema:      &huma.Schema{Type: huma.TypeString, MinLength: new(1)}},
		)
	}
	op.Responses = apiwire.JSONResponsesFor[Resp](api)
	apiwire.AddErrorResponses(api, op.Responses, errorStatuses...)
	addCardDAVRetryAfterHeader(op.Responses)
	apiwire.RegisterRawRoute(api, op, handler)
}

func registerCardDAVIDJSONRouteWithRequest[Req, Resp any](api huma.API, operationID, method, path, parameter, summary string, handler http.HandlerFunc, errorStatuses ...int) {
	op := cardDAVIDOperation(operationID, method, path, parameter, summary)
	op.RequestBody = apiwire.JSONRequestBodyFor[Req](api)
	op.Responses = apiwire.JSONResponsesFor[Resp](api)
	apiwire.AddErrorResponses(api, op.Responses, errorStatuses...)
	addCardDAVRetryAfterHeader(op.Responses)
	apiwire.RegisterRawRoute(api, op, handler)
}

func addCardDAVRetryAfterHeader(responses map[string]*huma.Response) {
	response := responses[apiwire.HTTPStatusKey(http.StatusServiceUnavailable)]
	if response == nil {
		return
	}
	if response.Headers == nil {
		response.Headers = make(map[string]*huma.Param)
	}
	minimum := float64(0)
	response.Headers["Retry-After"] = &huma.Param{
		Description: "Seconds until CardDAV retry is safe",
		Schema: &huma.Schema{
			Type: huma.TypeInteger, Format: apiwire.FormatInt64, Minimum: &minimum,
		},
	}
}

func decodeCardDAV(w http.ResponseWriter, r *http.Request, dst any) bool {
	dec := jsontext.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20), json.RejectUnknownMembers(true))

	if err := json.UnmarshalDecode(dec, dst); err != nil {
		apiwire.WriteError(w, 400, "bad_request", "Invalid JSON request")
		return false
	}
	if err := json.UnmarshalDecode(dec, &struct{}{}); !errors.Is(err, io.EOF) {
		apiwire.WriteError(w, 400, "bad_request", "Invalid JSON request")
		return false
	}
	return true
}
func (s *Server) cardDAVService(w http.ResponseWriter) CardDAVOperations {
	if s.cardDAV == nil {
		apiwire.WriteError(w, 503, "carddav_unavailable", "CardDAV is not configured")
		return nil
	}
	service := s.cardDAV.globalOperations()
	if service == nil {
		apiwire.WriteError(w, 503, "carddav_unavailable", "CardDAV is not configured")
		return nil
	}
	return service
}
func (s *Server) handleCardDAVAccountTest(w http.ResponseWriter, r *http.Request) {
	if s.cardDAV == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "carddav_unavailable", "CardDAV setup is unavailable")
		return
	}
	var req CardDAVAccountRequest
	if !decodeCardDAV(w, r, &req) {
		return
	}
	result, err := s.cardDAV.Test(r.Context(), req)
	if err != nil {
		s.writeCardDAVAccountError(w, err, "CardDAV discovery failed")
		return
	}
	apiwire.WriteJSON(w, 200, result)
}
func (s *Server) handleCardDAVAccountSave(w http.ResponseWriter, r *http.Request) {
	if s.cardDAV == nil {
		apiwire.WriteError(w, http.StatusServiceUnavailable, "carddav_unavailable", "CardDAV setup is unavailable")
		return
	}
	var req CardDAVAccountRequest
	if !decodeCardDAV(w, r, &req) {
		return
	}
	defer s.refreshCardDAVIdentityChanges(r.Context())()
	result, err := s.cardDAV.Save(r.Context(), req)
	if err != nil {
		s.writeCardDAVAccountError(w, err, "CardDAV discovery or save failed")
		return
	}
	apiwire.WriteJSON(w, 200, result)
}

func (s *Server) writeCardDAVAccountError(
	w http.ResponseWriter, err error, message string,
) {
	var statusErr *carddav.StatusError
	switch {
	case errors.Is(err, config.ErrDuplicateCardDAVAccount):
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "This CardDAV account already belongs to another connection. Use carddav connections or CardDAV settings to find and restore it.")
	case errors.Is(err, carddav.ErrGoogleAuthorizationRequired):
		apiwire.WriteError(w, http.StatusBadGateway, "google_authorization_required", "Check the selected OAuth app's client settings. Connect Google in CardDAV settings, or run msgvault carddav authorize-google with your account email and OAuth app, then try again")
	case errors.Is(err, carddav.ErrMicrosoftAuthorizationRequired):
		apiwire.WriteError(w, http.StatusBadGateway, "microsoft_authorization_required", "Microsoft Contacts authorization is required. Sign in with Microsoft in CardDAV account settings, then test the connection.")
	case errors.Is(err, errCardDAVValidation):
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", message)
	case errors.Is(err, carddavrecord.ErrCredentialChangePending),
		errors.Is(err, carddavrecord.ErrIdentityChangeOwned),
		errors.Is(err, config.ErrConfigConflict):
		apiwire.WriteError(w, http.StatusConflict, "conflict", message)
	case errors.As(err, &statusErr) &&
		(statusErr.StatusCode == http.StatusTooManyRequests || statusErr.RetryAfter > 0):
		setCardDAVRetryAfterHeader(w, statusErr.RetryAfter)
		apiwire.WriteError(w, http.StatusServiceUnavailable, "carddav_retry_after", message)
	case errors.Is(err, errCardDAVUpstream):
		if diagnostic, ok := errors.AsType[*carddav.DiscoveryOriginError](err); ok {
			message = diagnostic.Error()
		}
		apiwire.WriteError(w, http.StatusBadGateway, "carddav_upstream_failed", message)
	default:
		apiwire.WriteError(w, http.StatusInternalServerError, "carddav_storage_failed", message)
	}
}

func (s *Server) writeCardDAVOperationError(
	w http.ResponseWriter, err error, message string,
) {
	var statusErr *carddav.StatusError
	var networkErr net.Error
	switch {
	case errors.Is(err, carddav.ErrICloudReconnectRequired):
		apiwire.WriteError(w, http.StatusConflict, "carddav_icloud_reconnect_required", carddav.ErrICloudReconnectRequired.Error())
	case errors.Is(err, carddav.ErrGoogleAuthorizationRequired):
		apiwire.WriteError(w, http.StatusBadGateway, "google_authorization_required", "Check the selected OAuth app's client settings. Connect Google in CardDAV settings, or run msgvault carddav authorize-google with your account email and OAuth app, then try again")
	case errors.Is(err, carddav.ErrMicrosoftAuthorizationRequired):
		apiwire.WriteError(w, http.StatusBadGateway, "microsoft_authorization_required", "Microsoft Contacts authorization is required. Sign in with Microsoft in CardDAV account settings, then test the connection.")
	case errors.Is(err, carddav.ErrConnectionUnavailable):
		apiwire.WriteError(w, http.StatusServiceUnavailable, "carddav_unavailable", "CardDAV connection is unavailable")
	case errors.Is(err, errCardDAVValidation):
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid connection selector")
	case errors.Is(err, carddav.ErrInvalidResolutionChoice):
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", message)
	case errors.Is(err, carddav.ErrCardDAVPreviewTooLarge):
		apiwire.WriteError(w, http.StatusRequestEntityTooLarge, "carddav_preview_too_large", "CardDAV publication preview exceeds the 32 MiB limit")
	case errors.Is(err, carddav.ErrMicrosoftContactTooLarge):
		message := operations.FixedPublicError(operations.PublicErrorMicrosoftContactTooLarge).Message
		if tooLarge, ok := errors.AsType[*carddav.ContactTooLargeError](err); ok {
			message = operations.MicrosoftContactTooLargeMessage(tooLarge.PersonID)
		}
		apiwire.WriteError(w, http.StatusRequestEntityTooLarge, "microsoft_contact_too_large", message)
	case errors.Is(err, store.ErrCardDAVAddressBookNotFound),
		errors.Is(err, carddavrecord.ErrPublicationNotFound),
		errors.Is(err, carddavrecord.ErrConflictNotFound),
		errors.Is(err, store.ErrPersonNotFound):
		apiwire.WriteError(w, http.StatusNotFound, "not_found", message)
	case errors.Is(err, carddavrecord.ErrRemoteProtected):
		apiwire.WriteError(w, http.StatusConflict, "carddav_remote_protected", "The remote card would overwrite a value added in msgvault or another address book. Keep local, or restore that value in the address book and sync again.")
	case errors.Is(err, carddavrecord.ErrRemoteInvalid):
		apiwire.WriteError(w, http.StatusConflict, "carddav_remote_invalid", "The remote card has values that cannot be published, such as an invalid preference or location. Fix them in the address book and sync again, or keep local.")
	case errors.Is(err, carddavrecord.ErrConflictStale):
		apiwire.WriteError(w, http.StatusConflict, "carddav_conflict_stale", "CardDAV conflict changed; refresh before trying again")
	case errors.Is(err, carddav.ErrCardDAVConflictPending):
		apiwire.WriteError(w, http.StatusConflict, "carddav_conflict_pending", "Resolve the existing CardDAV conflict before trying again")
	case errors.Is(err, carddavrecord.ErrResourceAmbiguous):
		apiwire.WriteError(w, http.StatusConflict, "carddav_resource_ambiguous", "This person has more than one card in this address book. Split the merge that added the extra one (History, or msgvault person split). If there isn't one, delete the extra card and sync.")
	case errors.Is(err, carddavrecord.ErrPublicationPending):
		apiwire.WriteError(w, http.StatusConflict, "carddav_publication_pending", "CardDAV publication is pending; refresh before trying again")
	case errors.Is(err, store.ErrCardDAVInferenceReviewRequired):
		apiwire.WriteError(w, http.StatusConflict, "carddav_inference_review_required", "Inferred profile changes need review; preview the publication and approve it with the returned token")
	case errors.Is(err, carddav.ErrCardDAVUnsavedCardDetails):
		detailMsg := "This action deletes card details that msgvault does not keep in this profile. Export or copy them from your address book first, or retry with discard_unsaved_details=true and the current card version."
		if unsaved, ok := errors.AsType[*carddav.UnsavedCardDetailsError](err); ok && len(unsaved.Details) > 0 {
			detailMsg = fmt.Sprintf(
				"Unpublishing deletes card details that msgvault does not keep in this profile: %s. Export or copy them from your address book first, or read unsaved_card_details_etag and retry with discard_unsaved_details=true and expected_card_etag.",
				strings.Join(unsaved.Details, ", "),
			)
		}
		apiwire.WriteError(w, http.StatusConflict, "carddav_unsaved_card_details", detailMsg)
	case errors.Is(err, carddavrecord.ErrPublicationChanged):
		apiwire.WriteError(w, http.StatusConflict, "carddav_publication_changed", "CardDAV publication changed; read it again before retrying")
	case errors.Is(err, store.ErrCardDAVPublishPolicyNeedsWriteTarget), errors.Is(err, store.ErrCardDAVInvalidPublishPolicy):
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
	case errors.Is(err, store.ErrCardDAVRolesChanged):
		apiwire.WriteError(w, http.StatusConflict, "carddav_roles_changed", "CardDAV address book roles changed; read the books again before retrying")
	case errors.Is(err, store.ErrCardDAVReviewStale):
		apiwire.WriteError(w, http.StatusConflict, "carddav_review_stale", "CardDAV publication review is stale; preview again before approving")
	case errors.Is(err, store.ErrCardDAVChatHandlesTarget):
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "chat_handles requires write_target and subscribed")
	case errors.Is(err, carddavrecord.ErrStalePlan),
		errors.Is(err, carddavrepo.ErrSyncActive),
		errors.Is(err, store.ErrCardDAVWriteTargetSubscribed),
		errors.Is(err, store.ErrCardDAVReadOnlyAddressBook),
		errors.Is(err, store.ErrCardDAVRoleChangePending),
		errors.Is(err, carddavrecord.ErrPublicationMismatch),
		errors.Is(err, carddavrecord.ErrNoWriteTarget):
		apiwire.WriteError(w, http.StatusConflict, "conflict", message)
	case errors.Is(err, carddavrecord.ErrRetryAfter):
		var delay time.Duration
		if errors.As(err, &statusErr) {
			delay = statusErr.RetryAfter
		} else {
			if gate, ok := errors.AsType[*carddavrecord.RetryAfterError](err); ok {
				delay = max(time.Nanosecond, time.Until(gate.Until))
			}
		}
		setCardDAVRetryAfterHeader(w, delay)
		apiwire.WriteError(w, http.StatusServiceUnavailable, "carddav_retry_after", message)
	case errors.As(err, &statusErr) &&
		(statusErr.StatusCode == http.StatusTooManyRequests || statusErr.RetryAfter > 0):
		setCardDAVRetryAfterHeader(w, statusErr.RetryAfter)
		apiwire.WriteError(w, http.StatusServiceUnavailable, "carddav_retry_after", message)
	case errors.As(err, &statusErr), errors.As(err, &networkErr):
		apiwire.WriteError(w, http.StatusBadGateway, "carddav_upstream_failed", message)
	default:
		apiwire.WriteError(w, http.StatusInternalServerError, "carddav_storage_failed", message)
	}
}

func setCardDAVRetryAfterHeader(w http.ResponseWriter, delay time.Duration) {
	seconds := max(int64(1), int64((delay+time.Second-1)/time.Second))
	w.Header().Set("Retry-After", strconv.FormatInt(seconds, 10))
}

func bookResponse(b carddavrecord.AddressBook) CardDAVBookResponse {
	return CardDAVBookResponse{ID: b.ID, AccountID: b.AccountID, Name: b.DisplayName, URL: b.CanonicalURL, WriteTarget: b.IsWriteTarget, Subscribed: b.IsSubscribed, LookupSource: b.IsLookupSource, NeedsFullReconcile: b.NeedsFullReconcile, ChatHandles: b.IsChatHandles, PublishPolicy: b.PublishPolicy}
}
func (s *Server) handleCardDAVBooks(w http.ResponseWriter, r *http.Request) {
	if s.cardDAV == nil {
		apiwire.WriteError(w, 503, "carddav_unavailable", "CardDAV settings are unavailable")
		return
	}
	name, present, err := cardDAVQueryConnection(r)
	if err != nil {
		apiwire.WriteError(w, 400, "bad_request", "Invalid connection selector")
		return
	}
	var books []carddavrecord.AddressBook
	if s.cardDAV.store != nil {
		if present {
			// Accept configured connections before discovery and saved accounts
			// after configuration removal; reject unknown connection names.
			account, lookupErr := s.cardDAV.repo().GetAccountByName(r.Context(), name)
			if lookupErr != nil {
				err = lookupErr
			} else if account == nil {
				if name == config.DefaultCardDAVConnection {
					books, err = s.cardDAV.repo().ListAddressBooks(r.Context(), carddavrecord.DefaultAccountID)
				} else if s.cardDAV.hasConfiguredConnection(name) {
					books = []carddavrecord.AddressBook{}
				} else {
					apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "Invalid connection selector")
					return
				}
			} else {
				books, err = s.cardDAV.repo().ListAddressBooks(r.Context(), account.ID)
			}
		} else {
			books, err = s.cardDAV.repo().ListAddressBooks(r.Context(), carddavrecord.AllAccounts)
		}
	} else {
		service := s.cardDAVService(w)
		if service == nil {
			return
		}
		books, err = service.ListBooks(r.Context())
	}
	if err != nil {
		apiwire.WriteError(w, 500, "carddav_failed", "CardDAV book lookup failed")
		return
	}
	out := CardDAVBooksResponse{Books: make([]CardDAVBookResponse, 0, len(books))}
	var names map[int64]string
	if s.cardDAV.store != nil {
		names, err = s.cardDAV.accountNames(r.Context())
		if err != nil {
			apiwire.WriteError(w, 500, "carddav_failed", "CardDAV book lookup failed")
			return
		}
	}
	for _, book := range books {
		response := bookResponse(book)
		response.Connection = names[book.AccountID]
		out.Books = append(out.Books, response)
	}
	apiwire.WriteJSON(w, 200, out)
}

func cardDAVPositivePathID(r *http.Request, name string) (int64, error) {
	id, err := strconv.ParseInt(r.PathValue(name), 10, 64)
	if err != nil || id <= 0 {
		return 0, errors.New("ID must be positive")
	}
	return id, nil
}

var (
	cardDAVUpgradePausedMuxOnce sync.Once
	cardDAVUpgradePausedMux     *http.ServeMux
)

func isCardDAVUpgradePausedRequest(r *http.Request) bool {
	if r == nil {
		return false
	}
	cardDAVUpgradePausedMuxOnce.Do(func() {
		cardDAVUpgradePausedMux = http.NewServeMux()
		noop := func(http.ResponseWriter, *http.Request) {}
		cardDAVUpgradePausedMux.HandleFunc("PATCH /api/v1/carddav/books/{id}", noop)
		cardDAVUpgradePausedMux.HandleFunc("POST /api/v1/carddav/publications/{person_id}", noop)
		cardDAVUpgradePausedMux.HandleFunc("DELETE /api/v1/carddav/publications/{person_id}", noop)
		cardDAVUpgradePausedMux.HandleFunc("GET /api/v1/carddav/publications/{person_id}/preview", noop)
		cardDAVUpgradePausedMux.HandleFunc("POST /api/v1/carddav/publications/{person_id}/approve", noop)
		cardDAVUpgradePausedMux.HandleFunc("POST /api/v1/carddav/conflicts/{id}/resolve", noop)
		cardDAVUpgradePausedMux.HandleFunc("POST /api/v1/carddav/sync", noop)
	})
	_, pattern := cardDAVUpgradePausedMux.Handler(r)
	return pattern != ""
}

// cardDAVUpgradePauseMiddleware rejects authorized CardDAV export and sync
// requests with carddav_paused_for_upgrade before operationGateMiddleware waits
// on the archive-upgrade gate hold, while keeping authentication, CSRF, and
// post-upgrade serialization intact.
func (s *Server) cardDAVUpgradePauseMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if s.requestGateEligible(r) && isCardDAVUpgradePausedRequest(r) && s.rejectCardDAVDuringArchiveUpgrade(w) {
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (s *Server) rejectCardDAVDuringArchiveUpgrade(w http.ResponseWriter) bool {
	if !s.archiveUpgradePending() {
		return false
	}
	apiwire.WriteError(w, http.StatusServiceUnavailable, "carddav_paused_for_upgrade", "CardDAV changes are paused until the archive upgrade finishes. Try again after it finishes; if this continues, check the daemon log.")
	return true
}

func cardDAVRoleErrorMessage(err error) string {
	if refusal, ok := errors.AsType[*store.CardDAVRoleError](err); ok {
		return refusal.Error()
	}
	if errors.Is(err, store.ErrCardDAVAddressBookNotFound) {
		return store.ErrCardDAVAddressBookNotFound.Error()
	}
	if errors.Is(err, store.ErrCardDAVWriteTargetSubscribed) {
		return store.ErrCardDAVWriteTargetSubscribed.Error()
	}
	return "CardDAV role update failed"
}

func (s *Server) handleCardDAVBookRoles(w http.ResponseWriter, r *http.Request) {
	svc := s.cardDAVService(w)
	if svc == nil {
		return
	}
	id, err := cardDAVPositivePathID(r, "id")
	if err != nil {
		apiwire.WriteError(w, 400, "bad_request", err.Error())
		return
	}
	var req CardDAVBookRolesRequest
	fields, ok := apiwire.DecodeEntityRequestFields(w, r, &req, "CardDAV book roles")
	if !ok {
		return
	}
	if apiwire.IsJSONNull(fields["chat_handles"]) {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "chat_handles must be a boolean")
		return
	}
	if req.WriteTarget == nil || req.Subscribed == nil || req.LookupSource == nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "write_target, subscribed, and lookup_source are required")
		return
	}
	roles := carddav.BookRoles{WriteTarget: *req.WriteTarget, Subscribed: *req.Subscribed, LookupSource: *req.LookupSource, PublishPolicy: req.PublishPolicy, ChatHandles: req.ChatHandles}
	if e := req.Expected; e != nil {
		if e.Subscribed == nil || e.LookupSource == nil || e.WriteTargetBookID == nil || *e.WriteTargetBookID < 0 {
			apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "expected needs subscribed, lookup_source, and a write_target_book_id of 0 or more")
			return
		}
		roles.Expected = &store.CardDAVBookRoleExpectation{IsSubscribed: *e.Subscribed, IsLookupSource: *e.LookupSource, WriteTargetBookID: *e.WriteTargetBookID}
	}
	defer s.refreshCardDAVIdentityChanges(r.Context())()
	if err = svc.SetBookRoles(r.Context(), id, roles); err != nil {
		s.writeCardDAVOperationError(w, err, cardDAVRoleErrorMessage(err))
		return
	}
	books, err := svc.ListBooks(r.Context())
	if err != nil {
		s.writeCardDAVOperationError(w, err, "CardDAV book lookup failed")
		return
	}
	for _, b := range books {
		if b.ID == id {
			apiwire.WriteJSON(w, 200, bookResponse(b))
			return
		}
	}
	apiwire.WriteError(w, 404, "not_found", "CardDAV book not found")
}
func addressBookIdentityResponse(book carddav.AddressBookIdentity) CardDAVAddressBookIdentityResponse {
	return CardDAVAddressBookIdentityResponse{ID: book.ID, Name: book.Name}
}
func publicationResponse(view *carddav.PublicationView) CardDAVPublicationResponse {
	response := CardDAVPublicationResponse{
		PersonID: view.PersonID, State: view.State, Desired: view.Desired,
		PendingOperation: view.PendingOperation, ConflictID: view.ConflictID,
		InferenceReviewRequired: view.InferenceReviewRequired,
		UnsavedCardDetails:      view.UnsavedCardDetails,
		UnsavedCardDetailsETag:  view.UnsavedCardDetailsETag,
	}
	if view.AddressBook != nil {
		book := addressBookIdentityResponse(*view.AddressBook)
		response.AddressBook = &book
	}
	return response
}
func (s *Server) handleCardDAVPublication(w http.ResponseWriter, r *http.Request) {
	svc := s.cardDAVService(w)
	if svc == nil {
		return
	}
	id, err := cardDAVPositivePathID(r, "person_id")
	if err != nil {
		apiwire.WriteError(w, 400, "bad_request", err.Error())
		return
	}
	p, err := svc.PublicationView(r.Context(), id)
	if err != nil {
		s.writeCardDAVOperationError(w, err, "CardDAV publication lookup failed")
		return
	}
	apiwire.WriteJSON(w, 200, publicationResponse(p))
}
func (s *Server) mutatePublication(w http.ResponseWriter, r *http.Request, mutate func(CardDAVOperations, int64) error) {
	svc := s.cardDAVService(w)
	if svc == nil {
		return
	}
	id, err := cardDAVPositivePathID(r, "person_id")
	if err != nil {
		apiwire.WriteError(w, 400, "bad_request", err.Error())
		return
	}
	defer s.refreshCardDAVIdentityChanges(r.Context())()
	if err = mutate(svc, id); err != nil {
		s.writeCardDAVOperationError(w, err, "CardDAV publication failed")
		return
	}
	p, err := svc.PublicationView(r.Context(), id)
	if err != nil {
		apiwire.WriteError(w, http.StatusInternalServerError, "carddav_failed", "CardDAV publication lookup failed")
		return
	}
	apiwire.WriteJSON(w, 200, publicationResponse(p))
}
func (s *Server) handleCardDAVPublish(w http.ResponseWriter, r *http.Request) {
	s.mutatePublication(w, r, func(svc CardDAVOperations, id int64) error { return svc.PublishPerson(r.Context(), id) })
}
func (s *Server) handleCardDAVUnpublish(w http.ResponseWriter, r *http.Request) {
	var expected int64
	if query := r.URL.Query(); query.Has("expected_address_book_id") {
		value, err := strconv.ParseInt(query.Get("expected_address_book_id"), 10, 64)
		if err != nil || value <= 0 {
			apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "expected_address_book_id must be positive")
			return
		}
		expected = value
	}
	var expectedCardETag string
	if query := r.URL.Query(); query.Has("expected_card_etag") {
		value := strings.TrimSpace(query.Get("expected_card_etag"))
		if value == "" {
			apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "expected_card_etag must not be empty")
			return
		}
		expectedCardETag = value
	}
	discardUnsaved, _, err := apiwire.QueryBool(r, "discard_unsaved_details")
	if err != nil {
		apiwire.RejectBadParam(w, err)
		return
	}
	s.mutatePublication(w, r, func(svc CardDAVOperations, id int64) error {
		return svc.UnpublishPersonWithOptions(r.Context(), id, carddav.UnpublishOptions{
			ExpectedAddressBookID: expected,
			DiscardUnsavedDetails: discardUnsaved,
			ExpectedCardETag:      expectedCardETag,
		})
	})
}
func (s *Server) handleCardDAVPublicationApprove(w http.ResponseWriter, r *http.Request) {
	var req CardDAVPublicationApprovalRequest
	if !decodeCardDAV(w, r, &req) {
		return
	}
	if req.ApprovalToken == "" {
		apiwire.WriteError(w, 400, "bad_request", "approval_token is required; preview the publication to obtain one")
		return
	}
	s.mutatePublication(w, r, func(svc CardDAVOperations, id int64) error {
		return svc.PublishReviewedPerson(r.Context(), id, req.ApprovalToken)
	})
}
func (s *Server) handleCardDAVPublicationPreview(w http.ResponseWriter, r *http.Request) {
	svc := s.cardDAVService(w)
	if svc == nil {
		return
	}
	id, err := cardDAVPositivePathID(r, "person_id")
	if err != nil {
		apiwire.WriteError(w, 400, "bad_request", err.Error())
		return
	}
	preview, err := svc.PreviewPublication(r.Context(), id)
	if err != nil {
		s.writeCardDAVOperationError(w, err, "CardDAV publication preview failed")
		return
	}
	apiwire.WriteJSON(w, 200, CardDAVPublicationPreviewResponse{
		PersonID: preview.PersonID, AddressBook: addressBookIdentityResponse(preview.AddressBook),
		Kind: preview.Kind, VCard: preview.VCard, ApprovalToken: preview.ApprovalToken,
		ReviewRequired: preview.ReviewRequired, ConflictID: preview.ConflictID,
	})
}
func conflictResponse(c carddav.ConflictListItem) CardDAVConflictResponse {
	return CardDAVConflictResponse{
		ID: c.ID, AddressBook: addressBookIdentityResponse(c.AddressBook), Status: c.Status,
		LocalState: c.LocalState, RemoteState: c.RemoteState,
		AllowedResolutions: c.AllowedResolutions, UpdatedAt: c.UpdatedAt,
	}
}
func contactSummaryResponse(summary carddav.ContactSummary) CardDAVContactSummaryResponse {
	return CardDAVContactSummaryResponse{
		State: summary.State, DisplayName: summary.DisplayName, Emails: summary.Emails,
		Phones: summary.Phones, Truncated: summary.Truncated,
	}
}
func conflictDetailResponse(c carddav.ConflictDetail) CardDAVConflictDetailResponse {
	return CardDAVConflictDetailResponse{
		ID: c.ID, AddressBook: addressBookIdentityResponse(c.AddressBook), ReviewRevision: c.ReviewRevision, Status: c.Status,
		Resolution: c.Resolution, Base: contactSummaryResponse(c.Base),
		Local: contactSummaryResponse(c.Local), Remote: contactSummaryResponse(c.Remote),
		AllowedResolutions: c.AllowedResolutions, UnsavedCardDetails: c.UnsavedCardDetails,
		CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt, ResolvedAt: c.ResolvedAt,
	}
}
func (s *Server) handleCardDAVConflicts(w http.ResponseWriter, r *http.Request) {
	svc := s.cardDAVService(w)
	if svc == nil {
		return
	}
	items, err := svc.ListConflictViews(r.Context())
	if err != nil {
		apiwire.WriteError(w, 500, "carddav_failed", "CardDAV operation failed")
		return
	}
	out := CardDAVConflictsResponse{Conflicts: make([]CardDAVConflictResponse, 0, len(items))}
	for _, c := range items {
		out.Conflicts = append(out.Conflicts, conflictResponse(c))
	}
	apiwire.WriteJSON(w, 200, out)
}
func (s *Server) handleCardDAVConflict(w http.ResponseWriter, r *http.Request) {
	svc := s.cardDAVService(w)
	if svc == nil {
		return
	}
	id, err := cardDAVPositivePathID(r, "id")
	if err != nil {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	conflict, err := svc.GetConflictView(r.Context(), id)
	if err != nil {
		s.writeCardDAVOperationError(w, err, "CardDAV conflict lookup failed")
		return
	}
	apiwire.WriteJSON(w, http.StatusOK, conflictDetailResponse(*conflict))
}
func (s *Server) handleCardDAVResolve(w http.ResponseWriter, r *http.Request) {
	svc := s.cardDAVService(w)
	if svc == nil {
		return
	}
	id, err := cardDAVPositivePathID(r, "id")
	if err != nil {
		apiwire.WriteError(w, 400, "bad_request", err.Error())
		return
	}
	var req CardDAVResolveRequest
	if !decodeCardDAV(w, r, &req) {
		return
	}
	if req.ExpectedReviewRevision != nil && *req.ExpectedReviewRevision < 0 {
		apiwire.WriteError(w, http.StatusBadRequest, "bad_request", "expected_review_revision must be 0 or more")
		return
	}
	defer s.refreshCardDAVIdentityChanges(r.Context())()
	if err = svc.ResolveConflictWithOptions(r.Context(), id, req.Choice, carddav.ResolveConflictOptions{
		ExpectedReviewRevision: req.ExpectedReviewRevision,
		DiscardUnsavedDetails:  req.DiscardUnsavedDetails,
	}); err != nil {
		if errors.Is(err, carddav.ErrCardDAVUnsavedCardDetails) {
			detailMsg := "Keeping the local version deletes card details that msgvault does not keep in this profile. Export or copy them from your address book first, or retry with expected_review_revision and discard_unsaved_details=true."
			if unsaved, ok := errors.AsType[*carddav.UnsavedCardDetailsError](err); ok && len(unsaved.Details) > 0 {
				detailMsg = fmt.Sprintf(
					"Keeping the local version deletes card details that msgvault does not keep in this profile: %s. Export or copy them from your address book first, or retry with expected_review_revision and discard_unsaved_details=true.",
					strings.Join(unsaved.Details, ", "),
				)
			}
			apiwire.WriteError(w, http.StatusConflict, "carddav_unsaved_card_details", detailMsg)
			return
		}
		s.writeCardDAVOperationError(w, err, "CardDAV conflict resolution failed")
		return
	}
	apiwire.WriteJSON(w, 200, CardDAVConflictResolutionResponse{ID: id, Status: carddavrecord.ConflictResolved, Resolution: req.Choice})
}
func (s *Server) handleCardDAVSync(w http.ResponseWriter, r *http.Request) {
	if s.cardDAV == nil {
		apiwire.WriteError(w, 503, "carddav_unavailable", "CardDAV settings are unavailable")
		return
	}
	var req CardDAVSyncRequest
	if !decodeCardDAV(w, r, &req) {
		return
	}
	defer s.refreshCardDAVIdentityChanges(r.Context())()
	var result carddav.SyncResult
	var err error
	if s.cardDAV.cfg == nil {
		service := s.cardDAVService(w)
		if service == nil {
			return
		}
		result, err = service.Sync(r.Context(), carddav.SyncOptions{Full: req.Full, Trigger: carddavrepo.SyncTriggerManual})
	} else {
		result, err = s.cardDAV.Sync(r.Context(), req)
	}
	// Sync can fail for several people, so it keeps the fixed message.
	if errors.Is(err, carddav.ErrMicrosoftContactTooLarge) {
		apiwire.WriteError(w, http.StatusRequestEntityTooLarge, "microsoft_contact_too_large", operations.FixedPublicError(operations.PublicErrorMicrosoftContactTooLarge).Message)
		return
	}
	if err != nil {
		s.writeCardDAVOperationError(w, err, "CardDAV synchronization failed")
		return
	}
	apiwire.WriteJSON(w, 200, result)
}

func (s *Server) refreshCardDAVIdentityChanges(ctx context.Context) func() {
	return func() {
		if refresher, ok := s.store.(interface{ QueueCardDAVIdentityCacheRefresh(ctx context.Context) }); ok {
			refresher.QueueCardDAVIdentityCacheRefresh(context.WithoutCancel(ctx))
		}
	}
}
