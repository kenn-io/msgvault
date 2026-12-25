package api

import (
	"context"
	"encoding/json/jsontext"
	"encoding/json/v2"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/danielgtaylor/huma/v2"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/taskclient"
	"go.kenn.io/msgvault/internal/vector"
)

const (
	settingsPath                 = "/api/v1/settings"
	settingsGroupSources         = "sources"
	settingsGroupAttachments     = "attachments"
	settingsGroupEnrichment      = "enrichment"
	settingsGroupDeletion        = "deletion"
	settingsCredentialETagHeader = "Credential-Etag" // #nosec G101 -- concurrency header, not a credential.
	settingsCredentialETagSchema = "Credential-ETag" // #nosec G101 -- schema header name, not a credential.
)

// SecretSettingState is the only representation of a secret returned to a
// browser. The configured value never crosses the API boundary.
type SecretSettingState struct {
	Configured bool   `json:"configured"`
	Source     string `json:"source,omitempty" enum:"stored,environment,none"`
	// Hint is the first three and last three characters of the value joined
	// by an ellipsis, so a person can tell which key is set without seeing
	// it. It is omitted for a value under twelve characters, for passwords,
	// and when nothing is set.
	Hint string `json:"hint,omitempty" doc:"First three and last three characters of the value joined by an ellipsis, so a person can tell which key is set. Omitted for a value under twelve characters, for passwords, and when nothing is set."`
}

// secretHintMinimumLength is the shortest value that gets a hint: six of
// twelve characters leaves as much hidden as shown.
const secretHintMinimumLength = 12

// secretHint masks a secret for display: "sk-…x9Q". Values too short to
// hide most of themselves get no hint.
func secretHint(value string) string {
	runes := []rune(value)
	if len(runes) < secretHintMinimumLength {
		return ""
	}
	return string(runes[:3]) + "…" + string(runes[len(runes)-3:])
}

// secretStateOf reports a resolved credential to a client: whether it is
// set, where it comes from, and a masked hint of its value.
func secretStateOf(value string, state providercredentials.State) SecretSettingState {
	if !state.Configured {
		value = ""
	}
	return SecretSettingState{Configured: state.Configured, Source: string(state.Source), Hint: secretHint(value)}
}

// SettingValue is an explicit JSON union. Exactly one member is populated,
// keeping generated Go and TypeScript clients typed without exposing an
// unstructured config map.
type SettingValue struct {
	String  *string   `json:"string,omitzero" nullable:"false"`
	Integer *int      `json:"integer,omitzero" nullable:"false"`
	Number  *float64  `json:"number,omitzero" nullable:"false"`
	Boolean *bool     `json:"boolean,omitzero" nullable:"false"`
	Strings *[]string `json:"strings,omitzero" nullable:"false"`
}

// SettingValidation lets generic Settings clients render the same basic
// input constraints enforced by the daemon. More complex cross-field rules
// remain authoritative at PATCH/PUT time.
type SettingValidation struct {
	Hint     string   `json:"hint,omitempty"`
	Required bool     `json:"required,omitzero"`
	Minimum  *float64 `json:"minimum,omitzero" nullable:"false"`
	Maximum  *float64 `json:"maximum,omitzero" nullable:"false"`
	// Format names a structured syntax the client can check as the user
	// types and render with a purpose-built control.
	Format string `json:"format,omitempty" enum:"cron"`
	// Off names the value that switches the setting off. Minimum and
	// Maximum keep covering every accepted value, the off value included,
	// so a client that ignores Off still accepts what the daemon stores.
	// Clients that understand Off render a switch beside the value control
	// and bound the "on" values with OnMinimum.
	Off *SettingOff `json:"off,omitzero" nullable:"false"`
}

// SettingOff describes the one value that turns a setting off or hands it
// back to a default.
// text returns the off value as text; an absent value reads as "".
func (o *SettingOff) text() string {
	if o == nil || o.Value == nil {
		return ""
	}
	return *o.Value
}

type SettingOff struct {
	// Value is the off value in the same text form the value control shows:
	// "0" for a count, "0s" for a duration, "" for an optional size. It is
	// a pointer so a generated client can tell an empty off value, which is
	// a real value, from a missing one.
	Value *string `json:"value"`
	// Label says what happens while the setting is off, such as "No limit".
	Label string `json:"label"`
	// Suggest is the value the control starts from when switched on.
	Suggest string `json:"suggest,omitempty"`
	// OnMinimum is the smallest value accepted while the setting is on. It
	// is set when the off value sits below that range.
	OnMinimum *float64 `json:"on_minimum,omitzero" nullable:"false"`
}

// Setting describes one browser-managed allowlisted config value. ReadOnly
// marks settings that are visible over HTTP but can only be changed by
// editing config.toml on the daemon host; PATCH rejects updates to them.
type Setting struct {
	Key             string              `json:"key"`
	Group           string              `json:"group"`
	Label           string              `json:"label"`
	Description     string              `json:"description"`
	Kind            string              `json:"kind"`
	Value           *SettingValue       `json:"value,omitzero" nullable:"false"`
	Secret          *SecretSettingState `json:"secret,omitzero" nullable:"false"`
	Options         []string            `json:"options,omitempty"`
	RestartRequired bool                `json:"restart_required"`
	Testable        bool                `json:"testable,omitzero"`
	ReadOnly        bool                `json:"read_only,omitzero"`
	Inherited       bool                `json:"inherited,omitzero"`
	CredentialID    string              `json:"credential_id,omitempty"`
	Validation      *SettingValidation  `json:"validation,omitzero" nullable:"false"`
	// Section names one of the owning group's sections. Empty when the group
	// has no sections.
	Section string `json:"section,omitempty"`
}

// legacySettingsGroupIDs are group IDs that daemons before API schema 2.22.0
// emitted. They stay in the published enum so generated clients accept those
// daemons; the current daemon never emits them.
var legacySettingsGroupIDs = []string{"sync", "logging", "activity", "backup"}

// SettingSection is one titled run of settings inside a group. Clients render
// sections in the order the group lists them.
type SettingSection struct {
	ID          string `json:"id"`
	Label       string `json:"label"`
	Description string `json:"description,omitempty"`
}

type SettingGroup struct {
	ID          string           `json:"id"`
	Label       string           `json:"label"`
	Description string           `json:"description"`
	Sections    []SettingSection `json:"sections,omitempty"`
}

type SettingsResponse struct {
	InstanceID                string                            `json:"instance_id"`
	Groups                    []SettingGroup                    `json:"groups"`
	Settings                  []Setting                         `json:"settings"`
	PersonEnrichmentProviders []PersonEnrichmentProviderSetting `json:"person_enrichment_providers,omitempty"`
	CredentialETag            string                            `json:"credential_etag"`
	PendingRestart            bool                              `json:"pending_restart"`
}

type SecretSettingUpdate struct {
	Action string `json:"action" enum:"set,clear"`
	Value  string `json:"value,omitempty"`
}

type SettingUpdate struct {
	Key    string               `json:"key"`
	Value  *SettingValue        `json:"value,omitzero" nullable:"false"`
	Secret *SecretSettingUpdate `json:"secret,omitzero" nullable:"false"`
}

type SettingsPatchRequest struct {
	Updates []SettingUpdate `json:"updates" minItems:"1"`
}

var (
	errInvalidSettingUpdate      = errors.New("invalid setting update")
	errSuppressionRollbackFailed = errors.New("generated suppression key could not be rolled back")
)

type settingDefinition struct {
	key             string
	group           string
	kind            string
	options         []string
	restartRequired bool
	// localOnly settings are visible over HTTP but can only be changed by
	// editing config.toml on the daemon host. Used for values that select
	// daemon-side resources (such as environment variable names) which a
	// remote session must never control.
	localOnly             bool
	secret                func(*Server, *config.Config) string
	serverSecret          func(context.Context, *Server, *config.Config) bool
	credentialID          string
	credentialEndpoint    func(*config.Config) string
	credentialEnvironment func(*config.Config) string
	inherited             func(*config.Config) bool
	read                  func(*config.Config) any
}

var settingsCatalog = []settingDefinition{
	liveStringSetting("web.default_search_mode", "browser", []string{exploreSearchModeFullText, exploreSearchModeSemantic, exploreSearchModeHybrid}, func(c *config.Config) string { return c.Web.DefaultSearchMode }),
	liveStringSetting("web.theme", "browser", []string{"system", "light", "dark"}, func(c *config.Config) string { return c.Web.Theme }),
	liveStringSetting("web.density", "browser", []string{"compact", "comfortable"}, func(c *config.Config) string { return c.Web.Density }),
	readOnlyStringSetting("server.bind_addr", "server", func(c *config.Config) string { return c.Server.BindAddr }),
	readOnlyIntSetting("server.api_port", "server", func(c *config.Config) int { return c.Server.APIPort }),
	readOnlySecretSetting("server.api_key", "server", func(s *Server, _ *config.Config) string { return s.cfg.Server.AuthenticationKey() }),
	readOnlyBoolSetting("server.allow_insecure", "server", func(c *config.Config) bool { return c.Server.AllowInsecure }),
	readOnlyStringArraySetting("server.trusted_proxies", "server", func(c *config.Config) []string { return c.Server.TrustedProxies }),
	stringSetting("server.daemon_idle_timeout", "server", nil, func(c *config.Config) string { return c.Server.DaemonIdleTimeout.String() }),
	boolSetting("server.daemon_auto_start", "server", func(c *config.Config) bool { return c.Server.DaemonAutoStartEnabled() }),
	stringSetting("server.daemon_auto_restart", "server", []string{config.DaemonAutoRestartNewer, config.DaemonAutoRestartNever, config.DaemonAutoRestartAlways}, func(c *config.Config) string { return c.Server.DaemonAutoRestart }),
	stringSetting("analytics.engine", "archive", []string{"auto", "sql", "duckdb"}, func(c *config.Config) string { return c.Analytics.Engine }),
	boolSetting("analytics.auto_build_cache", "archive", func(c *config.Config) bool { return c.Analytics.AutoBuildCache }),
	stringSetting("analytics.min_rebuild_interval", "archive", nil, func(c *config.Config) string { return c.Analytics.MinRebuildInterval.String() }),
	stringSetting("analytics.builder_memory_limit", "archive", nil, func(c *config.Config) string { return c.Analytics.BuilderMemoryLimit }),
	intSetting("analytics.builder_threads", "archive", func(c *config.Config) int { return c.Analytics.BuilderThreads }),
	stringSetting("analytics.builder_temp_limit", "archive", nil, func(c *config.Config) string { return c.Analytics.BuilderTempLimit }),
	intSetting("sync.rate_limit_qps", settingsGroupSources, func(c *config.Config) int { return c.Sync.RateLimitQPS }),
	boolSetting("sync.archive_remote_images", settingsGroupSources, func(c *config.Config) bool { return c.Sync.ArchiveRemoteImages }),
	boolSetting("log.enabled", "server", func(c *config.Config) bool { return c.Log.Enabled }),
	stringSetting("log.level", "server", []string{"", "debug", "info", "warn", "error"}, func(c *config.Config) string { return c.Log.Level }),
	int64Setting("log.sql_slow_ms", "server", func(c *config.Config) int64 { return c.Log.SQLSlowMs }),
	boolSetting("log.sql_trace", "server", func(c *config.Config) bool { return c.Log.SQLTrace }),
	boolSetting("vector.enabled", "search", func(c *config.Config) bool { return c.Vector.Enabled }),
	readOnlyStringSettingWithOptions("vector.backend", "search", []string{"sqlite-vec", "pgvector"}, func(c *config.Config) string { return c.Vector.Backend }),
	readOnlyStringSetting("vector.db_path", "search", func(c *config.Config) string { return c.Vector.DBPath }),
	readOnlyBoolSetting("vector.skip_extension_create", "search", func(c *config.Config) bool { return c.Vector.SkipExtensionCreate }),
	stringSetting("vector.embeddings.api_format", "search", []string{"openai", "kit", "voyage-contextual"}, func(c *config.Config) string {
		return string(c.Vector.Embeddings.EffectiveAPIFormat())
	}),
	stringSetting("vector.embeddings.endpoint", "search", nil, func(c *config.Config) string { return c.Vector.Embeddings.Endpoint }),
	localOnlyStringSetting("vector.embeddings.api_key_env", "search", func(c *config.Config) string { return c.Vector.Embeddings.APIKeyEnv }),
	providerCredentialSetting("vector.embeddings.api_key", "search", providercredentials.VectorEmbeddingsID,
		func(c *config.Config) string { return c.Vector.Embeddings.Endpoint },
		func(c *config.Config) string { return c.Vector.Embeddings.APIKeyEnv }),
	stringSetting("vector.embeddings.model", "search", nil, func(c *config.Config) string { return c.Vector.Embeddings.Model }),
	stringSetting("vector.embeddings.document_prefix", "search", nil, func(c *config.Config) string { return c.Vector.Embeddings.DocumentPrefix }),
	stringSetting("vector.embeddings.query_prefix", "search", nil, func(c *config.Config) string { return c.Vector.Embeddings.QueryPrefix }),
	intSetting("vector.embeddings.dimension", "search", func(c *config.Config) int { return c.Vector.Embeddings.Dimension }),
	intSetting("vector.embeddings.batch_size", "search", func(c *config.Config) int { return c.Vector.Embeddings.BatchSize }),
	stringSetting("vector.embeddings.timeout", "search", nil, func(c *config.Config) string { return c.Vector.Embeddings.Timeout.String() }),
	intSetting("vector.embeddings.max_retries", "search", func(c *config.Config) int { return c.Vector.Embeddings.MaxRetries }),
	intSetting("vector.embeddings.max_input_chars", "search", func(c *config.Config) int { return c.Vector.Embeddings.MaxInputChars }),
	intSetting("vector.embeddings.eta_window", "search", func(c *config.Config) int { return c.Vector.Embeddings.ETAWindow }),
	boolSetting("vector.people.enabled", "search", func(c *config.Config) bool { return c.Vector.People.Enabled }),
	stringSetting("vector.people.retention_posture", "search", nil, func(c *config.Config) string {
		return c.Vector.People.RetentionPosture
	}),
	stringSetting("vector.people.training_posture", "search", nil, func(c *config.Config) string {
		return c.Vector.People.TrainingPosture
	}),
	stringSetting("vector.embed.schedule.cron", "search", nil, func(c *config.Config) string { return c.Vector.Embed.Schedule.Cron }),
	boolSetting("vector.embed.schedule.run_after_sync", "search", func(c *config.Config) bool { return c.Vector.Embed.Schedule.RunAfterSync }),
	stringArraySetting("vector.embed.scope.message_types", "search", func(c *config.Config) []string { return c.Vector.Embed.Scope.MessageTypes }),
	stringArraySetting("vector.embed.scope.accounts", "search", func(c *config.Config) []string { return c.Vector.Embed.Scope.Accounts }),
	stringSetting("vector.embed.backstop_interval", "search", nil, func(c *config.Config) string { return c.Vector.Embed.BackstopInterval.String() }),
	boolSetting("vector.multimodal.enabled", "search", func(c *config.Config) bool { return c.Vector.Multimodal.Enabled }),
	stringSetting("vector.multimodal.provider", "search", []string{"builtin", "voyage", "kit", "vertex"}, func(c *config.Config) string { return c.Vector.Multimodal.Provider }),
	stringSetting("vector.multimodal.endpoint", "search", nil, func(c *config.Config) string { return c.Vector.Multimodal.Endpoint }),
	localOnlyStringSetting("vector.multimodal.api_key_env", "search", func(c *config.Config) string { return c.Vector.Multimodal.APIKeyEnv }),
	providerCredentialSetting("vector.multimodal.api_key", "search", providercredentials.VectorMultimodalID,
		func(c *config.Config) string { return c.Vector.Multimodal.Endpoint },
		func(c *config.Config) string { return c.Vector.Multimodal.APIKeyEnv }),
	localOnlyStringSetting("vector.multimodal.capabilities_file", "search", func(c *config.Config) string { return c.Vector.Multimodal.CapabilitiesFile }),
	stringSetting("vector.multimodal.model", "search", nil, func(c *config.Config) string { return c.Vector.Multimodal.Model }),
	intSetting("vector.multimodal.dimension", "search", func(c *config.Config) int { return c.Vector.Multimodal.Dimension }),
	intSetting("vector.multimodal.max_context_chars", "search", func(c *config.Config) int { return c.Vector.Multimodal.MaxContextChars }),
	// Configured (default-resolved) values, NOT the runtime-gated helpers:
	// those return false whenever the lane is disabled, which would show
	// default-enabled consent options as off and then silently activate
	// them when only the parent switch is turned on.
	boolSetting("vector.multimodal.include_images", "search", func(c *config.Config) bool { return c.Vector.Multimodal.ConfiguredImages() }),
	boolSetting("vector.multimodal.include_animated_gifs", "search", func(c *config.Config) bool { return c.Vector.Multimodal.ConfiguredAnimatedGIFs() }),
	boolSetting("vector.multimodal.include_video", "search", func(c *config.Config) bool { return c.Vector.Multimodal.ConfiguredVideo() }),
	boolSetting("vector.multimodal.allow_image_queries", "search", func(c *config.Config) bool { return c.Vector.Multimodal.ConfiguredImageQueries() }),
	stringArraySetting("vector.multimodal.scope.message_types", "search", func(c *config.Config) []string { return c.Vector.Multimodal.Scope.MessageTypes }),
	stringSetting("vector.multimodal.schedule.cron", "search", nil, func(c *config.Config) string { return c.Vector.Multimodal.Schedule.Cron }),
	boolSetting("vector.multimodal.schedule.run_after_sync", "search", func(c *config.Config) bool { return c.Vector.Multimodal.Schedule.RunAfterSync }),
	intSetting("vector.search.rrf_k", "search", func(c *config.Config) int { return c.Vector.Search.RRFK }),
	intSetting("vector.search.k_per_signal", "search", func(c *config.Config) int { return c.Vector.Search.KPerSignal }),
	numberSetting("vector.search.subject_boost", "search", func(c *config.Config) float64 { return c.Vector.Search.SubjectBoost }),
	intSetting("vector.search.max_page_size_hybrid", "search", func(c *config.Config) int { return c.Vector.Search.MaxPageSizeHybridClamp() }),
	stringSetting("vector.search.sqlite_accelerator", "search", []string{"auto", "exact"}, func(c *config.Config) string { return c.Vector.Search.SQLiteAccelerator }),
	intSetting("vector.search.ann_nprobe", "search", func(c *config.Config) int { return c.Vector.Search.ANNNProbe }),
	intSetting("vector.search.ann_oversample", "search", func(c *config.Config) int { return c.Vector.Search.ANNOversample }),
	intSetting("vector.search.ann_threads", "search", func(c *config.Config) int { return c.Vector.Search.ANNThreads }),
	configuredBoolSetting("vector.preprocess.strip_quotes", "search", func(c *config.Config) bool { return c.Vector.Preprocess.StripQuotesEnabled() }, func(c *config.Config) bool { return c.Vector.Preprocess.StripQuotes == nil }),
	configuredBoolSetting("vector.preprocess.strip_signatures", "search", func(c *config.Config) bool { return c.Vector.Preprocess.StripSignaturesEnabled() }, func(c *config.Config) bool { return c.Vector.Preprocess.StripSignatures == nil }),
	configuredBoolSetting("vector.preprocess.strip_html", "search", func(c *config.Config) bool { return c.Vector.Preprocess.StripHTMLEnabled() }, func(c *config.Config) bool { return c.Vector.Preprocess.StripHTML == nil }),
	configuredBoolSetting("vector.preprocess.strip_base64", "search", func(c *config.Config) bool { return c.Vector.Preprocess.StripBase64Enabled() }, func(c *config.Config) bool { return c.Vector.Preprocess.StripBase64 == nil }),
	configuredBoolSetting("vector.preprocess.strip_url_tracking", "search", func(c *config.Config) bool { return c.Vector.Preprocess.StripURLTrackingEnabled() }, func(c *config.Config) bool { return c.Vector.Preprocess.StripURLTracking == nil }),
	configuredBoolSetting("vector.preprocess.collapse_whitespace", "search", func(c *config.Config) bool { return c.Vector.Preprocess.CollapseWhitespaceEnabled() }, func(c *config.Config) bool { return c.Vector.Preprocess.CollapseWhitespace == nil }),
	boolSetting("beeper.enabled", settingsGroupSources, func(c *config.Config) bool { return c.Beeper.Enabled }),
	stringSetting("beeper.schedule", settingsGroupSources, nil, func(c *config.Config) string { return c.Beeper.Schedule }),
	stringArraySetting("beeper.accounts", settingsGroupSources, func(c *config.Config) []string { return c.Beeper.Accounts }),
	stringArraySetting("beeper.exclude_accounts", settingsGroupSources, func(c *config.Config) []string { return c.Beeper.ExcludeAccounts }),
	numberSetting("beeper.rate_limit_qps", settingsGroupSources, func(c *config.Config) float64 { return c.Beeper.RateLimitQPS }),
	boolSetting("inline.enabled", settingsGroupSources, func(c *config.Config) bool { return c.Inline.Enabled }),
	stringSetting("inline.schedule", settingsGroupSources, nil, func(c *config.Config) string { return c.Inline.Schedule }),
	boolSetting("github.enabled", settingsGroupSources, func(c *config.Config) bool { return c.GitHub.Enabled }),
	stringSetting("github.schedule", settingsGroupSources, nil, func(c *config.Config) string { return c.GitHub.Schedule }),
	boolSetting("parcel.enabled", settingsGroupSources, func(c *config.Config) bool { return c.Parcel.Enabled }),
	stringSetting("parcel.schedule", settingsGroupSources, nil, func(c *config.Config) string { return c.Parcel.Schedule }),
	boolSetting("telegram.enabled", settingsGroupSources, func(c *config.Config) bool { return c.Telegram.Enabled }),
	stringSetting("telegram.schedule", settingsGroupSources, nil, func(c *config.Config) string { return c.Telegram.Schedule }),
	stringArraySetting("telegram.chats", settingsGroupSources, func(c *config.Config) []string { return c.Telegram.Chats }),
	stringArraySetting("telegram.exclude_chats", settingsGroupSources, func(c *config.Config) []string { return c.Telegram.ExcludeChats }),
	boolSetting("telegram.channels", settingsGroupSources, func(c *config.Config) bool { return c.Telegram.Channels }),
	boolSetting("feeds.enabled", settingsGroupSources, func(c *config.Config) bool { return c.Feeds.Enabled }),
	stringSetting("feeds.schedule", settingsGroupSources, nil, func(c *config.Config) string { return c.Feeds.Schedule }),
	configuredBoolSetting("inline.media", settingsGroupAttachments, func(c *config.Config) bool { return c.Inline.Media == nil || *c.Inline.Media }, func(c *config.Config) bool { return c.Inline.Media == nil }),
	stringSetting("inline.media_scope", settingsGroupAttachments, []string{string(attachmentpolicy.ScopeAll), string(attachmentpolicy.ScopeDirect), string(attachmentpolicy.ScopeNone)}, func(c *config.Config) string { return effectiveMediaScope(c.Inline.MediaScope) }),
	intSetting("inline.media_max_participants", settingsGroupAttachments, func(c *config.Config) int { return c.Inline.MediaMaxParticipants }),
	intSetting("inline.max_media_mb", settingsGroupAttachments, func(c *config.Config) int { return c.Inline.MaxMediaMB }),
	boolSetting("slack.enabled", settingsGroupSources, func(c *config.Config) bool { return c.Slack.Enabled }),
	stringSetting("slack.schedule", settingsGroupSources, nil, func(c *config.Config) string { return c.Slack.Schedule }),
	stringArraySetting("slack.channels", settingsGroupSources, func(c *config.Config) []string { return c.Slack.Channels }),
	stringArraySetting("slack.exclude_channels", settingsGroupSources, func(c *config.Config) []string { return c.Slack.ExcludeChannels }),
	configuredBoolSetting("slack.dms", settingsGroupSources, func(c *config.Config) bool { return c.Slack.DMsEnabled() }, func(c *config.Config) bool { return c.Slack.DMs == nil }),
	configuredBoolSetting("slack.group_dms", settingsGroupSources, func(c *config.Config) bool { return c.Slack.GroupDMsEnabled() }, func(c *config.Config) bool { return c.Slack.GroupDMs == nil }),
	configuredBoolSetting("beeper.media", settingsGroupAttachments, func(c *config.Config) bool { return c.Beeper.MediaEnabled() }, func(c *config.Config) bool { return c.Beeper.Media == nil }),
	stringSetting("beeper.media_scope", settingsGroupAttachments, []string{"all", "direct", "none"}, func(c *config.Config) string { return effectiveMediaScope(c.Beeper.MediaScope) }),
	intSetting("beeper.media_max_participants", settingsGroupAttachments, func(c *config.Config) int { return c.Beeper.MediaMaxParticipants }),
	intSetting("beeper.max_media_mb", settingsGroupAttachments, func(c *config.Config) int { return c.Beeper.MaxMediaMB }),
	configuredBoolSetting("slack.media", settingsGroupAttachments, func(c *config.Config) bool { return c.Slack.MediaEnabled() }, func(c *config.Config) bool { return c.Slack.Media == nil }),
	stringSetting("slack.media_scope", settingsGroupAttachments, []string{"all", "direct", "none"}, func(c *config.Config) string { return effectiveMediaScope(c.Slack.MediaScope) }),
	intSetting("slack.media_max_participants", settingsGroupAttachments, func(c *config.Config) int { return c.Slack.MediaMaxParticipants }),
	intSetting("slack.max_media_mb", settingsGroupAttachments, func(c *config.Config) int { return c.Slack.MaxMediaMB }),
	configuredBoolSetting("discord.media", settingsGroupAttachments, func(c *config.Config) bool { return c.Discord.Media == nil || *c.Discord.Media }, func(c *config.Config) bool { return c.Discord.Media == nil }),
	stringSetting("discord.media_scope", settingsGroupAttachments, []string{"all", "direct", "none"}, func(c *config.Config) string { return effectiveMediaScope(c.Discord.MediaScope) }),
	intSetting("discord.media_max_participants", settingsGroupAttachments, func(c *config.Config) int { return c.Discord.MediaMaxParticipants }),
	intSetting("discord.max_media_mb", settingsGroupAttachments, func(c *config.Config) int { return c.Discord.MaxMediaMB }),
	configuredBoolSetting("teams.media", settingsGroupAttachments, func(c *config.Config) bool { return c.Teams.Media == nil || *c.Teams.Media }, func(c *config.Config) bool { return c.Teams.Media == nil }),
	stringSetting("teams.media_scope", settingsGroupAttachments, []string{"all", "direct", "none"}, func(c *config.Config) string { return effectiveMediaScope(c.Teams.MediaScope) }),
	intSetting("teams.media_max_participants", settingsGroupAttachments, func(c *config.Config) int { return c.Teams.MediaMaxParticipants }),
	intSetting("teams.max_media_mb", settingsGroupAttachments, func(c *config.Config) int { return c.Teams.MaxMediaMB }),
	intSetting("imessage.media_max_participants", settingsGroupAttachments, func(c *config.Config) int { return c.IMessage.MediaMaxParticipants }),
	intSetting("imessage.max_media_mb", settingsGroupAttachments, func(c *config.Config) int { return c.IMessage.MaxMediaMB }),
	configuredBoolSetting("telegram.media", settingsGroupAttachments, func(c *config.Config) bool { return c.Telegram.MediaEnabled() }, func(c *config.Config) bool { return c.Telegram.Media == nil }),
	intSetting("telegram.max_media_mb", settingsGroupAttachments, func(c *config.Config) int { return c.Telegram.MaxMediaMB }),
	stringSetting("activity.timezone", "archive", nil, func(c *config.Config) string { return c.Activity.Timezone }),
	intSetting("activity.max_direct_counterparts", "archive", func(c *config.Config) int { return c.Activity.MaxDirectCounterparts }),
	intSetting("activity.batch_size", "archive", func(c *config.Config) int { return c.Activity.BatchSize }),
	stringSetting("activity.schedule", "archive", nil, func(c *config.Config) string { return c.Activity.Schedule }),
	intSetting("backup.zstd_level", "archive", func(c *config.Config) int { return c.Backup.ZstdLevel }),
	boolSetting("people.enrichment.enabled", settingsGroupEnrichment, func(c *config.Config) bool { return c.People.Enrichment.Enabled }),
	stringSetting("people.enrichment.schedule", settingsGroupEnrichment, nil, func(c *config.Config) string { return c.People.Enrichment.Schedule }),
	intSetting("people.enrichment.batch_size", settingsGroupEnrichment, func(c *config.Config) int { return c.People.Enrichment.BatchSize }),
	stringSetting("people.enrichment.lease_duration", settingsGroupEnrichment, nil, func(c *config.Config) string { return c.People.Enrichment.LeaseDuration.String() }),
	readOnlyStringSetting("carddav.provider", settingsGroupSources, func(c *config.Config) string { return c.CardDAV.Provider }),
	readOnlyStringSetting("carddav.oauth_app", settingsGroupSources, func(c *config.Config) string { return c.CardDAV.OAuthApp }),
	readOnlyStringSetting("carddav.base_url", settingsGroupSources, func(c *config.Config) string { return c.CardDAV.BaseURL }),
	readOnlyStringSetting("carddav.username", settingsGroupSources, func(c *config.Config) string { return c.CardDAV.Username }),
	readOnlyStringSetting("carddav.schedule", settingsGroupSources, func(c *config.Config) string { return c.CardDAV.Schedule }),
	readOnlyBoolSetting("carddav.enabled", settingsGroupSources, func(c *config.Config) bool { return c.CardDAV.Enabled }),
	readOnlyCardDAVSecretSetting(),
	boolSetting("integrations.tasks.enabled", "integrations", func(c *config.Config) bool { return c.Integrations.Tasks.Enabled }),
	stringSetting("integrations.tasks.endpoint", "integrations", nil, func(c *config.Config) string { return c.Integrations.Tasks.Endpoint }),
	secretSetting("integrations.tasks.api_key", "integrations", func(_ *Server, c *config.Config) string { return c.Integrations.Tasks.APIKey }),
	stringSetting("integrations.tasks.default_project", "integrations", nil, func(c *config.Config) string { return c.Integrations.Tasks.DefaultProject }),
	liveBoolSetting("deletion.remote_enabled", settingsGroupDeletion, func(c *config.Config) bool { return c.Deletion.RemoteEnabled }),
	boolSetting("integrations.kata.enabled", "integrations", func(c *config.Config) bool { return c.Integrations.Kata.Enabled }),
	boolSetting("integrations.kata.trust_private_network", "integrations", func(c *config.Config) bool { return c.Integrations.Kata.TrustPrivateNetwork }),
	stringSetting("integrations.kata.endpoint", "integrations", nil, func(c *config.Config) string { return c.Integrations.Kata.Endpoint }),
	secretSetting("integrations.kata.api_key", "integrations", func(_ *Server, c *config.Config) string { return c.Integrations.Kata.APIKey }),
	stringSetting("integrations.kata.default_project", "integrations", nil, func(c *config.Config) string { return c.Integrations.Kata.DefaultProject }),
}

func registerSettingsRoutes(api huma.API) {
	get := rawAPIV1Operation("getSettings", http.MethodGet, "/settings", "Get browser-managed settings")
	get.Responses = jsonResponsesFor[SettingsResponse](api)
	addSettingsETagHeader(get.Responses[httpStatusKey(http.StatusOK)])
	addSettingsCredentialETagHeader(get.Responses[httpStatusKey(http.StatusOK)])
	registerRawHumaRoute(api, get, withServer((*Server).handleGetSettings))

	patch := rawAPIV1Operation("patchSettings", http.MethodPatch, "/settings", "Update browser-managed settings")
	patch.Parameters = append(patch.Parameters, &huma.Param{
		Name:        ifMatchHeaderName,
		In:          headerParamLocation,
		Description: "Strong ETag returned by the latest settings read",
		Required:    true,
		Schema:      &huma.Schema{Type: huma.TypeString},
	})
	patch.RequestBody = jsonRequestBodyFor[SettingsPatchRequest](api)
	patch.Responses = jsonResponsesFor[SettingsResponse](api)
	for _, status := range []int{
		http.StatusBadRequest,
		http.StatusConflict,
		http.StatusPreconditionFailed,
		http.StatusPreconditionRequired,
		http.StatusUnprocessableEntity,
	} {
		patch.Responses[httpStatusKey(status)] = errorResponseFor(api)
	}
	addSettingsETagHeader(patch.Responses[httpStatusKey(http.StatusOK)])
	addSettingsCredentialETagHeader(patch.Responses[httpStatusKey(http.StatusOK)])
	registerRawHumaRoute(api, patch, withServer((*Server).handlePatchSettings))
	registerProviderCredentialSettingsRoutes(api)
	registerPersonEnrichmentSettingsRoute(api)
	registerPeopleInferenceSettingsRoute(api)
}

func addSettingsETagHeader(response *huma.Response) {
	response.Headers = map[string]*huma.Param{
		etagHeaderName: {
			Description: "Strong content hash for optimistic concurrency",
			Schema:      &huma.Schema{Type: huma.TypeString},
		},
	}
}

func addSettingsCredentialETagHeader(response *huma.Response) {
	if response.Headers == nil {
		response.Headers = map[string]*huma.Param{}
	}
	response.Headers[settingsCredentialETagSchema] = &huma.Param{
		Description: "Strong content hash for the independent provider credential store",
		Schema:      &huma.Schema{Type: huma.TypeString},
	}
}

func stringSetting(key, group string, options []string, read func(*config.Config) string) settingDefinition {
	return settingDefinition{key: key, group: group, kind: "string", options: options, restartRequired: true, read: func(c *config.Config) any { return read(c) }}
}

func liveStringSetting(key, group string, options []string, read func(*config.Config) string) settingDefinition {
	definition := stringSetting(key, group, options, read)
	definition.restartRequired = false
	return definition
}

func localOnlyStringSetting(key, group string, read func(*config.Config) string) settingDefinition {
	definition := stringSetting(key, group, nil, read)
	definition.localOnly = true
	return definition
}

func readOnlyStringSetting(key, group string, read func(*config.Config) string) settingDefinition {
	return localOnlyStringSetting(key, group, read)
}

func readOnlyStringSettingWithOptions(key, group string, options []string, read func(*config.Config) string) settingDefinition {
	definition := stringSetting(key, group, options, read)
	definition.localOnly = true
	return definition
}

func readOnlyBoolSetting(key, group string, read func(*config.Config) bool) settingDefinition {
	definition := boolSetting(key, group, read)
	definition.localOnly = true
	return definition
}

func readOnlyIntSetting(key, group string, read func(*config.Config) int) settingDefinition {
	definition := intSetting(key, group, read)
	definition.localOnly = true
	return definition
}

func readOnlyStringArraySetting(key, group string, read func(*config.Config) []string) settingDefinition {
	definition := stringArraySetting(key, group, read)
	definition.localOnly = true
	return definition
}

func readOnlySecretSetting(key, group string, value func(*Server, *config.Config) string) settingDefinition {
	definition := secretSetting(key, group, value)
	definition.localOnly = true
	return definition
}

func readOnlyCardDAVSecretSetting() settingDefinition {
	return settingDefinition{
		key: "carddav.password", group: settingsGroupSources, kind: "secret", localOnly: true,
		serverSecret: func(ctx context.Context, s *Server, c *config.Config) bool {
			return s != nil && s.cardDAV != nil &&
				s.cardDAV.passwordConfigured(ctx, c.CardDAV.BaseURL, c.CardDAV.Username)
		},
	}
}

func intSetting(key, group string, read func(*config.Config) int) settingDefinition {
	return settingDefinition{key: key, group: group, kind: "integer", restartRequired: true, read: func(c *config.Config) any { return read(c) }}
}

func int64Setting(key, group string, read func(*config.Config) int64) settingDefinition {
	return intSetting(key, group, func(c *config.Config) int { return int(read(c)) })
}

func numberSetting(key, group string, read func(*config.Config) float64) settingDefinition {
	return settingDefinition{key: key, group: group, kind: "number", restartRequired: true, read: func(c *config.Config) any { return read(c) }}
}

func boolSetting(key, group string, read func(*config.Config) bool) settingDefinition {
	return settingDefinition{key: key, group: group, kind: "boolean", restartRequired: true, read: func(c *config.Config) any { return read(c) }}
}

// liveBoolSetting is a boolean the daemon never reads at startup, such as
// consent the CLI reads from config.toml on each command.
func liveBoolSetting(key, group string, read func(*config.Config) bool) settingDefinition {
	definition := boolSetting(key, group, read)
	definition.restartRequired = false
	return definition
}

func configuredBoolSetting(
	key, group string,
	read func(*config.Config) bool,
	inherited func(*config.Config) bool,
) settingDefinition {
	definition := boolSetting(key, group, read)
	definition.inherited = inherited
	return definition
}

func stringArraySetting(key, group string, read func(*config.Config) []string) settingDefinition {
	return settingDefinition{key: key, group: group, kind: "string_array", restartRequired: true, read: func(c *config.Config) any { return read(c) }}
}

func secretSetting(key, group string, value func(*Server, *config.Config) string) settingDefinition {
	return settingDefinition{key: key, group: group, kind: "secret", restartRequired: true, secret: value}
}

func providerCredentialSetting(
	key, group, credentialID string,
	endpoint, environment func(*config.Config) string,
) settingDefinition {
	return settingDefinition{
		key: key, group: group, kind: "secret", restartRequired: true,
		credentialID: credentialID, credentialEndpoint: endpoint, credentialEnvironment: environment,
	}
}

func effectiveMediaScope(value string) string {
	if strings.TrimSpace(value) == "" {
		return "all"
	}
	return value
}

func settingsDefinitionByKey() map[string]settingDefinition {
	result := make(map[string]settingDefinition, len(settingsCatalog))
	for _, definition := range settingsCatalog {
		result[definition.key] = definition
	}
	return result
}

func (s *Server) handleGetSettings(w http.ResponseWriter, r *http.Request) {
	snapshot, cfg, err := s.readPersistedSettings()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "settings_read_failed", "Could not read settings")
		return
	}
	if err := validateSafePublicSettingsEndpoints(cfg); err != nil {
		writeError(w, http.StatusInternalServerError, "settings_read_failed", "Could not read settings")
		return
	}
	credentials, err := providercredentials.Read(cfg.TokensDir())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "settings_read_failed", "Could not read settings")
		return
	}
	response, err := s.buildSettingsResponse(r.Context(), cfg, credentials, s.settingsPendingRestart.Load())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "settings_read_failed", "Could not read settings")
		return
	}
	w.Header().Set(etagHeaderName, snapshot.ETag)
	w.Header().Set(settingsCredentialETagHeader, credentials.ETag)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, response)
}

func (s *Server) handlePatchSettings(w http.ResponseWriter, r *http.Request) {
	ifMatches := r.Header.Values(ifMatchHeaderName)
	if len(ifMatches) != 1 || strings.TrimSpace(ifMatches[0]) == "" {
		writeError(w, http.StatusPreconditionRequired, "if_match_required", "If-Match is required")
		return
	}
	var request SettingsPatchRequest
	decoder := jsontext.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<20), json.RejectUnknownMembers(true))

	if err := json.UnmarshalDecode(decoder, &request); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "Invalid settings request")
		return
	}
	if err := json.UnmarshalDecode(decoder, &struct{}{}); !errors.Is(err, io.EOF) {
		writeError(w, http.StatusBadRequest, "bad_request", "Invalid settings request")
		return
	}
	if len(request.Updates) == 0 {
		writeError(w, http.StatusBadRequest, "bad_request", "At least one settings update is required")
		return
	}
	_, current, err := s.readPersistedSettings()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "settings_read_failed", "Could not read settings")
		return
	}
	if s.sharedTextProvider(r.Context(), current) {
		for _, update := range request.Updates {
			if sharedTextProviderSetting(update.Key) {
				writeError(w, http.StatusPreconditionFailed, "settings_conflict", "Search provider changed; reload settings and retry")
				return
			}
		}
	}
	credentials, err := providercredentials.Read(current.TokensDir())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "settings_read_failed", "Could not read settings")
		return
	}
	edits, restartRequired, err := settingsEdits(current, request.Updates)
	if err != nil {
		if fieldErr, ok := errors.AsType[*vector.FieldError](err); ok {
			writeError(w, http.StatusUnprocessableEntity, "validation_failed", metadataForSetting(fieldErr.Key).label+" is required.")
			return
		}
		if errors.Is(err, errInvalidSettingUpdate) {
			writeError(w, http.StatusUnprocessableEntity, "validation_failed", "One or more settings are invalid")
			return
		}
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if message := connectionProblem(r.Context(), current.Integrations, edits); message != "" {
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", message)
		return
	}
	suppressionEdits, updatedCredentials, generatedSuppression, err :=
		prepareFirstEnrichmentEnable(current, request.Updates, credentials)
	if err != nil {
		writeFirstEnrichmentEnableError(w, err)
		return
	}
	credentials = updatedCredentials
	edits = append(edits, suppressionEdits...)

	snapshot, err := s.commitSettingsEdits(ifMatches[0], edits, generatedSuppression, current.TokensDir())
	if err != nil {
		if errors.Is(err, config.ErrConfigChanged) && restartRequired {
			s.settingsPendingRestart.Store(true)
		}
		s.writeSettingsConfigError(w, err)
		return
	}
	// A nil editor error means the candidate is already the committed config.
	// Record that fact before decoding the response snapshot so a subsequent
	// load failure cannot make the daemon report a false non-pending state.
	if restartRequired {
		s.settingsPendingRestart.Store(true)
	}
	loaded, err := s.cfg.ReloadConfigFile(snapshot)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "settings_read_failed", "Could not read settings")
		return
	}
	credentials, err = deleteStoredCredentials(current.TokensDir(), credentials,
		staleStoredCredentialIDs(loaded, credentials))
	if err != nil {
		writeProviderCredentialError(w, err)
		return
	}
	response, err := s.buildSettingsResponse(r.Context(), loaded, credentials, s.settingsPendingRestart.Load())
	if err != nil {
		writeError(w, http.StatusInternalServerError, "settings_read_failed", "Could not read settings")
		return
	}
	w.Header().Set(etagHeaderName, snapshot.ETag)
	w.Header().Set(settingsCredentialETagHeader, credentials.ETag)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusOK, response)
}

// connectionProblem says why an enabled task or Kata connection these edits
// change can't work after a restart, or "" when nothing is known to stop it.
func connectionProblem(ctx context.Context, current config.IntegrationsConfig, edits []config.Edit) string {
	tasks, kata := current.Tasks, current.Kata
	tasksEdited, kataEdited := false, false
	for _, edit := range edits {
		tasksEdited = tasksEdited || strings.HasPrefix(edit.Key, "integrations.tasks.")
		kataEdited = kataEdited || strings.HasPrefix(edit.Key, "integrations.kata.")
		switch value := edit.Value.(type) {
		case bool:
			switch edit.Key {
			case "integrations.tasks.enabled":
				tasks.Enabled = value
			case "integrations.kata.enabled":
				kata.Enabled = value
			case "integrations.kata.trust_private_network":
				kata.TrustPrivateNetwork = value
			}
		case string:
			switch edit.Key {
			case "integrations.tasks.endpoint":
				tasks.Endpoint = value
			case "integrations.tasks.api_key":
				tasks.APIKey = value
			case "integrations.kata.endpoint":
				kata.Endpoint = value
			case "integrations.kata.api_key":
				kata.APIKey = value
			}
		}
	}
	needsKey := func(options taskclient.ClientOptions) bool {
		_, err := taskclient.New(options)
		return errors.Is(err, taskclient.ErrAuthenticationRequired)
	}
	if tasksEdited && tasks.Enabled && needsKey(taskclient.ClientOptions{Endpoint: tasks.Endpoint, APIKey: tasks.APIKey}) {
		return taskclient.KeyRequiredMessage
	}
	if !kataEdited || !kata.Enabled {
		return ""
	}
	if strings.TrimSpace(kata.Endpoint) == "" {
		if _, err := taskclient.DiscoverLocalKata(ctx); err != nil {
			return taskclient.NoLocalKataMessage
		}
		return ""
	}
	if needsKey(taskclient.ClientOptions{Endpoint: kata.Endpoint, APIKey: kata.APIKey, TrustPrivateNetwork: kata.TrustPrivateNetwork}) {
		return taskclient.KeyRequiredMessage
	}
	return ""
}

func writeFirstEnrichmentEnableError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errSuppressionUnavailable):
		writeError(w, http.StatusUnprocessableEntity, "suppression_key_unavailable",
			"Person enrichment requires a valid host suppression key")
	case errors.Is(err, providercredentials.ErrConflict):
		writeError(w, http.StatusPreconditionFailed, "credential_conflict",
			"Provider credentials changed; reload settings and retry")
	default:
		writeError(w, http.StatusInternalServerError, "credential_store_unavailable",
			"Provider credential store is unavailable")
	}
}

// commitSettingsEdits writes the candidate config file. When this PATCH
// generated a suppression key for the first enrichment enable and the write
// provably did not reach the committed file, the generated key is removed
// again so the credential store does not keep a secret config never adopted.
func (s *Server) commitSettingsEdits(
	ifMatch string, edits []config.Edit, generatedSuppression, tokensDir string,
) (config.ConfigFile, error) {
	editor := s.settingsConfigEditor
	if editor == nil {
		editor = config.EditConfigFile
	}
	snapshot, err := editor(s.cfg.ConfigFilePath(), ifMatch, edits)
	if err == nil {
		return snapshot, nil
	}
	if generatedSuppression != "" && !errors.Is(err, config.ErrConfigChanged) {
		if _, rollbackErr := providercredentials.DeleteSuppressionIfValue(
			tokensDir, generatedSuppression,
		); rollbackErr != nil {
			return config.ConfigFile{}, fmt.Errorf("%w: %w", errSuppressionRollbackFailed, rollbackErr)
		}
	}
	return config.ConfigFile{}, err
}

func (s *Server) writeSettingsConfigError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, errSuppressionRollbackFailed):
		writeError(w, http.StatusInternalServerError, "credential_store_unavailable",
			"Provider credential store is unavailable")
	case errors.Is(err, config.ErrConfigChanged):
		writeError(w, http.StatusInternalServerError, "settings_write_failed",
			"Settings changed, but the write did not complete cleanly")
	case errors.Is(err, config.ErrConfigConflict):
		writeError(w, http.StatusPreconditionFailed, "settings_conflict", "The config file changed; reload settings and retry")
	case errors.Is(err, config.ErrAmbiguousConfigTarget), errors.Is(err, config.ErrUnsafeConfigTarget):
		writeError(w, http.StatusConflict, "settings_edit_rejected", "Settings could not be edited safely")
	case errors.Is(err, config.ErrInvalidConfigCandidate):
		var fieldErr *vector.FieldError
		if errors.As(err, &fieldErr) && errors.Is(fieldErr, vector.ErrRequired) {
			if _, ok := settingsDefinitionByKey()[fieldErr.Key]; ok {
				writeError(w, http.StatusUnprocessableEntity, "validation_failed", metadataForSetting(fieldErr.Key).label+" is required.")
				return
			}
		}
		writeError(w, http.StatusUnprocessableEntity, "validation_failed", "One or more settings are invalid")
	default:
		writeError(w, http.StatusInternalServerError, "settings_write_failed", "Could not write settings")
	}
}

func (s *Server) readPersistedSettings() (config.ConfigFile, *config.Config, error) {
	snapshot, err := config.ReadConfigFile(s.cfg.ConfigFilePath())
	if err != nil {
		return config.ConfigFile{}, nil, err
	}
	loaded, err := s.cfg.ReloadConfigFile(snapshot)
	if err != nil {
		return config.ConfigFile{}, nil, err
	}
	return snapshot, loaded, nil
}

// sharedTextProvider reports whether the runtime follows a shared embedding
// server, named or built in, that the saved settings don't configure.
func (s *Server) sharedTextProvider(ctx context.Context, saved *config.Config) bool {
	s.importMu.Lock()
	controller := s.localEmbeddings
	s.importMu.Unlock()
	if controller == nil {
		return false
	}
	status, err := controller.Inspect(ctx)
	if err != nil {
		return false
	}
	return status.Provider == "server" || (status.Provider == "builtin" && !saved.Vector.TextProviderConfigured())
}

// sharedTextProviderSettings are the settings the shared server supplies.
// Tuning settings such as timeout and batch size stay editable.
var sharedTextProviderSettings = map[string]struct{}{
	"vector.enabled":                    {},
	"vector.embeddings.api_format":      {},
	"vector.embeddings.endpoint":        {},
	"vector.embeddings.api_key_env":     {},
	"vector.embeddings.api_key":         {},
	"vector.embeddings.model":           {},
	"vector.embeddings.document_prefix": {},
	"vector.embeddings.query_prefix":    {},
	"vector.embeddings.dimension":       {},
	"vector.embeddings.max_input_chars": {},
}

func sharedTextProviderSetting(key string) bool {
	_, ok := sharedTextProviderSettings[key]
	return ok
}

func (s *Server) buildSettingsResponse(
	ctx context.Context,
	cfg *config.Config,
	credentials providercredentials.Snapshot,
	pendingRestart bool,
) (SettingsResponse, error) {
	_, _, runtimeConfig := s.vectorComponents()
	shared := s.sharedTextProvider(ctx, cfg)
	settings := make([]Setting, 0, len(settingsCatalog))
	for _, definition := range settingsCatalog {
		metadata := metadataForSetting(definition.key)
		setting := Setting{
			Key:             definition.key,
			Group:           definition.group,
			Label:           metadata.label,
			Description:     metadata.description,
			Kind:            definition.kind,
			Options:         definition.options,
			RestartRequired: definition.restartRequired,
			ReadOnly:        definition.localOnly,
			CredentialID:    definition.credentialID,
			Validation:      validationForSetting(definition.key),
			Section:         metadata.section,
		}
		if definition.inherited != nil {
			setting.Inherited = definition.inherited(cfg)
		}
		if definition.key == "vector.embeddings.endpoint" && cfg.Vector.Embeddings.LocalOnly {
			setting.Description = "Shared local embedding server selected. Enter a URL to switch providers."
		}
		if definition.credentialID == providercredentials.VectorEmbeddingsID && cfg.Vector.Embeddings.LocalOnly {
			setting.ReadOnly = true
			setting.Description = "Local embeddings don't use provider credentials."
			setting.Secret = &SecretSettingState{Configured: false, Source: string(providercredentials.SourceNone)}
		} else if definition.credentialID != "" {
			value, state, err := credentials.Resolve(definition.credentialID,
				definition.credentialEndpoint(cfg), definition.credentialEnvironment(cfg), osLookupEnv)
			if errors.Is(err, providercredentials.ErrOriginMismatch) {
				state = providercredentials.State{Configured: false, Source: providercredentials.SourceNone}
			} else if err != nil {
				return SettingsResponse{}, err
			}
			secret := secretStateOf(value, state)
			setting.Secret = &secret
		} else if definition.serverSecret != nil {
			setting.Secret = &SecretSettingState{Configured: definition.serverSecret(ctx, s, cfg)}
		} else if definition.secret != nil {
			value := definition.secret(s, cfg)
			setting.Secret = &SecretSettingState{Configured: value != "", Hint: secretHint(value)}
		} else {
			setting.Value = settingValue(definition.kind, definition.read(cfg))
		}
		if shared && sharedTextProviderSetting(definition.key) {
			setting.Inherited = true
			if setting.Secret == nil {
				setting.Value = settingValue(definition.kind, definition.read(&config.Config{Vector: runtimeConfig}))
			}
		}
		settings = append(settings, setting)
	}
	providers, err := personEnrichmentProviderSettings(cfg, credentials)
	if err != nil {
		return SettingsResponse{}, err
	}
	if len(providers) > 0 {
		if reader, ok := s.store.(interface {
			PersonEnrichmentProviderStatesContext(ctx context.Context, cfg personenrichment.Config) ([]store.PersonEnrichmentProviderState, error)
		}); ok {
			states, err := reader.PersonEnrichmentProviderStatesContext(ctx, cfg.People.Enrichment)
			if err != nil {
				return SettingsResponse{}, err
			}
			for _, state := range states {
				for i := range providers {
					if providers[i].Name == state.Name && providers[i].Notice == "" {
						providers[i].Notice = state.Notice
					}
				}
			}
		}
	}
	return SettingsResponse{
		Groups: append([]SettingGroup(nil), settingsGroups...), Settings: settings,
		PersonEnrichmentProviders: providers, CredentialETag: credentials.ETag,
		PendingRestart: pendingRestart, InstanceID: s.instanceID,
	}, nil
}

// credentialBinding ties an endpoint setting to the credential that gets sent
// to it. When the endpoint's origin changes, the stored credential must not
// silently follow: it is cleared unless the same PATCH explicitly provides a
// replacement, so a retained secret can never be replayed to a new
// destination after restart.
type credentialBinding struct {
	endpointKey     string
	credentialKey   string
	currentEndpoint func(*config.Config) string
	credentialSet   func(*config.Config) bool
}

var credentialBindings = []credentialBinding{
	{
		endpointKey:     "integrations.tasks.endpoint",
		credentialKey:   "integrations.tasks.api_key",
		currentEndpoint: func(c *config.Config) string { return c.Integrations.Tasks.Endpoint },
		credentialSet:   func(c *config.Config) bool { return c.Integrations.Tasks.APIKey != "" },
	},
	{
		endpointKey:     "integrations.kata.endpoint",
		credentialKey:   "integrations.kata.api_key",
		currentEndpoint: func(c *config.Config) string { return c.Integrations.Kata.Endpoint },
		credentialSet:   func(c *config.Config) bool { return c.Integrations.Kata.APIKey != "" },
	},
}

// storedCredentialBinding ties an endpoint setting to the write-only provider
// credential bound to its origin in the credential store. When a PATCH moves
// the endpoint to a different origin, the stored credential is deleted in the
// same request so it can never be replayed to the new destination.
type storedCredentialBinding struct {
	credentialID    string
	currentEndpoint func(*config.Config) string
}

var storedCredentialBindings = []storedCredentialBinding{
	{
		credentialID:    providercredentials.VectorEmbeddingsID,
		currentEndpoint: func(c *config.Config) string { return c.Vector.Embeddings.Endpoint },
	},
	{
		credentialID:    providercredentials.VectorMultimodalID,
		currentEndpoint: func(c *config.Config) string { return c.Vector.Multimodal.Endpoint },
	},
}

// staleStoredCredentialIDs lists the stored provider credentials that are
// bound to an origin other than the committed endpoint. Deciding from the
// committed state rather than from this request's edits makes severing
// idempotent: a credential left behind by an interrupted earlier cleanup, or
// by a host edit of config.toml, is removed by the next settings write.
func staleStoredCredentialIDs(committed *config.Config, credentials providercredentials.Snapshot) []string {
	var ids []string
	for _, binding := range storedCredentialBindings {
		if storedCredentialOriginMismatch(credentials, binding.credentialID, binding.currentEndpoint(committed)) {
			ids = append(ids, binding.credentialID)
		}
	}
	// Removal or a readable address elsewhere severs a key; invalid settings do not.
	providers := committed.People.Enrichment.Providers
	for _, id := range credentials.StoredPersonEnrichmentIDs() {
		if !slices.ContainsFunc(providers, func(p personenrichment.ProviderConfig) bool {
			return providercredentials.PersonEnrichmentID(p.Name) == id &&
				(safePublicProviderEndpoint(p.Endpoint) == "" || !storedCredentialOriginMismatch(credentials, id, p.Endpoint))
		}) {
			ids = append(ids, id)
		}
	}
	return ids
}

// storedCredentialOriginMismatch reports whether a stored credential exists
// for id but is bound to an origin other than endpoint's.
func storedCredentialOriginMismatch(credentials providercredentials.Snapshot, id, endpoint string) bool {
	if !credentials.Stored(id) {
		return false
	}
	_, _, err := credentials.Resolve(id, endpoint, "", nil)
	return errors.Is(err, providercredentials.ErrOriginMismatch)
}

// deleteStoredCredentials removes each stored credential from the store,
// threading the store ETag through successive writes.
func deleteStoredCredentials(
	tokensDir string, credentials providercredentials.Snapshot, ids []string,
) (providercredentials.Snapshot, error) {
	for _, id := range ids {
		if !credentials.Stored(id) {
			continue
		}
		next, err := providercredentials.Delete(tokensDir, credentials.ETag, id)
		if err != nil {
			return credentials, err
		}
		credentials = next
	}
	return credentials, nil
}

// endpointOrigin reduces an endpoint to the destination that would receive
// credentials: scheme plus host for URLs with a host, the socket or opaque
// path otherwise, and the trimmed raw value when it is not a URL. Values that
// cannot be proven to name the same destination compare as different, which
// errs toward clearing the credential.
func endpointOrigin(endpoint string) string {
	trimmed := strings.TrimSpace(endpoint)
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Scheme == "" {
		return trimmed
	}
	scheme := strings.ToLower(parsed.Scheme)
	if parsed.Host != "" {
		address := parsed.Host
		// The default port names the same destination as no port.
		if port := parsed.Port(); scheme == "https" && port == "443" || scheme == "http" && port == "80" {
			address = strings.TrimSuffix(address, ":"+port)
		}
		// IPv6 interface zones are case-sensitive destination identities.
		host, zone, zoned := strings.Cut(address, "%")
		origin := scheme + "://" + strings.ToLower(host)
		if zoned {
			origin += "%" + zone
		}
		return origin
	}
	return scheme + "://" + parsed.Opaque + parsed.Path
}

// environmentKeyBinding ties an endpoint setting to the environment variable
// whose key gets sent to it. The variable was chosen on the host for the old
// destination, and only the host can choose one for the new destination.
type environmentKeyBinding struct {
	endpointKey     string
	variableKey     string
	currentEndpoint func(*config.Config) string
	currentVariable func(*config.Config) string
}

var environmentKeyBindings = []environmentKeyBinding{
	{
		endpointKey:     "vector.embeddings.endpoint",
		variableKey:     "vector.embeddings.api_key_env",
		currentEndpoint: func(c *config.Config) string { return c.Vector.Embeddings.Endpoint },
		currentVariable: func(c *config.Config) string { return c.Vector.Embeddings.APIKeyEnv },
	},
	{
		endpointKey:     "vector.multimodal.endpoint",
		variableKey:     "vector.multimodal.api_key_env",
		currentEndpoint: func(c *config.Config) string { return c.Vector.Multimodal.Endpoint },
		currentVariable: func(c *config.Config) string { return c.Vector.Multimodal.APIKeyEnv },
	},
}

// credentialSeveranceEdits returns the extra edits that clear credentials
// whose endpoint origin is being changed by this PATCH without an explicit
// credential update alongside it.
func credentialSeveranceEdits(current *config.Config, edits []config.Edit) []config.Edit {
	byKey := make(map[string]any, len(edits))
	for _, edit := range edits {
		byKey[edit.Key] = edit.Value
	}
	var severance []config.Edit
	for _, binding := range credentialBindings {
		endpointValue, endpointEdited := byKey[binding.endpointKey]
		if !endpointEdited {
			continue
		}
		endpoint, ok := endpointValue.(string)
		if !ok || endpointOrigin(endpoint) == endpointOrigin(binding.currentEndpoint(current)) {
			continue
		}
		if _, credentialEdited := byKey[binding.credentialKey]; credentialEdited {
			continue
		}
		if !binding.credentialSet(current) {
			continue
		}
		severance = append(severance, config.Edit{Key: binding.credentialKey, Value: ""})
	}
	for _, binding := range environmentKeyBindings {
		endpoint, edited := byKey[binding.endpointKey].(string)
		if edited && binding.currentVariable(current) != "" &&
			endpointOrigin(endpoint) != endpointOrigin(binding.currentEndpoint(current)) {
			severance = append(severance, config.Edit{Key: binding.variableKey, Value: ""})
		}
	}
	return severance
}

func settingsEdits(current *config.Config, updates []SettingUpdate) ([]config.Edit, bool, error) {
	definitions := settingsDefinitionByKey()
	seen := make(map[string]struct{}, len(updates))
	edits := make([]config.Edit, 0, len(updates))
	restartRequired := false
	for _, update := range updates {
		definition, ok := definitions[update.Key]
		if !ok {
			return nil, false, fmt.Errorf("setting %q is not browser-managed", update.Key)
		}
		if definition.localOnly {
			return nil, false, fmt.Errorf("setting %q is host-managed and cannot be changed through remote Settings", update.Key)
		}
		if definition.credentialID != "" {
			return nil, false, fmt.Errorf("setting %q must use the provider credential endpoint", update.Key)
		}
		if _, duplicate := seen[update.Key]; duplicate {
			return nil, false, fmt.Errorf("setting %q is updated more than once", update.Key)
		}
		seen[update.Key] = struct{}{}
		var value any
		if definition.secret != nil {
			if update.Secret == nil || update.Value != nil {
				return nil, false, fmt.Errorf("setting %q must use a secret action", update.Key)
			}
			switch update.Secret.Action {
			case "set":
				if update.Secret.Value == "" {
					return nil, false, fmt.Errorf("setting %q cannot be set to an empty secret", update.Key)
				}
				value = update.Secret.Value
			case "clear":
				if update.Secret.Value != "" {
					return nil, false, fmt.Errorf("setting %q clear action cannot include a value", update.Key)
				}
				value = ""
			default:
				return nil, false, fmt.Errorf("setting %q has an invalid secret action", update.Key)
			}
		} else {
			if update.Secret != nil || update.Value == nil {
				return nil, false, fmt.Errorf("setting %q requires a value", update.Key)
			}
			converted, err := convertSettingValue(definition.kind, update.Value)
			if err != nil {
				return nil, false, fmt.Errorf("setting %q: %w", update.Key, err)
			}
			value = normalizeSettingValue(update.Key, converted)
		}
		if err := validateSettingUpdate(update.Key, value, definition.options); err != nil {
			if text, ok := value.(string); ok && text == "" {
				return nil, false, &vector.FieldError{Key: update.Key, Err: vector.ErrRequired}
			}
			return nil, false, fmt.Errorf("%w: %s", errInvalidSettingUpdate, update.Key)
		}
		edits = append(edits, config.Edit{Key: update.Key, Value: value})
		if update.Key == "vector.embeddings.endpoint" {
			edits = append(edits, config.Edit{Key: "vector.embeddings.local_only", Value: false})
		}
		restartRequired = restartRequired || definition.restartRequired
	}
	edits = append(edits, credentialSeveranceEdits(current, edits)...)
	return edits, restartRequired, nil
}

func validateSettingUpdate(key string, value any, options []string) error {
	if len(options) > 0 {
		text, ok := value.(string)
		if !ok {
			return errors.New("option must be a string")
		}
		if !slices.Contains(options, text) {
			return errors.New("unsupported option")
		}
	}
	if err := validateSettingBounds(key, value); err != nil {
		return err
	}
	if err := validateSettingText(key, value); err != nil {
		return err
	}
	switch key {
	case "sync.rate_limit_qps":
		integer, ok := value.(int)
		if !ok || integer <= 0 {
			return errors.New("must be positive")
		}
	case "log.sql_slow_ms", "beeper.media_max_participants", "beeper.max_media_mb",
		"slack.media_max_participants", "slack.max_media_mb", "inline.media_max_participants", "inline.max_media_mb", "discord.media_max_participants",
		"discord.max_media_mb", "teams.media_max_participants", "teams.max_media_mb",
		"imessage.media_max_participants", "imessage.max_media_mb", "telegram.max_media_mb",
		"vector.search.max_page_size_hybrid":
		integer, ok := value.(int)
		if !ok || integer < 0 {
			return errors.New("must be non-negative")
		}
	case "beeper.rate_limit_qps":
		number, ok := value.(float64)
		if !ok || number < 0 {
			return errors.New("must be non-negative")
		}
	case "vector.embeddings.endpoint", "vector.multimodal.endpoint":
		endpoint, ok := value.(string)
		if !ok {
			return errors.New("endpoint must be a string")
		}
		if _, err := providercredentials.EndpointOrigin(endpoint); err != nil {
			return err
		}
	case "vector.embeddings.timeout", "server.daemon_idle_timeout", "analytics.min_rebuild_interval",
		"people.enrichment.lease_duration":
		text, ok := value.(string)
		if !ok {
			return errors.New("duration must be a string")
		}
		duration, err := time.ParseDuration(text)
		if err != nil || duration < 0 || (key != "server.daemon_idle_timeout" && key != "analytics.min_rebuild_interval" && duration == 0) {
			return errors.New("invalid duration")
		}
	case "vector.embed.backstop_interval":
		text, ok := value.(string)
		if !ok {
			return errors.New("duration must be a string")
		}
		if _, err := time.ParseDuration(text); err != nil {
			return errors.New("invalid duration")
		}
	}
	return nil
}

// validateSettingText enforces the published Required and Format rules for
// string settings so the daemon rejects what the browser rejects. Config
// defaulting would otherwise turn an empty required schedule into the
// built-in one without telling the caller.
// normalizeSettingValue stores a schedule the way the scheduler reads it: a
// value made only of spaces, or only of a time zone with no fields, is the
// empty off value instead of text that fails the config check after the
// PATCH was accepted.
//
// A number that lands between the off value and the on minimum is raised to
// the on minimum: the control's step cannot express "any positive value", so
// the daemon settles the gap instead of rejecting the save.
func normalizeSettingValue(key string, value any) any {
	validation := validationForSetting(key)
	if validation == nil {
		return value
	}
	if text, ok := value.(string); ok && validation.Format == settingFormatCron {
		return scheduler.NormalizeCronExpr(text)
	}
	if validation.Off == nil || validation.Off.OnMinimum == nil {
		return value
	}
	off, err := strconv.ParseFloat(validation.Off.text(), 64)
	if err != nil {
		return value
	}
	onMinimum := *validation.Off.OnMinimum
	switch typed := value.(type) {
	case float64:
		if typed > off && typed < onMinimum {
			return onMinimum
		}
	case int:
		if float64(typed) > off && float64(typed) < onMinimum {
			return int(math.Ceil(onMinimum))
		}
	case int64:
		if float64(typed) > off && float64(typed) < onMinimum {
			return int64(math.Ceil(onMinimum))
		}
	}
	return value
}

func validateSettingText(key string, value any) error {
	validation := validationForSetting(key)
	if validation == nil {
		return nil
	}
	text, ok := value.(string)
	if !ok {
		return nil
	}
	trimmed := strings.TrimSpace(text)
	if validation.Required && trimmed == "" {
		return errors.New("a value is required")
	}
	if validation.Format == settingFormatCron && trimmed != "" {
		if err := scheduler.ValidateCronExpr(trimmed); err != nil {
			return err
		}
	}
	return nil
}

func settingValue(kind string, value any) *SettingValue {
	result := &SettingValue{}
	switch kind {
	case "string":
		if typed, ok := value.(string); ok {
			result.String = &typed
		}
	case "boolean":
		if typed, ok := value.(bool); ok {
			result.Boolean = &typed
		}
	case "integer":
		if typed, ok := value.(int); ok {
			result.Integer = &typed
		}
	case "number":
		if typed, ok := value.(float64); ok {
			result.Number = &typed
		}
	case "string_array":
		if typed, ok := value.([]string); ok {
			stringsValue := append([]string{}, typed...)
			result.Strings = &stringsValue
		}
	}
	return result
}

func convertSettingValue(kind string, value *SettingValue) (any, error) {
	if value == nil {
		return nil, errors.New("value is required")
	}
	populated := 0
	if value.String != nil {
		populated++
	}
	if value.Integer != nil {
		populated++
	}
	if value.Number != nil {
		populated++
	}
	if value.Boolean != nil {
		populated++
	}
	if value.Strings != nil {
		populated++
	}
	if populated != 1 {
		return nil, errors.New("value must contain exactly one typed member")
	}
	switch kind {
	case "string":
		if value.String == nil {
			return nil, errors.New("value must be a string")
		}
		return *value.String, nil
	case "boolean":
		if value.Boolean == nil {
			return nil, errors.New("value must be a boolean")
		}
		return *value.Boolean, nil
	case "integer":
		if value.Integer == nil {
			return nil, errors.New("value must be an integer")
		}
		return *value.Integer, nil
	case "number":
		if value.Number == nil || math.IsInf(*value.Number, 0) || math.IsNaN(*value.Number) {
			return nil, errors.New("value must be a finite number")
		}
		return *value.Number, nil
	case "string_array":
		if value.Strings == nil {
			return nil, errors.New("value must be an array of strings")
		}
		return *value.Strings, nil
	default:
		return nil, errors.New("unsupported setting type")
	}
}
