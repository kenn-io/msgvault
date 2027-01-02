package api

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/carddav"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/operations"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/carddavrecord"
	"go.kenn.io/msgvault/internal/store/carddavrepo"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestCardDAVAccountSaveDiscoversBeforePublishingConfigAndCredential(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	failing := true
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		assert.Equal("Basic YWxpY2U6c3ludGhldGljLXBhc3N3b3Jk", r.Header.Get("Authorization"))
		if failing {
			http.Error(w, "unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/xml")
		switch r.URL.Path {
		case "/dav":
			writeCardDAVMultiStatus(w, `<D:response><D:href>/dav</D:href><D:propstat><D:prop><D:current-user-principal><D:href>/principal/</D:href></D:current-user-principal></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
		case "/principal/":
			writeCardDAVMultiStatus(w, `<D:response><D:href>/principal/</D:href><D:propstat><D:prop><C:addressbook-home-set><D:href>/books/</D:href></C:addressbook-home-set></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
		case "/books/":
			writeCardDAVMultiStatus(w, `<D:response><D:href>/books/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/></D:resourcetype></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response><D:response><D:href>/books/personal/</D:href><D:propstat><D:prop><D:resourcetype><D:collection/><C:addressbook/></D:resourcetype><D:displayname>Personal</D:displayname><D:current-user-privilege-set><D:privilege><D:bind/></D:privilege></D:current-user-privilege-set></D:prop><D:status>HTTP/1.1 200 OK</D:status></D:propstat></D:response>`)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	serverURL, err := url.Parse(server.URL)
	require.NoError(err)
	baseURL := "http://contacts.example:" + serverURL.Port() + "/dav"
	home := t.TempDir()
	dataDir := t.TempDir()
	cfg := &config.Config{HomeDir: home, Data: config.DataConfig{DataDir: dataDir}}
	st := testutil.NewTestStore(t)
	controller := &CardDAVController{cfg: cfg, store: st}
	controller.factory = fixtureCardDAVFactory(t, serverURL)
	req := CardDAVAccountRequest{BaseURL: baseURL, Username: "alice", Password: "synthetic-password", Enabled: new(true), Schedule: "0 */6 * * *"}
	_, err = controller.Save(t.Context(), req)
	require.Error(err)
	assert.NoFileExists(cfg.ConfigFilePath())
	assert.NoFileExists(filepath.Join(cfg.TokensDir(), "carddav.json"))
	failing = false
	result, err := controller.Save(t.Context(), req)
	require.NoError(err)
	assert.Equal(1, result.Books)
	password, err := carddav.LoadPassword(cfg.TokensDir())
	require.NoError(err)
	assert.Equal("synthetic-password", password)
	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(filepath.Join(cfg.TokensDir(), "carddav.json"))
		require.NoError(statErr)
		assert.Equal(os.FileMode(0o600), info.Mode().Perm())
	}
	assert.NoFileExists(filepath.Join(home, "tokens", "carddav.json"))
	content, err := os.ReadFile(cfg.ConfigFilePath())
	require.NoError(err)
	assert.NotContains(string(content), "synthetic-password")
}

func TestNewCardDAVControllerLoadsCredentialFromConfiguredDataDir(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	home := t.TempDir()
	dataDir := t.TempDir()
	cfg := &config.Config{
		HomeDir: home, Data: config.DataConfig{DataDir: dataDir},
		CardDAV: config.CardDAVConfig{BaseURL: "https://contacts.example/dav", Username: "alice"},
	}
	st := testutil.NewTestStore(t)
	_, _, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{
		BaseURL: cfg.CardDAV.BaseURL, Username: cfg.CardDAV.Username,
		PrincipalURL: "https://contacts.example/principal/alice/",
		HomeURL:      "https://contacts.example/books/alice/",
		Books:        []store.CardDAVDiscoveredBook{{CanonicalURL: "https://contacts.example/books/alice/personal/"}},
	})
	require.NoError(err)
	require.NoError(carddav.SaveCredential(cfg.TokensDir(), carddav.Credential{
		Password: "synthetic-password", BaseURL: cfg.CardDAV.BaseURL,
		Username: cfg.CardDAV.Username, ConnectionGeneration: 1,
	}))

	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	require.NoError(err)
	assert.NotNil(controller.Current())
	assert.FileExists(filepath.Join(cfg.TokensDir(), "carddav.json"))
	assert.NoFileExists(filepath.Join(home, "tokens", "carddav.json"))
}

func TestCardDAVUnsupportedProviderDoesNotReuseCredential(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	required := require.New(t)
	cfg, st, _ := savedCardDAVFixture(t)
	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	required.NoError(err)
	required.NotNil(controller.Current())

	cfg.CardDAV.Provider = "googl"
	controller, err = NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	required.NoError(err)
	assertions.Nil(controller.Current())
	_, err = controller.reusableCredential(t.Context(), cfg.CardDAV.BaseURL, cfg.CardDAV.Username)
	required.ErrorIs(err, carddav.ErrCredentialNotBound)
}

func TestNewCardDAVControllerIgnoresUnrelatedTrustedOrigin(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	cfg, st, _ := savedCardDAVFixture(t)
	cfg.CardDAV.TrustedOrigin = "https://contacts.example:8443"
	cfg.CardDAV.TrustedAddresses = []string{"10.1.2.3"}
	require.NoError(cfg.Save())
	loaded, err := config.Load(cfg.ConfigFilePath(), "")
	require.NoError(err)
	controller, err := NewCardDAVController(loaded, st, slog.New(slog.DiscardHandler))
	require.NoError(err)
	assert.NotNil(t, controller.Current())
}

type controlledCardDAVCandidate struct {
	cardDAVListFixture

	discovery     carddav.Discovery
	discover      error
	discoverCalls atomic.Int32
}

func (f *controlledCardDAVCandidate) DiscoverConnection(context.Context, string) (carddav.Discovery, error) {
	f.discoverCalls.Add(1)
	return f.discovery, f.discover
}

func (f *controlledCardDAVCandidate) PersistDiscovery(
	context.Context, string, string, carddav.Discovery, bool,
) error {
	return nil
}

func savedCardDAVFixture(t *testing.T) (*config.Config, *store.Store, *controlledCardDAVCandidate) {
	t.Helper()
	home := t.TempDir()
	cfg := config.NewDefaultConfig()
	cfg.HomeDir = home
	cfg.Data.DataDir = home
	cfg.CardDAV = config.CardDAVConfig{
		BaseURL: "https://old.example/dav", Username: "old-user", Enabled: true, Schedule: "0 1 * * *",
	}
	require.NoError(t, cfg.Save())
	st := testutil.NewTestStore(t)
	_, _, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{
		BaseURL: "https://old.example/dav", Username: "old-user",
		PrincipalURL: "https://old.example/principal/", HomeURL: "https://old.example/books/",
		Books: []store.CardDAVDiscoveredBook{{CanonicalURL: "https://old.example/books/live/", DisplayName: "Old", CanCreate: new(true)}},
	})
	require.NoError(t, err)
	require.NoError(t, carddav.SaveCredential(cfg.TokensDir(), carddav.Credential{
		Password: "old-password", BaseURL: cfg.CardDAV.BaseURL, Username: cfg.CardDAV.Username, ConnectionGeneration: 1,
	}))
	service := &controlledCardDAVCandidate{discovery: carddav.Discovery{
		PrincipalURL: mustURL(t, "https://new.example/principal/"),
		HomeURL:      mustURL(t, "https://new.example/books/"),
		Books:        []carddav.DiscoveredBook{{URL: mustURL(t, "https://new.example/books/live/"), DisplayName: "New"}},
	}}
	return cfg, st, service
}

func mustURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	require.NoError(t, err)
	return parsed
}

func TestCardDAVControllerConfigurationSnapshotsDoNotMixConcurrentPublications(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	first := config.CardDAVConfig{BaseURL: "https://first.example/dav", Username: "first", Enabled: true}
	second := config.CardDAVConfig{BaseURL: "https://second.example/dav", Username: "second", Schedule: "0 2 * * *"}
	cfg := &config.Config{CardDAV: first}
	controller := &CardDAVController{cfg: cfg}

	const iterations = 200
	done := make(chan struct{})
	go func() {
		defer close(done)
		for range iterations {
			controller.publishCardDAVConfig(second)
			controller.publishCardDAVConfig(first)
		}
	}()
	for range iterations {
		got := controller.cardDAVConfigSnapshot()
		assert.True(cardDAVConfigEqual(got, first) || cardDAVConfigEqual(got, second), "configuration snapshot was mixed: %+v", got)
	}
	<-done
}

func TestCardDAVTrustedPolicySurvivesAccountSave(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	cfg, st, candidate := savedCardDAVFixture(t)
	cfg.CardDAV.TrustedOrigin = "https://old.example"
	cfg.CardDAV.TrustedAddresses = []string{"10.1.2.3"}
	require.NoError(cfg.Save())
	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	require.NoError(err)
	controller.factory = func(_ *store.Store, configured config.CardDAVConfig, _ string) (cardDAVCandidate, error) {
		assert.Equal("https://old.example", configured.TrustedOrigin)
		assert.Equal([]string{"10.1.2.3"}, configured.TrustedAddresses)
		return candidate, nil
	}
	_, err = controller.Save(t.Context(), CardDAVAccountRequest{
		BaseURL: cfg.CardDAV.BaseURL, Username: cfg.CardDAV.Username, Password: "new-password", Enabled: new(false),
	})
	require.NoError(err)
	persisted, err := config.Load(cfg.ConfigFilePath(), "")
	require.NoError(err)
	assert.Equal([]string{"10.1.2.3"}, persisted.CardDAV.TrustedAddresses)
	assert.Equal("https://old.example", persisted.CardDAV.TrustedOrigin)
}

func TestCardDAVTrustedPolicyChangeDuringDiscoveryConflicts(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	cfg, st, candidate := savedCardDAVFixture(t)
	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	require.NoError(err)
	controller.factory = func(_ *store.Store, configured config.CardDAVConfig, _ string) (cardDAVCandidate, error) {
		assert.Empty(configured.TrustedOrigin)
		before, readErr := config.ReadConfigFile(cfg.ConfigFilePath())
		require.NoError(readErr)
		_, editErr := config.EditConfigFile(cfg.ConfigFilePath(), before.ETag, []config.Edit{
			{Key: "carddav.trusted_origin", Value: "https://old.example"},
			{Key: "carddav.trusted_addresses", Value: []string{"10.1.2.3"}},
		})
		require.NoError(editErr)
		return candidate, nil
	}
	_, err = controller.Save(t.Context(), CardDAVAccountRequest{
		BaseURL: "https://new.example/dav", Username: "new-user", Password: "new-password", Enabled: new(false),
	})
	require.ErrorIs(err, config.ErrConfigConflict)
	assert.NotSame(candidate, cardDAVRuntimeDelegate(controller.Current()))
	persisted, loadErr := config.Load(cfg.ConfigFilePath(), "")
	require.NoError(loadErr)
	assert.Equal("https://old.example", persisted.CardDAV.TrustedOrigin)
	assert.Equal([]string{"10.1.2.3"}, persisted.CardDAV.TrustedAddresses)
}

func TestCardDAVTrustedPolicyChangeAfterPersistenceDoesNotPublishService(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	cfg, st, candidate := savedCardDAVFixture(t)
	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	require.NoError(err)
	require.NotNil(controller.Current())
	var reconciled CardDAVOperations
	reconciledCalled := false
	controller.SetScheduleReconciler(func(_ config.CardDAVConfig, service CardDAVOperations) error {
		reconciledCalled = true
		reconciled = service
		return nil
	})
	controller.factory = func(*store.Store, config.CardDAVConfig, string) (cardDAVCandidate, error) { return candidate, nil }
	controller.persistDiscovery = func(context.Context, cardDAVCandidate, string, string, carddav.Discovery, bool) error {
		before, readErr := config.ReadConfigFile(cfg.ConfigFilePath())
		require.NoError(readErr)
		_, editErr := config.EditConfigFile(cfg.ConfigFilePath(), before.ETag, []config.Edit{
			{Key: "carddav.trusted_origin", Value: "https://new.example"},
			{Key: "carddav.trusted_addresses", Value: []string{"10.1.2.3"}},
		})
		return editErr
	}
	_, err = controller.Save(t.Context(), CardDAVAccountRequest{
		BaseURL: "https://new.example/dav", Username: "new-user", Password: "new-password", Enabled: new(false),
	})
	require.ErrorIs(err, config.ErrConfigConflict)
	assert.Nil(controller.Current())
	assert.True(reconciledCalled)
	assert.Nil(reconciled)
	assert.Equal("https://new.example", controller.cardDAVConfigSnapshot().TrustedOrigin)
}

func TestCardDAVAccountSaveRollsBackPublishedFilesWhenDiscoveryStoreFails(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	cfg, st, oldService := savedCardDAVFixture(t)
	newService := &controlledCardDAVCandidate{discovery: oldService.discovery}
	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	require.NoError(err)
	controller.factory = func(*store.Store, config.CardDAVConfig, string) (cardDAVCandidate, error) { return newService, nil }
	controller.persistDiscovery = func(context.Context, cardDAVCandidate, string, string, carddav.Discovery, bool) error {
		return errors.New("injected database failure")
	}
	beforeConfig, err := os.ReadFile(cfg.ConfigFilePath())
	require.NoError(err)

	_, err = controller.Save(t.Context(), CardDAVAccountRequest{
		BaseURL: "https://new.example/dav", Username: "new-user", Password: "new-password", Enabled: new(true), Schedule: "0 2 * * *",
	})
	require.ErrorContains(err, "injected database failure")

	afterConfig, readErr := os.ReadFile(cfg.ConfigFilePath())
	require.NoError(readErr)
	assert.Equal(beforeConfig, afterConfig)
	credential, loadErr := carddav.LoadCredential(cfg.TokensDir())
	require.NoError(loadErr)
	assert.Equal("old-password", credential.Password)
	account, accountErr := carddavrepo.New(st.Core()).GetAccountByID(t.Context(), carddavrecord.DefaultAccountID)
	require.NoError(accountErr)
	require.NotNil(account)
	assert.Equal("https://old.example/dav", account.BaseURL)
	books, booksErr := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(booksErr)
	require.Len(books, 1)
	assert.Equal("Old", books[0].DisplayName)
	assert.NotSame(newService, cardDAVRuntimeDelegate(controller.Current()))
}

func TestCardDAVAccountSavePreservesOldStateWhenConfigPublicationFails(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	cfg, st, candidate := savedCardDAVFixture(t)
	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	require.NoError(err)
	controller.factory = func(*store.Store, config.CardDAVConfig, string) (cardDAVCandidate, error) { return candidate, nil }
	persisted := false
	controller.persistDiscovery = func(context.Context, cardDAVCandidate, string, string, carddav.Discovery, bool) error {
		persisted = true
		return nil
	}
	controller.saveConfig = func(*config.CardDAVConfig, config.CardDAVConfig) (config.CardDAVConfig, error) {
		return cfg.CardDAV, errors.New("injected config publication failure")
	}

	_, err = controller.Save(t.Context(), CardDAVAccountRequest{
		BaseURL: "https://new.example/dav", Username: "new-user", Password: "new-password", Enabled: new(true),
	})
	require.ErrorContains(err, "injected config publication failure")
	assert.False(persisted)
	assert.Equal(config.CardDAVConfig{BaseURL: "https://old.example/dav", Username: "old-user", Enabled: true, Schedule: "0 1 * * *"}, cfg.CardDAV)
	credential, loadErr := carddav.LoadCredential(cfg.TokensDir())
	require.NoError(loadErr)
	assert.Equal("old-password", credential.Password)
}

func TestCardDAVAccountSaveRepublishesPreviousConfigAfterPublishThenError(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	cfg, st, candidate := savedCardDAVFixture(t)
	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	require.NoError(err)
	controller.factory = func(*store.Store, config.CardDAVConfig, string) (cardDAVCandidate, error) { return candidate, nil }
	persisted := false
	controller.persistDiscovery = func(context.Context, cardDAVCandidate, string, string, carddav.Discovery, bool) error {
		persisted = true
		return nil
	}
	beforeConfig, err := os.ReadFile(cfg.ConfigFilePath())
	require.NoError(err)
	saveCalls := 0
	controller.saveConfig = func(expected *config.CardDAVConfig, next config.CardDAVConfig) (config.CardDAVConfig, error) {
		saveCalls++
		previous, publishErr := controller.saveCardDAVConfig(expected, next)
		require.NoError(publishErr, "exercise the real atomic config publication path")
		if saveCalls == 1 {
			return previous, errors.Join(config.ErrConfigChanged, errors.New("injected displaced-file retirement failure"))
		}
		return previous, errors.New("injected rollback retirement failure")
	}

	_, err = controller.Save(t.Context(), CardDAVAccountRequest{
		BaseURL: "https://new.example/dav", Username: "new-user", Password: "new-password", Enabled: new(true),
	})
	require.ErrorContains(err, "injected displaced-file retirement failure")
	require.ErrorContains(err, "injected rollback retirement failure")
	assert.Equal(2, saveCalls)
	assert.False(persisted)
	assert.Equal(config.CardDAVConfig{BaseURL: "https://old.example/dav", Username: "old-user", Enabled: true, Schedule: "0 1 * * *"}, cfg.CardDAV)
	afterConfig, readErr := os.ReadFile(cfg.ConfigFilePath())
	require.NoError(readErr)
	assert.Equal(beforeConfig, afterConfig)
	credential, loadErr := carddav.LoadCredential(cfg.TokensDir())
	require.NoError(loadErr)
	assert.Equal("old-password", credential.Password)
	assert.NotSame(candidate, cardDAVRuntimeDelegate(controller.Current()))
}

func TestCardDAVAccountSavePreservesConcurrentNonCardDAVConfigEdits(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	cfg, st, candidate := savedCardDAVFixture(t)
	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	require.NoError(err)
	controller.factory = func(*store.Store, config.CardDAVConfig, string) (cardDAVCandidate, error) { return candidate, nil }
	controller.persistDiscovery = func(context.Context, cardDAVCandidate, string, string, carddav.Discovery, bool) error { return nil }

	before, err := config.ReadConfigFile(cfg.ConfigFilePath())
	require.NoError(err)
	_, err = config.EditConfigFile(cfg.ConfigFilePath(), before.ETag, []config.Edit{{Key: "web.default_search_mode", Value: "hybrid"}})
	require.NoError(err)
	assert.Equal(config.WebSearchModeFullText, cfg.Web.DefaultSearchMode, "the daemon snapshot should remain stale for this regression")

	_, err = controller.Save(t.Context(), CardDAVAccountRequest{
		BaseURL: "https://new.example/dav", Username: "new-user", Password: "new-password",
		Enabled: new(false), Schedule: "0 4 * * *",
	})
	require.NoError(err)

	persisted, err := config.Load(cfg.ConfigFilePath(), "")
	require.NoError(err)
	assert.Equal(config.WebSearchModeHybrid, persisted.Web.DefaultSearchMode)
	assert.Equal(config.CardDAVConfig{
		BaseURL: "https://new.example/dav", Username: "new-user", Enabled: false, Schedule: "0 4 * * *",
	}, persisted.CardDAV)
}

func TestCardDAVAccountSavePreservesOldStateWhenCredentialPublicationFails(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	cfg, st, candidate := savedCardDAVFixture(t)
	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	require.NoError(err)
	controller.factory = func(*store.Store, config.CardDAVConfig, string) (cardDAVCandidate, error) { return candidate, nil }
	persisted := false
	controller.persistDiscovery = func(context.Context, cardDAVCandidate, string, string, carddav.Discovery, bool) error {
		persisted = true
		return nil
	}
	controller.saveCredential = func(_ string, credential carddav.Credential) error {
		if credential.Password == "new-password" {
			return errors.New("injected credential publication failure")
		}
		return carddav.SaveCredential(cfg.TokensDir(), credential)
	}

	_, err = controller.Save(t.Context(), CardDAVAccountRequest{
		BaseURL: "https://new.example/dav", Username: "new-user", Password: "new-password", Enabled: new(true),
	})
	require.ErrorContains(err, "injected credential publication failure")
	assert.False(persisted)
	assert.Equal("https://old.example/dav", cfg.CardDAV.BaseURL)
	credential, loadErr := carddav.LoadCredential(cfg.TokensDir())
	require.NoError(loadErr)
	assert.Equal("old-password", credential.Password)
}

func TestCardDAVControllerKeepsSetupAvailableForCredentialMismatch(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	cfg, st, _ := savedCardDAVFixture(t)
	require.NoError(carddav.SaveCredential(cfg.TokensDir(), carddav.Credential{
		Password: "wrong-origin-password", BaseURL: "https://different.example/dav",
		Username: cfg.CardDAV.Username, ConnectionGeneration: 1,
	}))

	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	require.NoError(err)
	assert.NotNil(controller)
	assert.Nil(controller.Current())
}

func TestCardDAVControllerMigratesLegacyPasswordWhenDurableIdentityMatches(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	cfg, st, _ := savedCardDAVFixture(t)
	require.NoError(carddav.SavePassword(cfg.TokensDir(), "legacy-password"))
	tokenPath := filepath.Join(cfg.HomeDir, "tokens", "carddav.json")
	before, err := os.Stat(tokenPath)
	require.NoError(err)

	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))

	require.NoError(err)
	assert.NotNil(controller.Current())
	credential, err := carddav.LoadCredential(cfg.TokensDir())
	require.NoError(err)
	assert.Equal(carddav.Credential{
		Password: "legacy-password", BaseURL: cfg.CardDAV.BaseURL,
		Username: cfg.CardDAV.Username, ConnectionGeneration: 1,
	}, credential)
	after, err := os.Stat(tokenPath)
	require.NoError(err)
	assert.Equal(before.Mode().Perm(), after.Mode().Perm())
	if runtime.GOOS != "windows" {
		assert.Equal(os.FileMode(0o600), after.Mode().Perm())
	}
}

func TestCardDAVControllerLeavesLegacyPasswordUnboundWhenIdentityDoesNotMatch(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	cfg, st, _ := savedCardDAVFixture(t)
	require.NoError(carddav.SavePassword(cfg.TokensDir(), "legacy-password"))
	cfg.CardDAV.Username = "different-user"
	require.NoError(cfg.Save())

	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))

	require.NoError(err)
	assert.NotNil(controller)
	assert.Nil(controller.Current())
	password, loadErr := carddav.LoadPassword(cfg.TokensDir())
	require.NoError(loadErr)
	assert.Equal("legacy-password", password)
	_, loadErr = carddav.LoadCredential(cfg.TokensDir())
	require.ErrorContains(loadErr, "not bound")
}

func TestCardDAVAccountSaveRepairsUnboundLegacyCredentialWithExplicitPassword(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	cfg, st, candidate := savedCardDAVFixture(t)
	require.NoError(carddav.SavePassword(cfg.TokensDir(), "legacy-password"))
	cfg.CardDAV.Username = "replacement-user"
	require.NoError(cfg.Save())
	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	require.NoError(err)
	require.Nil(controller.Current())
	controller.factory = func(*store.Store, config.CardDAVConfig, string) (cardDAVCandidate, error) {
		return candidate, nil
	}

	_, err = controller.Save(t.Context(), CardDAVAccountRequest{
		BaseURL: cfg.CardDAV.BaseURL, Username: cfg.CardDAV.Username,
		Password: "replacement-password", Enabled: new(true),
	})
	require.NoError(err)
	credential, loadErr := carddav.LoadCredential(cfg.TokensDir())
	require.NoError(loadErr)
	assert.Equal("replacement-password", credential.Password)
	assert.Equal("replacement-user", credential.Username)
	assert.Same(candidate, cardDAVRuntimeDelegate(controller.Current()))
}

func TestCardDAVAccountSaveRestoresUnboundLegacyCredentialOnRollback(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	cfg, st, candidate := savedCardDAVFixture(t)
	require.NoError(carddav.SavePassword(cfg.TokensDir(), "legacy-password"))
	cfg.CardDAV.Username = "replacement-user"
	require.NoError(cfg.Save())
	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	require.NoError(err)
	controller.factory = func(*store.Store, config.CardDAVConfig, string) (cardDAVCandidate, error) {
		return candidate, nil
	}
	controller.persistDiscovery = func(context.Context, cardDAVCandidate, string, string, carddav.Discovery, bool) error {
		return errors.New("injected discovery persistence failure")
	}

	_, err = controller.Save(t.Context(), CardDAVAccountRequest{
		BaseURL: cfg.CardDAV.BaseURL, Username: cfg.CardDAV.Username,
		Password: "replacement-password", Enabled: new(true),
	})
	require.ErrorContains(err, "injected discovery persistence failure")
	password, loadErr := carddav.LoadLegacyPassword(cfg.TokensDir())
	require.NoError(loadErr)
	assert.Equal("legacy-password", password)
	_, loadErr = carddav.LoadCredential(cfg.TokensDir())
	require.ErrorIs(loadErr, carddav.ErrCredentialNotBound)
}

func TestCardDAVControllerConstructsManualServiceWhenSchedulingDisabled(t *testing.T) {
	t.Parallel()
	cfg, st, _ := savedCardDAVFixture(t)
	cfg.CardDAV.Enabled = false
	require.NoError(t, cfg.Save())

	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	assert.NotNil(t, controller.Current())
}

func TestCardDAVAccountSaveUpdatesSchedulingWithoutDiscovery(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	cfg, st, candidate := savedCardDAVFixture(t)
	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	require.NoError(err)
	candidate.discover = errors.New("injected upstream outage")
	controller.service = candidate
	factoryCalled := false
	controller.factory = func(_ *store.Store, _ config.CardDAVConfig, password string) (cardDAVCandidate, error) {
		factoryCalled = true
		return candidate, nil
	}
	controller.saveCredential = func(string, carddav.Credential) error {
		return errors.New("unchanged credential must not be rewritten")
	}
	var scheduledConfig config.CardDAVConfig
	var scheduledService CardDAVOperations
	controller.SetScheduleReconciler(func(cfg config.CardDAVConfig, service CardDAVOperations) error {
		scheduledConfig, scheduledService = cfg, service
		return nil
	})

	response, err := controller.Save(t.Context(), CardDAVAccountRequest{
		BaseURL: cfg.CardDAV.BaseURL, Username: cfg.CardDAV.Username, Enabled: new(false), Schedule: "0 3 * * *",
	})
	require.NoError(err)
	assert.False(factoryCalled)
	assert.Equal(int32(0), candidate.discoverCalls.Load())
	assert.Equal(1, response.Books)
	assert.Equal(config.CardDAVConfig{BaseURL: cfg.CardDAV.BaseURL, Username: cfg.CardDAV.Username, Enabled: false, Schedule: "0 3 * * *"}, scheduledConfig)
	assert.Same(candidate, cardDAVRuntimeDelegate(scheduledService))
	assert.Same(candidate, cardDAVRuntimeDelegate(controller.Current()))
	credential, loadErr := carddav.LoadCredential(cfg.TokensDir())
	require.NoError(loadErr)
	assert.Equal("old-password", credential.Password)
}

func TestCardDAVAccountSaveDisablesUnavailableCredentialWithoutDiscovery(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	cfg, st, candidate := savedCardDAVFixture(t)
	credentialPath := filepath.Join(cfg.TokensDir(), "carddav.json")
	corruptCredential := []byte("{corrupt credential")
	requirements.NoError(os.WriteFile(credentialPath, corruptCredential, 0o600))
	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	requirements.NoError(err)
	requirements.Nil(controller.Current())
	controller.factory = func(*store.Store, config.CardDAVConfig, string) (cardDAVCandidate, error) {
		return nil, errors.New("credential-free update must not build a service")
	}
	var scheduledConfig config.CardDAVConfig
	var scheduledService CardDAVOperations
	controller.SetScheduleReconciler(func(cfg config.CardDAVConfig, service CardDAVOperations) error {
		scheduledConfig, scheduledService = cfg, service
		return nil
	})

	response, err := controller.Save(t.Context(), CardDAVAccountRequest{
		BaseURL: cfg.CardDAV.BaseURL, Username: cfg.CardDAV.Username,
		Enabled: new(false), Schedule: "0 3 * * *",
	})
	requirements.NoError(err)
	assertions.False(response.Enabled)
	assertions.Equal("0 3 * * *", response.Schedule)
	assertions.Equal(config.CardDAVConfig{
		BaseURL: cfg.CardDAV.BaseURL, Username: cfg.CardDAV.Username,
		Enabled: false, Schedule: "0 3 * * *",
	}, scheduledConfig)
	assertions.Nil(scheduledService)
	assertions.Zero(candidate.discoverCalls.Load())
	retained, err := os.ReadFile(credentialPath)
	requirements.NoError(err)
	assertions.Equal(corruptCredential, retained)
}

func TestCardDAVAccountSaveExplicitPasswordRefreshesDiscovery(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	cfg, st, candidate := savedCardDAVFixture(t)
	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	require.NoError(err)
	controller.factory = func(*store.Store, config.CardDAVConfig, string) (cardDAVCandidate, error) {
		return candidate, nil
	}

	response, err := controller.Save(t.Context(), CardDAVAccountRequest{
		BaseURL: cfg.CardDAV.BaseURL, Username: cfg.CardDAV.Username,
		Password: "old-password", Enabled: new(true), Schedule: cfg.CardDAV.Schedule,
	})
	require.NoError(err)
	assert.Equal(int32(1), candidate.discoverCalls.Load())
	assert.Equal(len(candidate.discovery.Books), response.Books)
	assert.Same(candidate, cardDAVRuntimeDelegate(controller.Current()))
}

func TestCardDAVAccountSaveRepairsMissingCredentialAfterStartup(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	cfg, st, candidate := savedCardDAVFixture(t)
	require.NoError(carddav.RemoveCredential(cfg.TokensDir()))
	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	require.NoError(err)
	assert.Nil(controller.Current())
	controller.factory = func(*store.Store, config.CardDAVConfig, string) (cardDAVCandidate, error) {
		return candidate, nil
	}
	controller.persistDiscovery = func(
		ctx context.Context, _ cardDAVCandidate, baseURL, username string,
		discovery carddav.Discovery, credentialsChanged bool,
	) error {
		_, _, persistErr := st.ReplaceCardDAVDiscoveryContext(ctx, store.CardDAVDiscoveryInput{
			BaseURL: baseURL, Username: username, CredentialsChanged: credentialsChanged,
			PrincipalURL: discovery.PrincipalURL.String(), HomeURL: discovery.HomeURL.String(),
			Books: []store.CardDAVDiscoveredBook{{
				CanonicalURL: discovery.Books[0].URL.String(),
				DisplayName:  discovery.Books[0].DisplayName,
			}},
		})
		return persistErr
	}

	_, err = controller.Save(t.Context(), CardDAVAccountRequest{
		BaseURL: cfg.CardDAV.BaseURL, Username: cfg.CardDAV.Username,
		Password: "replacement-password", Enabled: new(true), Schedule: cfg.CardDAV.Schedule,
	})
	require.NoError(err)
	assert.Same(candidate, cardDAVRuntimeDelegate(controller.Current()))
	credential, err := carddav.LoadCredential(cfg.TokensDir())
	require.NoError(err)
	account, err := carddavrepo.New(st.Core()).GetAccountByID(t.Context(), carddavrecord.DefaultAccountID)
	require.NoError(err)
	require.NotNil(account)
	assert.Equal(account.ConnectionGeneration, credential.ConnectionGeneration)
}

func TestCardDAVAccountSaveRepairsCorruptCredentialWithoutLosingItOnRollback(t *testing.T) {
	t.Parallel()
	assertions := assert.New(t)
	requirements := require.New(t)
	cfg, st, candidate := savedCardDAVFixture(t)
	credentialPath := filepath.Join(cfg.TokensDir(), "carddav.json")
	corruptCredential := []byte("{corrupt credential")
	requirements.NoError(os.WriteFile(credentialPath, corruptCredential, 0o600))
	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	requirements.NoError(err)
	requirements.Nil(controller.Current())
	controller.factory = func(*store.Store, config.CardDAVConfig, string) (cardDAVCandidate, error) {
		return candidate, nil
	}
	persistDiscovery := controller.persistDiscovery
	controller.persistDiscovery = func(context.Context, cardDAVCandidate, string, string, carddav.Discovery, bool) error {
		return errors.New("injected discovery persistence failure")
	}

	request := CardDAVAccountRequest{
		BaseURL: cfg.CardDAV.BaseURL, Username: cfg.CardDAV.Username,
		Password: "replacement-password", Enabled: new(true), Schedule: cfg.CardDAV.Schedule,
	}
	_, err = controller.Save(t.Context(), request)
	requirements.ErrorContains(err, "injected discovery persistence failure")
	retained, err := os.ReadFile(credentialPath)
	requirements.NoError(err)
	assertions.Equal(corruptCredential, retained)

	controller.persistDiscovery = persistDiscovery
	_, err = controller.Save(t.Context(), request)
	requirements.NoError(err)
	repaired, err := carddav.LoadCredential(cfg.TokensDir())
	requirements.NoError(err)
	assertions.Equal("replacement-password", repaired.Password)
}

func TestCardDAVAccountSavePasswordChangeAdvancesConnectionGeneration(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	cfg, st, candidate := savedCardDAVFixture(t)
	before, err := carddavrepo.New(st.Core()).GetAccountByID(t.Context(), carddavrecord.DefaultAccountID)
	require.NoError(err)
	require.NotNil(before)
	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	require.NoError(err)
	controller.factory = func(*store.Store, config.CardDAVConfig, string) (cardDAVCandidate, error) { return candidate, nil }
	controller.persistDiscovery = func(ctx context.Context, _ cardDAVCandidate, baseURL, username string, discovery carddav.Discovery, credentialsChanged bool) error {
		_, _, persistErr := st.ReplaceCardDAVDiscoveryContext(ctx, store.CardDAVDiscoveryInput{
			BaseURL: baseURL, Username: username, CredentialsChanged: credentialsChanged,
			PrincipalURL: discovery.PrincipalURL.String(), HomeURL: discovery.HomeURL.String(),
			Books: []store.CardDAVDiscoveredBook{{
				CanonicalURL: discovery.Books[0].URL.String(), DisplayName: discovery.Books[0].DisplayName,
			}},
		})
		return persistErr
	}

	_, err = controller.Save(t.Context(), CardDAVAccountRequest{
		BaseURL: cfg.CardDAV.BaseURL, Username: cfg.CardDAV.Username,
		Password: "replacement-password", Enabled: new(true),
	})
	require.NoError(err)
	saved, err := carddav.LoadCredential(cfg.TokensDir())
	require.NoError(err)
	account, err := carddavrepo.New(st.Core()).GetAccountByID(t.Context(), carddavrecord.DefaultAccountID)
	require.NoError(err)
	require.NotNil(account)
	assert.Equal(int64(2), saved.ConnectionGeneration)
	assert.Equal(saved.ConnectionGeneration, account.ConnectionGeneration)
	books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
	require.NoError(err)
	require.Len(books, 1)
	_, err = st.ApplyCardDAVSyncPlanContext(t.Context(), carddavrecord.SyncPlan{
		AddressBookID: books[0].ID, ConnectionGeneration: before.ConnectionGeneration,
		SyncRevision: books[0].SyncRevision,
	})
	require.ErrorIs(err, carddavrecord.ErrStalePlan,
		"work authenticated with the prior password must fail the advanced connection fence")
}

func TestCardDAVAccountSaveRejectsCredentialRotationBeforeDiscoveryWhenIntentIsPending(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		seed func(*testing.T, *store.Store, carddavrecord.AddressBook)
	}{
		{name: "publication", seed: func(t *testing.T, st *store.Store, book carddavrecord.AddressBook) {
			t.Helper()
			var personID int64
			require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`INSERT INTO persons (vcard_uid, display_name)
				VALUES (?, ?) RETURNING id`), "api-rotation-publication", "API Rotation").Scan(&personID))
			snapshot, err := st.LoadPersonVCardSnapshotContext(t.Context(), personID)
			require.NoError(t, err)
			_, err = st.PrepareCardDAVPublicationContext(t.Context(), store.CardDAVPublicationPlan{
				PersonID: personID, Desired: true, AddressBookID: book.ID,
				Href:                 book.CanonicalURL + "api-rotation-publication.vcf",
				OutgoingBody:         []byte("BEGIN:VCARD\r\nVERSION:4.0\r\nUID:api-rotation-publication\r\nFN:API Rotation\r\nEND:VCARD\r\n"),
				OutgoingSemanticHash: "semantic-api-rotation", LocalHash: snapshot.Fingerprint,
			})
			require.NoError(t, err)
		}},
		{name: "conflict", seed: func(t *testing.T, st *store.Store, book carddavrecord.AddressBook) {
			t.Helper()
			_, err := st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO carddav_conflicts (
				address_book_id, href, base_local_hash, local_hash, base_remote_hash,
				base_remote_etag, remote_etag, mapping_revision, local_body, remote_body,
				local_tombstone, remote_tombstone, pending_operation, connection_generation,
				book_sync_revision, previous_mapping_revision, pending_started_at
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, NULL, ?, TRUE, FALSE, 'delete', 1, ?, ?, ?)`),
				book.ID, book.CanonicalURL+"pending-conflict.vcf", "local", "local", "remote",
				`"one"`, `"two"`, int64(2), []byte("remote-body"), book.SyncRevision, int64(1), time.Now().UTC())
			require.NoError(t, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			cfg, st, candidate := savedCardDAVFixture(t)
			books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
			require.NoError(err)
			require.Len(books, 1)
			tc.seed(t, st, books[0])
			controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
			require.NoError(err)
			oldService := controller.Current()
			controller.factory = func(*store.Store, config.CardDAVConfig, string) (cardDAVCandidate, error) {
				return candidate, nil
			}
			beforeConfig, err := os.ReadFile(cfg.ConfigFilePath())
			require.NoError(err)

			_, err = controller.Save(t.Context(), CardDAVAccountRequest{
				BaseURL: cfg.CardDAV.BaseURL, Username: cfg.CardDAV.Username,
				Password: "replacement-password", Enabled: new(true),
			})

			require.ErrorIs(err, carddavrecord.ErrCredentialChangePending)
			assert.Zero(candidate.discoverCalls.Load(), "blocked rotation must make no network discovery")
			afterConfig, readErr := os.ReadFile(cfg.ConfigFilePath())
			require.NoError(readErr)
			assert.Equal(beforeConfig, afterConfig)
			credential, loadErr := carddav.LoadCredential(cfg.TokensDir())
			require.NoError(loadErr)
			assert.Equal("old-password", credential.Password)
			account, getErr := carddavrepo.New(st.Core()).GetAccountByID(t.Context(), carddavrecord.DefaultAccountID)
			require.NoError(getErr)
			require.NotNil(account)
			assert.Equal(int64(1), account.ConnectionGeneration)
			assert.Same(oldService, controller.Current())
		})
	}
}

func TestCardDAVAccountSaveRejectsIdentityChangeBeforeDiscoveryWhenRemoteStateIsOwned(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		seed func(*testing.T, *store.Store, carddavrecord.AddressBook)
	}{
		{name: "publication", seed: func(t *testing.T, st *store.Store, book carddavrecord.AddressBook) {
			t.Helper()
			var personID int64
			require.NoError(t, st.DB().QueryRowContext(t.Context(), st.Rebind(`INSERT INTO persons (vcard_uid, display_name)
				VALUES (?, ?) RETURNING id`), "api-identity-publication", "API Identity").Scan(&personID))
			_, err := st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO carddav_publications
				(person_id, desired, address_book_id, href) VALUES (?, TRUE, ?, ?)`),
				personID, book.ID, book.CanonicalURL+"api-identity-publication.vcf")
			require.NoError(t, err)
		}},
		{name: "conflict", seed: func(t *testing.T, st *store.Store, book carddavrecord.AddressBook) {
			t.Helper()
			_, err := st.DB().ExecContext(t.Context(), st.Rebind(`INSERT INTO carddav_conflicts (
				address_book_id, href, base_local_hash, local_hash, base_remote_hash,
				base_remote_etag, remote_etag, mapping_revision, local_body, remote_body,
				local_tombstone, remote_tombstone
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, FALSE, FALSE)`),
				book.ID, book.CanonicalURL+"unresolved-conflict.vcf", "local", "local", "remote",
				`"one"`, `"two"`, int64(1), []byte("local-body"), []byte("remote-body"))
			require.NoError(t, err)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)

			cfg, st, candidate := savedCardDAVFixture(t)
			books, err := carddavrepo.New(st.Core()).ListAddressBooks(t.Context(), carddavrecord.AllAccounts)
			require.NoError(err)
			require.Len(books, 1)
			tc.seed(t, st, books[0])
			controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
			require.NoError(err)
			oldService := controller.Current()
			controller.factory = func(*store.Store, config.CardDAVConfig, string) (cardDAVCandidate, error) {
				return candidate, nil
			}
			beforeConfig, err := os.ReadFile(cfg.ConfigFilePath())
			require.NoError(err)

			_, err = controller.Save(t.Context(), CardDAVAccountRequest{
				BaseURL: cfg.CardDAV.BaseURL, Username: "different-user",
				Password: "replacement-password", Enabled: new(true),
			})

			require.ErrorIs(err, carddavrecord.ErrIdentityChangeOwned)
			assert.Zero(candidate.discoverCalls.Load(), "blocked identity change must make no network discovery")
			credential, loadErr := carddav.LoadCredential(cfg.TokensDir())
			require.NoError(loadErr)
			assert.Equal("old-password", credential.Password)
			afterConfig, readErr := os.ReadFile(cfg.ConfigFilePath())
			require.NoError(readErr)
			assert.Equal(beforeConfig, afterConfig)
			account, getErr := carddavrepo.New(st.Core()).GetAccountByID(t.Context(), carddavrecord.DefaultAccountID)
			require.NoError(getErr)
			require.NotNil(account)
			assert.Equal("old-user", account.Username)
			assert.Same(oldService, controller.Current())
		})
	}
}

type blockingCardDAVCandidate struct {
	cardDAVListFixture

	discovery carddav.Discovery
	started   chan<- struct{}
	release   <-chan struct{}
}

func (f *blockingCardDAVCandidate) DiscoverConnection(ctx context.Context, _ string) (carddav.Discovery, error) {
	select {
	case f.started <- struct{}{}:
	case <-ctx.Done():
		return carddav.Discovery{}, ctx.Err()
	}
	select {
	case <-f.release:
		return f.discovery, nil
	case <-ctx.Done():
		return carddav.Discovery{}, ctx.Err()
	}
}

func (f *blockingCardDAVCandidate) PersistDiscovery(context.Context, string, string, carddav.Discovery, bool) error {
	return nil
}

func TestCardDAVAccountSaveSerializesCompleteCredentialTransition(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	cfg, st, fixture := savedCardDAVFixture(t)
	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	require.NoError(err)
	firstStarted := make(chan struct{}, 1)
	firstRelease := make(chan struct{})
	secondFactoryCalled := make(chan struct{}, 1)
	first := &blockingCardDAVCandidate{discovery: fixture.discovery, started: firstStarted, release: firstRelease}
	var factoryCalls atomic.Int32
	controller.factory = func(*store.Store, config.CardDAVConfig, string) (cardDAVCandidate, error) {
		if factoryCalls.Add(1) == 1 {
			return first, nil
		}
		secondFactoryCalled <- struct{}{}
		return fixture, nil
	}
	controller.persistDiscovery = func(context.Context, cardDAVCandidate, string, string, carddav.Discovery, bool) error { return nil }
	baseURL, username := cfg.CardDAV.BaseURL, cfg.CardDAV.Username

	results := make(chan error, 2)
	go func() {
		_, saveErr := controller.Save(t.Context(), CardDAVAccountRequest{
			BaseURL: baseURL, Username: username,
			Password: "first-password", Enabled: new(true),
		})
		results <- saveErr
	}()
	select {
	case <-firstStarted:
	case <-time.After(time.Second):
		require.FailNow("first save did not enter discovery")
	}
	go func() {
		_, saveErr := controller.Save(t.Context(), CardDAVAccountRequest{
			BaseURL: baseURL, Username: username,
			Password: "second-password", Enabled: new(true),
		})
		results <- saveErr
	}()
	select {
	case <-secondFactoryCalled:
		assert.Fail("second save entered the transition while the first save was in discovery")
	case <-time.After(50 * time.Millisecond): //nolint:kennlint // deadlinetest: absence check: the first save holds the transition in discovery
	}
	close(firstRelease)
	for range 2 {
		require.NoError(<-results)
	}
	credential, err := carddav.LoadCredential(cfg.TokensDir())
	require.NoError(err)
	assert.Equal("second-password", credential.Password)
}

func TestCardDAVAccountRequiresPasswordWhenConnectionIdentityChanges(t *testing.T) {
	t.Parallel()
	cfg, st, _ := savedCardDAVFixture(t)
	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	require.NoError(t, err)

	_, err = controller.Test(t.Context(), CardDAVAccountRequest{
		BaseURL: "https://new.example/dav", Username: cfg.CardDAV.Username, Enabled: new(true),
	})
	require.ErrorIs(t, err, errCardDAVValidation)
	assert.ErrorContains(t, err, "password")
}

func TestCardDAVAccountTestDoesNotCreateSyncRun(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	cfg, st, candidate := savedCardDAVFixture(t)
	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	require.NoError(err)
	controller.factory = func(*store.Store, config.CardDAVConfig, string) (cardDAVCandidate, error) {
		return candidate, nil
	}

	_, err = controller.Test(t.Context(), CardDAVAccountRequest{
		BaseURL: cfg.CardDAV.BaseURL, Username: cfg.CardDAV.Username,
		Enabled: new(true),
	})
	require.NoError(err)
	runs, err := carddavrepo.New(st.Core()).ListSyncRuns(t.Context(), 10, nil, carddavrecord.AllAccounts)
	require.NoError(err)
	assert.Empty(t, runs)
}

func writeCardDAVMultiStatus(w http.ResponseWriter, body string) {
	_, _ = w.Write([]byte(`<?xml version="1.0"?><D:multistatus xmlns:D="DAV:" xmlns:C="urn:ietf:params:xml:ns:carddav">` + body + `</D:multistatus>`))
}

func fixtureCardDAVFactory(t *testing.T, target *url.URL) cardDAVServiceFactory {
	t.Helper()
	resolver := fixtureCardDAVResolver(t, netip.MustParseAddr("203.0.113.9"))
	dialer := net.Dialer{}
	return func(st *store.Store, configured config.CardDAVConfig, password string) (cardDAVCandidate, error) {
		origin, err := url.Parse(configured.BaseURL)
		if err != nil {
			return nil, fmt.Errorf("parse fixture CardDAV base URL: %w", err)
		}
		client, err := carddav.NewClient(carddav.ClientOptions{CredentialOrigin: origin, Username: configured.Username, Password: password, Resolver: resolver, AllowInsecureCredentials: true, DialContext: func(ctx context.Context, network, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, network, target.Host)
		}})
		if err != nil {
			return nil, err
		}
		return carddav.NewService(st, client), nil
	}
}

func fixtureCardDAVResolver(t *testing.T, address netip.Addr) *net.Resolver {
	t.Helper()
	listener, err := (&net.ListenConfig{}).ListenPacket(t.Context(), "udp4", "127.0.0.1:0")
	require.NoError(t, err)
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		buffer := make([]byte, 512)
		for {
			n, remote, readErr := listener.ReadFrom(buffer)
			if readErr != nil {
				return
			}
			_, _ = listener.WriteTo(fixtureCardDAVDNSResponse(buffer[:n], address), remote)
		}
	}()
	dialer := net.Dialer{}
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, network, _ string) (net.Conn, error) {
		return dialer.DialContext(ctx, network, listener.LocalAddr().String())
	}}
}
func fixtureCardDAVDNSResponse(request []byte, address netip.Addr) []byte {
	questionEnd := 12
	for questionEnd < len(request) && request[questionEnd] != 0 {
		questionEnd += int(request[questionEnd]) + 1
	}
	questionEnd += 5
	response := append([]byte{}, request[:2]...)
	response = append(response, 0x81, 0x80, 0x00, 0x01)
	// #nosec G602 -- questionEnd >= 4 proves both question-type indexes are in bounds.
	if address.Is4() && questionEnd >= 4 && request[questionEnd-4] == 0 && request[questionEnd-3] == 1 {
		response = append(response, 0x00, 0x01)
	} else {
		response = append(response, 0, 0)
	}
	response = append(response, 0, 0, 0, 0)
	response = append(response, request[12:questionEnd]...)
	// #nosec G602 -- questionEnd >= 4 proves both question-type indexes are in bounds.
	if address.Is4() && questionEnd >= 4 && request[questionEnd-4] == 0 && request[questionEnd-3] == 1 {
		response = append(response, 0xc0, 0x0c, 0, 1, 0, 1, 0, 0, 0, 0x3c, 0, 4)
		response = append(response, address.AsSlice()...)
	}
	return response
}

type cardDAVListFixture struct{ conflict carddavrecord.Conflict }

func (f cardDAVListFixture) Sync(context.Context, carddav.SyncOptions) (carddav.SyncResult, error) {
	return carddav.SyncResult{}, nil
}
func (f cardDAVListFixture) ListBooks(context.Context) ([]carddavrecord.AddressBook, error) {
	return nil, nil
}
func (f cardDAVListFixture) SetBookRoles(context.Context, int64, carddav.BookRoles) error { return nil }
func (f cardDAVListFixture) PublicationView(context.Context, int64) (*carddav.PublicationView, error) {
	return &carddav.PublicationView{PersonID: 7, State: carddav.PublicationUnpublished}, nil
}
func (f cardDAVListFixture) PublishPerson(context.Context, int64) error { return nil }
func (f cardDAVListFixture) PreviewPublication(context.Context, int64) (*carddav.PublicationPreview, error) {
	return &carddav.PublicationPreview{PersonID: 7, Kind: carddav.PublicationReviewCurrent}, nil
}
func (f cardDAVListFixture) PublishReviewedPerson(context.Context, int64, string) error { return nil }
func (f cardDAVListFixture) UnpublishPersonWithOptions(context.Context, int64, carddav.UnpublishOptions) error {
	return nil
}
func (f cardDAVListFixture) ListConflicts(context.Context) ([]carddavrecord.Conflict, error) {
	return []carddavrecord.Conflict{f.conflict}, nil
}
func (f cardDAVListFixture) GetConflict(context.Context, int64) (*carddavrecord.Conflict, error) {
	conflict := f.conflict
	return &conflict, nil
}
func (f cardDAVListFixture) ListConflictViews(context.Context) ([]carddav.ConflictListItem, error) {
	state := carddav.ConflictSidePresent
	if f.conflict.LocalTombstone {
		state = carddav.ConflictSideDeleted
	}
	return []carddav.ConflictListItem{{
		ID: f.conflict.ID, AddressBook: carddav.AddressBookIdentity{ID: f.conflict.AddressBookID, Name: "Personal"},
		Status: f.conflict.Status, LocalState: state, RemoteState: carddav.ConflictSidePresent,
		AllowedResolutions: []carddav.ResolutionChoice{carddav.ResolutionKeepLocal, carddav.ResolutionKeepRemote},
	}}, nil
}
func (f cardDAVListFixture) GetConflictView(context.Context, int64) (*carddav.ConflictDetail, error) {
	return &carddav.ConflictDetail{
		ID: f.conflict.ID, AddressBook: carddav.AddressBookIdentity{ID: f.conflict.AddressBookID, Name: "Personal"},
		Status:             f.conflict.Status,
		Base:               carddav.ContactSummary{State: carddav.ConflictSideUnavailable, Emails: []string{}, Phones: []string{}},
		Local:              carddav.ContactSummary{State: carddav.ConflictSidePresent, DisplayName: "Alice Local", Emails: []string{}, Phones: []string{}},
		Remote:             carddav.ContactSummary{State: carddav.ConflictSidePresent, DisplayName: "Alice Remote", Emails: []string{}, Phones: []string{}},
		AllowedResolutions: []carddav.ResolutionChoice{carddav.ResolutionKeepLocal, carddav.ResolutionKeepRemote},
	}, nil
}
func (f cardDAVListFixture) ResolveConflictWithOptions(context.Context, int64, carddav.ResolutionChoice, carddav.ResolveConflictOptions) error {
	return errors.New("unused")
}

func TestCardDAVConflictListNeverExposesSnapshots(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)

	controller := &CardDAVController{service: cardDAVListFixture{conflict: carddavrecord.Conflict{ID: 7, AddressBookID: 2, Href: "/books/personal/alice.vcf", Status: carddavrecord.ConflictUnresolved, LocalBody: []byte("private-local-card"), RemoteBody: []byte("private-remote-card")}}}
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Store: &mockStore{}, Logger: testLogger(), CardDAV: controller})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/carddav/conflicts", nil)
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	assert.NotContains(resp.Body.String(), "private-local-card")
	assert.NotContains(resp.Body.String(), "private-remote-card")
	assert.Contains(resp.Body.String(), `"id":7`)
}

func TestCardDAVConflictDetailExposesOnlyRequestedSnapshots(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	conflict := carddavrecord.Conflict{
		ID: 7, AddressBookID: 2, Href: "/books/personal/alice.vcf",
		Status:     carddavrecord.ConflictUnresolved,
		LocalBody:  []byte("BEGIN:VCARD\r\nFN:Alice Local\r\nEND:VCARD\r\n"),
		RemoteBody: []byte("BEGIN:VCARD\r\nFN:Alice Remote\r\nEND:VCARD\r\n"),
	}
	resp := cardDAVRouteResponse(t, cardDAVListFixture{conflict: conflict}, http.MethodGet,
		"/api/v1/carddav/conflicts/7", "")

	require.Equal(http.StatusOK, resp.Code, resp.Body.String())
	assert.Contains(resp.Body.String(), "Alice Local")
	assert.Contains(resp.Body.String(), "Alice Remote")
	assert.NotContains(resp.Body.String(), "href")
	assert.Contains(resp.Body.String(), `"address_book":{"id":2,"name":"Personal"}`)
}

func TestCardDAVConflictResolutionReturnsOnlyResolvedIdentity(t *testing.T) {
	t.Parallel()
	resp := cardDAVRouteResponse(t, cardDAVErrorFixture{}, http.MethodPost,
		"/api/v1/carddav/conflicts/7/resolve", `{"choice":"keep_remote"}`)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	assert.JSONEq(t, `{"id":7,"status":"resolved","resolution":"keep_remote"}`, resp.Body.String())
}

type cardDAVResolveCountFixture struct {
	cardDAVErrorFixture

	calls  int
	choice carddav.ResolutionChoice
	err    error
}

func (f *cardDAVResolveCountFixture) ResolveConflictWithOptions(_ context.Context, _ int64, choice carddav.ResolutionChoice, _ carddav.ResolveConflictOptions) error {
	f.calls++
	f.choice = choice
	return f.err
}

func TestCardDAVConflictResolutionIsOneStrictMutationWithTypedStaleResponse(t *testing.T) {
	t.Parallel()
	require := require.New(t)
	assert := assert.New(t)
	service := &cardDAVResolveCountFixture{err: carddavrecord.ErrConflictStale}
	resp := cardDAVRouteResponse(t, service, http.MethodPost,
		"/api/v1/carddav/conflicts/7/resolve", `{"choice":"keep_local"}`)
	require.Equal(http.StatusConflict, resp.Code, resp.Body.String())
	assert.JSONEq(`{"error":"carddav_conflict_stale","message":"CardDAV conflict changed; refresh before trying again"}`, resp.Body.String())
	assert.Equal(1, service.calls)
	assert.Equal(carddav.ResolutionKeepLocal, service.choice)

	resp = cardDAVRouteResponse(t, service, http.MethodPost,
		"/api/v1/carddav/conflicts/7/resolve", `{"choice":"keep_local","retry":true}`)
	require.Equal(http.StatusBadRequest, resp.Code, resp.Body.String())
	assert.Equal(1, service.calls, "unknown request fields must be rejected before the service")

	resp = cardDAVRouteResponse(t, service, http.MethodPost,
		"/api/v1/carddav/conflicts/7/resolve", `{"choice":"keep_local"}{"choice":"keep_remote"}`)
	require.Equal(http.StatusBadRequest, resp.Code, resp.Body.String())
	assert.Equal(1, service.calls, "trailing JSON must be rejected before the service")
}

func TestCardDAVMutationPendingErrorsHaveStable409Codes(t *testing.T) {
	t.Parallel()
	tests := []struct {
		name    string
		err     error
		code    string
		message string
	}{
		{name: "ambiguous resource", err: carddavrecord.ErrResourceAmbiguous, code: "carddav_resource_ambiguous", message: "This person has more than one card in this address book. Split the merge that added the extra one (History, or msgvault person split). If there isn't one, delete the extra card and sync."},
		{name: "conflict pending", err: carddav.ErrCardDAVConflictPending, code: "carddav_conflict_pending"},
		{name: "publication pending", err: carddavrecord.ErrPublicationPending, code: "carddav_publication_pending"},
		{name: "inference review required", err: store.ErrCardDAVInferenceReviewRequired, code: "carddav_inference_review_required"},
		{name: "review stale", err: store.ErrCardDAVReviewStale, code: "carddav_review_stale"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := cardDAVRouteResponse(t, cardDAVErrorFixture{mutateErr: tt.err}, http.MethodPost,
				"/api/v1/carddav/publications/7", "")
			require.Equal(t, http.StatusConflict, resp.Code, resp.Body.String())
			assert.Contains(t, resp.Body.String(), `"error":"`+tt.code+`"`)
			if tt.message != "" {
				assert.Contains(t, resp.Body.String(), tt.message)
			}
		})
	}
}

func TestCardDAVPublicationTooLargeResponses(t *testing.T) {
	t.Parallel()
	document := OpenAPIDocument()
	for _, route := range []struct {
		method, suffix, body string
	}{
		{http.MethodPost, "", ""},
		{http.MethodGet, "/preview", ""},
		{http.MethodPost, "/approve", `{"approval_token":"token-1"}`},
	} {
		t.Run(route.method+route.suffix, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			service := cardDAVErrorFixture{
				mutateErr: carddav.ErrCardDAVPreviewTooLarge, previewErr: carddav.ErrCardDAVPreviewTooLarge,
			}
			resp := cardDAVRouteResponse(t, service, route.method,
				"/api/v1/carddav/publications/7"+route.suffix, route.body)
			require.Equal(http.StatusRequestEntityTooLarge, resp.Code, resp.Body.String())
			assert.Contains(resp.Body.String(), `"error":"carddav_preview_too_large"`)
			if route.method == http.MethodPost {
				tooLarge := &carddav.ContactTooLargeError{PersonID: 7, Err: errors.Join(carddav.ErrMicrosoftContactTooLarge, &carddav.StatusError{StatusCode: http.StatusRequestEntityTooLarge})}
				resp = cardDAVRouteResponse(t, cardDAVErrorFixture{mutateErr: tooLarge}, route.method,
					"/api/v1/carddav/publications/7"+route.suffix, route.body)
				require.Equal(http.StatusRequestEntityTooLarge, resp.Code, resp.Body.String())
				assert.Contains(resp.Body.String(), `"error":"microsoft_contact_too_large"`)
				assert.Contains(resp.Body.String(), operations.MicrosoftContactTooLargeMessage(7))
			}
			path := document.Paths["/api/v1/carddav/publications/{person_id}"+route.suffix]
			require.NotNil(path)
			operation := path.Post
			if route.method == http.MethodGet {
				operation = path.Get
			}
			require.NotNil(operation)
			assert.Contains(operation.Responses, "413")
		})
	}
	t.Run("POST sync", func(t *testing.T) {
		require := require.New(t)
		assert := assert.New(t)
		tooLarge := &carddav.ContactTooLargeError{PersonID: 7, Err: carddav.ErrMicrosoftContactTooLarge}
		resp := cardDAVRouteResponse(t, cardDAVErrorFixture{syncErr: tooLarge}, http.MethodPost, "/api/v1/carddav/sync", `{}`)
		require.Equal(http.StatusRequestEntityTooLarge, resp.Code, resp.Body.String())
		assert.Contains(resp.Body.String(), `"error":"microsoft_contact_too_large"`)
		assert.Contains(resp.Body.String(), operations.FixedPublicError(operations.PublicErrorMicrosoftContactTooLarge).Message)
		assert.NotContains(resp.Body.String(), "Person 7")
		path := document.Paths["/api/v1/carddav/sync"]
		require.NotNil(path)
		require.NotNil(path.Post)
		assert.Contains(path.Post.Responses, "413")
	})
}

func TestCardDAVPublicationPreviewAndApprovalRoutes(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	conflictID := int64(3)
	preview := &carddav.PublicationPreview{
		PersonID: 7, AddressBook: carddav.AddressBookIdentity{ID: 2, Name: "Personal"},
		Kind: carddav.PublicationReviewConflict, VCard: "BEGIN:VCARD\r\nEND:VCARD\r\n",
		ApprovalToken: "token-1", ReviewRequired: true, ConflictID: &conflictID,
	}
	approved := ""
	service := cardDAVErrorFixture{
		preview: preview, approved: &approved,
		publication: &carddav.PublicationView{PersonID: 7, State: carddav.PublicationConflict, Desired: true, ConflictID: &conflictID},
	}

	resp := cardDAVRouteResponse(t, service, http.MethodGet, "/api/v1/carddav/publications/7/preview", "")
	require.Equal(http.StatusOK, resp.Code, resp.Body.String())
	assert.JSONEq(`{"person_id":7,"address_book":{"id":2,"name":"Personal"},"kind":"conflict","vcard":"BEGIN:VCARD\r\nEND:VCARD\r\n","approval_token":"token-1","review_required":true,"conflict_id":3}`, resp.Body.String())

	resp = cardDAVRouteResponse(t, service, http.MethodPost, "/api/v1/carddav/publications/7/approve", `{"approval_token":"token-1"}`)
	require.Equal(http.StatusOK, resp.Code, resp.Body.String())
	assert.Equal("token-1", approved)
	assert.JSONEq(`{"person_id":7,"state":"conflict","desired":true,"conflict_id":3}`, resp.Body.String())

	resp = cardDAVRouteResponse(t, service, http.MethodPost, "/api/v1/carddav/publications/7/approve", `{"approval_token":""}`)
	assert.Equal(http.StatusBadRequest, resp.Code, resp.Body.String())
	resp = cardDAVRouteResponse(t, service, http.MethodPost, "/api/v1/carddav/publications/7/approve", `{}`)
	assert.Equal(http.StatusBadRequest, resp.Code, resp.Body.String())

	resp = cardDAVRouteResponse(t, cardDAVErrorFixture{previewErr: store.ErrCardDAVReviewStale}, http.MethodGet, "/api/v1/carddav/publications/7/preview", "")
	assert.Equal(http.StatusConflict, resp.Code, resp.Body.String())
	assert.Contains(resp.Body.String(), `"error":"carddav_review_stale"`)
	resp = cardDAVRouteResponse(t, cardDAVErrorFixture{previewErr: store.ErrPersonNotFound}, http.MethodGet, "/api/v1/carddav/publications/7/preview", "")
	assert.Equal(http.StatusNotFound, resp.Code, resp.Body.String())
}

type cardDAVErrorFixture struct {
	cardDAVListFixture

	books          []carddavrecord.AddressBook
	booksErr       error
	rolesErr       error
	publication    *carddav.PublicationView
	pubErr         error
	mutateErr      error
	preview        *carddav.PublicationPreview
	previewErr     error
	approved       *string
	unpublishOpts  *carddav.UnpublishOptions
	conflictDetail *carddav.ConflictDetail
	conflictErr    error
	resolveOpts    *carddav.ResolveConflictOptions
	resolveErr     error
	syncResult     carddav.SyncResult
	syncErr        error
}

func (f cardDAVErrorFixture) Sync(context.Context, carddav.SyncOptions) (carddav.SyncResult, error) {
	return f.syncResult, f.syncErr
}

func (f cardDAVErrorFixture) ListBooks(context.Context) ([]carddavrecord.AddressBook, error) {
	return f.books, f.booksErr
}
func (f cardDAVErrorFixture) SetBookRoles(context.Context, int64, carddav.BookRoles) error {
	return f.rolesErr
}
func (f cardDAVErrorFixture) PublicationView(context.Context, int64) (*carddav.PublicationView, error) {
	return f.publication, f.pubErr
}
func (f cardDAVErrorFixture) PublishPerson(context.Context, int64) error { return f.mutateErr }
func (f cardDAVErrorFixture) PreviewPublication(context.Context, int64) (*carddav.PublicationPreview, error) {
	return f.preview, f.previewErr
}
func (f cardDAVErrorFixture) PublishReviewedPerson(_ context.Context, _ int64, token string) error {
	if f.approved != nil {
		*f.approved = token
	}
	return f.mutateErr
}
func (f cardDAVErrorFixture) UnpublishPersonWithOptions(_ context.Context, _ int64, opts carddav.UnpublishOptions) error {
	if f.unpublishOpts != nil {
		*f.unpublishOpts = opts
	}
	return f.mutateErr
}
func (f cardDAVErrorFixture) GetConflictView(context.Context, int64) (*carddav.ConflictDetail, error) {
	if f.conflictErr != nil {
		return nil, f.conflictErr
	}
	if f.conflictDetail != nil {
		return f.conflictDetail, nil
	}
	return f.cardDAVListFixture.GetConflictView(context.Background(), 0)
}
func (f cardDAVErrorFixture) ResolveConflictWithOptions(_ context.Context, _ int64, _ carddav.ResolutionChoice, opts carddav.ResolveConflictOptions) error {
	if f.resolveOpts != nil {
		*f.resolveOpts = opts
	}
	return f.resolveErr
}

func cardDAVRouteResponse(t *testing.T, service CardDAVOperations, method, path, body string) *httptest.ResponseRecorder {
	t.Helper()
	controller := &CardDAVController{service: service}
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Store: &mockStore{}, Logger: testLogger(), CardDAV: controller})
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp := httptest.NewRecorder()
	srv.Router().ServeHTTP(resp, req)
	return resp
}

func TestCardDAVRoleRefusalReportsMissingPrivilege(t *testing.T) {
	st := testutil.NewTestStore(t)
	_, books, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{
		BaseURL: "https://contacts.example/dav", Username: "alice",
		PrincipalURL: "https://contacts.example/principal/", HomeURL: "https://contacts.example/books/",
		Books: []store.CardDAVDiscoveredBook{{CanonicalURL: "https://contacts.example/books/live/", CanCreate: new(true), CanUpdate: new(true), CanDelete: new(false)}},
	})
	require.NoError(t, err)
	require.Len(t, books, 1)
	err = st.SetCardDAVBookRolesContext(t.Context(), books[0].ID, store.CardDAVBookRoles{IsSubscribed: true, IsWriteTarget: true}, nil)
	require.ErrorIs(t, err, store.ErrCardDAVReadOnlyAddressBook)
	resp := cardDAVRouteResponse(t, cardDAVErrorFixture{rolesErr: fmt.Errorf("private detail: %w", err)}, http.MethodPatch, fmt.Sprintf("/api/v1/carddav/books/%d", books[0].ID), `{"write_target":true,"subscribed":true,"lookup_source":false}`)
	assert.Equal(t, http.StatusConflict, resp.Code)
	assert.JSONEq(t, `{"error":"conflict","message":"CardDAV address book is read-only: server does not grant DAV:unbind"}`, resp.Body.String())
}

func TestCardDAVRoutesMapValidationMissingConflictAndStorageStatuses(t *testing.T) {
	t.Parallel()
	const roles = `{"write_target":false,"subscribed":true,"lookup_source":false}`
	tests := []struct {
		name, method, path, body string
		code, message            string
		service                  CardDAVOperations
		want                     int
	}{
		{name: "role required fields", method: http.MethodPatch, path: "/api/v1/carddav/books/7", body: `{"subscribed":true}`, service: cardDAVErrorFixture{}, want: http.StatusBadRequest},
		{name: "chat handles without target", method: http.MethodPatch, path: "/api/v1/carddav/books/7", body: `{"write_target":false,"subscribed":false,"lookup_source":false,"chat_handles":true}`, service: cardDAVErrorFixture{rolesErr: store.ErrCardDAVChatHandlesTarget}, want: http.StatusBadRequest, code: "bad_request", message: "chat_handles requires write_target and subscribed"},
		{name: "role missing", method: http.MethodPatch, path: "/api/v1/carddav/books/7", body: roles, service: cardDAVErrorFixture{rolesErr: store.ErrCardDAVAddressBookNotFound}, want: http.StatusNotFound, code: "not_found", message: "CardDAV address book not found"},
		{name: "write target requires subscription", method: http.MethodPatch, path: "/api/v1/carddav/books/7", body: roles, service: cardDAVErrorFixture{rolesErr: store.ErrCardDAVWriteTargetSubscribed}, want: http.StatusConflict, code: "conflict", message: "CardDAV write target must remain subscribed"},
		{name: "role conflict", method: http.MethodPatch, path: "/api/v1/carddav/books/7", body: roles, service: cardDAVErrorFixture{rolesErr: store.ErrCardDAVReadOnlyAddressBook}, want: http.StatusConflict},
		{name: "role pending mutation", method: http.MethodPatch, path: "/api/v1/carddav/books/7", body: roles, service: cardDAVErrorFixture{rolesErr: store.ErrCardDAVRoleChangePending}, want: http.StatusConflict},
		{name: "role partial expectation", method: http.MethodPatch, path: "/api/v1/carddav/books/7", body: `{"write_target":false,"subscribed":true,"lookup_source":false,"expected":{"subscribed":true}}`, service: cardDAVErrorFixture{}, want: http.StatusBadRequest},
		{name: "role negative expected target", method: http.MethodPatch, path: "/api/v1/carddav/books/7", body: `{"write_target":false,"subscribed":true,"lookup_source":false,"expected":{"subscribed":true,"lookup_source":false,"write_target_book_id":-1}}`, service: cardDAVErrorFixture{}, want: http.StatusBadRequest},
		{name: "unpublish invalid expected book", method: http.MethodDelete, path: "/api/v1/carddav/publications/7?expected_address_book_id=0", service: cardDAVErrorFixture{}, want: http.StatusBadRequest},
		{name: "unpublish empty expected card etag", method: http.MethodDelete, path: "/api/v1/carddav/publications/7?expected_card_etag=", service: cardDAVErrorFixture{}, want: http.StatusBadRequest},
		{name: "unpublish invalid discard flag", method: http.MethodDelete, path: "/api/v1/carddav/publications/7?discard_unsaved_details=maybe", service: cardDAVErrorFixture{}, want: http.StatusBadRequest, code: "invalid_discard_unsaved_details", message: `query parameter "discard_unsaved_details" must be a boolean, got "maybe"`},
		{name: "unpublish publication changed", method: http.MethodDelete, path: "/api/v1/carddav/publications/7?expected_address_book_id=3", service: cardDAVErrorFixture{mutateErr: carddavrecord.ErrPublicationChanged}, want: http.StatusConflict, code: "carddav_publication_changed", message: "CardDAV publication changed; read it again before retrying"},
		{name: "unpublish unsaved card details", method: http.MethodDelete, path: "/api/v1/carddav/publications/7", service: cardDAVErrorFixture{mutateErr: &carddav.UnsavedCardDetailsError{Details: []string{"birthday", "photo"}, CardETag: `"etag-1"`}}, want: http.StatusConflict, code: "carddav_unsaved_card_details", message: "Unpublishing deletes card details that msgvault does not keep in this profile: birthday, photo. Export or copy them from your address book first, or read unsaved_card_details_etag and retry with discard_unsaved_details=true and expected_card_etag."},
		{name: "conflict keep_local unsaved card details", method: http.MethodPost, path: "/api/v1/carddav/conflicts/7/resolve", body: `{"choice":"keep_local"}`, service: cardDAVErrorFixture{resolveErr: &carddav.UnsavedCardDetailsError{Details: []string{"birthday", "email label"}}}, want: http.StatusConflict, code: "carddav_unsaved_card_details", message: "Keeping the local version deletes card details that msgvault does not keep in this profile: birthday, email label. Export or copy them from your address book first, or retry with expected_review_revision and discard_unsaved_details=true."},
		{name: "role state changed", method: http.MethodPatch, path: "/api/v1/carddav/books/7", body: `{"write_target":false,"subscribed":true,"lookup_source":false,"expected":{"subscribed":false,"lookup_source":false,"write_target_book_id":3}}`, service: cardDAVErrorFixture{rolesErr: store.ErrCardDAVRolesChanged}, want: http.StatusConflict, code: "carddav_roles_changed", message: "CardDAV address book roles changed; read the books again before retrying"},
		{name: "role follow-up storage", method: http.MethodPatch, path: "/api/v1/carddav/books/7", body: roles, service: cardDAVErrorFixture{booksErr: errors.New("database unavailable")}, want: http.StatusInternalServerError},
		{name: "publication person missing", method: http.MethodGet, path: "/api/v1/carddav/publications/7", service: cardDAVErrorFixture{pubErr: store.ErrPersonNotFound}, want: http.StatusNotFound},
		{name: "person missing", method: http.MethodPost, path: "/api/v1/carddav/publications/7", service: cardDAVErrorFixture{mutateErr: store.ErrPersonNotFound}, want: http.StatusNotFound},
		{name: "publication follow-up missing", method: http.MethodPost, path: "/api/v1/carddav/publications/7", service: cardDAVErrorFixture{pubErr: carddavrecord.ErrPublicationNotFound}, want: http.StatusInternalServerError},
		{name: "conflict detail missing", method: http.MethodGet, path: "/api/v1/carddav/conflicts/7", service: cardDAVErrorFixture{conflictErr: carddavrecord.ErrConflictNotFound}, want: http.StatusNotFound},
		{name: "resolution validation", method: http.MethodPost, path: "/api/v1/carddav/conflicts/7/resolve", body: `{"choice":"invalid"}`, service: cardDAVErrorFixture{resolveErr: carddav.ErrInvalidResolutionChoice}, want: http.StatusBadRequest},
		{name: "conflict missing", method: http.MethodPost, path: "/api/v1/carddav/conflicts/7/resolve", body: `{"choice":"keep_remote"}`, service: cardDAVErrorFixture{resolveErr: carddavrecord.ErrConflictNotFound}, want: http.StatusNotFound},
		{name: "conflict stale", method: http.MethodPost, path: "/api/v1/carddav/conflicts/7/resolve", body: `{"choice":"keep_remote"}`, service: cardDAVErrorFixture{resolveErr: carddavrecord.ErrConflictStale}, want: http.StatusConflict},
		{name: "remote protected", method: http.MethodPost, path: "/api/v1/carddav/conflicts/7/resolve", body: `{"choice":"keep_remote"}`, service: cardDAVErrorFixture{resolveErr: fmt.Errorf("%w: private detail", carddavrecord.ErrRemoteProtected)}, want: http.StatusConflict, code: "carddav_remote_protected", message: "The remote card would overwrite a value added in msgvault or another address book. Keep local, or restore that value in the address book and sync again."},
		{name: "remote invalid", method: http.MethodPost, path: "/api/v1/carddav/conflicts/7/resolve", body: `{"choice":"keep_remote"}`, service: cardDAVErrorFixture{resolveErr: fmt.Errorf("%w: private detail", carddavrecord.ErrRemoteInvalid)}, want: http.StatusConflict, code: "carddav_remote_invalid", message: "The remote card has values that cannot be published, such as an invalid preference or location. Fix them in the address book and sync again, or keep local."},
		{name: "conflict storage", method: http.MethodPost, path: "/api/v1/carddav/conflicts/7/resolve", body: `{"choice":"keep_remote"}`, service: cardDAVErrorFixture{resolveErr: errors.New("database unavailable")}, want: http.StatusInternalServerError},
		{name: "sync stale", method: http.MethodPost, path: "/api/v1/carddav/sync", body: `{}`, service: cardDAVErrorFixture{syncErr: carddavrecord.ErrStalePlan}, want: http.StatusConflict},
		{name: "sync already active", method: http.MethodPost, path: "/api/v1/carddav/sync", body: `{}`, service: cardDAVErrorFixture{syncErr: carddavrepo.ErrSyncActive}, want: http.StatusConflict},
		{name: "sync retry gate", method: http.MethodPost, path: "/api/v1/carddav/sync", body: `{}`, service: cardDAVErrorFixture{syncErr: carddavrecord.ErrRetryAfter}, want: http.StatusServiceUnavailable},
		{name: "sync storage", method: http.MethodPost, path: "/api/v1/carddav/sync", body: `{}`, service: cardDAVErrorFixture{syncErr: errors.New("database unavailable")}, want: http.StatusInternalServerError},
		{name: "sync upstream", method: http.MethodPost, path: "/api/v1/carddav/sync", body: `{}`, service: cardDAVErrorFixture{syncErr: &carddav.StatusError{StatusCode: http.StatusBadGateway}}, want: http.StatusBadGateway},
		{name: "sync upstream rate limit", method: http.MethodPost, path: "/api/v1/carddav/sync", body: `{}`, service: cardDAVErrorFixture{syncErr: &carddav.StatusError{StatusCode: http.StatusTooManyRequests, RetryAfter: 17 * time.Second}}, want: http.StatusServiceUnavailable},
		{name: "zero id", method: http.MethodGet, path: "/api/v1/carddav/publications/0", service: cardDAVErrorFixture{}, want: http.StatusBadRequest},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			resp := cardDAVRouteResponse(t, tt.service, tt.method, tt.path, tt.body)
			assert.Equal(t, tt.want, resp.Code, resp.Body.String())
			if tt.code != "" {
				assert.JSONEq(t, fmt.Sprintf(`{"error":%q,"message":%q}`, tt.code, tt.message), resp.Body.String())
			}
		})
	}
}

func TestCardDAVRetryGateResponseCarriesSafeRetryAfter(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)

	_, st, _ := savedCardDAVFixture(t)
	retryAt := time.Now().UTC().Add(90 * time.Second)
	require.NoError(carddavrepo.New(st.Core()).SetRetryAfter(t.Context(), retryAt, carddavrecord.DefaultAccountID))
	controller := &CardDAVController{
		store:   st,
		service: cardDAVErrorFixture{syncErr: carddavrecord.ErrRetryAfter},
	}
	srv := NewServerWithOptions(ServerOptions{
		Config: &config.Config{}, Store: &mockStore{}, Logger: testLogger(), CardDAV: controller,
	})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/carddav/sync", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()

	srv.Router().ServeHTTP(resp, req)

	require.Equal(http.StatusServiceUnavailable, resp.Code, resp.Body.String())
	retrySeconds, err := strconv.ParseInt(resp.Header().Get("Retry-After"), 10, 64)
	require.NoError(err)
	assert.GreaterOrEqual(retrySeconds, int64(1))
	assert.LessOrEqual(retrySeconds, int64(90))
}

func TestCardDAVFreshRateLimitsMapToServiceUnavailableWithRetryAfter(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	require := require.New(t)
	srv := &Server{}
	statusErr := &carddav.StatusError{
		StatusCode: http.StatusTooManyRequests, RetryAfter: 17 * time.Second,
	}

	operation := httptest.NewRecorder()
	srv.writeCardDAVOperationError(operation, statusErr, "CardDAV sync failed")
	require.Equal(http.StatusServiceUnavailable, operation.Code, operation.Body.String())
	assert.Equal("17", operation.Header().Get("Retry-After"))

	account := httptest.NewRecorder()
	srv.writeCardDAVAccountError(account,
		errors.Join(errCardDAVUpstream, statusErr), "CardDAV discovery failed")
	require.Equal(http.StatusServiceUnavailable, account.Code, account.Body.String())
	assert.Equal("17", account.Header().Get("Retry-After"))
}

func TestCardDAVAccountTestMapsValidationAndUpstreamFailures(t *testing.T) {
	t.Parallel()
	st := testutil.NewTestStore(t)
	candidate := &controlledCardDAVCandidate{discover: errors.New("remote unavailable")}
	controller := &CardDAVController{cfg: &config.Config{HomeDir: t.TempDir()}, store: st}
	controller.factory = func(*store.Store, config.CardDAVConfig, string) (cardDAVCandidate, error) { return candidate, nil }
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Store: &mockStore{}, Logger: testLogger(), CardDAV: controller})

	for _, tc := range []struct {
		name, body string
		want       int
	}{
		{name: "validation", body: `{"base_url":"","username":"alice","password":"secret"}`, want: http.StatusBadRequest},
		{name: "enabled required", body: `{"base_url":"https://contacts.example/dav","username":"alice","password":"secret"}`, want: http.StatusBadRequest},
		{name: "upstream", body: `{"base_url":"https://contacts.example/dav","username":"alice","password":"secret","enabled":true}`, want: http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/carddav/account/test", strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			resp := httptest.NewRecorder()
			srv.Router().ServeHTTP(resp, req)
			assert.Equal(t, tc.want, resp.Code, resp.Body.String())
		})
	}
}

func TestCardDAVAccountChangeOwnershipErrorsMapConflict(t *testing.T) {
	t.Parallel()
	srv := &Server{}
	for _, err := range []error{
		carddavrecord.ErrCredentialChangePending,
		carddavrecord.ErrIdentityChangeOwned,
		config.ErrConfigConflict,
	} {
		resp := httptest.NewRecorder()
		srv.writeCardDAVAccountError(resp, err, "CardDAV account change blocked")
		assert.Equal(t, http.StatusConflict, resp.Code, resp.Body.String())
	}
}

func TestCardDAVAccountTestMapsCredentialStorageFailure(t *testing.T) {
	t.Parallel()
	cfg, st, _ := savedCardDAVFixture(t)
	controller, err := NewCardDAVController(cfg, st, slog.New(slog.DiscardHandler))
	require.NoError(t, err)
	controller.loadCredential = func(string) (carddav.Credential, error) {
		return carddav.Credential{}, errors.New("database-backed credential lookup unavailable")
	}
	srv := NewServerWithOptions(ServerOptions{Config: &config.Config{}, Store: &mockStore{}, Logger: testLogger(), CardDAV: controller})
	req := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/carddav/account/test", strings.NewReader(`{
		"base_url":"https://old.example/dav","username":"old-user","enabled":true
	}`))
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()

	srv.Router().ServeHTTP(resp, req)

	assert.Equal(t, http.StatusInternalServerError, resp.Code, resp.Body.String())
}

func TestCardDAVSyncResponseUsesLowercaseJSONFields(t *testing.T) {
	t.Parallel()
	resp := cardDAVRouteResponse(t, cardDAVErrorFixture{syncResult: carddav.SyncResult{
		Books: 1, Created: 2, Updated: 3, Removed: 4,
	}}, http.MethodPost, "/api/v1/carddav/sync", `{}`)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	assert.JSONEq(t, `{"books":1,"created":2,"updated":3,"removed":4}`, resp.Body.String())
}

type cardDAVSyncOptionsFixture struct {
	cardDAVListFixture

	options carddav.SyncOptions
}

func (f *cardDAVSyncOptionsFixture) Sync(_ context.Context, options carddav.SyncOptions) (carddav.SyncResult, error) {
	f.options = options
	return carddav.SyncResult{}, nil
}

func TestCardDAVSyncRouteMarksRunManual(t *testing.T) {
	t.Parallel()
	service := &cardDAVSyncOptionsFixture{}
	resp := cardDAVRouteResponse(t, service, http.MethodPost, "/api/v1/carddav/sync", `{"full":true}`)
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	assert.True(t, service.options.Full)
	assert.Equal(t, carddavrepo.SyncTriggerManual, service.options.Trigger)
}

func TestCardDAVPublicationStateRouteRequiresAuthAndReturnsState(t *testing.T) {
	t.Parallel()
	assert := assert.New(t)
	controller := &CardDAVController{service: cardDAVErrorFixture{publication: &carddav.PublicationView{
		PersonID: 11, State: carddav.PublicationPending, Desired: true,
		PendingOperation: carddavrecord.MutationCreate,
		AddressBook:      &carddav.AddressBookIdentity{ID: 2, Name: "Personal"},
	}}}
	cfg := &config.Config{Server: config.ServerConfig{APIKey: "synthetic-api-key"}}
	srv := NewServerWithOptions(ServerOptions{Config: cfg, Store: &mockStore{}, Logger: testLogger(), CardDAV: controller})

	unauthorized := httptest.NewRecorder()
	srv.Router().ServeHTTP(unauthorized, httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/carddav/publications/11", nil))
	assert.Equal(http.StatusUnauthorized, unauthorized.Code)

	req := httptest.NewRequestWithContext(t.Context(), http.MethodGet, "/api/v1/carddav/publications/11", nil)
	req.Header.Set("X-Api-Key", "synthetic-api-key")
	authorized := httptest.NewRecorder()
	srv.Router().ServeHTTP(authorized, req)
	require.Equal(t, http.StatusOK, authorized.Code, authorized.Body.String())
	assert.JSONEq(`{"person_id":11,"state":"pending","desired":true,"pending_operation":"create","address_book":{"id":2,"name":"Personal"}}`, authorized.Body.String())
	assert.NotContains(authorized.Body.String(), "href")
}

func TestCardDAVUnpublishReturnsDesiredFalseWhenPublicationIsGone(t *testing.T) {
	t.Parallel()
	resp := cardDAVRouteResponse(t, cardDAVErrorFixture{
		publication: &carddav.PublicationView{PersonID: 11, State: carddav.PublicationUnpublished},
	}, http.MethodDelete, "/api/v1/carddav/publications/11", "")
	require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
	assert.JSONEq(t, `{"person_id":11,"state":"unpublished","desired":false}`, resp.Body.String())
}

func TestCardDAVPublicationExposesUnsavedDetailsAndForwardsDiscardFlag(t *testing.T) {
	t.Parallel()
	getResp := cardDAVRouteResponse(t, cardDAVErrorFixture{
		publication: &carddav.PublicationView{
			PersonID:               11,
			State:                  carddav.PublicationPublished,
			Desired:                true,
			UnsavedCardDetails:     []string{"birthday", "note"},
			UnsavedCardDetailsETag: `"etag-1"`,
		},
	}, http.MethodGet, "/api/v1/carddav/publications/11", "")
	require.Equal(t, http.StatusOK, getResp.Code, getResp.Body.String())
	assert.JSONEq(t, `{"person_id":11,"state":"published","desired":true,"unsaved_card_details":["birthday","note"],"unsaved_card_details_etag":"\"etag-1\""}`, getResp.Body.String())

	var seen carddav.UnpublishOptions
	delResp := cardDAVRouteResponse(t, cardDAVErrorFixture{
		unpublishOpts: &seen,
		publication:   &carddav.PublicationView{PersonID: 11, State: carddav.PublicationUnpublished},
	}, http.MethodDelete, `/api/v1/carddav/publications/11?expected_address_book_id=3&discard_unsaved_details=true&expected_card_etag=%22etag-1%22`, "")
	require.Equal(t, http.StatusOK, delResp.Code, delResp.Body.String())
	assert.Equal(t, carddav.UnpublishOptions{
		ExpectedAddressBookID: 3,
		DiscardUnsavedDetails: true,
		ExpectedCardETag:      `"etag-1"`,
	}, seen)

	var seenResolve carddav.ResolveConflictOptions
	resolveResp := cardDAVRouteResponse(t, cardDAVErrorFixture{
		resolveOpts: &seenResolve,
	}, http.MethodPost, "/api/v1/carddav/conflicts/7/resolve", `{"choice":"keep_local","expected_review_revision":4,"discard_unsaved_details":true}`)
	require.Equal(t, http.StatusOK, resolveResp.Code, resolveResp.Body.String())
	require.NotNil(t, seenResolve.ExpectedReviewRevision)
	assert.Equal(t, int64(4), *seenResolve.ExpectedReviewRevision)
	assert.True(t, seenResolve.DiscardUnsavedDetails)

	conflictResp := cardDAVRouteResponse(t, cardDAVErrorFixture{
		conflictDetail: &carddav.ConflictDetail{
			ID: 7, AddressBook: carddav.AddressBookIdentity{ID: 2, Name: "Personal"},
			ReviewRevision: 4, Status: carddavrecord.ConflictUnresolved,
			Base:               carddav.ContactSummary{State: carddav.ConflictSideUnavailable, Emails: []string{}, Phones: []string{}},
			Local:              carddav.ContactSummary{State: carddav.ConflictSideDeleted, Emails: []string{}, Phones: []string{}},
			Remote:             carddav.ContactSummary{State: carddav.ConflictSidePresent, DisplayName: "Ann", Emails: []string{}, Phones: []string{}},
			AllowedResolutions: []carddav.ResolutionChoice{carddav.ResolutionKeepLocal, carddav.ResolutionKeepRemote},
			UnsavedCardDetails: []string{"birthday", "email label"},
		},
	}, http.MethodGet, "/api/v1/carddav/conflicts/7", "")
	require.Equal(t, http.StatusOK, conflictResp.Code, conflictResp.Body.String())
	assert.Contains(t, conflictResp.Body.String(), `"unsaved_card_details":["birthday","email label"]`)
}

func TestCardDAVExportsRejectedWhileArchiveUpgradePending(t *testing.T) {
	t.Parallel()
	pending := true
	gate := NewSerialOperationGate()
	releaseUpgrade, ok := gate.BeginLabeledWorkContext(t.Context(), "archive upgrade")
	require.True(t, ok)
	t.Cleanup(func() {
		if releaseUpgrade != nil {
			releaseUpgrade()
		}
	})
	controller := &CardDAVController{service: cardDAVErrorFixture{
		publication: &carddav.PublicationView{PersonID: 11, State: carddav.PublicationUnpublished},
		preview: &carddav.PublicationPreview{
			PersonID: 11, Kind: carddav.PublicationReviewCurrent,
			AddressBook: carddav.AddressBookIdentity{ID: 2, Name: "Personal"},
		},
	}}
	srv := NewServerWithOptions(ServerOptions{
		Config:                &config.Config{Server: config.ServerConfig{APIKey: "test-owner-key"}},
		Store:                 &mockStore{},
		Logger:                testLogger(),
		CardDAV:               controller,
		OperationGate:         gate,
		ArchiveUpgradePending: func() bool { return pending },
	})

	// Unauthenticated callers must still hit API auth rather than observing upgrade state.
	unauthReq := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "/api/v1/carddav/sync", strings.NewReader(`{}`))
	unauthReq.Header.Set("Content-Type", "application/json")
	unauthW := httptest.NewRecorder()
	srv.Router().ServeHTTP(unauthW, unauthReq)
	require.Equal(t, http.StatusUnauthorized, unauthW.Code, unauthW.Body.String())

	for _, tc := range []struct {
		method string
		path   string
		body   string
	}{
		{http.MethodPost, "/api/v1/carddav/publications/11", ""},
		{http.MethodDelete, "/api/v1/carddav/publications/11", ""},
		{http.MethodGet, "/api/v1/carddav/publications/11/preview", ""},
		{http.MethodPost, "/api/v1/carddav/publications/11/approve", `{"approval_token":"tok"}`},
		{http.MethodPost, "/api/v1/carddav/conflicts/7/resolve", `{"choice":"keep_local"}`},
		{http.MethodPatch, "/api/v1/carddav/books/2", `{"is_write_target":true}`},
		{http.MethodPost, "/api/v1/carddav/sync", `{}`},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			req := httptest.NewRequestWithContext(t.Context(), tc.method, tc.path, strings.NewReader(tc.body))
			req.Header.Set("X-Api-Key", "test-owner-key")
			if tc.body != "" {
				req.Header.Set("Content-Type", "application/json")
			}
			w := httptest.NewRecorder()
			srv.Router().ServeHTTP(w, req)
			require.Equal(t, http.StatusServiceUnavailable, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), `"carddav_paused_for_upgrade"`)
			assert.Contains(t, w.Body.String(), "archive upgrade")
		})
	}

	// Clearing upgradePending and releasing the upgrade gate re-enables CardDAV endpoints immediately.
	pending = false
	releaseUpgrade()
	releaseUpgrade = nil
	req := httptest.NewRequestWithContext(t.Context(), http.MethodDelete, "/api/v1/carddav/publications/11", nil)
	req.Header.Set("X-Api-Key", "test-owner-key")
	w := httptest.NewRecorder()
	srv.Router().ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
}

func TestCardDAVBookPublishPolicy(t *testing.T) {
	for _, tc := range []struct {
		name   string
		target bool
		policy string
		status int
	}{
		{name: "all", target: true, policy: "all", status: http.StatusOK},
		{name: "invalid policy", target: true, policy: "invalid", status: http.StatusBadRequest},
		{name: "non-target", target: false, policy: "all", status: http.StatusBadRequest},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg, st, _ := savedCardDAVFixture(t)
			controller := &CardDAVController{store: st, cfg: cfg}
			svc := controller.globalOperations()
			books, err := svc.ListBooks(t.Context())
			require.NoError(t, err)
			require.Len(t, books, 1)
			path := fmt.Sprintf("/api/v1/carddav/books/%d", books[0].ID)
			body := fmt.Sprintf(`{"write_target":%t,"subscribed":true,"lookup_source":true,"publish_policy":%q}`, tc.target, tc.policy)
			resp := cardDAVRouteResponse(t, svc, http.MethodPatch, path, body)
			require.Equal(t, tc.status, resp.Code, resp.Body.String())
			switch tc.status {
			case http.StatusOK:
				assert.Contains(t, resp.Body.String(), `"publish_policy":"all"`)
			case http.StatusBadRequest:
				assert.Contains(t, resp.Body.String(), "bad_request")
			}
		})
	}
}

func TestCardDAVChatHandleRoles(t *testing.T) {
	st := testutil.NewTestStore(t)
	_, books, err := st.ReplaceCardDAVDiscoveryContext(t.Context(), store.CardDAVDiscoveryInput{
		BaseURL: "https://contacts.example/", Username: "alice", PrincipalURL: "https://contacts.example/principal/", HomeURL: "https://contacts.example/books/",
		Books: []store.CardDAVDiscoveredBook{{CanonicalURL: "https://contacts.example/books/personal/", DisplayName: "Personal", CanCreate: new(true)}},
	})
	require.NoError(t, err)
	svc := carddav.NewService(st, nil)
	path := fmt.Sprintf("/api/v1/carddav/books/%d", books[0].ID)
	const roles = `{"write_target":true,"subscribed":true,"lookup_source":true,"chat_handles":%v}`
	resp := cardDAVRouteResponse(t, svc, http.MethodPatch, path, fmt.Sprintf(roles, "null"))
	require.Equal(t, http.StatusBadRequest, resp.Code, resp.Body.String())
	assert.Contains(t, resp.Body.String(), "chat_handles")

	for _, enabled := range []bool{true, false} {
		resp := cardDAVRouteResponse(t, svc, http.MethodPatch, path, fmt.Sprintf(roles, enabled))
		require.Equal(t, http.StatusOK, resp.Code, resp.Body.String())
		var book CardDAVBookResponse
		require.NoError(t, json.Unmarshal(resp.Body.Bytes(), &book))
		assert.Equal(t, enabled, book.ChatHandles)
	}
}
