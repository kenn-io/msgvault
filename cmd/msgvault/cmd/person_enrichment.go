package cmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/store"
)

const personEnrichmentConsentActor = "cli"

type personEnrichmentManualWorkerFunc func(context.Context, int64) (bool, error)

func (f personEnrichmentManualWorkerFunc) RunOnce(ctx context.Context, runID int64) (bool, error) {
	return f(ctx, runID)
}

type personEnrichmentCommandDeps struct {
	lookupProvider     personenrichment.ProviderCredentialLookup
	bind               func(context.Context) personEnrichmentCommandDeps
	config             func() personenrichment.Config
	openStore          func() (*store.Store, func(), error)
	lookupEnv          personenrichment.CredentialLookup
	proxyLookupEnv     personenrichment.CredentialLookup
	isDaemonSubprocess func() bool
	proxyArgs          func(*cobra.Command, []string, map[string]string) error
	newManualWorker    func(*store.Store, manualEnrichmentWorker) (personEnrichmentScheduleWorker, error)
	clock              func() time.Time
}

func defaultPersonEnrichmentCommandDeps(contexts ...context.Context) personEnrichmentCommandDeps {
	if len(contexts) > 0 {
		state := invocationFromContext(contexts[0])
		deps := defaultPersonEnrichmentCommandDeps()
		if state != nil {
			return deps.bind(contexts[0])
		}
	}
	return personEnrichmentCommandDeps{
		bind: func(ctx context.Context) personEnrichmentCommandDeps {
			deps := defaultPersonEnrichmentCommandDeps()
			state := invocationFromContext(ctx)
			var currentCfg *config.Config
			if state != nil && state.cfg != nil {
				currentCfg = state.cfg
			}
			deps.config = func() personenrichment.Config {
				if currentCfg == nil {
					return personenrichment.Config{}
				}
				return currentCfg.People.Enrichment
			}
			deps.lookupProvider = personEnrichmentProviderCredentialLookup(currentCfg)
			deps.lookupEnv = func(name string) (string, bool) {
				return personEnrichmentEnvironmentLookup(currentCfg)(name)
			}
			deps.openStore = func() (*store.Store, func(), error) {
				return openWritableStoreAndInitForInvocation(ctx, state)
			}
			return deps
		},
		config: func() personenrichment.Config {
			return personenrichment.Config{}
		},
		openStore: func() (*store.Store, func(), error) {
			return nil, nil, errors.New("configuration is unavailable")
		},
		lookupEnv: func(name string) (string, bool) {
			return personEnrichmentEnvironmentLookup(nil)(name)
		},
		lookupProvider:     personEnrichmentProviderCredentialLookup(nil),
		proxyLookupEnv:     os.LookupEnv,
		isDaemonSubprocess: isDaemonCLISubprocess,
		proxyArgs: func(command *cobra.Command, args []string, env map[string]string) error {
			return runDaemonCLICommandHTTPWithEnv(command, args, env, false, false)
		},
		newManualWorker: newPersonEnrichmentCLIWorker,
		clock:           time.Now,
	}
}

func newPersonEnrichmentCommand(deps personEnrichmentCommandDeps) *cobra.Command {
	command := &cobra.Command{Use: "enrichment", Short: "Manage external person enrichment"}
	command.AddCommand(
		newPersonEnrichmentStatusCommand(deps),
		newPersonEnrichmentHistoryCommand(deps),
		newPersonEnrichmentProfilesCommand(deps),
		newPersonEnrichmentConsentCommand(deps),
		newPersonEnrichmentRevokeCommand(deps),
		newPersonEnrichmentRunCommand(deps),
		newPersonEnrichmentSuppressCommand(deps),
	)
	return command
}

func proxyPersonEnrichmentCommand(command *cobra.Command, args []string, deps personEnrichmentCommandDeps) error {
	proxied, err := daemonCLIArgsFromCobra(command, args)
	if err != nil {
		return err
	}
	return deps.proxyArgs(command, proxied, nil)
}

func proxyPersonEnrichmentCommandWithEnv(
	command *cobra.Command, args []string, deps personEnrichmentCommandDeps, names ...string,
) error {
	proxied, err := daemonCLIArgsFromCobra(command, args)
	if err != nil {
		return err
	}
	env := make(map[string]string, len(names))
	lookup := deps.proxyLookupEnv
	if lookup == nil {
		lookup = deps.lookupEnv
	}
	for _, name := range names {
		if name == "" || name == providercredentials.StoredSuppressionEnvironment {
			continue
		}
		if value, ok := lookup(name); ok && value != "" {
			env[name] = value
		}
	}
	if len(env) == 0 {
		env = nil
	}
	return deps.proxyArgs(command, proxied, env)
}

type personEnrichmentStatusOutput struct {
	Providers    []store.PersonEnrichmentProviderState `json:"providers"`
	SetupError   string                                `json:"setup_error,omitempty"`
	Profiles     []personenrichment.ProviderProfile    `json:"profiles"`
	Consents     []store.ProviderConsentStatus         `json:"consents"`
	Suppressions []store.PersonEnrichmentSuppression   `json:"suppressions"`
}

func newPersonEnrichmentStatusCommand(deps personEnrichmentCommandDeps) *cobra.Command {
	var limit int
	var jsonOutput bool
	command := &cobra.Command{
		Use: "status", Args: cobra.NoArgs, Short: "Show provider setup, consent, usage, and opt-outs",
		RunE: func(command *cobra.Command, args []string) error {
			if invocationFromContext(command.Context()) != nil && deps.bind != nil {
				deps = deps.bind(command.Context())
			}
			if !deps.isDaemonSubprocess() {
				return proxyPersonEnrichmentCommand(command, args, deps)
			}
			if limit < 1 || limit > 200 {
				return errors.New("status limit must be in [1,200]")
			}
			st, cleanup, err := deps.openStore()
			if err != nil {
				return err
			}
			defer cleanup()
			profiles, err := st.ListPersonEnrichmentProfilesContext(command.Context())
			if err != nil {
				return err
			}
			output := personEnrichmentStatusOutput{Profiles: profiles}
			output.Providers, output.SetupError, err = personEnrichmentStates(command.Context(), st, deps.config(), deps.lookupEnv, deps.lookupProvider)
			if err != nil {
				return err
			}
			for _, profile := range profiles {
				status, statusErr := st.PersonEnrichmentConsentStatus(command.Context(), profile.Fingerprint)
				if statusErr != nil {
					return statusErr
				}
				output.Consents = append(output.Consents, *status)
			}
			output.Suppressions, err = st.ListPersonEnrichmentSuppressionsContext(command.Context(),
				store.PersonEnrichmentSuppressionFilter{Limit: limit})
			if err != nil {
				return err
			}
			if jsonOutput {
				return json.MarshalEncode(jsontext.NewEncoder(command.OutOrStdout()), output, json.Deterministic(true))
			}
			if output.SetupError != "" {
				if _, err := fmt.Fprintln(command.OutOrStdout(), output.SetupError); err != nil {
					return fmt.Errorf("write person enrichment status: %w", err)
				}
				output.Providers = nil
			}
			for _, state := range output.Providers {
				var estimated string
				if state.CostEstimated {
					estimated = "; Exa amounts are estimates"
				}
				if _, err := fmt.Fprintf(command.OutOrStdout(), "%s %s: consent %t, paused %t, requests today %d/%d, reported cost %d millionths of a US dollar (leaves out unreported charges%s), people waiting %d. %s\n", state.Name, state.Fingerprint, state.Consent, state.Paused, state.RequestsToday, state.MaxRequestsPerDay, state.CostUSDMicros, estimated, state.Waiting, state.Notice); err != nil {
					return fmt.Errorf("write person enrichment status: %w", err)
				}
			}
			_, err = fmt.Fprintf(command.OutOrStdout(), "Profiles: %d\nSuppressions shown: %d\n",
				len(output.Profiles), len(output.Suppressions))
			if err != nil {
				return fmt.Errorf("write person enrichment status: %w", err)
			}
			return nil
		},
	}
	command.Flags().IntVar(&limit, "limit", 20, "Maximum suppression history rows (1-200)")
	command.Flags().BoolVar(&jsonOutput, flagJSON, false, "Output structured JSON")
	return command
}

func newPersonEnrichmentProfilesCommand(deps personEnrichmentCommandDeps) *cobra.Command {
	var jsonOutput bool
	command := &cobra.Command{
		Use: "profiles", Args: cobra.NoArgs, Short: "List immutable enrichment provider profiles",
		RunE: func(command *cobra.Command, args []string) error {
			if invocationFromContext(command.Context()) != nil && deps.bind != nil {
				deps = deps.bind(command.Context())
			}
			if !deps.isDaemonSubprocess() {
				return proxyPersonEnrichmentCommand(command, args, deps)
			}
			st, cleanup, err := deps.openStore()
			if err != nil {
				return err
			}
			defer cleanup()
			profiles, err := st.ListPersonEnrichmentProfilesContext(command.Context())
			if err != nil {
				return err
			}
			if jsonOutput {
				return json.MarshalEncode(jsontext.NewEncoder(command.OutOrStdout()), profiles, json.Deterministic(true))
			}
			for _, profile := range profiles {
				if _, err := fmt.Fprintf(command.OutOrStdout(), "%s\t%s\t%s\n",
					profile.Fingerprint, profile.Name, profile.ProviderNamespace); err != nil {
					return fmt.Errorf("write person enrichment profile: %w", err)
				}
			}
			return nil
		},
	}
	command.Flags().BoolVar(&jsonOutput, flagJSON, false, "Output structured JSON")
	return command
}

func newPersonEnrichmentConsentCommand(deps personEnrichmentCommandDeps) *cobra.Command {
	var jsonOutput bool
	command := &cobra.Command{
		Use: "consent <fingerprint>", Args: cobra.ExactArgs(1), Short: "Grant exact enrichment policy consent",
		RunE: func(command *cobra.Command, args []string) error {
			if invocationFromContext(command.Context()) != nil && deps.bind != nil {
				deps = deps.bind(command.Context())
			}
			if !deps.isDaemonSubprocess() {
				return proxyPersonEnrichmentCommand(command, args, deps)
			}
			st, cleanup, err := deps.openStore()
			if err != nil {
				return err
			}
			defer cleanup()
			consent, created, err := st.GrantPersonEnrichmentConsent(
				command.Context(), args[0], personEnrichmentConsentActor)
			if err != nil {
				return err
			}
			if jsonOutput {
				return json.MarshalEncode(jsontext.NewEncoder(command.OutOrStdout()), struct {
					Consent *store.ProviderConsent `json:"consent"`
					Created bool                   `json:"created"`
				}{consent, created}, json.Deterministic(true))
			}
			_, err = fmt.Fprintf(command.OutOrStdout(), "Consent active for %s\n", consent.ProfileFingerprint)
			if err != nil {
				return fmt.Errorf("write person enrichment consent: %w", err)
			}
			return nil
		},
	}
	command.Flags().BoolVar(&jsonOutput, flagJSON, false, "Output structured JSON")
	return command
}

func newPersonEnrichmentRevokeCommand(deps personEnrichmentCommandDeps) *cobra.Command {
	var all bool
	var jsonOutput bool
	command := &cobra.Command{
		Use: "revoke [fingerprint]", Args: cobra.MaximumNArgs(1), Short: "Revoke exact enrichment policy consent",
		RunE: func(command *cobra.Command, args []string) error {
			if invocationFromContext(command.Context()) != nil && deps.bind != nil {
				deps = deps.bind(command.Context())
			}
			if all == (len(args) == 1) {
				return errors.New("revoke requires exactly one fingerprint or --all")
			}
			if !deps.isDaemonSubprocess() {
				return proxyPersonEnrichmentCommand(command, args, deps)
			}
			st, cleanup, err := deps.openStore()
			if err != nil {
				return err
			}
			defer cleanup()
			var revoked int64
			if all {
				revoked, err = st.RevokeAllPersonEnrichmentConsents(command.Context(), personEnrichmentConsentActor)
			} else {
				var changed bool
				changed, err = st.RevokePersonEnrichmentConsent(command.Context(), args[0], personEnrichmentConsentActor)
				if changed {
					revoked = 1
				}
			}
			if err != nil {
				return err
			}
			if jsonOutput {
				return json.MarshalEncode(jsontext.NewEncoder(command.OutOrStdout()), map[string]int64{"revoked": revoked}, json.Deterministic(true))
			}
			_, err = fmt.Fprintf(command.OutOrStdout(), "Revoked: %d\n", revoked)
			if err != nil {
				return fmt.Errorf("write person enrichment revocation: %w", err)
			}
			return nil
		},
	}
	command.Flags().BoolVar(&all, "all", false, "Revoke all active enrichment policies")
	command.Flags().BoolVar(&jsonOutput, flagJSON, false, "Output structured JSON")
	return command
}

func newPersonEnrichmentRunCommand(deps personEnrichmentCommandDeps) *cobra.Command {
	var personID int64
	var providerName string
	var idempotencyKey string
	var jsonOutput bool
	command := &cobra.Command{
		Use: "run", Args: cobra.NoArgs, Short: "Run durable enrichment work for one person and provider",
		RunE: func(command *cobra.Command, args []string) error {
			if invocationFromContext(command.Context()) != nil && deps.bind != nil {
				deps = deps.bind(command.Context())
			}
			if personID <= 0 || strings.TrimSpace(providerName) == "" || strings.TrimSpace(idempotencyKey) == "" {
				return errors.New("run requires --person, --provider, and --idempotency-key")
			}
			config := deps.config()
			if !config.Enabled {
				return errors.New("person enrichment is disabled")
			}
			if !deps.isDaemonSubprocess() {
				provider, ok := personEnrichmentProviderConfig(config, providerName)
				if !ok {
					return fmt.Errorf("person enrichment provider %q is not enabled", providerName)
				}
				return proxyPersonEnrichmentCommandWithEnv(command, args, deps,
					config.SuppressionKeyEnv, provider.APIKeyEnv)
			}
			return runPersonEnrichmentManual(
				command, deps, config, personID, providerName, idempotencyKey, jsonOutput)
		},
	}
	command.Flags().Int64Var(&personID, "person", 0, "Person ID")
	command.Flags().StringVar(&providerName, "provider", "", "Configured provider name")
	command.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "Durable caller idempotency key")
	command.Flags().BoolVar(&jsonOutput, flagJSON, false, "Output structured JSON")
	return command
}

func runPersonEnrichmentManual(
	command *cobra.Command, deps personEnrichmentCommandDeps, config personenrichment.Config,
	personID int64, providerName, idempotencyKey string, jsonOutput bool,
) error {
	st, cleanup, err := deps.openStore()
	if err != nil {
		return err
	}
	defer cleanup()
	provider, ok := personEnrichmentProviderConfig(config, providerName)
	if !ok {
		return fmt.Errorf("person enrichment provider %q is not enabled", providerName)
	}
	hasher, profiles, err := preparePersonEnrichment(command.Context(), st, config, deps.lookupEnv)
	if err != nil {
		return err
	}
	profile := profiles[provider.Name]
	if _, err := st.EnsurePersonEnrichmentProfile(command.Context(), profile); err != nil {
		return err
	}
	clockNow := func() time.Time {
		if deps.clock != nil {
			return deps.clock().UTC()
		}
		return time.Now().UTC()
	}
	now := clockNow()
	run, _, err := st.StartManualPersonEnrichmentRunContext(
		command.Context(), personID, profile.Fingerprint, idempotencyKey, now)
	if err != nil {
		return err
	}
	if run.State == "running" {
		worker, err := deps.newManualWorker(st, manualEnrichmentWorker{provider: provider, profile: profile, hasher: hasher, lookup: deps.lookupProvider, lease: config.LeaseDuration, since: now})
		if err != nil {
			return err
		}
		for {
			processed, err := worker.RunOnce(command.Context(), run.ID)
			if err != nil {
				return err
			}
			if !processed {
				break
			}
		}
		err = st.CompleteRun(command.Context(), run.ID, personenrichment.RunCompletion{
			State: "", CompletedAt: clockNow(),
		})
		if err != nil && !errors.Is(err, store.ErrRunNotTerminal) {
			return err
		}
	}
	stored, err := st.GetPersonEnrichmentRunContext(command.Context(), run.ID)
	if err != nil {
		return err
	}
	attempts, err := st.ListPersonEnrichmentAttemptsContext(command.Context(), store.PersonEnrichmentAttemptFilter{
		RunID: stored.ID, PersonID: personID, ProfileFingerprint: profile.Fingerprint, Limit: 1,
	})
	if err != nil {
		return err
	}
	output := struct {
		*store.PersonEnrichmentRun

		Outcome string                `json:"outcome"`
		Lookup  *enrichmentHistoryRow `json:"lookup,omitempty"`
	}{PersonEnrichmentRun: stored}
	if len(attempts) > 0 {
		row := enrichmentRow(attempts[0], profile)
		output.Lookup = &row
		output.Outcome = row.Outcome
	} else {
		state, err := enrichmentState(command.Context(), st, profile, deps.lookupProvider)
		if err != nil {
			return err
		}
		output.Outcome = state.Notice
		if output.Outcome == "" {
			output.Outcome = "No lookup recorded for this run"
		}
	}
	if jsonOutput {
		return json.MarshalEncode(jsontext.NewEncoder(command.OutOrStdout()), output, json.Deterministic(true))
	}
	if output.Lookup != nil {
		return output.Lookup.write(command.OutOrStdout())
	}
	_, err = fmt.Fprintf(command.OutOrStdout(), "Run %d: %s\n", stored.ID, output.Outcome)
	if err != nil {
		return fmt.Errorf("write person enrichment run: %w", err)
	}
	return nil
}

func newPersonEnrichmentSuppressCommand(deps personEnrichmentCommandDeps) *cobra.Command {
	var personID int64
	var providerName string
	var providerNamespace string
	var class string
	var version string
	var keyID string
	var digestHex string
	var reason string
	var actor string
	command := &cobra.Command{
		Use: "suppress", Args: cobra.NoArgs, Short: "Suppress enrichment by person or stdin identifier",
		RunE: func(command *cobra.Command, _ []string) error {
			if invocationFromContext(command.Context()) != nil && deps.bind != nil {
				deps = deps.bind(command.Context())
			}
			personMode := personID > 0
			providerMode := strings.TrimSpace(providerName) != "" || strings.TrimSpace(providerNamespace) != ""
			if personMode == providerMode {
				return errors.New("suppress requires exactly one of --person or --provider with --identifier-class")
			}
			if personMode && (strings.TrimSpace(providerName) != "" ||
				strings.TrimSpace(providerNamespace) != "" || strings.TrimSpace(class) != "" ||
				strings.TrimSpace(version) != "" || strings.TrimSpace(keyID) != "" ||
				strings.TrimSpace(digestHex) != "" || strings.TrimSpace(actor) != "") {
				return errors.New("person suppression does not accept provider digest metadata")
			}
			suppressionReason, err := personEnrichmentCLIReason(reason)
			if err != nil {
				return err
			}
			if !deps.isDaemonSubprocess() {
				if personMode {
					return proxyPersonEnrichmentCommandWithEnv(command, nil, deps,
						deps.config().SuppressionKeyEnv)
				}
				return proxyPersonEnrichmentDigest(command, deps, providerName,
					personenrichment.SuppressionIdentifierClass(class), suppressionReason)
			}
			st, cleanup, err := deps.openStore()
			if err != nil {
				return err
			}
			defer cleanup()
			if personMode {
				return suppressPersonEnrichmentPerson(command, deps, st, personID, suppressionReason)
			}
			return persistPersonEnrichmentDigest(command, deps, st, providerNamespace,
				personenrichment.SuppressionIdentifierClass(class), version, keyID,
				digestHex, suppressionReason, actor)
		},
	}
	command.Flags().Int64Var(&personID, "person", 0, "Suppress every current identifier for this person")
	command.Flags().StringVar(&providerName, "provider", "", "Configured provider name")
	command.Flags().StringVar(&class, "identifier-class", "", "Identifier class")
	command.Flags().StringVar(&reason, "reason", "", "opt_out or data_subject_request")
	command.Flags().StringVar(&providerNamespace, "provider-namespace", "", "Digest-only provider namespace")
	command.Flags().StringVar(&version, "normalization-version", "", "Digest normalization version")
	command.Flags().StringVar(&keyID, "key-id", "", "Suppression key ID")
	command.Flags().StringVar(&digestHex, "digest", "", "Hex suppression digest")
	command.Flags().StringVar(&actor, "actor", "", "Safe audit actor")
	for _, name := range []string{"provider-namespace", "normalization-version", "key-id", "digest", "actor"} {
		_ = command.Flags().MarkHidden(name)
	}
	return command
}

func proxyPersonEnrichmentDigest(
	command *cobra.Command, deps personEnrichmentCommandDeps, providerName string,
	class personenrichment.SuppressionIdentifierClass,
	reason store.PersonEnrichmentSuppressionReason,
) error {
	provider, ok := personEnrichmentProviderConfig(deps.config(), providerName)
	if !ok {
		return fmt.Errorf("person enrichment provider %q is not enabled", providerName)
	}
	namespace, err := provider.ProviderNamespace()
	if err != nil {
		return err
	}
	key, ok := deps.lookupEnv(deps.config().SuppressionKeyEnv)
	if !ok || key == "" {
		return fmt.Errorf("person enrichment suppression key environment %q is not set",
			deps.config().SuppressionKeyEnv)
	}
	keyBytes := []byte(key)
	hasher, err := personenrichment.NewSuppressionHasher(keyBytes)
	clear(keyBytes)
	if err != nil {
		return err
	}
	values, err := readPersonEnrichmentSuppressionInput(command.InOrStdin(), class)
	if err != nil {
		return err
	}
	normalized, err := personenrichment.NormalizeSuppressionIdentifier(class, values)
	clearPersonEnrichmentStrings(values)
	if err != nil {
		return errors.New("suppression identifier input is invalid")
	}
	digest := hasher.Digest(namespace, normalized.Class, normalized.NormalizationVersion, normalized.Value)
	normalized.Value = ""
	args := []string{
		"person", "enrichment", "suppress",
		"--provider-namespace=" + digest.ProviderNamespace,
		"--identifier-class=" + string(digest.IdentifierClass),
		"--normalization-version=" + digest.NormalizationVersion,
		"--key-id=" + digest.KeyID,
		"--digest=" + hex.EncodeToString(digest.Digest),
		"--reason=" + string(reason), "--actor=" + personEnrichmentConsentActor,
	}
	return deps.proxyArgs(command, args, nil)
}

func readPersonEnrichmentSuppressionInput(
	reader io.Reader, class personenrichment.SuppressionIdentifierClass,
) ([]string, error) {
	count := 1
	if class == personenrichment.SuppressionNameCompany {
		count = 2
	}
	buffered := bufio.NewReaderSize(reader, 4096)
	values := make([]string, 0, count)
	for i := range count {
		line, err := buffered.ReadBytes('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			clear(line)
			clearPersonEnrichmentStrings(values)
			return nil, fmt.Errorf("read suppression input: %w", err)
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			clear(line)
			clearPersonEnrichmentStrings(values)
			if class == personenrichment.SuppressionNameCompany {
				return nil, errors.New("name_company requires non-empty name and company")
			}
			return nil, fmt.Errorf("%s requires one non-empty stdin line", class)
		}
		values = append(values, string(trimmed))
		clear(line)
		if errors.Is(err, io.EOF) && i+1 < count {
			clearPersonEnrichmentStrings(values)
			return nil, errors.New("name_company requires exactly name and company")
		}
	}
	extra, err := buffered.ReadBytes('\n')
	if len(bytes.TrimSpace(extra)) != 0 || (err == nil && len(extra) != 0) {
		clear(extra)
		clearPersonEnrichmentStrings(values)
		return nil, fmt.Errorf("%s accepts exactly %d stdin line(s)", class, count)
	}
	clear(extra)
	if err != nil && !errors.Is(err, io.EOF) {
		clearPersonEnrichmentStrings(values)
		return nil, fmt.Errorf("read trailing suppression input: %w", err)
	}
	return values, nil
}

func persistPersonEnrichmentDigest(
	command *cobra.Command, deps personEnrichmentCommandDeps, st *store.Store, namespace string,
	class personenrichment.SuppressionIdentifierClass, version, keyID, digestHex string,
	reason store.PersonEnrichmentSuppressionReason, actor string,
) error {
	digest, err := hex.DecodeString(digestHex)
	if err != nil {
		return errors.New("suppression digest is invalid")
	}
	if actor != personEnrichmentConsentActor {
		return errors.New("suppression actor is invalid")
	}
	hasher, err := loadPersonEnrichmentSuppressionHasher(
		command.Context(), st, deps.config(), deps.lookupEnv)
	if err != nil {
		return err
	}
	configuredKeyID, err := hasher.KeyID()
	if err != nil {
		return err
	}
	if keyID != configuredKeyID {
		return personenrichment.ErrSuppressionKeyMismatch
	}
	input := store.PersonEnrichmentSuppressionInput{
		ProviderNamespace: namespace, IdentifierClass: class, NormalizationVersion: version,
		KeyID: keyID, Digest: digest, Reason: reason, Actor: actor,
	}
	if err := st.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(command.Context(), configuredKeyID,
		[]store.PersonEnrichmentSuppressionInput{input}); err != nil {
		return err
	}
	rows, err := st.ListPersonEnrichmentSuppressionsContext(command.Context(),
		store.PersonEnrichmentSuppressionFilter{
			ProviderNamespace: namespace, IdentifierClass: class,
			NormalizationVersion: version, KeyID: keyID, Limit: 1,
		})
	if err != nil {
		return err
	}
	if len(rows) != 1 {
		return errors.New("suppression insert was not durable")
	}
	_, err = fmt.Fprintf(command.OutOrStdout(), "Suppressed %s digest %s\n", class, rows[0].DigestPrefix)
	if err != nil {
		return fmt.Errorf("write person enrichment suppression: %w", err)
	}
	return nil
}

func suppressPersonEnrichmentPerson(
	command *cobra.Command, deps personEnrichmentCommandDeps, st *store.Store,
	personID int64, reason store.PersonEnrichmentSuppressionReason,
) error {
	hasher, err := loadPersonEnrichmentSuppressionHasher(command.Context(), st, deps.config(), deps.lookupEnv)
	if err != nil {
		return err
	}
	adapter := &storeAPIAdapter{
		store: st, personEnrichmentConfig: deps.config(), lookupEnv: deps.lookupEnv,
	}
	configuredKeyID, err := hasher.KeyID()
	if err != nil {
		return err
	}
	const snapshotAttempts = 3
	var digestCount int
	for range snapshotAttempts {
		digests, revision, snapshotErr := adapter.personEnrichmentDeletionDigests(
			command.Context(), personID, hasher)
		if snapshotErr != nil {
			return snapshotErr
		}
		for i := range digests {
			digests[i].Reason = reason
			digests[i].Actor = personEnrichmentConsentActor
		}
		err = st.InsertPersonEnrichmentSuppressionsForPersonRevisionContext(
			command.Context(), personID, revision, configuredKeyID, digests)
		if !errors.Is(err, store.ErrPersonRevisionConflict) {
			if err != nil {
				return err
			}
			digestCount = len(digests)
			break
		}
	}
	if err != nil {
		return fmt.Errorf("person identity changed during suppression: %w", err)
	}
	_, err = fmt.Fprintf(command.OutOrStdout(), "Suppressed %d digest(s) for person %d\n", digestCount, personID)
	if err != nil {
		return fmt.Errorf("write person enrichment person suppression: %w", err)
	}
	return nil
}

func loadPersonEnrichmentSuppressionHasher(
	ctx context.Context, st *store.Store, config personenrichment.Config,
	lookup personenrichment.CredentialLookup,
) (*personenrichment.SuppressionHasher, error) {
	key, ok := lookup(config.SuppressionKeyEnv)
	if !ok || key == "" {
		return nil, fmt.Errorf("person enrichment suppression key environment %q is not set", config.SuppressionKeyEnv)
	}
	keyBytes := []byte(key)
	hasher, err := personenrichment.NewSuppressionHasher(keyBytes)
	clear(keyBytes)
	if err != nil {
		return nil, err
	}
	configuredKeyID, err := hasher.KeyID()
	if err != nil {
		return nil, err
	}
	keyIDs, err := st.ListPersonEnrichmentSuppressionKeyIDsContext(ctx)
	if err != nil {
		return nil, err
	}
	for _, keyID := range keyIDs {
		if keyID != configuredKeyID {
			return nil, personenrichment.ErrSuppressionKeyMismatch
		}
	}
	return hasher, nil
}

func personEnrichmentCLIReason(value string) (store.PersonEnrichmentSuppressionReason, error) {
	reason := store.PersonEnrichmentSuppressionReason(strings.TrimSpace(value))
	if reason != store.PersonEnrichmentSuppressionOptOut && reason != store.PersonEnrichmentSuppressionDataSubjectRequest {
		return "", errors.New("suppression reason must be opt_out or data_subject_request")
	}
	return reason, nil
}

func personEnrichmentProviderConfig(
	config personenrichment.Config, name string,
) (personenrichment.ProviderConfig, bool) {
	for _, provider := range config.Providers {
		if provider.Enabled && provider.Name == strings.TrimSpace(name) {
			return provider, true
		}
	}
	return personenrichment.ProviderConfig{}, false
}

type manualEnrichmentWorker struct {
	provider personenrichment.ProviderConfig
	profile  personenrichment.ProviderProfile
	hasher   *personenrichment.SuppressionHasher
	lookup   personenrichment.ProviderCredentialLookup
	lease    time.Duration
	since    time.Time
}

func newPersonEnrichmentCLIWorker(st *store.Store, setup manualEnrichmentWorker) (personEnrichmentScheduleWorker, error) {
	provider := setup.provider
	factories := make(map[string]personenrichment.ProviderFactory)
	switch provider.Kind {
	case personenrichment.ProviderExa:
		factories[provider.Name] = func(config personenrichment.ProviderConfig, credential string) (personenrichment.Provider, error) {
			return personenrichment.NewExaProvider(config, credential, http.DefaultClient)
		}
	case personenrichment.ProviderSixtyfour:
		factories[provider.Name] = func(config personenrichment.ProviderConfig, credential string) (personenrichment.Provider, error) {
			return personenrichment.NewSixtyfourProvider(config, credential, http.DefaultClient)
		}
	}
	gate, err := personenrichment.NewProviderBoundEgressGate(st, st, setup.hasher, setup.lookup)
	if err != nil {
		return nil, err
	}
	return personenrichment.NewWorker(st, st, *gate, factories, personenrichment.WorkerOptions{
		PauseSince: setup.since, Owner: "daemon-person-enrichment-manual", LeaseDuration: setup.lease,
		RenewEvery: setup.lease / 4, Clock: time.Now,
		Jitter:               func(delay time.Duration) time.Duration { return delay },
		ProviderConfigs:      map[string]personenrichment.ProviderConfig{provider.Name: provider},
		ProviderFingerprints: map[string]string{provider.Name: setup.profile.Fingerprint},
	})
}

func personEnrichmentStates(ctx context.Context, st *store.Store, cfg personenrichment.Config, lookup personenrichment.CredentialLookup, credentials personenrichment.ProviderCredentialLookup) ([]store.PersonEnrichmentProviderState, string, error) {
	_, profiles, err := preparePersonEnrichment(ctx, st, cfg, lookup)
	var problem string
	if err != nil {
		problem = "No lookups will run after a restart until this is fixed: " + err.Error()
	}
	var states []store.PersonEnrichmentProviderState
	for _, p := range cfg.Providers {
		if problem != "" {
			states = append(states, store.PersonEnrichmentProviderState{Name: p.Name, Notice: problem})
			continue
		}
		if profile, ok := profiles[p.Name]; ok {
			state, err := enrichmentState(ctx, st, profile, credentials)
			if err != nil {
				return nil, "", err
			}
			states = append(states, state)
		}
	}
	return states, problem, nil
}

func enrichmentState(ctx context.Context, st *store.Store, profile personenrichment.ProviderProfile, credentials personenrichment.ProviderCredentialLookup) (store.PersonEnrichmentProviderState, error) {
	state, err := st.PersonEnrichmentProviderStateContext(ctx, profile)
	if err == nil && state.Notice == "" && credentials != nil {
		if _, ok, keyErr := credentials(profile); keyErr != nil {
			state.Notice = "Can't read the API key for " + profile.Name
		} else if !ok {
			state.Notice = "Waiting: no API key for " + profile.Name
		}
	}
	return state, err
}

type enrichmentHistoryRow struct {
	AttemptID    int64     `json:"attempt_id"`
	RunID        int64     `json:"run_id"`
	PersonID     int64     `json:"person_id"`
	Provider     string    `json:"provider"`
	CreatedAt    time.Time `json:"created_at"`
	State        string    `json:"state"`
	FailureClass *string   `json:"failure_class,omitempty"`
	Cost         *int64    `json:"actual_cost_usd_micros,omitempty"`
	Estimated    bool      `json:"cost_estimated,omitzero"`
	Outcome      string    `json:"outcome"`
}

func enrichmentRow(a store.PersonEnrichmentAttempt, p personenrichment.ProviderProfile) enrichmentHistoryRow {
	return enrichmentHistoryRow{
		AttemptID: a.ID, RunID: a.RunID, PersonID: a.PersonID, Provider: p.Name,
		CreatedAt: a.CreatedAt, State: a.State, FailureClass: a.FailureClass,
		Cost: a.ActualCostUSDMicros, Outcome: enrichmentOutcome(a, p),
		// Without an adapter version no response arrived, so a zero is ours.
		Estimated: a.ActualCostUSDMicros != nil && a.AdapterVersion != nil && p.Kind == personenrichment.ProviderExa,
	}
}

func (row enrichmentHistoryRow) write(w io.Writer) error {
	cost := "unknown"
	if row.Cost != nil {
		cost = fmt.Sprintf("%d millionths of a US dollar", *row.Cost)
	}
	if row.Estimated {
		cost += " (estimate)"
	}
	_, err := fmt.Fprintf(w, "Run %d: %s, person %d, provider %s, cost %s. %s\n", row.RunID, row.CreatedAt.Format(time.RFC3339), row.PersonID, row.Provider, cost, row.Outcome)
	if err != nil {
		return fmt.Errorf("write person enrichment history: %w", err)
	}
	return nil
}

func enrichmentOutcome(a store.PersonEnrichmentAttempt, p personenrichment.ProviderProfile) string {
	if a.FailureClass != nil {
		switch personenrichment.FailureClass(*a.FailureClass) {
		case "missing_identity":
			if p.Kind == personenrichment.ProviderSixtyfour {
				return "Not sent: needs a name and a current company"
			}
			people, link := p.Mode == "people", slices.Contains(p.AllowedIdentifiers, personenrichment.IdentifierPublicProfileURL)
			pair := people && slices.Contains(p.AllowedIdentifiers, personenrichment.IdentifierName) && slices.Contains(p.AllowedIdentifiers, personenrichment.IdentifierCurrentCompany)
			switch {
			case link && pair:
				return "Not sent: needs a profile link, or a name and a current company"
			case pair:
				return "Not sent: needs a name and a current company"
			case link:
				return "Not sent: needs a profile link"
			case people:
				return `Not sent: "Details sent to the provider" must include public_profile_url, or both name and current_company`
			}
			return `Not sent: "Details sent to the provider" must include public_profile_url`
		case personenrichment.FailureCredentialRejected:
			return "Failed: the provider refused the API key"
		case personenrichment.FailurePaymentRequired:
			return "Failed: the provider account is out of credit"
		case personenrichment.FailurePolicy, personenrichment.FailureProfileUnavailable:
			return "Stopped: the provider's settings or consent changed"
		case personenrichment.FailureInvalidOutput:
			return "Failed: msgvault couldn't use the provider's response"
		case personenrichment.FailureRateLimited:
			if a.State == "retry_wait" {
				return "Waiting to retry: the provider's rate limit was reached"
			}
			return "Failed: the provider's rate limit was reached"
		default: // Report the attempt state below.
		}
	}
	if a.State == "suppressed" {
		if a.AttemptCount > 0 {
			return "Nothing saved: this person opted out"
		}
		return "Not sent: this person opted out"
	}
	if outcome, ok := enrichmentStateOutcomes[a.State]; ok {
		return outcome
	}
	return "Unknown outcome"
}

var enrichmentStateOutcomes = map[string]string{
	"succeeded":         "Found",
	"identity_rejected": "Not saved: the provider didn't return this person",
	"terminal":          "Failed: the provider didn't answer or returned an error",
	"uncertain_start":   "No clear answer: the provider may still have accepted and charged for the lookup",
	"retry_wait":        "Waiting to retry after a temporary problem",
	"queued":            "Waiting to start",
	"starting":          "Starting the lookup",
	"pending":           "Waiting for the provider",
}

func newPersonEnrichmentHistoryCommand(deps personEnrichmentCommandDeps) *cobra.Command {
	var filter store.PersonEnrichmentAttemptFilter
	var jsonOutput bool
	command := &cobra.Command{Use: "history", Short: "List past lookups with their outcomes and costs", Args: cobra.NoArgs, RunE: func(cmd *cobra.Command, args []string) error {
		ctx := cmd.Context()
		if invocationFromContext(ctx) != nil && deps.bind != nil {
			deps = deps.bind(ctx)
		}
		if cmd.Flags().Changed("person") && filter.PersonID <= 0 {
			return errors.New("--person must be a positive person ID")
		}
		if filter.Limit < 1 || filter.Limit > 200 {
			return errors.New("--limit must be between 1 and 200")
		}
		if !deps.isDaemonSubprocess() {
			return proxyPersonEnrichmentCommand(cmd, args, deps)
		}
		st, cleanup, err := deps.openStore()
		if err != nil {
			return err
		}
		defer cleanup()
		attempts, err := st.ListPersonEnrichmentAttemptsContext(ctx, filter)
		if err != nil {
			return err
		}
		profiles := map[string]personenrichment.ProviderProfile{}
		rows := make([]enrichmentHistoryRow, 0, len(attempts))
		for _, a := range attempts {
			p, ok := profiles[a.ProfileFingerprint]
			if !ok {
				p, err = st.LoadProviderProfile(ctx, a.ProfileFingerprint)
				if err != nil {
					return err
				}
				profiles[a.ProfileFingerprint] = p
			}
			row := enrichmentRow(a, p)
			rows = append(rows, row)
			if !jsonOutput {
				if err := row.write(cmd.OutOrStdout()); err != nil {
					return err
				}
			}
		}
		if jsonOutput {
			return json.MarshalEncode(jsontext.NewEncoder(cmd.OutOrStdout()), rows, json.Deterministic(true))
		}
		return nil
	}}
	command.Flags().Int64Var(&filter.PersonID, "person", 0, "Show only this person ID")
	command.Flags().IntVar(&filter.Limit, "limit", 20, "Maximum lookups to show, newest first (1-200)")
	command.Flags().BoolVar(&jsonOutput, flagJSON, false, "Output structured JSON")
	return command
}
