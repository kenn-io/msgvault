// Package enrichmentcmd manages enrichment consent, suppressions and manual runs.
package enrichmentcmd

import (
	"bufio"
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/clioutput"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/scheduler/enrichmentjob"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/store/enrichment"
	"go.kenn.io/msgvault/internal/store/enrichment/ledger"
	"go.kenn.io/msgvault/internal/store/providerconsent"
)

const flagJSON = "json"

const personEnrichmentConsentActor = "cli"

type personEnrichmentManualWorkerFunc func(context.Context, int64) (bool, error)

func (f personEnrichmentManualWorkerFunc) RunOnce(ctx context.Context, runID int64) (bool, error) {
	return f(ctx, runID)
}

type bindCommand func(context.Context) personEnrichmentCommandDeps

type personEnrichmentCommandDeps struct {
	lookupProvider  personenrichment.ProviderCredentialLookup
	config          func() personenrichment.Config
	openStore       func() (*store.Store, func(), error)
	lookupEnv       personenrichment.CredentialLookup
	proxyLookupEnv  personenrichment.CredentialLookup
	inDaemon        func() bool
	proxyCommand    func(*cobra.Command, []string, map[string]string) error
	proxyDigest     func(*cobra.Command, []string) error
	newManualWorker func(*store.Store, manualEnrichmentWorker) (enrichmentjob.Worker, error)
	clock           func() time.Time
}

// Runtime connects the commands to the current invocation and daemon.
type Runtime struct {
	Config       func(context.Context) *config.Config
	OpenStore    func(context.Context) (*store.Store, func(), error)
	InDaemon     func(context.Context) bool
	LookupEnv    func(context.Context) personenrichment.CredentialLookup
	ProxyCommand func(*cobra.Command, []string, map[string]string) error
	// ProxyDigest sends only the precomputed digest arguments, bypassing the original flags.
	ProxyDigest func(*cobra.Command, []string) error
}

// NewCommand returns the person enrichment command tree.
func NewCommand(runtime Runtime) *cobra.Command {
	return newPersonEnrichmentCommand(runtime.dependencies)
}

func (r Runtime) dependencies(ctx context.Context) personEnrichmentCommandDeps {
	cfg := r.Config(ctx)
	lookup := personenrichment.CredentialLookup(os.LookupEnv)
	if r.LookupEnv != nil {
		lookup = r.LookupEnv(ctx)
	}
	credentials := enrichmentjob.CredentialsForRequest(cfg, lookup)
	return personEnrichmentCommandDeps{
		config: func() personenrichment.Config {
			if cfg == nil {
				return personenrichment.Config{}
			}
			return cfg.People.Enrichment
		},
		openStore:       func() (*store.Store, func(), error) { return r.OpenStore(ctx) },
		lookupProvider:  credentials.Provider,
		lookupEnv:       credentials.Suppression,
		proxyLookupEnv:  os.LookupEnv,
		inDaemon:        func() bool { return r.InDaemon(ctx) },
		proxyCommand:    r.ProxyCommand,
		proxyDigest:     r.ProxyDigest,
		newManualWorker: newPersonEnrichmentCLIWorker,
		clock:           time.Now,
	}
}

func newPersonEnrichmentCommand(bind bindCommand) *cobra.Command {
	command := &cobra.Command{Use: "enrichment", Short: "Manage external person enrichment"}
	command.AddCommand(
		newPersonEnrichmentStatusCommand(bind),
		newPersonEnrichmentHistoryCommand(bind),
		newPersonEnrichmentProfilesCommand(bind),
		newPersonEnrichmentConsentCommand(bind),
		newPersonEnrichmentRevokeCommand(bind),
		newPersonEnrichmentRunCommand(bind),
		newPersonEnrichmentSuppressCommand(bind),
	)
	return command
}

func proxyPersonEnrichmentCommandWithEnv(
	command *cobra.Command, args []string, deps personEnrichmentCommandDeps, names ...string,
) error {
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
	return deps.proxyCommand(command, args, env)
}

type personEnrichmentStatusOutput struct {
	Providers    []enrichment.PersonEnrichmentProviderState `json:"providers"`
	SetupError   string                                     `json:"setup_error,omitempty"`
	Profiles     []personenrichment.ProviderProfile         `json:"profiles"`
	Consents     []providerconsent.Status                   `json:"consents"`
	Suppressions []enrichment.PersonEnrichmentSuppression   `json:"suppressions"`
}

// forwardPersonEnrichment sends a command to the daemon unless this process is
// already the daemon's.
func forwardPersonEnrichment(bind bindCommand) func(*cobra.Command, []string) (bool, error) {
	return func(command *cobra.Command, args []string) (bool, error) {
		deps := bind(command.Context())
		if deps.inDaemon() {
			return false, nil
		}
		return true, deps.proxyCommand(command, args, nil)
	}
}

func writePersonEnrichmentStatus(w io.Writer, output personEnrichmentStatusOutput) error {
	if output.SetupError != "" {
		if _, err := fmt.Fprintln(w, output.SetupError); err != nil {
			return fmt.Errorf("write person enrichment status: %w", err)
		}
		output.Providers = nil
	}
	for _, state := range output.Providers {
		var estimated string
		if state.CostEstimated {
			estimated = "; Exa amounts are estimates"
		}
		if _, err := fmt.Fprintf(w, "%s %s: consent %t, paused %t, requests today %d/%d, reported cost %d millionths of a US dollar (leaves out unreported charges%s), people waiting %d. %s\n", state.Name, state.Fingerprint, state.Consent, state.Paused, state.RequestsToday, state.MaxRequestsPerDay, state.CostUSDMicros, estimated, state.Waiting, state.Notice); err != nil {
			return fmt.Errorf("write person enrichment status: %w", err)
		}
	}
	_, err := fmt.Fprintf(w, "Profiles: %d\nSuppressions shown: %d\n",
		len(output.Profiles), len(output.Suppressions))
	if err != nil {
		return fmt.Errorf("write person enrichment status: %w", err)
	}
	return nil
}

func writePersonEnrichmentProfiles(w io.Writer, profiles []personenrichment.ProviderProfile) error {
	for _, profile := range profiles {
		if _, err := fmt.Fprintf(w, "%s\t%s\t%s\n",
			profile.Fingerprint, profile.Name, profile.ProviderNamespace); err != nil {
			return fmt.Errorf("write person enrichment profile: %w", err)
		}
	}
	return nil
}

type personEnrichmentConsentOutput struct {
	Consent *providerconsent.Record `json:"consent"`
	Created bool                    `json:"created"`
}

func writePersonEnrichmentConsent(w io.Writer, output personEnrichmentConsentOutput) error {
	_, err := fmt.Fprintf(w, "Consent active for %s\n", output.Consent.ProfileFingerprint)
	if err != nil {
		return fmt.Errorf("write person enrichment consent: %w", err)
	}
	return nil
}

type personEnrichmentRevocationOutput struct {
	Revoked int64 `json:"revoked"`
}

func writePersonEnrichmentRevocation(w io.Writer, output personEnrichmentRevocationOutput) error {
	_, err := fmt.Fprintf(w, "Revoked: %d\n", output.Revoked)
	if err != nil {
		return fmt.Errorf("write person enrichment revocation: %w", err)
	}
	return nil
}

func newPersonEnrichmentStatusCommand(bind bindCommand) *cobra.Command {
	var limit int
	command := &cobra.Command{
		Use: "status", Args: cobra.NoArgs, Short: "Show provider setup, consent, usage, and opt-outs",
	}
	clioutput.BindResult(command, func(command *cobra.Command, _ []string) (personEnrichmentStatusOutput, error) {
		deps := bind(command.Context())
		if limit < 1 || limit > 200 {
			return personEnrichmentStatusOutput{}, errors.New("status limit must be in [1,200]")
		}
		st, cleanup, err := deps.openStore()
		if err != nil {
			return personEnrichmentStatusOutput{}, err
		}
		defer cleanup()
		repo := enrichment.New(st)
		profiles, err := repo.ListPersonEnrichmentProfilesContext(command.Context())
		if err != nil {
			return personEnrichmentStatusOutput{}, err
		}
		output := personEnrichmentStatusOutput{Profiles: profiles}
		output.Providers, output.SetupError, err = enrichmentjob.States(command.Context(), st, deps.config(), deps.lookupEnv, deps.lookupProvider)
		if err != nil {
			return personEnrichmentStatusOutput{}, err
		}
		for _, profile := range profiles {
			status, statusErr := repo.PersonEnrichmentConsentStatus(command.Context(), profile.Fingerprint)
			if statusErr != nil {
				return personEnrichmentStatusOutput{}, statusErr
			}
			output.Consents = append(output.Consents, *status)
		}
		output.Suppressions, err = repo.ListPersonEnrichmentSuppressionsContext(command.Context(),
			enrichment.PersonEnrichmentSuppressionFilter{Limit: limit})
		if err != nil {
			return personEnrichmentStatusOutput{}, err
		}
		return output, nil
	}, clioutput.WriteCompactJSON, writePersonEnrichmentStatus)
	command.Flags().Lookup(flagJSON).Usage = "Output structured JSON"
	clioutput.RunFirst(command, forwardPersonEnrichment(bind))
	command.Flags().IntVar(&limit, "limit", 20, "Maximum suppression history rows (1-200)")
	return command
}

func newPersonEnrichmentProfilesCommand(bind bindCommand) *cobra.Command {
	command := &cobra.Command{
		Use: "profiles", Args: cobra.NoArgs, Short: "List immutable enrichment provider profiles",
	}
	clioutput.BindResult(command, func(command *cobra.Command, _ []string) ([]personenrichment.ProviderProfile, error) {
		deps := bind(command.Context())
		st, cleanup, err := deps.openStore()
		if err != nil {
			return nil, err
		}
		defer cleanup()
		return enrichment.New(st).ListPersonEnrichmentProfilesContext(command.Context())
	}, clioutput.WriteCompactJSON, writePersonEnrichmentProfiles)
	command.Flags().Lookup(flagJSON).Usage = "Output structured JSON"
	clioutput.RunFirst(command, forwardPersonEnrichment(bind))
	return command
}

func newPersonEnrichmentConsentCommand(bind bindCommand) *cobra.Command {
	command := &cobra.Command{
		Use: "consent <fingerprint>", Args: cobra.ExactArgs(1), Short: "Grant exact enrichment policy consent",
	}
	clioutput.BindResult(command, func(command *cobra.Command, args []string) (personEnrichmentConsentOutput, error) {
		deps := bind(command.Context())
		st, cleanup, err := deps.openStore()
		if err != nil {
			return personEnrichmentConsentOutput{}, err
		}
		defer cleanup()
		consent, created, err := enrichment.New(st).GrantPersonEnrichmentConsent(
			command.Context(), args[0], personEnrichmentConsentActor)
		if err != nil {
			return personEnrichmentConsentOutput{}, err
		}
		return personEnrichmentConsentOutput{Consent: consent, Created: created}, nil
	}, clioutput.WriteCompactJSON, writePersonEnrichmentConsent)
	command.Flags().Lookup(flagJSON).Usage = "Output structured JSON"
	clioutput.RunFirst(command, forwardPersonEnrichment(bind))
	return command
}

func newPersonEnrichmentRevokeCommand(bind bindCommand) *cobra.Command {
	var all bool
	command := &cobra.Command{
		Use: "revoke [fingerprint]", Args: cobra.MaximumNArgs(1), Short: "Revoke exact enrichment policy consent",
	}
	clioutput.BindResult(command, func(command *cobra.Command, args []string) (personEnrichmentRevocationOutput, error) {
		deps := bind(command.Context())
		st, cleanup, err := deps.openStore()
		if err != nil {
			return personEnrichmentRevocationOutput{}, err
		}
		defer cleanup()
		var revoked int64
		if all {
			revoked, err = enrichment.New(st).RevokeAllPersonEnrichmentConsents(command.Context(), personEnrichmentConsentActor)
		} else {
			var changed bool
			changed, err = enrichment.New(st).RevokePersonEnrichmentConsent(command.Context(), args[0], personEnrichmentConsentActor)
			if changed {
				revoked = 1
			}
		}
		if err != nil {
			return personEnrichmentRevocationOutput{}, err
		}
		return personEnrichmentRevocationOutput{Revoked: revoked}, nil
	}, clioutput.WriteCompactJSON, writePersonEnrichmentRevocation)
	command.Flags().Lookup(flagJSON).Usage = "Output structured JSON"
	clioutput.RunFirst(command, func(command *cobra.Command, args []string) (bool, error) {
		if all == (len(args) == 1) {
			return false, errors.New("revoke requires exactly one fingerprint or --all")
		}
		return forwardPersonEnrichment(bind)(command, args)
	})
	command.Flags().BoolVar(&all, "all", false, "Revoke all active enrichment policies")
	return command
}

func newPersonEnrichmentRunCommand(bind bindCommand) *cobra.Command {
	var personID int64
	var providerName string
	var idempotencyKey string
	command := &cobra.Command{
		Use: "run", Args: cobra.NoArgs, Short: "Run durable enrichment work for one person and provider",
	}
	clioutput.BindResult(command, func(command *cobra.Command, _ []string) (personEnrichmentRunOutput, error) {
		deps := bind(command.Context())
		return runPersonEnrichmentManual(
			command, deps, deps.config(), personID, providerName, idempotencyKey)
	}, clioutput.WriteCompactJSON, writePersonEnrichmentRun)
	command.Flags().Lookup(flagJSON).Usage = "Output structured JSON"
	clioutput.RunFirst(command, func(command *cobra.Command, args []string) (bool, error) {
		deps := bind(command.Context())
		if personID <= 0 || strings.TrimSpace(providerName) == "" || strings.TrimSpace(idempotencyKey) == "" {
			return false, errors.New("run requires --person, --provider, and --idempotency-key")
		}
		config := deps.config()
		if !config.Enabled {
			return false, errors.New("person enrichment is disabled")
		}
		if deps.inDaemon() {
			return false, nil
		}
		provider, ok := personEnrichmentProviderConfig(config, providerName)
		if !ok {
			return false, fmt.Errorf("person enrichment provider %q is not enabled", providerName)
		}
		return true, proxyPersonEnrichmentCommandWithEnv(command, args, deps,
			config.SuppressionKeyEnv, provider.APIKeyEnv)
	})
	command.Flags().Int64Var(&personID, "person", 0, "Person ID")
	command.Flags().StringVar(&providerName, "provider", "", "Configured provider name")
	command.Flags().StringVar(&idempotencyKey, "idempotency-key", "", "Durable caller idempotency key")
	return command
}

func runPersonEnrichmentManual(
	command *cobra.Command, deps personEnrichmentCommandDeps, config personenrichment.Config,
	personID int64, providerName, idempotencyKey string,
) (personEnrichmentRunOutput, error) {
	st, cleanup, err := deps.openStore()
	if err != nil {
		return personEnrichmentRunOutput{}, err
	}
	defer cleanup()
	provider, ok := personEnrichmentProviderConfig(config, providerName)
	if !ok {
		return personEnrichmentRunOutput{}, fmt.Errorf("person enrichment provider %q is not enabled", providerName)
	}
	hasher, profiles, err := enrichmentjob.Prepare(command.Context(), st, config, deps.lookupEnv)
	if err != nil {
		return personEnrichmentRunOutput{}, err
	}
	profile := profiles[provider.Name]
	repo := enrichment.New(st)
	if _, err := repo.EnsurePersonEnrichmentProfile(command.Context(), profile); err != nil {
		return personEnrichmentRunOutput{}, err
	}
	clockNow := func() time.Time {
		if deps.clock != nil {
			return deps.clock().UTC()
		}
		return time.Now().UTC()
	}
	now := clockNow()
	run, _, err := repo.StartManualPersonEnrichmentRunContext(
		command.Context(), personID, profile.Fingerprint, idempotencyKey, now)
	if err != nil {
		return personEnrichmentRunOutput{}, err
	}
	if run.State == "running" {
		worker, err := deps.newManualWorker(st, manualEnrichmentWorker{provider: provider, profile: profile, hasher: hasher, lookup: deps.lookupProvider, lease: config.LeaseDuration, since: now})
		if err != nil {
			return personEnrichmentRunOutput{}, err
		}
		for {
			processed, err := worker.RunOnce(command.Context(), run.ID)
			if err != nil {
				return personEnrichmentRunOutput{}, err
			}
			if !processed {
				break
			}
		}
		err = repo.CompleteRun(command.Context(), run.ID, personenrichment.RunCompletion{
			State: "", CompletedAt: clockNow(),
		})
		if err != nil && !errors.Is(err, enrichment.ErrRunNotTerminal) {
			return personEnrichmentRunOutput{}, err
		}
	}
	stored, err := repo.GetPersonEnrichmentRunContext(command.Context(), run.ID)
	if err != nil {
		return personEnrichmentRunOutput{}, err
	}
	attempts, err := repo.ListPersonEnrichmentAttemptsContext(command.Context(), enrichment.PersonEnrichmentAttemptFilter{
		RunID: stored.ID, PersonID: personID, ProfileFingerprint: profile.Fingerprint, Limit: 1,
	})
	if err != nil {
		return personEnrichmentRunOutput{}, err
	}
	output := personEnrichmentRunOutput{PersonEnrichmentRun: stored}
	if len(attempts) > 0 {
		row := enrichmentRow(attempts[0], profile)
		output.Lookup = &row
		output.Outcome = row.Outcome
	} else {
		state, err := enrichmentjob.State(command.Context(), repo, profile, deps.lookupProvider)
		if err != nil {
			return personEnrichmentRunOutput{}, err
		}
		output.Outcome = state.Notice
		if output.Outcome == "" {
			output.Outcome = "No lookup recorded for this run"
		}
	}
	return output, nil
}

type personEnrichmentRunOutput struct {
	*enrichment.PersonEnrichmentRun

	Outcome string                `json:"outcome"`
	Lookup  *enrichmentHistoryRow `json:"lookup,omitempty"`
}

func writePersonEnrichmentRun(w io.Writer, output personEnrichmentRunOutput) error {
	if output.Lookup != nil {
		return output.Lookup.write(w)
	}
	if _, err := fmt.Fprintf(w, "Run %d: %s\n", output.ID, output.Outcome); err != nil {
		return fmt.Errorf("write person enrichment run: %w", err)
	}
	return nil
}

func newPersonEnrichmentSuppressCommand(bind bindCommand) *cobra.Command {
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
			deps := bind(command.Context())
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
			if !deps.inDaemon() {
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
			return persistPersonEnrichmentDigest(command, deps, enrichment.New(st), providerNamespace,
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
	reason ledger.SuppressionReason,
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
	clear(values)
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
	return deps.proxyDigest(command, args)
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
			clear(values)
			return nil, fmt.Errorf("read suppression input: %w", err)
		}
		trimmed := bytes.TrimSpace(line)
		if len(trimmed) == 0 {
			clear(line)
			clear(values)
			if class == personenrichment.SuppressionNameCompany {
				return nil, errors.New("name_company requires non-empty name and company")
			}
			return nil, fmt.Errorf("%s requires one non-empty stdin line", class)
		}
		values = append(values, string(trimmed))
		clear(line)
		if errors.Is(err, io.EOF) && i+1 < count {
			clear(values)
			return nil, errors.New("name_company requires exactly name and company")
		}
	}
	extra, err := buffered.ReadBytes('\n')
	if len(bytes.TrimSpace(extra)) != 0 || (err == nil && len(extra) != 0) {
		clear(extra)
		clear(values)
		return nil, fmt.Errorf("%s accepts exactly %d stdin line(s)", class, count)
	}
	clear(extra)
	if err != nil && !errors.Is(err, io.EOF) {
		clear(values)
		return nil, fmt.Errorf("read trailing suppression input: %w", err)
	}
	return values, nil
}

func persistPersonEnrichmentDigest(
	command *cobra.Command, deps personEnrichmentCommandDeps, st *enrichment.Store, namespace string,
	class personenrichment.SuppressionIdentifierClass, version, keyID, digestHex string,
	reason ledger.SuppressionReason, actor string,
) error {
	digest, err := hex.DecodeString(digestHex)
	if err != nil {
		return errors.New("suppression digest is invalid")
	}
	if actor != personEnrichmentConsentActor {
		return errors.New("suppression actor is invalid")
	}
	hasher, err := enrichmentjob.LoadSuppressionHasher(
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
	input := ledger.SuppressionInput{
		ProviderNamespace: namespace, IdentifierClass: class, NormalizationVersion: version,
		KeyID: keyID, Digest: digest, Reason: reason, Actor: actor,
	}
	if err := st.InsertPersonEnrichmentSuppressionsForConfiguredKeyContext(command.Context(), configuredKeyID,
		[]ledger.SuppressionInput{input}); err != nil {
		return err
	}
	rows, err := st.ListPersonEnrichmentSuppressionsContext(command.Context(),
		enrichment.PersonEnrichmentSuppressionFilter{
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
	personID int64, reason ledger.SuppressionReason,
) error {
	hasher, err := enrichmentjob.LoadSuppressionHasher(command.Context(), enrichment.New(st), deps.config(), deps.lookupEnv)
	if err != nil {
		return err
	}
	configuredKeyID, err := hasher.KeyID()
	if err != nil {
		return err
	}
	const snapshotAttempts = 3
	var digestCount int
	for range snapshotAttempts {
		digests, revision, snapshotErr := enrichmentjob.DeletionDigests(
			command.Context(), st, personID, hasher)
		if snapshotErr != nil {
			return snapshotErr
		}
		for i := range digests {
			digests[i].Reason = reason
			digests[i].Actor = personEnrichmentConsentActor
		}
		err = enrichment.New(st).InsertPersonEnrichmentSuppressionsForPersonRevisionContext(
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

func personEnrichmentCLIReason(value string) (ledger.SuppressionReason, error) {
	reason := ledger.SuppressionReason(strings.TrimSpace(value))
	if reason != ledger.SuppressionOptOut && reason != ledger.SuppressionDataSubjectRequest {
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

func newPersonEnrichmentCLIWorker(st *store.Store, setup manualEnrichmentWorker) (enrichmentjob.Worker, error) {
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
	repo := enrichment.New(st)
	gate, err := personenrichment.NewProviderBoundEgressGate(repo, repo, setup.hasher, setup.lookup)
	if err != nil {
		return nil, err
	}
	return personenrichment.NewWorker(repo, st, *gate, factories, personenrichment.WorkerOptions{
		PauseSince: setup.since, Owner: "daemon-person-enrichment-manual", LeaseDuration: setup.lease,
		RenewEvery: setup.lease / 4, Clock: time.Now,
		Jitter:               func(delay time.Duration) time.Duration { return delay },
		ProviderConfigs:      map[string]personenrichment.ProviderConfig{provider.Name: provider},
		ProviderFingerprints: map[string]string{provider.Name: setup.profile.Fingerprint},
	})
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

func enrichmentRow(a enrichment.PersonEnrichmentAttempt, p personenrichment.ProviderProfile) enrichmentHistoryRow {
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

func enrichmentOutcome(a enrichment.PersonEnrichmentAttempt, p personenrichment.ProviderProfile) string {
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

func newPersonEnrichmentHistoryCommand(bind bindCommand) *cobra.Command {
	var filter enrichment.PersonEnrichmentAttemptFilter
	command := &cobra.Command{Use: "history", Short: "List past lookups with their outcomes and costs", Args: cobra.NoArgs}
	clioutput.BindResult(command, func(cmd *cobra.Command, _ []string) ([]enrichmentHistoryRow, error) {
		ctx := cmd.Context()
		st, cleanup, err := bind(ctx).openStore()
		if err != nil {
			return nil, err
		}
		defer cleanup()
		repo := enrichment.New(st)
		attempts, err := repo.ListPersonEnrichmentAttemptsContext(ctx, filter)
		if err != nil {
			return nil, err
		}
		profiles := map[string]personenrichment.ProviderProfile{}
		rows := make([]enrichmentHistoryRow, 0, len(attempts))
		for _, a := range attempts {
			p, ok := profiles[a.ProfileFingerprint]
			if !ok {
				p, err = repo.LoadProviderProfile(ctx, a.ProfileFingerprint)
				if err != nil {
					return nil, err
				}
				profiles[a.ProfileFingerprint] = p
			}
			rows = append(rows, enrichmentRow(a, p))
		}
		return rows, nil
	}, clioutput.WriteCompactJSON, func(w io.Writer, rows []enrichmentHistoryRow) error {
		for _, row := range rows {
			if err := row.write(w); err != nil {
				return err
			}
		}
		return nil
	})
	command.Flags().Lookup(flagJSON).Usage = "Output structured JSON"
	clioutput.RunFirst(command, func(cmd *cobra.Command, args []string) (bool, error) {
		if cmd.Flags().Changed("person") && filter.PersonID <= 0 {
			return false, errors.New("--person must be a positive person ID")
		}
		if filter.Limit < 1 || filter.Limit > 200 {
			return false, errors.New("--limit must be between 1 and 200")
		}
		return forwardPersonEnrichment(bind)(cmd, args)
	})
	command.Flags().Int64Var(&filter.PersonID, "person", 0, "Show only this person ID")
	command.Flags().IntVar(&filter.Limit, "limit", 20, "Maximum lookups to show, newest first (1-200)")
	return command
}
