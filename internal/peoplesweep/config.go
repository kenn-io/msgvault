// Package peoplesweep owns the privacy and provider boundary for model-backed
// person-profile maintenance.
package peoplesweep

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/url"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
)

const (
	ProtocolOpenAIChat            Protocol = "openai_chat"
	ProtocolOpenAIResponses       Protocol = "openai_responses"
	ProtocolAnthropicMessages     Protocol = "anthropic_messages"
	ProtocolGoogleGenerateContent Protocol = "google_generate_content"
	ProtocolCodexAppServer        Protocol = "codex_app_server"

	OutputModeNativeJSONSchema OutputMode = "native_json_schema"
	OutputModeJSONObject       OutputMode = "json_object"
	OutputModePromptJSON       OutputMode = "prompt_json"

	AuthBearer       AuthScheme = "bearer"
	AuthXAPIKey      AuthScheme = "x_api_key"
	AuthGoogleAPIKey AuthScheme = "google_api_key"
	AuthNone         AuthScheme = "none"

	CredentialStored CredentialSource = "stored"
	CredentialEnv    CredentialSource = "env"
	CredentialNone   CredentialSource = "none"

	CodexExecutionBoundaryV1     = "codex-app-server-packet-only-v1"
	PacketRendererPolicyV1       = "person-sweep-packet-v1"
	reasoningModeProviderDefault = "provider_default"

	SourceConversationText  SourceClass = "conversation_text"
	SourceMeetingText       SourceClass = "meeting_text"
	SourceDocumentText      SourceClass = "document_text"
	SourceAttachmentCaption SourceClass = "attachment_caption"
	SourceAttachmentOCR     SourceClass = "attachment_ocr"
)

var disclosedPacketFieldsV1 = []string{
	"person_id",
	"program_identity",
	"catalog",
	"current_projection",
	"unresolved_claims",
	"seed_evidence",
	"retrieved_context",
}

var environmentNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

var warnedDocumentText atomic.Bool

type Protocol string
type OutputMode string
type AuthScheme string
type CredentialSource string

// SourceClass identifies one text-only archive lane that may contribute to a
// future evidence pack. It never identifies raw attachment or media bytes.
type SourceClass string

// ProviderSelection names the active profile. It decodes from and encodes to
// a scalar profile-name string.
type ProviderSelection struct {
	Name string `toml:"-"`
}

func (s *ProviderSelection) UnmarshalTOML(value any) error {
	name, ok := value.(string)
	if !ok {
		return fmt.Errorf("[people.sweep] provider must be a profile name, got %T", value)
	}
	s.Name = name
	return nil
}

func (s *ProviderSelection) MarshalTOML() ([]byte, error) {
	return json.Marshal(s.Name, json.Deterministic(true))
}

// Config controls the model-backed people sweep. Disabled is the safe default.
//
//nolint:recvcheck // ApplyDefaults mutates while validation and profile construction do not.
type Config struct {
	Enabled              bool   `toml:"enabled"`
	Schedule             string `toml:"schedule"`
	WorkBatchSize        int    `toml:"work_batch_size"`
	ChangeBatchSize      int    `toml:"change_batch_size"`
	HistoricalMessageCap int    `toml:"historical_message_cap"`
	ContextPerTarget     int    `toml:"context_per_target"`
	// ExtractionMaxOutputTokens caps the output of one extraction request.
	// Reasoning models spend part of it on thinking before they answer.
	ExtractionMaxOutputTokens int                       `toml:"extraction_max_output_tokens"`
	EvidenceMaxBytes          int                       `toml:"evidence_max_bytes"`
	EvidenceMaxItems          int                       `toml:"evidence_max_items"`
	LeaseDuration             time.Duration             `toml:"lease_duration"`
	BackstopInterval          time.Duration             `toml:"backstop_interval"`
	RetryBase                 time.Duration             `toml:"retry_base"`
	RetryMax                  time.Duration             `toml:"retry_max"`
	Budgets                   BudgetConfig              `toml:"budgets"`
	Brief                     BriefConfig               `toml:"brief"`
	Provider                  ProviderSelection         `toml:"provider"`
	Providers                 map[string]ProviderConfig `toml:"providers"`
	Shared                    *SharedProvider           `toml:"shared"`
}

// SharedProvider describes a provider supplied by another local app.
type SharedProvider struct {
	Version       int    `toml:"version"`
	Label         string `toml:"label"`
	Endpoint      string `toml:"endpoint"`
	Model         string `toml:"model"`
	Generation    string `toml:"generation"`
	CredentialEnv string `toml:"credential_env"`
}

func (s *SharedProvider) Validate() error {
	if s.Version != 1 {
		return errors.New("unsupported shared people provider version")
	}
	_, loopback, err := validateEndpoint(s.Endpoint)
	if err != nil {
		return err
	}
	if !loopback {
		return errors.New("shared people provider endpoint must be loopback")
	}
	if strings.TrimSpace(s.Model) == "" || strings.TrimSpace(s.Generation) == "" || strings.TrimSpace(s.CredentialEnv) == "" {
		return errors.New("shared people provider model, generation, and credential_env are required")
	}
	if !environmentNamePattern.MatchString(s.CredentialEnv) {
		return errors.New("invalid shared people provider credential_env")
	}
	if strings.TrimSpace(s.Label) == "" || len(s.Label) > 100 || strings.IndexFunc(s.Label, unicode.IsControl) >= 0 {
		return errors.New("shared people provider label must be short plain text")
	}
	return nil
}

func (s *SharedProvider) Available() bool {
	return s != nil && s.Validate() == nil && os.Getenv(s.CredentialEnv) != ""
}

// BriefConfig bounds the "last time we talked" person brief. Enrollment is the
// real opt-in, so the lane defaults on; this table lets an operator turn the
// feature off globally without unenrolling anybody.
//
// Enabled is a pointer so a nil value still means "default"; an explicit
// enabled = false in the file survives ApplyDefaults.
type BriefConfig struct {
	Enabled          *bool         `toml:"enabled"`
	MinInterval      time.Duration `toml:"min_interval"`
	PreCallWindow    time.Duration `toml:"pre_call_window"`
	MaxItems         int           `toml:"max_items"`
	MaxBytes         int           `toml:"max_bytes"`
	OverlapItems     int           `toml:"overlap_items"`
	MaxOutputTokens  int64         `toml:"max_output_tokens"`
	MaxRenderedRunes int           `toml:"max_rendered_runes"`
}

// IsEnabled reports whether briefs may be generated. An unset value is enabled.
func (b BriefConfig) IsEnabled() bool { return b.Enabled == nil || *b.Enabled }

// BudgetConfig caps hosted-inference usage. Costs are integer micro-USD so
// accounting stays exact without floating-point conversions.
type BudgetConfig struct {
	MaxRequestsPerPerson               int   `toml:"max_requests_per_person"`
	MaxInputTokensPerPerson            int64 `toml:"max_input_tokens_per_person"`
	MaxOutputTokensPerPerson           int64 `toml:"max_output_tokens_per_person"`
	MaxRequestsPerRun                  int   `toml:"max_requests_per_run"`
	MaxInputTokensPerRun               int64 `toml:"max_input_tokens_per_run"`
	MaxOutputTokensPerRun              int64 `toml:"max_output_tokens_per_run"`
	MaxEstimatedCostMicroUSDPerRun     int64 `toml:"max_estimated_cost_microusd_per_run"`
	MaxRequestsPerDay                  int   `toml:"max_requests_per_day"`
	MaxInputTokensPerDay               int64 `toml:"max_input_tokens_per_day"`
	MaxOutputTokensPerDay              int64 `toml:"max_output_tokens_per_day"`
	MaxEstimatedCostMicroUSDPerDay     int64 `toml:"max_estimated_cost_microusd_per_day"`
	InputCostMicroUSDPerMillionTokens  int64 `toml:"input_cost_microusd_per_million_tokens"`
	OutputCostMicroUSDPerMillionTokens int64 `toml:"output_cost_microusd_per_million_tokens"`
}

// ProviderConfig contains runtime settings and the exact outbound-data policy
// that must be consented before use.
type ProviderConfig struct {
	PresetID            string           `toml:"preset_id,omitempty"`
	Protocol            Protocol         `toml:"protocol"`
	Endpoint            string           `toml:"endpoint,omitempty"`
	Model               string           `toml:"model"`
	Auth                AuthScheme       `toml:"auth"`
	Credential          CredentialSource `toml:"credential"`
	CredentialEnv       string           `toml:"credential_env,omitempty"`
	OutputMode          OutputMode       `toml:"output_mode"`
	TokenLimitParameter string           `toml:"token_limit_parameter,omitempty"`
	ReasoningEffort     string           `toml:"reasoning_effort,omitempty"`
	ReasoningMode       string           `toml:"reasoning_mode,omitempty"`
	DriverVersion       string           `toml:"-"`
	Generation          string           `toml:"-"`
	RetentionPosture    string           `toml:"retention_posture"`
	TrainingPosture     string           `toml:"training_posture"`
	AllowedSources      []SourceClass    `toml:"allowed_sources"`
	SourceSince         string           `toml:"source_since"`
	SourceUntil         string           `toml:"source_until,omitempty"`
	AllowSensitive      bool             `toml:"allow_sensitive"`
	Executable          string           `toml:"executable,omitempty"`
	ExecutionBoundary   string           `toml:"execution_boundary,omitempty"`
	RequestTimeout      time.Duration    `toml:"request_timeout"`
}

// ProviderTOMLValues derives the editable provider table from ProviderConfig's tags.
func ProviderTOMLValues(provider ProviderConfig) map[string]any {
	values := make(map[string]any)
	value := reflect.ValueOf(provider)
	typeOfProvider := value.Type()
	for index := range value.NumField() {
		field := typeOfProvider.Field(index)
		tag := field.Tag.Get("toml")
		name, options, _ := strings.Cut(tag, ",")
		if provider.PresetID == "shared" {
			switch name {
			case "protocol", "endpoint", "model", "auth", "credential", "credential_env", "output_mode", "token_limit_parameter":
				continue
			}
		}
		if name == "" || name == "-" || (options == "omitempty" && value.Field(index).IsZero()) {
			continue
		}
		fieldValue := value.Field(index).Interface()
		if sources, ok := fieldValue.([]SourceClass); ok {
			sorted := slices.Clone(sources)
			slices.Sort(sorted)
			encoded := make([]string, len(sorted))
			for sourceIndex, source := range sorted {
				encoded[sourceIndex] = string(source)
			}
			fieldValue = encoded
		}
		values[name] = fieldValue
	}
	return values
}

// ProviderProfile is one immutable, fingerprinted egress policy. PolicyJSON is
// canonical and intentionally excludes the credential value and request
// timeout.
type ProviderProfile struct {
	Fingerprint           string           `json:"fingerprint"`
	PresetID              string           `json:"preset_id,omitempty"`
	ProviderGeneration    string           `json:"provider_generation,omitempty"`
	Protocol              Protocol         `json:"protocol"`
	Endpoint              string           `json:"endpoint"`
	Model                 string           `json:"model"`
	Auth                  AuthScheme       `json:"auth"`
	Credential            CredentialSource `json:"credential"`
	CredentialRef         string           `json:"credential_ref"`
	OutputMode            OutputMode       `json:"output_mode"`
	TokenLimitParameter   string           `json:"token_limit_parameter"`
	ReasoningEffort       string           `json:"reasoning_effort"`
	ReasoningMode         string           `json:"reasoning_mode"`
	DriverVersion         string           `json:"driver_version"`
	RetentionPosture      string           `json:"retention_posture"`
	TrainingPosture       string           `json:"training_posture"`
	AllowedSources        []SourceClass    `json:"allowed_sources"`
	SourceSince           string           `json:"source_since"`
	SourceUntil           string           `json:"source_until"`
	AllowSensitive        bool             `json:"allow_sensitive"`
	ExecutionBoundary     string           `json:"execution_boundary"`
	PacketRendererPolicy  string           `json:"packet_renderer_policy"`
	ProgramFingerprint    string           `json:"program_fingerprint"`
	DisclosedPacketFields []string         `json:"disclosed_packet_fields"`
	PolicyJSON            jsontext.Value   `json:"-"`
}

// ApplyDefaults fills operational defaults without enabling inference.
func (c *Config) ApplyDefaults() {
	if c.Shared != nil {
		if err := c.Shared.Validate(); err != nil {
			slog.Warn("shared people provider unavailable", "error", err)
			c.Shared = nil
		}
	}
	setDefaultString(&c.Schedule, "15 2 * * *")
	setDefaultInt(&c.WorkBatchSize, 25)
	setDefaultInt(&c.ChangeBatchSize, 256)
	setDefaultInt(&c.HistoricalMessageCap, 2_000)
	setDefaultInt(&c.ContextPerTarget, 8)
	setDefaultInt(&c.ExtractionMaxOutputTokens, extractionMaxOutputTokens)
	setDefaultInt(&c.EvidenceMaxBytes, 131_072)
	setDefaultInt(&c.EvidenceMaxItems, 200)
	setDefaultDuration(&c.LeaseDuration, 15*time.Minute)
	setDefaultDuration(&c.BackstopInterval, 24*time.Hour)
	setDefaultDuration(&c.RetryBase, time.Minute)
	setDefaultDuration(&c.RetryMax, 6*time.Hour)
	setDefaultInt(&c.Budgets.MaxRequestsPerPerson, 4)
	setDefaultInt64(&c.Budgets.MaxInputTokensPerPerson, 200_000)
	setDefaultInt64(&c.Budgets.MaxOutputTokensPerPerson, 16_000)
	setDefaultInt(&c.Budgets.MaxRequestsPerRun, 100)
	setDefaultInt64(&c.Budgets.MaxInputTokensPerRun, 1_000_000)
	setDefaultInt64(&c.Budgets.MaxOutputTokensPerRun, 160_000)
	setDefaultInt(&c.Budgets.MaxRequestsPerDay, 500)
	setDefaultInt64(&c.Budgets.MaxInputTokensPerDay, 5_000_000)
	setDefaultInt64(&c.Budgets.MaxOutputTokensPerDay, 800_000)
	if c.Brief.Enabled == nil {
		enabled := true
		c.Brief.Enabled = &enabled
	}
	setDefaultDuration(&c.Brief.MinInterval, 168*time.Hour)
	setDefaultDuration(&c.Brief.PreCallWindow, 72*time.Hour)
	setDefaultInt(&c.Brief.MaxItems, 40)
	setDefaultInt(&c.Brief.MaxBytes, 65_536)
	setDefaultInt(&c.Brief.OverlapItems, 8)
	setDefaultInt64(&c.Brief.MaxOutputTokens, briefMaxOutputTokens)
	setDefaultInt(&c.Brief.MaxRenderedRunes, briefDefaultMaxRenderedRunes)

	if c.Provider.Name == "" && len(c.Providers) == 0 {
		c.Provider.Name = "default"
		c.Providers = map[string]ProviderConfig{"default": defaultProviderConfig()}
	}
	for name, provider := range c.Providers {
		if provider.PresetID == "shared" {
			if c.Shared != nil {
				provider.Protocol = ProtocolOpenAIChat
				provider.Endpoint = c.Shared.Endpoint
				provider.Model = c.Shared.Model
				provider.Generation = c.Shared.Generation
				provider.Auth = AuthBearer
				provider.Credential = CredentialEnv
				provider.CredentialEnv = c.Shared.CredentialEnv
				provider.OutputMode = OutputModeNativeJSONSchema
				provider.TokenLimitParameter = "max_completion_tokens"
			} else if c.Provider.Name == name && c.Enabled {
				slog.Warn("people sweep disabled because the shared provider is unavailable", "provider", name)
				c.Enabled = false
			}
		}
		applyProviderDefaults(&provider)
		hadSources := len(provider.AllowedSources) > 0
		provider.AllowedSources = slices.DeleteFunc(slices.Clone(provider.AllowedSources), func(source SourceClass) bool {
			if source == SourceDocumentText {
				if !warnedDocumentText.Swap(true) {
					slog.Warn("document_text was removed; drop it from allowed_sources", "provider", name)
				}
				return true
			}
			return false
		})
		if hadSources && len(provider.AllowedSources) == 0 && c.Provider.Name == name && c.Enabled {
			slog.Warn("people sweep disabled because allowed_sources contains only retired sources", "provider", name)
			c.Enabled = false
		}
		c.Providers[name] = provider
	}
}

//nolint:gosec // This names the required environment variable; it is not a credential value.
func defaultProviderConfig() ProviderConfig {
	return ProviderConfig{
		Protocol: ProtocolOpenAIChat, Endpoint: "https://api.openai.com/v1",
		Auth: AuthBearer, Credential: CredentialEnv, CredentialEnv: "OPENAI_API_KEY",
		OutputMode: OutputModeNativeJSONSchema, TokenLimitParameter: "max_completion_tokens",
	}
}

// PresetProviderConfig binds a named HTTP provider to its first-party API base.
// The caller still supplies the credential source and explicit disclosure policy.
func PresetProviderConfig(id, model string) (ProviderConfig, error) {
	if strings.TrimSpace(model) == "" {
		return ProviderConfig{}, errors.New("people provider preset requires a model")
	}
	endpoint, ok := presetEndpoint(id)
	if !ok {
		return ProviderConfig{}, fmt.Errorf("unsupported people provider preset %q", id)
	}
	return ProviderConfig{
		PresetID: id, Protocol: ProtocolOpenAIChat, Endpoint: endpoint,
		Model: model, Auth: AuthBearer, Credential: CredentialStored,
		OutputMode: OutputModeNativeJSONSchema, TokenLimitParameter: "max_completion_tokens",
	}, nil
}

func presetEndpoint(id string) (string, bool) {
	switch id {
	case "openai":
		return "https://api.openai.com/v1", true
	case "openrouter":
		return "https://openrouter.ai/api/v1", true
	case "venice":
		return "https://api.venice.ai/api/v1", true
	default:
		return "", false
	}
}

func validateProviderPreset(provider ProviderConfig) error {
	if provider.PresetID == "" {
		return nil
	}
	if provider.PresetID == "shared" {
		_, loopback, err := validateEndpoint(provider.Endpoint)
		if err != nil {
			return err
		}
		if !loopback || provider.Protocol != ProtocolOpenAIChat || provider.Auth != AuthBearer || provider.Credential != CredentialEnv || strings.TrimSpace(provider.Generation) == "" {
			return errors.New("shared people provider requires a loopback endpoint and bearer environment credential")
		}
		return nil
	}
	endpoint, ok := presetEndpoint(provider.PresetID)
	if !ok {
		return fmt.Errorf("unsupported people provider preset %q", provider.PresetID)
	}
	if provider.Endpoint != endpoint || provider.Protocol != ProtocolOpenAIChat || provider.Auth != AuthBearer {
		return fmt.Errorf("people provider preset %q requires endpoint %q, protocol %q, and bearer auth",
			provider.PresetID, endpoint, ProtocolOpenAIChat)
	}
	if provider.Credential == CredentialNone {
		return fmt.Errorf("people provider preset %q requires a credential", provider.PresetID)
	}
	return nil
}

func applyProviderDefaults(provider *ProviderConfig) {
	setDefaultDuration(&provider.RequestTimeout, time.Minute)
	if provider.DriverVersion == "" {
		provider.DriverVersion = defaultDriverVersion(provider.Protocol)
	}
	if provider.Protocol == ProtocolCodexAppServer {
		setDefaultString(&provider.Executable, "codex")
		setDefaultString(&provider.ExecutionBoundary, CodexExecutionBoundaryV1)
	}
}

func defaultDriverVersion(protocol Protocol) string {
	if capability, ok := ProtocolCapabilityFor(protocol); ok {
		return capability.DriverVersion
	}
	if protocol == ProtocolCodexAppServer {
		return CodexAppServerProviderVersion
	}
	return ""
}

// ActiveProviderConfig resolves the active profile by value so callers cannot
// retain a mutable map entry by pointer.
func (c Config) ActiveProviderConfig() (string, ProviderConfig, error) {
	name := c.Provider.Name
	if name == "" {
		return "", ProviderConfig{}, errors.New("[people.sweep] provider profile name is required")
	}
	if err := ValidateProviderProfileName(name); err != nil {
		return "", ProviderConfig{}, err
	}
	provider, ok := c.Providers[name]
	if !ok {
		return "", ProviderConfig{}, fmt.Errorf("[people.sweep] provider %q is not defined", name)
	}
	provider.AllowedSources = slices.Clone(provider.AllowedSources)
	return name, provider, nil
}

// Validate rejects unsafe or ambiguous runtime configuration. The selected
// profile must be well formed; an incomplete disabled policy is permitted. A
// selection is required only once the sweep is enabled, so profiles can be
// published before one is chosen.
func (c Config) Validate() error {
	if c.Shared != nil {
		if err := c.Shared.Validate(); err != nil {
			return err
		}
	}

	if c.Provider.Name != "" {
		if err := ValidateProviderProfileName(c.Provider.Name); err != nil {
			return err
		}
	}
	for name := range c.Providers {
		if err := ValidateProviderProfileName(name); err != nil {
			return err
		}
	}
	if err := c.validateOperationalConfig(); err != nil {
		return err
	}
	if !c.Enabled && c.Provider.Name == "" {
		return nil
	}
	_, provider, err := c.ActiveProviderConfig()
	if err != nil {
		return err
	}
	if provider.PresetID == "shared" && c.Shared == nil {
		if c.Enabled {
			return errors.New("shared people provider is unavailable")
		}
		return nil
	}
	if provider.RequestTimeout <= 0 {
		return fmt.Errorf("invalid [people.sweep.provider] request_timeout %s: must be positive", provider.RequestTimeout)
	}
	return c.validateProvider(provider)
}

func (c Config) validateOperationalConfig() error {
	for _, value := range []struct {
		name  string
		value int
	}{
		{"work_batch_size", c.WorkBatchSize}, {"change_batch_size", c.ChangeBatchSize},
		{"historical_message_cap", c.HistoricalMessageCap}, {"context_per_target", c.ContextPerTarget},
		{"evidence_max_bytes", c.EvidenceMaxBytes}, {"evidence_max_items", c.EvidenceMaxItems},
		{"max_requests_per_person", c.Budgets.MaxRequestsPerPerson},
		{"max_requests_per_run", c.Budgets.MaxRequestsPerRun},
		{"max_requests_per_day", c.Budgets.MaxRequestsPerDay},
	} {
		if value.value <= 0 {
			return fmt.Errorf("invalid [people.sweep] %s: must be positive", value.name)
		}
	}
	for _, value := range []struct {
		name  string
		value int64
	}{
		{"max_input_tokens_per_person", c.Budgets.MaxInputTokensPerPerson},
		{"max_output_tokens_per_person", c.Budgets.MaxOutputTokensPerPerson},
		{"max_input_tokens_per_run", c.Budgets.MaxInputTokensPerRun},
		{"max_output_tokens_per_run", c.Budgets.MaxOutputTokensPerRun},
		{"max_input_tokens_per_day", c.Budgets.MaxInputTokensPerDay},
		{"max_output_tokens_per_day", c.Budgets.MaxOutputTokensPerDay},
	} {
		if value.value <= 0 {
			return fmt.Errorf("invalid [people.sweep.budgets] %s: must be positive", value.name)
		}
	}
	if c.LeaseDuration <= 0 || c.BackstopInterval <= 0 || c.RetryBase <= 0 || c.RetryMax <= 0 {
		return errors.New("invalid [people.sweep] lease, backstop, and retry durations must be positive")
	}
	if c.ExtractionMaxOutputTokens <= 0 || c.ExtractionMaxOutputTokens > extractionMaxOutputTokensLimit {
		return fmt.Errorf("invalid [people.sweep] extraction_max_output_tokens: must be between 1 and %d", extractionMaxOutputTokensLimit)
	}
	if c.Budgets.MaxOutputTokensPerPerson < int64(c.ExtractionMaxOutputTokens) {
		return fmt.Errorf("invalid [people.sweep.budgets] max_output_tokens_per_person: must be at least %d, the extraction_max_output_tokens value", c.ExtractionMaxOutputTokens)
	}
	if err := c.Brief.validate(c.Budgets); err != nil {
		return err
	}
	if c.Budgets.MaxEstimatedCostMicroUSDPerRun < 0 || c.Budgets.MaxEstimatedCostMicroUSDPerDay < 0 ||
		c.Budgets.InputCostMicroUSDPerMillionTokens < 0 || c.Budgets.OutputCostMicroUSDPerMillionTokens < 0 {
		return errors.New("invalid [people.sweep.budgets] cost values must not be negative")
	}
	if (c.Budgets.MaxEstimatedCostMicroUSDPerRun > 0 || c.Budgets.MaxEstimatedCostMicroUSDPerDay > 0) &&
		(c.Budgets.InputCostMicroUSDPerMillionTokens <= 0 || c.Budgets.OutputCostMicroUSDPerMillionTokens <= 0) {
		return errors.New("[people.sweep.budgets] cost prices are required when a positive cost cap is configured")
	}
	return nil
}

func (c Config) validateProvider(provider ProviderConfig) error {
	if err := validateProviderPreset(provider); err != nil {
		return err
	}
	var capability ProtocolCapability
	if provider.Protocol == ProtocolCodexAppServer {
		if err := requireCodexIsolationFields(provider); err != nil {
			return err
		}
	} else {
		var ok bool
		capability, ok = ProtocolCapabilityFor(provider.Protocol)
		if !ok {
			return fmt.Errorf("unsupported people inference protocol %q", provider.Protocol)
		}
		if err := requireOneOf(provider.TokenLimitParameter, capability.TokenParameters...); err != nil {
			return err
		}
	}
	if err := validateReasoning(provider); err != nil {
		return err
	}
	if provider.Protocol == ProtocolCodexAppServer {
		if !c.Enabled {
			return nil
		}
		if strings.TrimSpace(provider.Model) == "" || strings.TrimSpace(provider.ReasoningEffort) == "" {
			return errors.New("[people.sweep.provider] codex_app_server requires model and reasoning_effort")
		}
		return validateCommonEnabledPolicy(provider)
	}
	return c.validateHTTPProvider(provider, capability)
}

func requireOneOf(value string, allowed ...string) error {
	if !slices.Contains(allowed, value) {
		return fmt.Errorf("[people.sweep.provider] token_limit_parameter %q is not supported", value)
	}
	return nil
}

func requireCodexIsolationFields(provider ProviderConfig) error {
	if provider.Endpoint != "" || provider.Auth != AuthNone || provider.Credential != CredentialNone ||
		provider.CredentialEnv != "" {
		return errors.New("[people.sweep.provider] codex_app_server does not accept HTTP or credential fields")
	}
	if provider.ExecutionBoundary != CodexExecutionBoundaryV1 {
		return fmt.Errorf("invalid [people.sweep.provider] execution_boundary %q", provider.ExecutionBoundary)
	}
	return nil
}

func validateReasoning(provider ProviderConfig) error {
	if provider.ReasoningEffort != "" &&
		!slices.Contains([]string{"low", "medium", "high", "max"}, provider.ReasoningEffort) {
		return fmt.Errorf("invalid [people.sweep.provider] reasoning_effort %q", provider.ReasoningEffort)
	}
	if provider.ReasoningMode != "" &&
		!slices.Contains([]string{reasoningModeProviderDefault, "enabled", "disabled"}, provider.ReasoningMode) {
		return fmt.Errorf("invalid [people.sweep.provider] reasoning_mode %q", provider.ReasoningMode)
	}
	return nil
}

func (c Config) validateHTTPProvider(provider ProviderConfig, capability ProtocolCapability) error {
	endpoint, loopback, err := validateEndpoint(provider.Endpoint)
	if err != nil {
		return err
	}
	if err := capability.validateHTTP(provider); err != nil {
		return err
	}
	if !slices.Contains([]CredentialSource{CredentialStored, CredentialEnv, CredentialNone}, provider.Credential) {
		return fmt.Errorf("invalid [people.sweep.provider] credential %q", provider.Credential)
	}
	if provider.Credential == CredentialEnv {
		if !environmentNamePattern.MatchString(provider.CredentialEnv) {
			return fmt.Errorf("invalid [people.sweep.provider] credential_env %q", provider.CredentialEnv)
		}
	} else if provider.CredentialEnv != "" {
		return errors.New("[people.sweep.provider] credential_env requires credential=env")
	}
	if provider.Auth == AuthNone || provider.Credential == CredentialNone {
		if provider.Auth != AuthNone || provider.Credential != CredentialNone {
			return errors.New("[people.sweep.provider] auth=none and credential=none must be configured together")
		}
		if !loopback {
			return errors.New("[people.sweep.provider] unauthenticated mode requires a loopback endpoint")
		}
	}
	if endpoint.Scheme == "http" && !loopback {
		return errors.New("[people.sweep.provider] remote endpoint must use HTTPS")
	}
	if !c.Enabled {
		return nil
	}
	if strings.TrimSpace(provider.Model) == "" {
		return errors.New("[people.sweep.provider] model is required when people sweep is enabled")
	}
	return validateCommonEnabledPolicy(provider)
}

func validateCommonEnabledPolicy(provider ProviderConfig) error {
	if err := validatePosture("retention", provider.RetentionPosture); err != nil {
		return err
	}
	if err := validatePosture("training", provider.TrainingPosture); err != nil {
		return err
	}
	if err := validateSources(provider.AllowedSources); err != nil {
		return err
	}
	if err := validateDate("source_since", provider.SourceSince, false); err != nil {
		return err
	}
	if err := validateDate("source_until", provider.SourceUntil, true); err != nil {
		return err
	}
	if provider.SourceUntil != "" && provider.SourceUntil < provider.SourceSince {
		return errors.New("[people.sweep.provider] source_until is before source_since")
	}
	return nil
}

// Profile returns the canonical immutable policy for enabled configuration.
func (c Config) Profile() (ProviderProfile, error) {
	if !c.Enabled {
		return ProviderProfile{}, errors.New("people sweep provider is disabled")
	}
	if err := c.Validate(); err != nil {
		return ProviderProfile{}, err
	}
	name, provider, err := c.ActiveProviderConfig()
	if err != nil {
		return ProviderProfile{}, err
	}
	endpoint := (*url.URL)(nil)
	if provider.Protocol != ProtocolCodexAppServer {
		endpoint, _, err = validateEndpoint(provider.Endpoint)
		if err != nil {
			return ProviderProfile{}, err
		}
	}
	credentialRef := ""
	switch provider.Credential {
	case CredentialEnv:
		credentialRef = provider.CredentialEnv
	case CredentialStored:
		credentialRef = name
	case CredentialNone:
		credentialRef = ""
	}
	sources := slices.Clone(provider.AllowedSources)
	slices.Sort(sources)
	profile := ProviderProfile{
		PresetID: provider.PresetID, ProviderGeneration: provider.Generation,
		Protocol: provider.Protocol, Model: strings.TrimSpace(provider.Model),
		Auth: provider.Auth, Credential: provider.Credential, CredentialRef: credentialRef,
		OutputMode: provider.OutputMode, TokenLimitParameter: provider.TokenLimitParameter,
		ReasoningEffort: strings.TrimSpace(provider.ReasoningEffort), ReasoningMode: provider.ReasoningMode,
		DriverVersion: provider.DriverVersion, RetentionPosture: strings.TrimSpace(provider.RetentionPosture),
		TrainingPosture: strings.TrimSpace(provider.TrainingPosture), AllowedSources: sources,
		SourceSince: provider.SourceSince, SourceUntil: provider.SourceUntil,
		AllowSensitive: provider.AllowSensitive, ExecutionBoundary: provider.ExecutionBoundary,
		PacketRendererPolicy: PacketRendererPolicyV1, ProgramFingerprint: ProgramFingerprint(),
		DisclosedPacketFields: slices.Clone(disclosedPacketFieldsV1),
	}
	if endpoint != nil {
		profile.Endpoint = canonicalEndpoint(endpoint)
	}
	policyJSON, err := policyJSONForProviderProfile(profile)
	if err != nil {
		return ProviderProfile{}, fmt.Errorf("encode people inference provider policy: %w", err)
	}
	digest := sha256.Sum256(policyJSON)
	profile.Fingerprint = hex.EncodeToString(digest[:])
	profile.PolicyJSON = policyJSON
	return profile, nil
}

// Validate proves the profile fields, canonical policy bytes, and fingerprint
// still describe exactly the same policy.
func (p ProviderProfile) Validate() error {
	want, err := CanonicalProviderProfile(p)
	if err != nil {
		return err
	}
	if p.Fingerprint != want.Fingerprint {
		return errors.New("people inference provider profile fingerprint does not match policy")
	}
	if !bytes.Equal(p.PolicyJSON, want.PolicyJSON) {
		return errors.New("people inference provider profile policy is not canonical")
	}
	canonicalJSON, err := policyJSONForProviderProfile(p)
	if err != nil {
		return fmt.Errorf("encode people inference provider policy: %w", err)
	}
	if !bytes.Equal(canonicalJSON, want.PolicyJSON) {
		return errors.New("people inference provider profile fields are not canonical")
	}
	return nil
}

// CanonicalStoredProviderProfile verifies and canonicalizes an immutable
// policy while preserving its historical program and disclosure fields.
func CanonicalStoredProviderProfile(p ProviderProfile) (ProviderProfile, error) {
	provider := providerConfigForProfile(p)
	if err := (Config{Enabled: true}).validateProvider(provider); err != nil {
		return ProviderProfile{}, err
	}
	switch p.Credential {
	case CredentialEnv:
	case CredentialStored:
		if err := ValidateProviderProfileName(p.CredentialRef); err != nil {
			return ProviderProfile{}, err
		}
	case CredentialNone:
		if p.CredentialRef != "" {
			return ProviderProfile{}, errors.New("stored people inference provider profile has an unexpected credential reference")
		}
	}
	if p.ProgramFingerprint == "" {
		return ProviderProfile{}, errors.New("stored people inference provider profile has no program fingerprint")
	}
	if p.PacketRendererPolicy == "" {
		return ProviderProfile{}, errors.New("stored people inference provider profile has no packet renderer policy")
	}
	if len(p.DisclosedPacketFields) == 0 {
		return ProviderProfile{}, errors.New("stored people inference provider profile has no disclosed packet fields")
	}
	canonical := p
	canonical.Model = strings.TrimSpace(canonical.Model)
	canonical.ReasoningEffort = strings.TrimSpace(canonical.ReasoningEffort)
	canonical.RetentionPosture = strings.TrimSpace(canonical.RetentionPosture)
	canonical.TrainingPosture = strings.TrimSpace(canonical.TrainingPosture)
	canonical.AllowedSources = slices.Clone(canonical.AllowedSources)
	slices.Sort(canonical.AllowedSources)
	canonical.DisclosedPacketFields = slices.Clone(canonical.DisclosedPacketFields)
	if canonical.Protocol != ProtocolCodexAppServer {
		endpoint, _, err := validateEndpoint(canonical.Endpoint)
		if err != nil {
			return ProviderProfile{}, err
		}
		canonical.Endpoint = canonicalEndpoint(endpoint)
	}
	policyJSON, err := policyJSONForProviderProfile(canonical)
	if err != nil {
		return ProviderProfile{}, fmt.Errorf("encode stored people inference provider policy: %w", err)
	}
	digest := sha256.Sum256(policyJSON)
	if p.Fingerprint != hex.EncodeToString(digest[:]) {
		return ProviderProfile{}, errors.New("stored people inference provider profile fingerprint does not match policy")
	}
	canonical.PolicyJSON = policyJSON
	return canonical, nil
}

// CanonicalProviderProfile rebuilds a profile through the validated config path.
func CanonicalProviderProfile(p ProviderProfile) (ProviderProfile, error) {
	name := "profile"
	provider := providerConfigForProfile(p)
	switch p.Credential {
	case CredentialEnv:
		provider.CredentialEnv = p.CredentialRef
	case CredentialStored:
		name = p.CredentialRef
	case CredentialNone:
		provider.CredentialEnv = ""
	}
	config := Config{
		Enabled: true, Provider: ProviderSelection{Name: name},
		Providers: map[string]ProviderConfig{name: provider},
	}
	if p.PresetID == "shared" {
		config.Shared = &SharedProvider{Version: 1, Label: "shared", Endpoint: p.Endpoint, Model: p.Model, Generation: p.ProviderGeneration, CredentialEnv: p.CredentialRef}
	}
	config.ApplyDefaults()
	return config.Profile()
}

func providerConfigForProfile(p ProviderProfile) ProviderConfig {
	provider := ProviderConfig{
		PresetID: p.PresetID, Generation: p.ProviderGeneration,
		Protocol: p.Protocol, Endpoint: p.Endpoint, Model: p.Model, Auth: p.Auth,
		Credential: p.Credential, OutputMode: p.OutputMode,
		TokenLimitParameter: p.TokenLimitParameter, ReasoningEffort: p.ReasoningEffort,
		ReasoningMode: p.ReasoningMode, DriverVersion: p.DriverVersion,
		RetentionPosture: p.RetentionPosture, TrainingPosture: p.TrainingPosture,
		AllowedSources: slices.Clone(p.AllowedSources), SourceSince: p.SourceSince,
		SourceUntil: p.SourceUntil, AllowSensitive: p.AllowSensitive,
		ExecutionBoundary: p.ExecutionBoundary, RequestTimeout: time.Second,
	}
	if p.Credential == CredentialEnv {
		provider.CredentialEnv = p.CredentialRef
	}
	return provider
}

func policyJSONForProviderProfile(profile ProviderProfile) ([]byte, error) {
	typeOfProfile := reflect.TypeOf(profile)
	value := reflect.ValueOf(profile)
	fields := make([]reflect.StructField, 0, value.NumField()-2)
	values := make([]reflect.Value, 0, value.NumField()-2)
	for index := range value.NumField() {
		field := typeOfProfile.Field(index)
		name, _, _ := strings.Cut(field.Tag.Get("json"), ",")
		if name == "fingerprint" || name == "" || name == "-" {
			continue
		}
		fields = append(fields, field)
		values = append(values, value.Field(index))
	}
	policy := reflect.New(reflect.StructOf(fields)).Elem()
	for index, fieldValue := range values {
		policy.Field(index).Set(fieldValue)
	}
	return json.Marshal(policy.Interface(), json.Deterministic(true))
}

// validate rejects a brief lane that cannot run inside the person budget. The
// output cap is checked against max_output_tokens_per_person because a brief
// call is one more call against the same per-person ceiling.
func (b BriefConfig) validate(budgets BudgetConfig) error {
	for _, value := range []struct {
		name  string
		value time.Duration
	}{{"min_interval", b.MinInterval}, {"pre_call_window", b.PreCallWindow}} {
		if value.value <= 0 {
			return fmt.Errorf("invalid [people.sweep.brief] %s: must be positive", value.name)
		}
	}
	for _, value := range []struct {
		name  string
		value int
	}{{"max_items", b.MaxItems}, {"max_bytes", b.MaxBytes}} {
		if value.value <= 0 {
			return fmt.Errorf("invalid [people.sweep.brief] %s: must be positive", value.name)
		}
	}
	if b.OverlapItems < 0 {
		return errors.New("invalid [people.sweep.brief] overlap_items: must not be negative")
	}
	if b.OverlapItems > b.MaxItems {
		return errors.New("invalid [people.sweep.brief] overlap_items: must not exceed max_items")
	}
	if b.MaxOutputTokens <= 0 {
		return errors.New("invalid [people.sweep.brief] max_output_tokens: must be positive")
	}
	if b.MaxOutputTokens > budgets.MaxOutputTokensPerPerson {
		return fmt.Errorf(
			"invalid [people.sweep.brief] max_output_tokens: must not exceed max_output_tokens_per_person (%d)",
			budgets.MaxOutputTokensPerPerson)
	}
	// The floor is the interaction summary's own schema maximum. It bounds what
	// an operator may configure rather than promising the paragraph fits: the
	// rendered sentence prepends a header, and a paragraph still over the cap
	// once every droppable item is gone is stored as it is, not truncated.
	if b.MaxRenderedRunes < briefMinRenderedRunes {
		return fmt.Errorf(
			"invalid [people.sweep.brief] max_rendered_runes: must be at least %d",
			briefMinRenderedRunes)
	}
	return nil
}

func setDefaultString(target *string, value string) {
	if *target == "" {
		*target = value
	}
}

func setDefaultInt(target *int, value int) {
	if *target == 0 {
		*target = value
	}
}

func setDefaultInt64(target *int64, value int64) {
	if *target == 0 {
		*target = value
	}
}

func setDefaultDuration(target *time.Duration, value time.Duration) {
	if *target == 0 {
		*target = value
	}
}

// validateHTTP applies the same declaration to config validation and driver
// preparation, which calls ProviderProfile.Validate before encoding a request.
func (capability ProtocolCapability) validateHTTP(provider ProviderConfig) error {
	if !slices.Contains(capability.AuthSchemes, provider.Auth) {
		if len(capability.AuthSchemes) == 1 {
			return fmt.Errorf("[people.sweep.provider] %s requires auth %q",
				capability.Protocol, capability.AuthSchemes[0])
		}
		return fmt.Errorf("[people.sweep.provider] auth %q is not supported by %s",
			provider.Auth, capability.Protocol)
	}
	if !slices.Contains(capability.OutputModes, provider.OutputMode) {
		return fmt.Errorf("[people.sweep.provider] output_mode %q is not supported by %s",
			provider.OutputMode, capability.Protocol)
	}
	return capability.validateReasoning(provider)
}

func (capability ProtocolCapability) validateReasoning(provider ProviderConfig) error {
	customReasoningMode := provider.ReasoningMode != "" && provider.ReasoningMode != reasoningModeProviderDefault
	if (provider.ReasoningEffort == "" || capability.SupportsReasoningEffort) &&
		(!customReasoningMode || capability.SupportsCustomReasoningMode) {
		return nil
	}
	if !capability.SupportsReasoningEffort {
		return fmt.Errorf("[people.sweep.provider] reasoning settings are not supported by %s", capability.Protocol)
	}
	return fmt.Errorf("[people.sweep.provider] reasoning_mode %q is not supported by %s",
		provider.ReasoningMode, capability.Protocol)
}

func validateEndpoint(raw string) (*url.URL, bool, error) {
	parsed, err := url.Parse(raw)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" {
		return nil, false, fmt.Errorf("invalid [people.sweep.provider] endpoint %q", raw)
	}
	if parsed.User != nil {
		return nil, false, errors.New("[people.sweep.provider] endpoint must not contain credentials")
	}
	if parsed.RawQuery != "" {
		return nil, false, errors.New("[people.sweep.provider] endpoint must not contain a query")
	}
	if parsed.Fragment != "" {
		return nil, false, errors.New("[people.sweep.provider] endpoint must not contain a fragment")
	}
	if parsed.Scheme != "https" && parsed.Scheme != "http" {
		return nil, false, errors.New("[people.sweep.provider] endpoint must use HTTPS or loopback HTTP")
	}
	host := parsed.Hostname()
	ip := net.ParseIP(host)
	loopback := strings.EqualFold(host, "localhost") || (ip != nil && ip.IsLoopback())
	if parsed.Scheme == "http" && !loopback {
		return nil, false, errors.New("[people.sweep.provider] remote endpoint must use HTTPS")
	}
	return parsed, loopback, nil
}

func canonicalEndpoint(endpoint *url.URL) string {
	canonical := *endpoint
	canonical.Path = strings.TrimRight(canonical.Path, "/")
	return canonical.String()
}

func validatePosture(name, value string) error {
	value = strings.TrimSpace(value)
	if value == "" || strings.EqualFold(value, "unknown") {
		return fmt.Errorf("[people.sweep.provider] %s_posture must be explicit", name)
	}
	return nil
}

func validateSources(sources []SourceClass) error {
	if len(sources) == 0 {
		return errors.New("[people.sweep.provider] allowed_sources must not be empty")
	}
	seen := make(map[SourceClass]struct{}, len(sources))
	for _, source := range sources {
		switch source {
		case SourceConversationText, SourceMeetingText, SourceDocumentText:
			// Stored policies retain document_text; ApplyDefaults removes it from active config.
		case SourceAttachmentCaption, SourceAttachmentOCR:
			return fmt.Errorf("[people.sweep.provider] allowed_sources %q is not yet supported", source)
		default:
			return fmt.Errorf("[people.sweep.provider] allowed_sources contains %q", source)
		}
		if _, exists := seen[source]; exists {
			return fmt.Errorf("[people.sweep.provider] allowed_sources contains duplicate %q", source)
		}
		seen[source] = struct{}{}
	}
	return nil
}

func validateDate(name, value string, optional bool) error {
	if value == "" && optional {
		return nil
	}
	parsed, err := time.Parse(time.DateOnly, value)
	if err != nil || parsed.Format(time.DateOnly) != value {
		return fmt.Errorf("[people.sweep.provider] %s must be YYYY-MM-DD", name)
	}
	return nil
}
