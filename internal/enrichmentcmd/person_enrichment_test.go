package enrichmentcmd

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json/v2"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"os"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/personfacts"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/scheduler/enrichmentjob"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/enrichment"
	"go.kenn.io/msgvault/internal/store/enrichment/ledger"
	"go.kenn.io/msgvault/internal/testutil/clitest"
	"go.kenn.io/msgvault/internal/testutil/enrichmenttest"
	"go.kenn.io/msgvault/internal/testutil/storetest"
)

func TestMain(m *testing.M) { os.Exit(clitest.Run(m)) }

type statusTransport func(*http.Request) (*http.Response, error)

func (f statusTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestPersonEnrichmentSuppressHashesStdinBeforeDaemonRequest(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	raw := "Person@Example.com"
	normalized := "person@example.com"
	key := strings.Repeat("k", 32)
	var proxied []string
	deps := personEnrichmentCommandDeps{
		config: func() personenrichment.Config {
			return enrichmenttest.CLIConfig("TEST_PERSON_ENRICHMENT_SUPPRESSION_KEY")
		},
		lookupEnv: func(name string) (string, bool) {
			assert.Equal(t, "TEST_PERSON_ENRICHMENT_SUPPRESSION_KEY", name)
			return key, true
		},
		inDaemon: func() bool { return false },
		proxyDigest: func(_ *cobra.Command, args []string) error {
			proxied = append([]string(nil), args...)
			return nil
		},
	}
	stdout, stderr, err := executePersonEnrichmentCommand(t, deps, raw+"\n",
		"suppress", "--provider", "exa-default", "--identifier-class", "email",
		"--reason", "opt_out")
	requirements.NoError(err)
	combined := stdout + stderr + strings.Join(proxied, " ")
	checks.NotContains(combined, raw)
	checks.NotContains(combined, normalized)
	checks.Contains(proxied, "--normalization-version="+personenrichment.EmailNormalizationV1)
	checks.Contains(proxied, "--reason=opt_out")
	checks.Contains(proxied, "--actor=cli")
	hasher, hashErr := personenrichment.NewSuppressionHasher([]byte(key))
	requirements.NoError(hashErr)
	provider, ok := personEnrichmentProviderConfig(deps.config(), "exa-default")
	requirements.True(ok)
	namespace, namespaceErr := provider.ProviderNamespace()
	requirements.NoError(namespaceErr)
	want := hasher.Digest(namespace, personenrichment.SuppressionEmail,
		personenrichment.EmailNormalizationV1, normalized)
	checks.Contains(proxied, "--provider-namespace="+namespace)
	checks.Contains(proxied, "--key-id="+want.KeyID)
	checks.Contains(proxied, "--digest="+hex.EncodeToString(want.Digest))
	checks.NotContains(strings.Join(proxied, " "), "--provider=exa-default")
}

func TestPersonEnrichmentDaemonProxyForwardsOnlyRequiredConfiguredCredentials(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	config := enrichmenttest.CLIConfig("TEST_PERSON_ENRICHMENT_SUPPRESSION_KEY")
	provider, ok := personEnrichmentProviderConfig(config, "exa-default")
	requirements.True(ok)
	values := map[string]string{
		config.SuppressionKeyEnv: "suppression-secret",
		provider.APIKeyEnv:       "provider-secret",
		"UNRELATED_KEY":          "must-not-forward",
	}
	var proxiedEnv map[string]string
	deps := personEnrichmentCommandDeps{
		config:    func() personenrichment.Config { return config },
		lookupEnv: func(name string) (string, bool) { value, found := values[name]; return value, found },
		inDaemon:  func() bool { return false },
		proxyCommand: func(_ *cobra.Command, _ []string, env map[string]string) error {
			proxiedEnv = env
			return nil
		},
	}

	_, _, err := executePersonEnrichmentCommand(t, deps, "", "run",
		"--person=7", "--provider=exa-default", "--idempotency-key=manual-1")
	requirements.NoError(err)
	checks.Equal(map[string]string{
		config.SuppressionKeyEnv: "suppression-secret",
		provider.APIKeyEnv:       "provider-secret",
	}, proxiedEnv)

	proxiedEnv = nil
	_, _, err = executePersonEnrichmentCommand(t, deps, "", "suppress",
		"--person=7", "--reason=opt_out")
	requirements.NoError(err)
	checks.Equal(map[string]string{config.SuppressionKeyEnv: "suppression-secret"}, proxiedEnv)
}

func TestPersonEnrichmentSuppressInputModesAndReasons(t *testing.T) {
	tests := []struct {
		name  string
		stdin string
		args  []string
		want  string
	}{
		{name: "provider person id", stdin: "Opaque-ID\n", args: []string{
			"suppress", "--provider", "exa-default", "--identifier-class", "provider_person_id", "--reason", "data_subject_request"}},
		{name: "name company", stdin: "Alice Example\nExample Labs\n", args: []string{
			"suppress", "--provider", "exa-default", "--identifier-class", "name_company", "--reason", "opt_out"}},
		{name: "name only rejected", stdin: "Alice Example\n", args: []string{
			"suppress", "--provider", "exa-default", "--identifier-class", "name_company", "--reason", "opt_out"}, want: "name_company"},
		{name: "blank company rejected", stdin: "Alice Example\n \n", args: []string{
			"suppress", "--provider", "exa-default", "--identifier-class", "name_company", "--reason", "opt_out"}, want: "non-empty"},
		{name: "raw argv rejected", args: []string{
			"suppress", "person@example.com", "--provider", "exa-default", "--identifier-class", "email", "--reason", "opt_out"}, want: "unknown command"},
		{name: "both modes rejected", args: []string{
			"suppress", "--person", "7", "--provider", "exa-default", "--identifier-class", "email", "--reason", "opt_out"}, want: "exactly one"},
		{name: "class without provider rejected", stdin: "person@example.com\n", args: []string{
			"suppress", "--identifier-class", "email", "--reason", "opt_out"}, want: "exactly one"},
		{name: "bad reason", stdin: "person@example.com\n", args: []string{
			"suppress", "--provider", "exa-default", "--identifier-class", "email", "--reason", "deletion"}, want: "reason"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			checks := assert.New(t)
			requirements := require.New(t)
			var proxied []string
			deps := personEnrichmentCommandDeps{
				config: func() personenrichment.Config {
					return enrichmenttest.CLIConfig("TEST_SUPPRESSION_KEY")
				},
				lookupEnv: func(string) (string, bool) { return strings.Repeat("s", 32), true },
				inDaemon:  func() bool { return false },
				proxyDigest: func(_ *cobra.Command, args []string) error {
					proxied = append([]string(nil), args...)
					return nil
				},
			}
			stdout, stderr, err := executePersonEnrichmentCommand(t, deps, test.stdin, test.args...)
			if test.want == "" {
				requirements.NoError(err)
				checks.NotEmpty(proxied)
				checks.NotContains(stdout+stderr+strings.Join(proxied, " "), strings.TrimSpace(test.stdin))
				return
			}
			requirements.ErrorContains(err, test.want)
			checks.Empty(proxied)
		})
	}
}

func TestPersonEnrichmentSuppressSanitizesMalformedRawInputErrors(t *testing.T) {
	tests := []struct {
		name      string
		class     string
		stdin     string
		forbidden []string
	}{
		{name: "phone", class: "phone", stdin: "RAWPHONE++not-a-number++\n",
			forbidden: []string{"RAWPHONE", "rawphone", "not-a-number"}},
		{name: "public URL", class: "public_profile_url", stdin: "https://RAWURL.invalid/%zz\n",
			forbidden: []string{"RAWURL", "rawurl", "%zz"}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var daemonArgs []string
			deps := personEnrichmentCommandDeps{
				config:    func() personenrichment.Config { return enrichmenttest.CLIConfig("TEST_SUPPRESSION_KEY") },
				lookupEnv: func(string) (string, bool) { return strings.Repeat("s", 32), true },
				inDaemon:  func() bool { return false },
				proxyDigest: func(_ *cobra.Command, args []string) error {
					daemonArgs = append([]string(nil), args...)
					return nil
				},
			}
			var logs bytes.Buffer
			previousLogger := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previousLogger) })
			stdout, stderr, err := executePersonEnrichmentCommand(t, deps, test.stdin,
				"suppress", "--provider", "exa-default", "--identifier-class", test.class,
				"--reason", "opt_out")
			require.Error(t, err)
			combined := err.Error() + stdout + stderr + logs.String() + strings.Join(daemonArgs, " ")
			for _, marker := range test.forbidden {
				if strings.Contains(combined, marker) {
					assert.Fail(t, "privacy boundary leaked a forbidden input marker")
				}
			}
			assert.Empty(t, daemonArgs)
		})
	}
}

func TestPersonEnrichmentSuppressPersonModeRejectsProviderMetadataSmuggling(t *testing.T) {
	marker := "RAW-MARKER"
	fields := []struct {
		name string
		args []string
	}{
		{name: "provider", args: []string{"--provider", marker}},
		{name: "provider namespace", args: []string{"--provider-namespace", marker}},
		{name: "identifier class", args: []string{"--identifier-class", marker}},
		{name: "normalization version", args: []string{"--normalization-version", marker}},
		{name: "key ID", args: []string{"--key-id", marker}},
		{name: "digest", args: []string{"--digest", marker}},
		{name: "actor", args: []string{"--actor", marker}},
	}
	for _, field := range fields {
		t.Run(field.name, func(t *testing.T) {
			var daemonArgs []string
			deps := personEnrichmentCommandDeps{
				inDaemon: func() bool { return false },
				proxyDigest: func(_ *cobra.Command, args []string) error {
					daemonArgs = append([]string(nil), args...)
					return nil
				},
			}
			args := []string{"suppress", "--person", "7", "--reason", "opt_out"}
			args = append(args, field.args...)
			stdout, stderr, err := executePersonEnrichmentCommand(t, deps, "", args...)
			require.Error(t, err)
			assert.Empty(t, daemonArgs)
			if strings.Contains(err.Error()+stdout+stderr+strings.Join(daemonArgs, " "), marker) {
				assert.Fail(t, "person-mode rejection leaked smuggled metadata")
			}
		})
	}
}

func TestPersonEnrichmentSuppressPersonPersistsCurrentIdentityDigests(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := storetest.New(t)
	participantID := f.EnsureParticipant("person@example.test", "Test Person", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipantContext(t.Context(), participantID)
	requirements.NoError(err)
	provider, profile, _ := enrichmenttest.WorkerProfile(t, f, "suppression-provider", "TEST_PROVIDER_KEY")
	config := personenrichment.Config{
		Enabled: true, SuppressionKeyEnv: "TEST_SUPPRESSION_KEY",
		Providers: []personenrichment.ProviderConfig{provider},
	}
	key := strings.Repeat("s", 32)
	hasher, err := personenrichment.NewSuppressionHasher([]byte(key))
	requirements.NoError(err)
	deps := testPersonEnrichmentCommandDeps(t, config, f.Store)
	t.Setenv("TEST_SUPPRESSION_KEY", key)

	stdout, stderr, err := executePersonEnrichmentCommand(t, deps, "",
		"suppress", "--person", strconv.FormatInt(person.ID, 10), "--reason", "opt_out")
	requirements.NoError(err)
	checks.Empty(stderr)
	checks.Contains(stdout, "for person "+strconv.FormatInt(person.ID, 10))
	digest := hasher.Digest(personenrichment.GlobalSuppressionNamespace, personenrichment.SuppressionEmail,
		personenrichment.EmailNormalizationV1, "person@example.test")
	repo := enrichment.New(f.Store)
	found, err := repo.HasPersonEnrichmentSuppressionContext(t.Context(), digest)
	requirements.NoError(err)
	checks.True(found)

	// The opt-out follows the person into a record that shares no identifier.
	other, _, err := f.Store.CreatePersonFromParticipantContext(t.Context(),
		f.EnsureParticipant("other@example.test", "Other Name", "example.test"))
	requirements.NoError(err)
	person, err = f.Store.GetPersonContext(t.Context(), person.ID)
	requirements.NoError(err)
	merged, err := f.Store.MergePersonsContext(t.Context(), store.PersonMergeRequest{
		SurvivorID: other.ID, AbsorbedID: person.ID,
		ExpectedSurvivorRevision: other.Revision, ExpectedAbsorbedRevision: person.Revision,
		IdempotencyKey: "opt-out-merge", Actor: "test",
	})
	requirements.NoError(err)
	gate, err := personenrichment.NewEgressGate(repo, repo, hasher,
		func(string) (string, bool) { return "unused-test-credential", true })
	requirements.NoError(err)
	_, _, err = repo.GrantPersonEnrichmentConsent(t.Context(), profile.Fingerprint, "test")
	requirements.NoError(err)
	requireSuppressed := func(personID int64) {
		t.Helper()
		input, err := f.Store.LoadRequestInput(t.Context(), personenrichment.WorkLease{PersonID: personID})
		requirements.NoError(err)
		_, err = gate.Authorize(t.Context(), personenrichment.EgressInput{
			Profile: profile,
			Request: personenrichment.Request{Identity: personenrichment.Identity{Name: "New Name", CurrentCompany: "New Company"}},
			Person:  personenrichment.RequestInput{PersonUIDs: input.PersonUIDs},
		})
		requirements.ErrorIs(err, personenrichment.ErrSuppressed)
	}
	requireSuppressed(other.ID)

	// Undoing the merge gives the person a new ID. The opt-out still applies.
	split, err := f.Store.SplitPersonMergeContext(t.Context(), store.PersonSplitRequest{
		SourcePersonID: other.ID, MergeID: merged.Merge.ID, ParticipantIDs: []int64{participantID},
		ExpectedSourceRevision: merged.Person.Revision, IdempotencyKey: "opt-out-split", Actor: "test",
	})
	requirements.NoError(err)
	requireSuppressed(split.NewPerson.ID)
}

func TestPersonEnrichmentSuppressPersonSkipsMalformedProfileURLAndAppliesCrossProvider(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := storetest.New(t)
	participantID := f.EnsureParticipant("ann@example.test", "Ann Example", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipantContext(t.Context(), participantID)
	requirements.NoError(err)
	_, err = f.Store.AddPersonContactPointContext(t.Context(), person.ID, store.PersonContactPointInput{
		AddressKind:   store.ContactAddressURL,
		OriginalValue: "https://profiles.example.test/ann-good",
		Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	requirements.NoError(err)
	_, err = f.Store.AddPersonContactPointContext(t.Context(), person.ID, store.PersonContactPointInput{
		AddressKind:   store.ContactAddressURL,
		OriginalValue: "profiles.example.test/ann-missing-scheme",
		Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	requirements.NoError(err)

	// Opt out BEFORE any provider profile exists in the archive, while a
	// malformed profile URL is stored alongside a valid one.
	key := strings.Repeat("k", 32)
	hasher, err := personenrichment.NewSuppressionHasher([]byte(key))
	requirements.NoError(err)
	config := personenrichment.Config{
		Enabled: true, SuppressionKeyEnv: "TEST_CROSS_PROVIDER_SUPPRESSION_KEY",
	}
	deps := testPersonEnrichmentCommandDeps(t, config, f.Store)
	t.Setenv("TEST_CROSS_PROVIDER_SUPPRESSION_KEY", key)

	stdout, stderr, err := executePersonEnrichmentCommand(t, deps, "",
		"suppress", "--person", strconv.FormatInt(person.ID, 10), "--reason", "opt_out")
	requirements.NoError(err)
	checks.Empty(stderr)
	checks.Contains(stdout, "for person "+strconv.FormatInt(person.ID, 10))

	// Add an Exa provider, a re-addressed Exa provider, and a Sixtyfour provider
	// later; all three must be blocked for the opted-out person and for the good
	// profile link.
	repo := enrichment.New(f.Store)
	gate, err := personenrichment.NewEgressGate(repo, repo, hasher,
		func(string) (string, bool) { return "unused-test-credential", true })
	requirements.NoError(err)
	_, exaProfile, _ := enrichmenttest.WorkerProfile(t, f, "exa-later", "TEST_EXA_LATER_KEY")
	_, _, err = repo.GrantPersonEnrichmentConsent(t.Context(), exaProfile.Fingerprint, "test")
	requirements.NoError(err)

	readdressedCfg, _, _ := enrichmenttest.WorkerProfile(t, f, "exa-readdressed", "TEST_EXA_READDRESSED_KEY")
	readdressedCfg.Endpoint = "https://mirror.exa.example/search"
	catalog, err := f.Store.BuildPersonFactCatalogContext(t.Context(), true)
	requirements.NoError(err)
	readdressedProfile, err := readdressedCfg.Profile(catalog)
	requirements.NoError(err)
	_, err = repo.EnsurePersonEnrichmentProfile(t.Context(), readdressedProfile)
	requirements.NoError(err)
	_, _, err = repo.GrantPersonEnrichmentConsent(t.Context(), readdressedProfile.Fingerprint, "test")
	requirements.NoError(err)

	sixtyfourCfg := personenrichment.ProviderConfig{
		Name: "sixtyfour-later", Kind: personenrichment.ProviderSixtyfour, Enabled: true,
		Endpoint: "https://api.sixtyfour.example/async", PollEndpoint: "https://api.sixtyfour.example/status",
		Tier: "standard", APIKeyEnv: "TEST_SIXTYFOUR_KEY",
		AllowedIdentifiers: []personenrichment.IdentifierClass{
			personenrichment.IdentifierName, personenrichment.IdentifierCurrentCompany,
		},
		TargetKeys:       []string{exaProfile.Targets[0].Key},
		RetentionPosture: "provider-declared", TrainingPosture: "provider-declared",
		RefreshInterval: 24 * time.Hour, MaxRequestsPerRun: 5, MaxRequestsPerDay: 20,
		RequestTimeout: time.Minute, PollInterval: time.Second, MaxJobAge: time.Minute, MaxRetries: 1,
	}
	sixtyfourProfile, err := sixtyfourCfg.Profile(catalog)
	requirements.NoError(err)
	_, err = repo.EnsurePersonEnrichmentProfile(t.Context(), sixtyfourProfile)
	requirements.NoError(err)
	_, _, err = repo.GrantPersonEnrichmentConsent(t.Context(), sixtyfourProfile.Fingerprint, "test")
	requirements.NoError(err)

	input, err := f.Store.LoadRequestInput(t.Context(), personenrichment.WorkLease{PersonID: person.ID})
	requirements.NoError(err)
	for _, profile := range []personenrichment.ProviderProfile{exaProfile, readdressedProfile, sixtyfourProfile} {
		_, err = gate.Authorize(t.Context(), personenrichment.EgressInput{
			Profile: profile,
			Request: personenrichment.Request{Identity: personenrichment.Identity{
				Name: "Ann Newname", CurrentCompany: "New Company",
			}},
			Person: input,
		})
		requirements.ErrorIs(err, personenrichment.ErrSuppressed, "provider %s", profile.Name)
	}
	// The good link is also suppressed for a separate record that shares it.
	urlCfg, _, _ := enrichmenttest.WorkerProfile(t, f, "exa-url-later", "TEST_EXA_URL_KEY")
	urlCfg.AllowedIdentifiers = []personenrichment.IdentifierClass{personenrichment.IdentifierPublicProfileURL}
	urlProfile, err := urlCfg.Profile(catalog)
	requirements.NoError(err)
	_, err = repo.EnsurePersonEnrichmentProfile(t.Context(), urlProfile)
	requirements.NoError(err)
	_, _, err = repo.GrantPersonEnrichmentConsent(t.Context(), urlProfile.Fingerprint, "test")
	requirements.NoError(err)
	_, err = gate.Authorize(t.Context(), personenrichment.EgressInput{
		Profile: urlProfile,
		Request: personenrichment.Request{Identity: personenrichment.Identity{
			PublicProfileURLs: []string{"https://profiles.example.test/ann-good"},
		}},
	})
	requirements.ErrorIs(err, personenrichment.ErrSuppressed)
}

func TestProviderScopedPersonMarkerOptOutBlocksReaddressedAndNewProviders(t *testing.T) {
	requirements := require.New(t)
	f := storetest.New(t)
	participantID := f.EnsureParticipant("legacy@example.test", "Legacy OptOut", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipantContext(t.Context(), participantID)
	requirements.NoError(err)
	oldCfg, oldProfile, _ := enrichmenttest.WorkerProfile(t, f, "exa-old", "TEST_EXA_OLD_KEY")
	repo := enrichment.New(f.Store)
	hasher, err := personenrichment.NewSuppressionHasher(bytes.Repeat([]byte{'l'}, 32))
	requirements.NoError(err)

	// Simulate a pre-global opt-out carrying the local person marker
	// (msgvault-person:<uid>) under oldProfile.ProviderNamespace only (no "all"
	// namespace row); released v0.29.0 opt-outs did not write this marker.
	localDigest := hasher.Digest(
		oldProfile.ProviderNamespace,
		personenrichment.SuppressionProviderPersonID,
		personenrichment.ProviderPersonIDNormalizationV1,
		personenrichment.LocalPersonIdentifier(person.VCardUID),
	)
	requirements.NoError(repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(
		t.Context(), localDigest.KeyID, []ledger.SuppressionInput{{
			ProviderNamespace:    localDigest.ProviderNamespace,
			IdentifierClass:      localDigest.IdentifierClass,
			NormalizationVersion: localDigest.NormalizationVersion,
			KeyID:                localDigest.KeyID,
			Digest:               localDigest.Digest,
			Reason:               ledger.SuppressionOptOut,
			Actor:                "cli",
		}},
	))

	// Re-address Exa to a new endpoint (changing its ProviderNamespace).
	newCfg := oldCfg
	newCfg.Name = "exa-readdressed"
	newCfg.Endpoint = "https://new-endpoint.exa.example/search"
	catalog, err := f.Store.BuildPersonFactCatalogContext(t.Context(), true)
	requirements.NoError(err)
	newProfile, err := newCfg.Profile(catalog)
	requirements.NoError(err)
	requirements.NotEqual(oldProfile.ProviderNamespace, newProfile.ProviderNamespace)
	_, err = repo.EnsurePersonEnrichmentProfile(t.Context(), newProfile)
	requirements.NoError(err)
	_, _, err = repo.GrantPersonEnrichmentConsent(t.Context(), newProfile.Fingerprint, "test")
	requirements.NoError(err)

	input, err := f.Store.LoadRequestInput(t.Context(), personenrichment.WorkLease{PersonID: person.ID})
	requirements.NoError(err)
	gate, err := personenrichment.NewEgressGate(repo, repo, hasher,
		func(string) (string, bool) { return "unused-test-credential", true })
	requirements.NoError(err)
	_, err = gate.Authorize(t.Context(), personenrichment.EgressInput{
		Profile: newProfile,
		Request: personenrichment.Request{Identity: personenrichment.Identity{
			Name: "Legacy Renamed", CurrentCompany: "New Company",
		}},
		Person: input,
	})
	requirements.ErrorIs(err, personenrichment.ErrSuppressed)
}

func TestPersonEnrichmentSuppressDaemonPersistsOnlyDigestMetadata(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := storetest.New(t)
	config := enrichmenttest.CLIConfig("TEST_SUPPRESSION_KEY")
	provider := config.Providers[0]
	namespace, err := provider.ProviderNamespace()
	requirements.NoError(err)
	hasher, err := personenrichment.NewSuppressionHasher(bytes.Repeat([]byte{'z'}, 32))
	requirements.NoError(err)
	digest := hasher.Digest(namespace, personenrichment.SuppressionProviderPersonID,
		personenrichment.ProviderPersonIDNormalizationV1, "Opaque-ID")
	deps := personEnrichmentCommandDeps{
		config:    func() personenrichment.Config { return config },
		openStore: func() (*store.Store, func(), error) { return f.Store, func() {}, nil },
		lookupEnv: func(string) (string, bool) { return strings.Repeat("z", 32), true },
		inDaemon:  func() bool { return true },
	}
	stdout, stderr, err := executePersonEnrichmentCommand(t, deps, "",
		"suppress", "--provider-namespace", namespace,
		"--identifier-class", "provider_person_id",
		"--normalization-version", personenrichment.ProviderPersonIDNormalizationV1,
		"--key-id", digest.KeyID, "--digest", hex.EncodeToString(digest.Digest),
		"--reason", "data_subject_request", "--actor", "cli")
	requirements.NoError(err)
	checks.NotContains(stdout+stderr, "Opaque-ID")
	repo := enrichment.New(f.Store)
	found, err := repo.HasPersonEnrichmentSuppressionContext(t.Context(), digest)
	requirements.NoError(err)
	checks.True(found)
	rows, err := repo.ListPersonEnrichmentSuppressionsContext(t.Context(),
		enrichment.PersonEnrichmentSuppressionFilter{Limit: 10})
	requirements.NoError(err)
	requirements.Len(rows, 1)
	checks.Equal(hex.EncodeToString(digest.Digest[:6]), rows[0].DigestPrefix)
}

func TestPersonEnrichmentSuppressDaemonRejectsMismatchedDurableKey(t *testing.T) {
	requirements := require.New(t)
	f := storetest.New(t)
	config := enrichmenttest.CLIConfig("TEST_SUPPRESSION_KEY")
	namespace, err := config.Providers[0].ProviderNamespace()
	requirements.NoError(err)
	oldHasher, err := personenrichment.NewSuppressionHasher(bytes.Repeat([]byte{'o'}, 32))
	requirements.NoError(err)
	oldDigest := oldHasher.Digest(namespace, personenrichment.SuppressionEmail,
		personenrichment.EmailNormalizationV1, "old@example.test")
	repo := enrichment.New(f.Store)
	requirements.NoError(repo.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(t.Context(), oldDigest.KeyID,
		[]ledger.SuppressionInput{{
			ProviderNamespace: oldDigest.ProviderNamespace, IdentifierClass: oldDigest.IdentifierClass,
			NormalizationVersion: oldDigest.NormalizationVersion, KeyID: oldDigest.KeyID,
			Digest: oldDigest.Digest, Reason: ledger.SuppressionOptOut, Actor: "test",
		}}))
	newHasher, err := personenrichment.NewSuppressionHasher(bytes.Repeat([]byte{'n'}, 32))
	requirements.NoError(err)
	newDigest := newHasher.Digest(namespace, personenrichment.SuppressionEmail,
		personenrichment.EmailNormalizationV1, "new@example.test")
	deps := testPersonEnrichmentCommandDeps(t, config, f.Store)
	t.Setenv("TEST_SUPPRESSION_KEY", strings.Repeat("n", 32))
	_, _, err = executePersonEnrichmentCommand(t, deps, "",
		"suppress", "--provider-namespace", namespace, "--identifier-class", "email",
		"--normalization-version", personenrichment.EmailNormalizationV1,
		"--key-id", newDigest.KeyID, "--digest", hex.EncodeToString(newDigest.Digest),
		"--reason", "opt_out", "--actor", "cli")
	requirements.ErrorIs(err, personenrichment.ErrSuppressionKeyMismatch)
	rows, err := repo.ListPersonEnrichmentSuppressionsContext(t.Context(),
		enrichment.PersonEnrichmentSuppressionFilter{Limit: 10})
	requirements.NoError(err)
	requirements.Len(rows, 1)
	assert.Equal(t, oldDigest.KeyID, rows[0].KeyID)
}

func TestPersonEnrichmentSuppressDaemonRejectsWrongConfiguredKeyOnEmptyLedger(t *testing.T) {
	requirements := require.New(t)
	f := storetest.New(t)
	config := enrichmenttest.CLIConfig("TEST_SUPPRESSION_KEY")
	namespace, err := config.Providers[0].ProviderNamespace()
	requirements.NoError(err)
	wrongHasher, err := personenrichment.NewSuppressionHasher(bytes.Repeat([]byte{'w'}, 32))
	requirements.NoError(err)
	wrong := wrongHasher.Digest(namespace, personenrichment.SuppressionEmail,
		personenrichment.EmailNormalizationV1, "wrong@example.test")
	deps := testPersonEnrichmentCommandDeps(t, config, f.Store)
	t.Setenv("TEST_SUPPRESSION_KEY", strings.Repeat("c", 32))
	_, _, err = executePersonEnrichmentCommand(t, deps, "",
		"suppress", "--provider-namespace", namespace, "--identifier-class", "email",
		"--normalization-version", personenrichment.EmailNormalizationV1,
		"--key-id", wrong.KeyID, "--digest", hex.EncodeToString(wrong.Digest),
		"--reason", "opt_out", "--actor", "cli")
	requirements.ErrorIs(err, personenrichment.ErrSuppressionKeyMismatch)
	rows, err := enrichment.New(f.Store).ListPersonEnrichmentSuppressionsContext(t.Context(),
		enrichment.PersonEnrichmentSuppressionFilter{Limit: 10})
	requirements.NoError(err)
	assert.Empty(t, rows)
}

func TestPersonEnrichmentSuppressDaemonConcurrentDifferingKeysPersistOnlyConfiguredKey(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := storetest.New(t)
	config := enrichmenttest.CLIConfig("TEST_SUPPRESSION_KEY")
	namespace, err := config.Providers[0].ProviderNamespace()
	requirements.NoError(err)
	configuredKey := strings.Repeat("c", 32)
	configuredHasher, err := personenrichment.NewSuppressionHasher([]byte(configuredKey))
	requirements.NoError(err)
	wrongHasher, err := personenrichment.NewSuppressionHasher(bytes.Repeat([]byte{'w'}, 32))
	requirements.NoError(err)
	configured := configuredHasher.Digest(namespace, personenrichment.SuppressionEmail,
		personenrichment.EmailNormalizationV1, "configured@example.test")
	wrong := wrongHasher.Digest(namespace, personenrichment.SuppressionEmail,
		personenrichment.EmailNormalizationV1, "wrong@example.test")
	deps := testPersonEnrichmentCommandDeps(t, config, f.Store)
	t.Setenv("TEST_SUPPRESSION_KEY", configuredKey)
	start := make(chan struct{})
	errs := make(chan error, 2)
	for _, digest := range []personenrichment.SuppressionDigest{configured, wrong} {
		go func() {
			<-start
			_, _, commandErr := executePersonEnrichmentCommand(t, deps, "",
				"suppress", "--provider-namespace", namespace, "--identifier-class", "email",
				"--normalization-version", personenrichment.EmailNormalizationV1,
				"--key-id", digest.KeyID, "--digest", hex.EncodeToString(digest.Digest),
				"--reason", "opt_out", "--actor", "cli")
			errs <- commandErr
		}()
	}
	close(start)
	gotErrs := []error{<-errs, <-errs}
	checks.Equal(1, countNilErrors(gotErrs))
	checks.Equal(1, countMatchingErrors(gotErrs, personenrichment.ErrSuppressionKeyMismatch))
	rows, err := enrichment.New(f.Store).ListPersonEnrichmentSuppressionsContext(t.Context(),
		enrichment.PersonEnrichmentSuppressionFilter{Limit: 10})
	requirements.NoError(err)
	requirements.Len(rows, 1)
	checks.Equal(configured.KeyID, rows[0].KeyID)
}

func countNilErrors(errs []error) int {
	count := 0
	for _, err := range errs {
		if err == nil {
			count++
		}
	}
	return count
}

func countMatchingErrors(errs []error, target error) int {
	count := 0
	for _, err := range errs {
		if errors.Is(err, target) {
			count++
		}
	}
	return count
}

func TestPersonEnrichmentConsentProfilesStatusAndRevoke(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := storetest.New(t)
	provider, profile, _ := enrichmenttest.WorkerProfile(t, f, "cli-controls", "TEST_CLI_PROVIDER_KEY")
	config := personenrichment.Config{Enabled: true, SuppressionKeyEnv: "TEST_SUPPRESSION_KEY", Providers: []personenrichment.ProviderConfig{provider}}
	deps := testPersonEnrichmentCommandDeps(t, config, f.Store)

	profiles, _, err := executePersonEnrichmentCommand(t, deps, "", "profiles", "--json")
	requirements.NoError(err)
	checks.Contains(profiles, profile.Fingerprint)
	_, _, err = executePersonEnrichmentCommand(t, deps, "", "consent", profile.Fingerprint)
	requirements.NoError(err)
	status, _, err := executePersonEnrichmentCommand(t, deps, "", "status", "--limit", "1", "--json")
	requirements.NoError(err)
	checks.Contains(status, `"active":true`)
	_, _, err = executePersonEnrichmentCommand(t, deps, "", "revoke", profile.Fingerprint)
	requirements.NoError(err)
	status, _, err = executePersonEnrichmentCommand(t, deps, "", "status", "--limit", "1", "--json")
	requirements.NoError(err)
	checks.Contains(status, `"active":false`)
}

func TestPersonEnrichmentManualRunPersistsAndReusesRunIDBeforeWork(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := storetest.New(t)
	participantID := f.EnsureParticipant("manual@example.test", "Manual Person", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipantContext(t.Context(), participantID)
	requirements.NoError(err)
	_, err = f.Store.SetPersonTrackingContext(t.Context(), person.ID, true)
	requirements.NoError(err)
	provider, profile, _ := enrichmenttest.WorkerProfile(t, f, "manual-provider", "TEST_MANUAL_PROVIDER_KEY")
	repo := enrichment.New(f.Store)
	_, _, err = repo.GrantPersonEnrichmentConsent(t.Context(), profile.Fingerprint, "test")
	requirements.NoError(err)
	config := personenrichment.Config{Enabled: true, SuppressionKeyEnv: "TEST_SUPPRESSION_KEY", Providers: []personenrichment.ProviderConfig{provider}}
	var observed []int64
	deps := testPersonEnrichmentCommandDeps(t, config, f.Store)
	now := time.Date(2026, 8, 23, 20, 0, 0, 0, time.UTC)
	deps.clock = func() time.Time { return now }
	deps.newManualWorker = func(st *store.Store, _ manualEnrichmentWorker) (enrichmentjob.Worker, error) {
		return personEnrichmentManualWorkerFunc(func(ctx context.Context, runID int64) (bool, error) {
			run, getErr := enrichment.New(st).GetPersonEnrichmentRunContext(ctx, runID)
			require.NoError(t, getErr)
			assert.Equal(t, "manual-key", run.RequestedBy)
			observed = append(observed, runID)
			if len(observed) == 1 {
				work, workErr := enrichment.New(st).ListPersonEnrichmentWorkContext(ctx, enrichment.PersonEnrichmentWorkFilter{
					PersonID: person.ID, ProfileFingerprint: profile.Fingerprint, Limit: 10,
				})
				require.NoError(t, workErr)
				require.NotEmpty(t, work)
				lease, claimErr := enrichment.New(st).ClaimWork(ctx, personenrichment.ClaimOptions{
					RunID: runID, Owner: "manual-test-worker", ProviderName: profile.Name, ProfileFingerprint: profile.Fingerprint,
					Now: now, LeaseDuration: time.Minute,
				})
				require.NoError(t, claimErr)
				require.NotNil(t, lease, "work=%+v now=%s", work, now)
				assert.Equal(t, runID, lease.RunID)
			}
			return false, nil
		}), nil
	}

	first, _, err := executePersonEnrichmentCommand(t, deps, "", "run",
		"--person", strconv.FormatInt(person.ID, 10), "--provider", "manual-provider", "--idempotency-key", "manual-key", "--json")
	requirements.NoError(err)
	second, _, err := executePersonEnrichmentCommand(t, deps, "", "run",
		"--person", strconv.FormatInt(person.ID, 10), "--provider", "manual-provider", "--idempotency-key", "manual-key", "--json")
	requirements.NoError(err)
	requirements.Len(observed, 2)
	checks.Equal(observed[0], observed[1])
	checks.Contains(first, `"state":"running"`)
	checks.Contains(first, "no API key for manual-provider")
	checks.Contains(second, `"state":"running"`)
	run, err := repo.GetPersonEnrichmentRunContext(t.Context(), observed[0])
	requirements.NoError(err)
	checks.Equal("running", run.State)
}

func TestPersonEnrichmentManualRunRejectsUntrackedPersonWithoutRunOrWork(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := storetest.New(t)
	participantID := f.EnsureParticipant("untracked@example.test", "Untracked Person", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipantContext(t.Context(), participantID)
	requirements.NoError(err)
	provider, profile, _ := enrichmenttest.WorkerProfile(t, f, "manual-untracked", "TEST_MANUAL_PROVIDER_KEY")
	_, _, err = enrichment.New(f.Store).GrantPersonEnrichmentConsent(t.Context(), profile.Fingerprint, "test")
	requirements.NoError(err)
	config := personenrichment.Config{Enabled: true, SuppressionKeyEnv: "TEST_SUPPRESSION_KEY", Providers: []personenrichment.ProviderConfig{provider}}
	deps := testPersonEnrichmentCommandDeps(t, config, f.Store)
	deps.newManualWorker = func(*store.Store, manualEnrichmentWorker) (enrichmentjob.Worker, error) {
		require.FailNow(t, "untracked manual run must not construct a worker")
		return nil, errors.New("unreachable test worker construction")
	}
	_, _, err = executePersonEnrichmentCommand(t, deps, "", "run",
		"--person", strconv.FormatInt(person.ID, 10), "--provider", provider.Name,
		"--idempotency-key", "untracked-key", "--json")
	requirements.ErrorContains(err, "tracked")
	var runs, work int64
	requirements.NoError(f.Store.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM person_enrichment_runs WHERE kind = 'manual' AND requested_by = 'untracked-key'`).Scan(&runs))
	requirements.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
		`SELECT COUNT(*) FROM person_enrichment_work WHERE person_id = ?`), person.ID).Scan(&work))
	checks.Zero(runs)
	checks.Zero(work)
}

func TestPersonEnrichmentManualRunRejectsGloballyDisabledEnrichment(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := storetest.New(t)
	participantID := f.EnsureParticipant("disabled@example.test", "Disabled Person", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipantContext(t.Context(), participantID)
	requirements.NoError(err)
	_, err = f.Store.SetPersonTrackingContext(t.Context(), person.ID, true)
	requirements.NoError(err)
	provider, profile, _ := enrichmenttest.WorkerProfile(t, f, "manual-disabled", "TEST_MANUAL_PROVIDER_KEY")
	_, _, err = enrichment.New(f.Store).GrantPersonEnrichmentConsent(t.Context(), profile.Fingerprint, "test")
	requirements.NoError(err)
	config := personenrichment.Config{
		Enabled: false, SuppressionKeyEnv: "TEST_SUPPRESSION_KEY",
		Providers: []personenrichment.ProviderConfig{provider},
	}
	var workBefore int64
	requirements.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
		`SELECT COUNT(*) FROM person_enrichment_work WHERE person_id = ?`), person.ID).Scan(&workBefore))
	deps := testPersonEnrichmentCommandDeps(t, config, f.Store)
	deps.newManualWorker = func(*store.Store, manualEnrichmentWorker) (enrichmentjob.Worker, error) {
		require.FailNow(t, "disabled manual enrichment must not construct a worker")
		return nil, errors.New("unreachable test worker construction")
	}
	_, _, err = executePersonEnrichmentCommand(t, deps, "", "run",
		"--person", strconv.FormatInt(person.ID, 10), "--provider", provider.Name,
		"--idempotency-key", "disabled-key", "--json")
	requirements.ErrorContains(err, "disabled")
	var runs, work int64
	requirements.NoError(f.Store.DB().QueryRowContext(t.Context(),
		`SELECT COUNT(*) FROM person_enrichment_runs WHERE kind = 'manual' AND requested_by = 'disabled-key'`).Scan(&runs))
	requirements.NoError(f.Store.DB().QueryRowContext(t.Context(), f.Store.Rebind(
		`SELECT COUNT(*) FROM person_enrichment_work WHERE person_id = ?`), person.ID).Scan(&work))
	checks.Zero(runs)
	checks.Equal(workBefore, work)
}

func TestPersonEnrichmentManualRunKeepsRunIDOnLeaseAndAttemptAndReportsFinalCounts(t *testing.T) {
	checks := assert.New(t)
	requirements := require.New(t)
	f := storetest.New(t)
	participantID := f.EnsureParticipant("finished@example.test", "Finished Person", "example.test")
	person, _, err := f.Store.CreatePersonFromParticipantContext(t.Context(), participantID)
	requirements.NoError(err)
	_, err = f.Store.SetPersonTrackingContext(t.Context(), person.ID, true)
	requirements.NoError(err)
	provider, profile, _ := enrichmenttest.WorkerProfile(t, f, "manual-finished", "TEST_MANUAL_PROVIDER_KEY")
	repo := enrichment.New(f.Store)
	_, _, err = repo.GrantPersonEnrichmentConsent(t.Context(), profile.Fingerprint, "test")
	requirements.NoError(err)
	config := personenrichment.Config{Enabled: true, SuppressionKeyEnv: "TEST_SUPPRESSION_KEY", Providers: []personenrichment.ProviderConfig{provider}}
	now := time.Date(2026, 8, 23, 21, 0, 0, 0, time.UTC)
	completionClock := now
	deps := testPersonEnrichmentCommandDeps(t, config, f.Store)
	deps.clock = func() time.Time {
		current := completionClock
		completionClock = completionClock.Add(time.Minute)
		return current
	}
	var attemptID, durableRunID int64
	var calls int
	deps.newManualWorker = func(st *store.Store, _ manualEnrichmentWorker) (enrichmentjob.Worker, error) {
		return personEnrichmentManualWorkerFunc(func(ctx context.Context, runID int64) (bool, error) {
			calls++
			if calls > 1 {
				return false, nil
			}
			lease, claimErr := enrichment.New(st).ClaimWork(ctx, personenrichment.ClaimOptions{
				RunID: runID, Owner: "manual-final-worker", ProviderName: profile.Name, ProfileFingerprint: profile.Fingerprint,
				Now: now, LeaseDuration: time.Minute,
			})
			require.NoError(t, claimErr)
			require.NotNil(t, lease)
			assert.Equal(t, runID, lease.RunID)
			current, getErr := st.GetPersonContext(ctx, person.ID)
			require.NoError(t, getErr)
			attempt, created, beginErr := enrichment.New(st).BeginAttempt(ctx, lease.Token, personenrichment.AttemptStart{
				RunID: runID, PersonID: person.ID, ProfileFingerprint: profile.Fingerprint,
				PayloadHash: strings.Repeat("a", 64), RequestHash: strings.Repeat("b", 64),
				PersonRevision: current.Revision, Trigger: lease.Trigger,
			})
			require.NoError(t, beginErr)
			require.True(t, created)
			assert.Equal(t, runID, attempt.RunID)
			require.NoError(t, enrichment.New(st).MarkTerminal(ctx, attempt.Token, personenrichment.SafeFailure{
				Class: personenrichment.FailureRateLimited, HTTPStatus: 429,
			}))
			attemptID, durableRunID = attempt.ID, runID
			return true, nil
		}), nil
	}

	output, _, err := executePersonEnrichmentCommand(t, deps, "", "run",
		"--person", strconv.FormatInt(person.ID, 10), "--provider", provider.Name,
		"--idempotency-key", "finished-key", "--json")
	requirements.NoError(err)
	checks.Contains(output, `"state":"failed"`)
	checks.Contains(output, `"failed_count":1`)
	checks.Contains(output, `"outcome":"Failed:`)
	history, _, err := executePersonEnrichmentCommand(t, deps, "", "history", "--person", strconv.FormatInt(person.ID, 10), "--limit", "1", "--json")
	requirements.NoError(err)
	checks.Contains(history, `"failure_class":"rate_limited"`)
	checks.Contains(history, "Failed: the provider's rate limit was reached")
	checks.Contains(history, provider.Name)
	status, _, err := executePersonEnrichmentCommand(t, deps, "", "status", "--json")
	requirements.NoError(err)
	checks.Contains(status, `"requests_today":1`)
	checks.Contains(status, `"max_requests_per_day":1000`)
	checks.NotContains(status, `"cost_estimated"`)
	status, _, err = executePersonEnrichmentCommand(t, deps, "", "status")
	requirements.NoError(err)
	checks.Contains(status, "reported cost 0 millionths of a US dollar (leaves out unreported charges)")
	attempt, err := repo.GetPersonEnrichmentAttemptContext(t.Context(), attemptID)
	requirements.NoError(err)
	checks.Equal(durableRunID, attempt.RunID)
	run, err := repo.GetPersonEnrichmentRunContext(t.Context(), durableRunID)
	requirements.NoError(err)
	checks.Equal(int64(1), run.FailedCount)
	checks.Equal("failed", run.State)
	requirements.NotNil(run.CompletedAt)
	checks.True(run.CompletedAt.After(run.RequestedAt),
		"manual runs must record the post-drain completion time, not the pre-run clock read")
}

func executePersonEnrichmentCommand(
	t *testing.T, deps personEnrichmentCommandDeps, stdin string, args ...string,
) (string, string, error) {
	t.Helper()
	root := &cobra.Command{Use: "msgvault", SilenceErrors: true, SilenceUsage: true}
	person := &cobra.Command{Use: "person"}
	person.AddCommand(newPersonEnrichmentCommand(func(context.Context) personEnrichmentCommandDeps { return deps }))
	root.AddCommand(person)
	root.SetArgs(append([]string{"person", "enrichment"}, args...))
	root.SetIn(strings.NewReader(stdin))
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	err := root.ExecuteContext(t.Context())
	return stdout.String(), stderr.String(), err
}

// testPersonEnrichmentCommandDeps composes the production command
// dependencies against an already open store. Credential lookups are the ones
// the daemon builds; only the store, config source, and daemon-subprocess
// detection are replaced.
func testPersonEnrichmentCommandDeps(
	t *testing.T, enrichment personenrichment.Config, st *store.Store,
) personEnrichmentCommandDeps {
	t.Helper()
	cfg := enrichmenttest.Config(t)
	enrichment.ApplyDefaults()
	cfg.People.Enrichment = enrichment
	if enrichment.SuppressionKeyEnv == "TEST_SUPPRESSION_KEY" {
		t.Setenv("TEST_SUPPRESSION_KEY", strings.Repeat("s", 32))
	}
	deps := Runtime{
		Config:    func(context.Context) *config.Config { return cfg },
		OpenStore: func(context.Context) (*store.Store, func(), error) { return st, func() {}, nil },
		InDaemon:  func(context.Context) bool { return true },
	}.dependencies(t.Context())
	return deps
}

func TestPersonEnrichmentLookupOutcome(t *testing.T) {
	assert.Contains(t, enrichmentOutcome(enrichment.PersonEnrichmentAttempt{State: "suppressed", AttemptCount: 1}, personenrichment.ProviderProfile{}), "Nothing saved")
	for _, tc := range []struct{ state, class, want string }{
		{"retry_wait", "transient", "Waiting to retry"}, {"pending", "", "Waiting for the provider"}, {"succeeded", "", "Found"}, {"identity_rejected", "identity_rejected", "Not saved"},
		{"terminal", "missing_identity", "profile link, or a name and a current company"},
		{"suppressed", "suppressed", "opted out"}, {"terminal", "credential_rejected", "refused the API key"},
		{"terminal", "payment_required", "out of credit"}, {"uncertain_start", "uncertain_start", "may still have accepted"},
	} {
		t.Run(tc.state+tc.class, func(t *testing.T) {
			attempt := enrichment.PersonEnrichmentAttempt{State: tc.state}
			if tc.class != "" {
				attempt.FailureClass = &tc.class
			}
			row := enrichmentRow(attempt, personenrichment.ProviderProfile{Kind: personenrichment.ProviderExa, Mode: "people", AllowedIdentifiers: []personenrichment.IdentifierClass{personenrichment.IdentifierName, personenrichment.IdentifierCurrentCompany, personenrichment.IdentifierPublicProfileURL}})
			var out bytes.Buffer
			require.NoError(t, row.write(&out))
			assert.Contains(t, out.String(), tc.want)
		})
	}
	class := "missing_identity"
	a := enrichment.PersonEnrichmentAttempt{State: "terminal", FailureClass: &class}
	profile := personenrichment.ProviderProfile{Kind: personenrichment.ProviderExa, Mode: "people", AllowedIdentifiers: []personenrichment.IdentifierClass{personenrichment.IdentifierPublicProfileURL}}
	assert.NotContains(t, enrichmentOutcome(a, profile), "company")
	profile.AllowedIdentifiers = []personenrichment.IdentifierClass{personenrichment.IdentifierName, personenrichment.IdentifierCurrentCompany}
	assert.NotContains(t, enrichmentOutcome(a, profile), "link")
}

func TestPersonEnrichmentHistoryLabelsEstimatedCost(t *testing.T) {
	amount, adapter := int64(1000), "v1"
	for _, tc := range []struct {
		kind      string
		cost      *int64
		text      string
		estimated bool
	}{
		{personenrichment.ProviderExa, &amount, "cost 1000 millionths of a US dollar (estimate).", true},
		{personenrichment.ProviderExa, nil, "cost unknown.", false},
		{personenrichment.ProviderSixtyfour, &amount, "cost 1000 millionths of a US dollar.", false},
	} {
		row := enrichmentRow(enrichment.PersonEnrichmentAttempt{State: "succeeded", ActualCostUSDMicros: tc.cost, AdapterVersion: &adapter}, personenrichment.ProviderProfile{Kind: tc.kind})
		var out bytes.Buffer
		require.NoError(t, row.write(&out))
		assert.Contains(t, out.String(), tc.text)
		encoded, err := json.Marshal(row)
		require.NoError(t, err)
		assert.Equal(t, tc.estimated, strings.Contains(string(encoded), `"cost_estimated":true`), string(encoded))
	}
}

func TestPersonEnrichmentUnsentLookupCostIsNotAnEstimate(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	provider, profile, _ := enrichmenttest.WorkerProfile(t, f, "unsent", "TEST_UNSENT_KEY")
	repo := enrichment.New(f.Store)
	_, _, err := repo.GrantPersonEnrichmentConsent(ctx, profile.Fingerprint, "test")
	require.NoError(t, err)
	person := enrichmenttest.Person(t, f, "unsent@example.test")
	_, err = f.Store.SetPersonTrackingContext(ctx, person.ID, true)
	require.NoError(t, err)
	person, err = f.Store.GetPersonContext(ctx, person.ID)
	require.NoError(t, err)
	now := time.Now().UTC()
	run, _, err := repo.StartRun(ctx, personenrichment.RunStart{Kind: "scheduled", RequestedBy: "unsent", RequestedAt: now})
	require.NoError(t, err)
	require.NoError(t, repo.PutPersonEnrichmentWorkContext(ctx, enrichment.PersonEnrichmentWorkInput{
		PersonID: person.ID, ProfileFingerprint: profile.Fingerprint,
		Trigger: personenrichment.Trigger{Kind: personenrichment.TriggerManual, Generation: "unsent"}, DueAt: now,
	}))
	lease, err := repo.ClaimWork(ctx, personenrichment.ClaimOptions{
		RunID: run.ID, Owner: "unsent", ProviderName: profile.Name, ProfileFingerprint: profile.Fingerprint,
		Now: now, LeaseDuration: time.Minute,
	})
	require.NoError(t, err)
	require.NotNil(t, lease)
	attempt, _, err := repo.BeginAttempt(ctx, lease.Token, personenrichment.AttemptStart{
		RunID: run.ID, PersonID: person.ID, ProfileFingerprint: profile.Fingerprint,
		PayloadHash: strings.Repeat("a", 64), RequestHash: strings.Repeat("b", 64),
		PersonRevision: person.Revision, Trigger: lease.Trigger,
	})
	require.NoError(t, err)
	// The profile changes before the request goes out, so it is never sent.
	_, err = f.Store.AddPersonCategoryContext(ctx, person.ID, store.PersonCategoryInput{
		OriginalValue: "friend", Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	require.ErrorIs(t, repo.AuthorizeAttemptDispatch(ctx, attempt.Token), ledger.ErrStaleLease)

	deps := testPersonEnrichmentCommandDeps(t, personenrichment.Config{Enabled: true, SuppressionKeyEnv: "TEST_SUPPRESSION_KEY", Providers: []personenrichment.ProviderConfig{provider}}, f.Store)
	history, _, err := executePersonEnrichmentCommand(t, deps, "", "history", "--json")
	require.NoError(t, err)
	require.Contains(t, history, `"actual_cost_usd_micros":0`)
	assert.NotContains(t, history, `"cost_estimated"`)
	status, _, err := executePersonEnrichmentCommand(t, deps, "", "status", "--json")
	require.NoError(t, err)
	assert.NotContains(t, status, `"cost_estimated"`)
}

func TestPersonEnrichmentStatusCostLabels(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	provider, profile, _ := enrichmenttest.WorkerProfile(t, f, "free", "TEST_FREE_KEY")
	_, _, err := enrichment.New(f.Store).GrantPersonEnrichmentConsent(ctx, profile.Fingerprint, "test")
	require.NoError(t, err)
	person := enrichmenttest.Person(t, f, "free@example.test")
	_, err = f.Store.SetPersonTrackingContext(ctx, person.ID, true)
	require.NoError(t, err)
	t.Setenv(provider.APIKeyEnv, "test-key")
	other := provider
	other.Name, other.Kind, other.Mode, other.NumResults, other.Tier = "other", personenrichment.ProviderSixtyfour, "", 0, "standard"
	other.PollEndpoint = other.Endpoint
	other.AllowedIdentifiers = []personenrichment.IdentifierClass{personenrichment.IdentifierName, personenrichment.IdentifierCurrentCompany}
	deps := testPersonEnrichmentCommandDeps(t, personenrichment.Config{Enabled: true, SuppressionKeyEnv: "TEST_SUPPRESSION_KEY", Providers: []personenrichment.ProviderConfig{provider, other}}, f.Store)
	client := &http.Client{Transport: statusTransport(func(*http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusOK, Header: http.Header{"Content-Type": {"application/json"}},
			Body: io.NopCloser(strings.NewReader(`{"requestId":"free","results":[],"costDollars":{"total":0}}`))}, nil
	})}
	deps.newManualWorker = func(st *store.Store, setup manualEnrichmentWorker) (enrichmentjob.Worker, error) {
		gate, err := personenrichment.NewProviderBoundEgressGate(enrichment.New(st), enrichment.New(st), setup.hasher, setup.lookup)
		require.NoError(t, err)
		return personenrichment.NewWorker(enrichment.New(st), st, *gate, map[string]personenrichment.ProviderFactory{provider.Name: func(config personenrichment.ProviderConfig, credential string) (personenrichment.Provider, error) {
			return personenrichment.NewExaProvider(config, credential, client)
		}}, personenrichment.WorkerOptions{
			PauseSince: setup.since, Owner: "manual-free", LeaseDuration: time.Minute, RenewEvery: 10 * time.Second,
			Clock: time.Now, Jitter: func(delay time.Duration) time.Duration { return delay },
			ProviderConfigs:      map[string]personenrichment.ProviderConfig{provider.Name: provider},
			ProviderFingerprints: map[string]string{provider.Name: profile.Fingerprint},
		})
	}
	run, _, err := executePersonEnrichmentCommand(t, deps, "", "run", "--person", strconv.FormatInt(person.ID, 10), "--provider", provider.Name, "--idempotency-key", "free")
	require.NoError(t, err)
	require.Contains(t, run, "cost 0 millionths of a US dollar (estimate)")

	status, _, err := executePersonEnrichmentCommand(t, deps, "", "status", "--json")
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(status, `"cost_estimated":true`), status)
	status, _, err = executePersonEnrichmentCommand(t, deps, "", "status")
	require.NoError(t, err)
	assert.Equal(t, 1, strings.Count(status, "Exa amounts are estimates"), status)
}

func TestPersonEnrichmentManualRunDailyLimit(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	provider, profile, _ := enrichmenttest.WorkerProfile(t, f, "limited", "TEST_LIMITED_PROVIDER_KEY")
	repo := enrichment.New(f.Store)
	_, _, err := repo.GrantPersonEnrichmentConsent(ctx, profile.Fingerprint, "test")
	require.NoError(t, err)
	person := enrichmenttest.Person(t, f, "limited@example.test")
	_, err = f.Store.SetPersonTrackingContext(ctx, person.ID, true)
	require.NoError(t, err)
	_, err = f.Store.DB().ExecContext(ctx, f.Store.Rebind(`INSERT INTO person_enrichment_day_counters(profile_fingerprint,utc_day,requests_started) VALUES (?,?,?)`), profile.Fingerprint, time.Now().UTC().Format(time.DateOnly), profile.MaxRequestsPerDay)
	require.NoError(t, err)
	t.Setenv(provider.APIKeyEnv, "test-key")
	cfg := personenrichment.Config{Enabled: true, SuppressionKeyEnv: "TEST_SUPPRESSION_KEY", Providers: []personenrichment.ProviderConfig{provider}}
	deps := testPersonEnrichmentCommandDeps(t, cfg, f.Store)
	out, _, err := executePersonEnrichmentCommand(t, deps, "", "run", "--person", strconv.FormatInt(person.ID, 10), "--provider", provider.Name, "--idempotency-key", "limited")
	require.NoError(t, err)
	assert.Contains(t, out, "00:00 UTC")
	history, _, err := executePersonEnrichmentCommand(t, deps, "", "history", "--json")
	require.NoError(t, err)
	assert.JSONEq(t, "[]", history)
	_, err = repo.RevokePersonEnrichmentConsent(ctx, profile.Fingerprint, "test")
	require.NoError(t, err)
	cfg = deps.config()
	states, _, err := enrichmentjob.States(ctx, f.Store, cfg, deps.lookupEnv, deps.lookupProvider)
	require.NoError(t, err)
	require.Len(t, states, 1)
	assert.Contains(t, states[0].Notice, "UTC. Needs consent.")
	_, err = f.Store.DB().ExecContext(ctx, f.Store.Rebind(`UPDATE person_enrichment_day_counters SET cost_charged_usd_micros=123 WHERE profile_fingerprint=?`), profile.Fingerprint)
	require.NoError(t, err)
	cfg.Providers[0].MaxRequestsPerDay++
	states, _, err = enrichmentjob.States(ctx, f.Store, cfg, deps.lookupEnv, deps.lookupProvider)
	require.NoError(t, err)
	require.Len(t, states, 1)
	assert.Equal(t, int64(123), states[0].CostUSDMicros)
	assert.True(t, states[0].CostEstimated)
	assert.Zero(t, states[0].RequestsToday)

	switched := &cfg.Providers[0]
	switched.Kind, switched.Mode, switched.NumResults, switched.Tier = personenrichment.ProviderSixtyfour, "", 0, "standard"
	switched.PollEndpoint = switched.Endpoint
	switched.AllowedIdentifiers = []personenrichment.IdentifierClass{personenrichment.IdentifierName, personenrichment.IdentifierCurrentCompany}
	states, problem, err := enrichmentjob.States(ctx, f.Store, cfg, deps.lookupEnv, deps.lookupProvider)
	require.NoError(t, err)
	require.Empty(t, problem)
	require.Len(t, states, 1)
	assert.NotEqual(t, profile.Fingerprint, states[0].Fingerprint)
	assert.True(t, states[0].CostEstimated, "the total still includes the Exa estimate")
}

func TestPersonEnrichmentHistoryRejectsInvalidFiltersBeforeProxy(t *testing.T) {
	for _, flag := range []string{"--person=0", "--person=-1", "--limit=0", "--limit=201"} {
		deps := personEnrichmentCommandDeps{inDaemon: func() bool { return false }, proxyCommand: func(*cobra.Command, []string, map[string]string) error {
			require.FailNow(t, "unexpected proxy")
			return nil
		}}
		_, _, err := executePersonEnrichmentCommand(t, deps, "", "history", flag)
		require.ErrorContains(t, err, strings.Split(flag, "=")[0])
	}
}

func TestPersonEnrichmentRenamedProvider(t *testing.T) {
	f := storetest.New(t)
	provider, profile, _ := enrichmenttest.WorkerProfile(t, f, "original", "TEST_PROVIDER_KEY")
	_, _, err := enrichment.New(f.Store).GrantPersonEnrichmentConsent(t.Context(), profile.Fingerprint, "test")
	require.NoError(t, err)
	provider.Name = "renamed"
	deps := testPersonEnrichmentCommandDeps(t, personenrichment.Config{Enabled: true, SuppressionKeyEnv: "TEST_SUPPRESSION_KEY", Providers: []personenrichment.ProviderConfig{provider}}, f.Store)
	states, problem, err := enrichmentjob.States(t.Context(), f.Store, deps.config(), deps.lookupEnv, nil)
	require.NoError(t, err)
	assert.NotEmpty(t, problem)
	assert.Contains(t, states[0].Notice, provider.Name)
}

func TestPersonEnrichmentInvalidEndpoint(t *testing.T) {
	f := storetest.New(t)
	cfg := enrichmenttest.CLIConfig("TEST_SUPPRESSION_KEY")
	cfg.Providers[0].Endpoint = "https://user:secret@"
	cfg.ApplyDefaults()
	states, problem, err := enrichmentjob.States(t.Context(), f.Store, cfg, nil, nil)
	require.NoError(t, err)
	assert.Contains(t, problem, "endpoint must be a valid web address")
	assert.NotContains(t, states[0].Notice, "secret")
}

func TestPersonEnrichmentDeepInputs(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	provider, _, target := enrichmenttest.WorkerProfile(t, f, "deep", "TEST_DEEP_KEY")
	provider.Mode = "deep"
	provider.AllowedIdentifiers = []personenrichment.IdentifierClass{personenrichment.IdentifierName, personenrichment.IdentifierCurrentCompany}
	profile, err := provider.Profile(personfacts.Catalog{Targets: []personfacts.TargetDescriptor{target}})
	require.NoError(t, err)
	repo := enrichment.New(f.Store)
	_, err = repo.EnsurePersonEnrichmentProfile(ctx, profile)
	require.NoError(t, err)
	_, _, err = repo.GrantPersonEnrichmentConsent(ctx, profile.Fingerprint, "test")
	require.NoError(t, err)
	person := enrichmenttest.Person(t, f, "deep@example.test")
	_, err = f.Store.AddPersonContactPointContext(ctx, person.ID, store.PersonContactPointInput{
		AddressKind: store.ContactAddressURL, OriginalValue: "https://profiles.example.test/person",
		Envelope: store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	require.NoError(t, err)
	_, err = f.Store.SetPersonTrackingContext(ctx, person.ID, true)
	require.NoError(t, err)
	t.Setenv(provider.APIKeyEnv, "test-key")
	deps := testPersonEnrichmentCommandDeps(t, personenrichment.Config{Enabled: true, SuppressionKeyEnv: "TEST_SUPPRESSION_KEY", Providers: []personenrichment.ProviderConfig{provider}}, f.Store)
	out, _, err := executePersonEnrichmentCommand(t, deps, "", "run", "--person", strconv.FormatInt(person.ID, 10), "--provider", provider.Name, "--idempotency-key", "deep")
	require.NoError(t, err)
	assert.Contains(t, out, "public_profile_url")
}

func TestPersonEnrichmentNoticeForUnavailableField(t *testing.T) {
	inactive := false
	description := func(value string) store.AttributeDefinitionUpdate {
		text := &value
		return store.AttributeDefinitionUpdate{Description: &text}
	}
	for name, update := range map[string]store.AttributeDefinitionUpdate{
		"cleared description": description(""),
		"long description":    description(strings.Repeat("a", 281)),
		"inactive":            {IsActive: &inactive},
	} {
		t.Run(name, func(t *testing.T) {
			f := storetest.New(t)
			field, err := f.Store.GetAttributeDefinitionBySlugContext(t.Context(), store.AttributeObjectPerson, "location")
			require.NoError(t, err)
			cfg := enrichmenttest.CLIConfig("TEST_SUPPRESSION_KEY")
			cfg.Providers[0].TargetKeys = []string{field.UniversalID}
			cfg.ApplyDefaults()
			lookup := func(string) (string, bool) { return strings.Repeat("s", 32), true }
			_, problem, err := enrichmentjob.States(t.Context(), f.Store, cfg, lookup, nil)
			require.NoError(t, err)
			require.Empty(t, problem)

			_, err = f.Store.UpdateAttributeDefinitionContext(t.Context(), field.ID, field.Revision, update)
			require.NoError(t, err)
			states, _, err := enrichmentjob.States(t.Context(), f.Store, cfg, lookup, nil)
			require.NoError(t, err)
			require.Len(t, states, 1)
			assert.Contains(t, states[0].Notice, "unavailable (deleted, inactive, or without a usable description)")
			assert.Contains(t, states[0].Notice, `clear "Unavailable field" in Settings`)
		})
	}
}

func TestEnrichmentDuplicatePolicy(t *testing.T) {
	f := storetest.New(t)
	cfg := enrichmenttest.CLIConfig("TEST_SUPPRESSION_KEY")
	cfg.Providers[0].TargetKeys = []string{store.AttributeUniversalIDLocation}
	copyProvider := cfg.Providers[0]
	copyProvider.Name = "copy"
	cfg.Providers = append(cfg.Providers, copyProvider)
	cfg.ApplyDefaults()
	_, _, err := enrichmentjob.Prepare(t.Context(), f.Store, cfg, func(string) (string, bool) { return strings.Repeat("s", 32), true })
	require.ErrorContains(t, err, "exa-default")
	assert.ErrorContains(t, err, "copy")
}

func TestEnrichmentUnavailableHistory(t *testing.T) {
	class := string(personenrichment.FailureProfileUnavailable)
	a := enrichment.PersonEnrichmentAttempt{State: "terminal", FailureClass: &class}
	assert.Equal(t, "Stopped: the provider's settings or consent changed", enrichmentOutcome(a, personenrichment.ProviderProfile{}))
}

func TestPersonEnrichmentManualRetryAfterInterveningKeyRejection(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	provider, profile, _ := enrichmenttest.WorkerProfile(t, f, "retry", "TEST_RETRY_KEY")
	_, _, err := enrichment.New(f.Store).GrantPersonEnrichmentConsent(ctx, profile.Fingerprint, "test")
	require.NoError(t, err)
	first := enrichmenttest.Person(t, f, "first@example.test")
	second := enrichmenttest.Person(t, f, "second@example.test")
	for _, person := range []*store.Person{first, second} {
		_, err = f.Store.SetPersonTrackingContext(ctx, person.ID, true)
		require.NoError(t, err)
	}

	t.Setenv(provider.APIKeyEnv, "old-key")
	deps := testPersonEnrichmentCommandDeps(t, personenrichment.Config{Enabled: true, SuppressionKeyEnv: "TEST_SUPPRESSION_KEY", Providers: []personenrichment.ProviderConfig{provider}}, f.Store)
	// Start both commands before the store records the rejection. Advance the worker clock so the retry falls in the future.
	now := time.Now().UTC().Add(-time.Minute)
	deps.clock = func() time.Time { return now }
	var keys []string
	var factory personenrichment.ProviderFactory = func(_ personenrichment.ProviderConfig, key string) (personenrichment.Provider, error) {
		return &enrichmenttest.Provider{StartFunc: func(_ context.Context, request personenrichment.Request) (personenrichment.Attempt, error) {
			keys = append(keys, key)
			if len(keys) == 1 {
				return personenrichment.Attempt{}, &personenrichment.ProviderError{Class: personenrichment.FailureRateLimited, Status: 429, RetryAfter: "10"}
			}
			if key == "old-key" {
				return personenrichment.Attempt{}, &personenrichment.ProviderError{Class: personenrichment.FailureCredentialRejected, Status: 401}
			}
			result := enrichmenttest.Result(t, request, request.Targets[0], "retry-request", "")
			return personenrichment.Attempt{State: personenrichment.AttemptComplete, RequestID: result.RequestID, AdapterVersion: result.AdapterVersion, SchemaVersion: result.SchemaVersion, ProgramFingerprint: enrichmenttest.ProgramFingerprint(t), Result: &result}, nil
		}}, nil
	}
	deps.newManualWorker = func(st *store.Store, setup manualEnrichmentWorker) (enrichmentjob.Worker, error) {
		gate, err := personenrichment.NewProviderBoundEgressGate(enrichment.New(st), enrichment.New(st), setup.hasher, setup.lookup)
		require.NoError(t, err)
		return personenrichment.NewWorker(enrichment.New(st), st, *gate, map[string]personenrichment.ProviderFactory{provider.Name: factory}, personenrichment.WorkerOptions{
			PauseSince: setup.since, Owner: "manual-retry", LeaseDuration: time.Minute, RenewEvery: 10 * time.Second,
			Clock: func() time.Time { return now.Add(time.Minute) }, Jitter: func(delay time.Duration) time.Duration { return delay },
			ProviderConfigs:      map[string]personenrichment.ProviderConfig{provider.Name: provider},
			ProviderFingerprints: map[string]string{provider.Name: profile.Fingerprint},
		})
	}
	run := func(person *store.Person, key string) {
		t.Helper()
		_, _, err := executePersonEnrichmentCommand(t, deps, "", "run", "--person", strconv.FormatInt(person.ID, 10), "--provider", provider.Name, "--idempotency-key", key)
		require.NoError(t, err)
	}
	run(first, "first")
	history, _, err := executePersonEnrichmentCommand(t, deps, "", "history", "--person", strconv.FormatInt(first.ID, 10))
	require.NoError(t, err)
	assert.Contains(t, history, "Waiting to retry: the provider's rate limit was reached")
	now = now.Add(30 * time.Second)
	run(second, "second")
	require.Equal(t, []string{"old-key", "old-key"}, keys)
	t.Setenv(provider.APIKeyEnv, "corrected-key")
	now = now.Add(2 * time.Minute)
	run(first, "first")
	assert.Equal(t, []string{"old-key", "old-key", "corrected-key"}, keys)
}

func TestPersonEnrichmentHistoryUncertainStart(t *testing.T) {
	f := storetest.New(t)
	ctx := t.Context()
	provider, profile, _ := enrichmenttest.WorkerProfile(t, f, "dropped", "TEST_DROPPED_KEY")
	_, _, err := enrichment.New(f.Store).GrantPersonEnrichmentConsent(ctx, profile.Fingerprint, "test")
	require.NoError(t, err)
	person := enrichmenttest.Person(t, f, "dropped@example.test")
	_, err = f.Store.SetPersonTrackingContext(ctx, person.ID, true)
	require.NoError(t, err)
	t.Setenv(provider.APIKeyEnv, "test-key")
	deps := testPersonEnrichmentCommandDeps(t, personenrichment.Config{Enabled: true, SuppressionKeyEnv: "TEST_SUPPRESSION_KEY", Providers: []personenrichment.ProviderConfig{provider}}, f.Store)
	deps.newManualWorker = func(st *store.Store, setup manualEnrichmentWorker) (enrichmentjob.Worker, error) {
		gate, err := personenrichment.NewProviderBoundEgressGate(enrichment.New(st), enrichment.New(st), setup.hasher, setup.lookup)
		require.NoError(t, err)
		return personenrichment.NewWorker(enrichment.New(st), st, *gate, map[string]personenrichment.ProviderFactory{provider.Name: func(personenrichment.ProviderConfig, string) (personenrichment.Provider, error) {
			return &enrichmenttest.Provider{StartFunc: func(context.Context, personenrichment.Request) (personenrichment.Attempt, error) {
				return personenrichment.Attempt{}, errors.New("connection dropped")
			}}, nil
		}}, personenrichment.WorkerOptions{
			PauseSince: setup.since, Owner: "manual-dropped", LeaseDuration: time.Minute, RenewEvery: 10 * time.Second,
			Clock: time.Now, Jitter: func(delay time.Duration) time.Duration { return delay },
			ProviderConfigs:      map[string]personenrichment.ProviderConfig{provider.Name: provider},
			ProviderFingerprints: map[string]string{provider.Name: profile.Fingerprint},
		})
	}
	_, _, err = executePersonEnrichmentCommand(t, deps, "", "run", "--person", strconv.FormatInt(person.ID, 10), "--provider", provider.Name, "--idempotency-key", "dropped")
	require.NoError(t, err)
	history, _, err := executePersonEnrichmentCommand(t, deps, "", "history")
	require.NoError(t, err)
	assert.Contains(t, history, "No clear answer: the provider may still have accepted and charged for the lookup")
}

func TestDefaultPersonEnrichmentLookupReadsRuntimeConfig(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	configured := enrichmenttest.Config(t)
	t.Setenv("TEST_PROVIDER_KEY", "")
	configured.People.Enrichment = enrichmenttest.CLIConfig(providercredentials.StoredSuppressionEnvironment)
	empty, err := providercredentials.Read(configured.TokensDir())
	requirements.NoError(err)
	stored, err := providercredentials.PutSuppression(
		configured.TokensDir(), empty.ETag, "runtime-suppression-key-0123456789012345",
	)
	requirements.NoError(err)

	provider := configured.People.Enrichment.Providers[0]
	_, err = providercredentials.Put(configured.TokensDir(), stored.ETag,
		providercredentials.PersonEnrichmentID(provider.Name), provider.Endpoint, "stored-enrichment-secret")
	requirements.NoError(err)
	deps := Runtime{Config: func(context.Context) *config.Config { return configured }}.dependencies(t.Context())

	value, ok := deps.lookupEnv(providercredentials.StoredSuppressionEnvironment)
	assertions.True(ok)
	assertions.Equal("runtime-suppression-key-0123456789012345", value)
	value, ok = deps.proxyLookupEnv(providercredentials.StoredSuppressionEnvironment)
	assertions.False(ok)
	assertions.Empty(value)
}

func TestPersonEnrichmentOptOutSuppressesContactDetailsEmbeddedInDisplayName(t *testing.T) {
	requirements := require.New(t)
	f := storetest.New(t)
	ctx := t.Context()

	// Person A stores an email only inside a display name (not as a structured
	// email contact point) plus a 7+-digit display name.
	pidA, err := f.Store.EnsureParticipantByIdentifierContext(ctx, "beeper", "beeper:acct:@a:example.test", "Alex o'connor@example.test")
	requirements.NoError(err)
	personA, _, err := f.Store.CreatePersonFromParticipantContext(ctx, pidA)
	requirements.NoError(err)
	_, err = f.Store.AddPersonNameContext(ctx, personA.ID, store.PersonNameInput{
		NameKind:      store.PersonNameFormatted,
		Formatted:     new("Alex +1\u2011202\u2011555\u20110100"),
		OriginalValue: "Alex +1\u2011202\u2011555\u20110100",
		Envelope:      store.ValueEnvelopeInput{Source: store.ProvenanceUser},
	})
	requirements.NoError(err)

	provider, profile, _ := enrichmenttest.WorkerProfile(t, f, "embedded-optout", "TEST_EMBEDDED_KEY")
	repo := enrichment.New(f.Store)
	_, _, err = repo.GrantPersonEnrichmentConsent(ctx, profile.Fingerprint, "test")
	requirements.NoError(err)

	cfg := personenrichment.Config{
		Enabled: true, SuppressionKeyEnv: "TEST_SUPPRESSION_KEY",
		Providers: []personenrichment.ProviderConfig{provider},
	}
	deps := testPersonEnrichmentCommandDeps(t, cfg, f.Store)
	_, _, err = executePersonEnrichmentCommand(t, deps, "", "suppress", "--person", strconv.FormatInt(personA.ID, 10), "--reason", "opt_out")
	requirements.NoError(err)

	key, ok := deps.lookupEnv("TEST_SUPPRESSION_KEY")
	requirements.True(ok)
	hasher, err := personenrichment.NewSuppressionHasher([]byte(key))
	requirements.NoError(err)
	gate, err := personenrichment.NewEgressGate(repo, repo, hasher, func(string) (string, bool) { return "secret", true })
	requirements.NoError(err)

	// A separate person record sharing the embedded email must be blocked from
	// enrichment, and any 7+-digit display name must be rejected outright.
	_, err = gate.Authorize(ctx, personenrichment.EgressInput{
		Request: personenrichment.Request{Identity: personenrichment.Identity{Email: "o'connor@example.test"}},
		Profile: profile,
	})
	requirements.ErrorIs(err, personenrichment.ErrSuppressed)

	_, err = gate.Authorize(ctx, personenrichment.EgressInput{
		Request: personenrichment.Request{Identity: personenrichment.Identity{
			Name:           "Alex +1\u2011202\u2011555\u20110100",
			CurrentCompany: "Example Labs",
			Email:          "different@example.test",
		}},
		Profile: profile,
	})
	requirements.ErrorContains(err, "7 or more digits")
}
