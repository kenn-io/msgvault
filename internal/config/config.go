// Package config handles loading and managing msgvault configuration.
package config

import (
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/mail"
	"net/netip"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
	"uuid"

	"github.com/BurntSushi/toml"
	"go.kenn.io/msgvault/internal/attachmentpolicy"
	"go.kenn.io/msgvault/internal/conversationpolicy"
	"go.kenn.io/msgvault/internal/cronexpr"
	"go.kenn.io/msgvault/internal/duckdbutil"
	"go.kenn.io/msgvault/internal/fileutil"
	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/meetingimport"
	"go.kenn.io/msgvault/internal/mime"
	"go.kenn.io/msgvault/internal/netguard"
	"go.kenn.io/msgvault/internal/omi"
	"go.kenn.io/msgvault/internal/peoplesweep"
	"go.kenn.io/msgvault/internal/personenrichment"
	"go.kenn.io/msgvault/internal/personmatch"
	"go.kenn.io/msgvault/internal/persontiers"
	"go.kenn.io/msgvault/internal/recordingref"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/sqliteutil"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/taskclient"
	"go.kenn.io/msgvault/internal/twenty"
	"go.kenn.io/msgvault/internal/vector"
)

var warnedRemovedDocuments atomic.Bool

const (
	AnalyticsEngineAuto   = "auto"
	AnalyticsEngineSQL    = "sql"
	AnalyticsEngineDuckDB = "duckdb"

	DaemonAutoRestartNewer  = "newer"
	DaemonAutoRestartNever  = "never"
	DaemonAutoRestartAlways = "always"
)

// ChatConfig holds chat/LLM configuration.
type ChatConfig struct {
	Server     string `toml:"server"`      // Ollama server URL
	Model      string `toml:"model"`       // Model name
	MaxResults int    `toml:"max_results"` // Top-K messages to retrieve
}

// AnalyticsConfig controls daemon-side analytics engine selection.
type AnalyticsConfig struct {
	Engine             string        `toml:"engine"`               // auto, sql, or duckdb
	AutoBuildCache     bool          `toml:"auto_build_cache"`     // Build stale/missing Parquet cache before using DuckDB
	MinRebuildInterval time.Duration `toml:"min_rebuild_interval"` // Minimum age before a scheduled sync can rebuild a usable stale cache
	BuilderMemoryLimit string        `toml:"builder_memory_limit"` // Empty: quarter of available memory, 256MiB–16GiB; 2GB fallback
	BuilderThreads     int           `toml:"builder_threads"`      // Optional DuckDB cache-builder threads; zero uses the default
	BuilderTempLimit   string        `toml:"builder_temp_limit"`   // Optional DuckDB cache-builder temp-directory limit
	QueryMemoryLimit   string        `toml:"query_memory_limit"`   // Empty: quarter of available memory, 512MB–16GiB; 2GB fallback
	QueryThreads       int           `toml:"query_threads"`        // Optional DuckDB daemon-query threads; zero uses the default
	QueryTempLimit     string        `toml:"query_temp_limit"`     // Optional DuckDB daemon-query temp-directory limit; empty uses the default
}

const (
	WebSearchModeFullText = "full_text"
	WebSearchModeSemantic = "semantic"
	WebSearchModeHybrid   = "hybrid"
	windowsOS             = "windows"
)

// WebConfig stores browser-owned defaults that do not affect the CLI or TUI.
type WebConfig struct {
	DefaultSearchMode string `toml:"default_search_mode"`
}

func (w *WebConfig) ApplyDefaults() {
	w.DefaultSearchMode = strings.ToLower(strings.TrimSpace(w.DefaultSearchMode))
	if w.DefaultSearchMode == "" {
		w.DefaultSearchMode = WebSearchModeFullText
	}
}

func (w *WebConfig) Validate() error {
	if !slices.Contains([]string{WebSearchModeFullText, WebSearchModeSemantic, WebSearchModeHybrid}, w.DefaultSearchMode) {
		return fmt.Errorf("invalid [web] default_search_mode %q", w.DefaultSearchMode)
	}
	return nil
}

// SearchConfig stores defaults for the msgvault search command. They do not
// affect the web UI, TUI, or MCP tools, which have their own deletion controls.
type SearchConfig struct {
	// DefaultDeletionScope is the source-deletion scope msgvault search uses
	// in full-text mode when --deletion-scope is not passed.
	DefaultDeletionScope string `toml:"default_deletion_scope"`
}

func (s *SearchConfig) ApplyDefaults() {
	s.DefaultDeletionScope = strings.ToLower(strings.TrimSpace(s.DefaultDeletionScope))
	if s.DefaultDeletionScope == "" {
		s.DefaultDeletionScope = string(search.DeletionScopeActive)
	}
}

func (s *SearchConfig) Validate() error {
	if _, err := search.ParseDeletionScope(s.DefaultDeletionScope); err != nil {
		return fmt.Errorf("invalid [search] default_deletion_scope %q (want active, deleted, or any)", s.DefaultDeletionScope)
	}
	return nil
}

// IntegrationsConfig groups optional, server-side integrations.
type IntegrationsConfig struct {
	Tasks   TaskIntegrationConfig    `toml:"tasks"`
	Kata    TaskIntegrationConfig    `toml:"kata"`
	Docbank DocbankIntegrationConfig `toml:"docbank"`
}

// DocbankIntegrationConfig configures the optional stored-media destination.
// The selected API key source is read when a request runs.
type DocbankIntegrationConfig struct {
	TrustPrivateNetwork     bool     `toml:"trust_private_network"`
	Enabled                 bool     `toml:"enabled"`
	URL                     string   `toml:"url"`
	APIKeyEnv               string   `toml:"api_key_env"`
	APIKey                  string   `toml:"api_key"`
	APIKeyFile              string   `toml:"api_key_file"`
	AllSourcesUploadConsent bool     `toml:"all_sources_upload_consent"`
	DocumentProfile         string   `toml:"document_profile"`
	VoiceTranscriptSearch   bool     `toml:"voice_transcript_search"`
	ASRProfile              string   `toml:"asr_profile"`
	ReferenceConsent        bool     `toml:"reference_consent"`
	ReferenceOrigins        []string `toml:"reference_origins"`
	AttachmentUploadConsent bool     `toml:"attachment_upload_consent"`
	AttachmentFolder        string   `toml:"attachment_folder"`
	AttachmentSearchProfile string   `toml:"attachment_search_profile"`
	RecordingSearchProfile  string   `toml:"recording_search_profile"`
}

// MirrorFolder returns the destination virtual directory.
func (d DocbankIntegrationConfig) MirrorFolder() string {
	if d.AttachmentFolder == "" {
		return "/msgvault"
	}
	return d.AttachmentFolder
}

func (d DocbankIntegrationConfig) validate() error {
	for i, origin := range d.ReferenceOrigins {
		if _, err := recordingref.CanonicalOrigin(origin); err != nil {
			return fmt.Errorf("integrations.docbank.reference_origins[%d]: invalid origin", i+1)
		}
	}
	folder := d.MirrorFolder()
	if !strings.HasPrefix(folder, "/") || path.Clean(folder) != folder {
		return errors.New("integrations.docbank.attachment_folder must be a clean absolute virtual path")
	}
	if strings.TrimSpace(d.ASRProfile) == "supplied-transcript" {
		return errors.New(`integrations.docbank.asr_profile: "supplied-transcript" is reserved for supplied transcript input`)
	}
	return nil
}

// TaskIntegrationConfig configures a task service connection.
type TaskIntegrationConfig struct {
	TrustPrivateNetwork bool   `toml:"trust_private_network"`
	Enabled             bool   `toml:"enabled"`
	Endpoint            string `toml:"endpoint"`
	APIKey              string `toml:"api_key"`
	DefaultProject      string `toml:"default_project"`
}

func (t *TaskIntegrationConfig) ApplyDefaults() {
	if strings.TrimSpace(t.DefaultProject) == "" {
		t.DefaultProject = "msgvault"
	}
}

// Validate rejects endpoint shapes the runtime task client would refuse, so a
// saved configuration cannot silently break task integration after restart.
// Shape rules live in taskclient.ValidateEndpoint; runtime-only checks
// (authentication, socket existence and ownership) still happen when the
// client connects.
func (t *TaskIntegrationConfig) Validate(section string) error {
	if section != "kata" && t.TrustPrivateNetwork {
		return fmt.Errorf("trust_private_network is only supported in [integrations.kata], not [integrations.%s]", section)
	}
	endpoint := strings.TrimSpace(t.Endpoint)
	if endpoint == "" {
		return nil
	}
	if err := taskclient.ValidateEndpoint(endpoint, section == "kata" && t.TrustPrivateNetwork); err != nil {
		return fmt.Errorf("invalid [integrations.%s] endpoint %q: %w "+
			"(valid forms: https://tasks.example.com, http://localhost:8080, unix:///path/to/socket.sock)",
			section, t.Endpoint, err)
	}
	return nil
}

func (a *AnalyticsConfig) ApplyDefaults() {
	a.Engine = strings.ToLower(strings.TrimSpace(a.Engine))
	if a.Engine == "" {
		a.Engine = AnalyticsEngineAuto
	}
}

func (a *AnalyticsConfig) Validate() error {
	switch a.Engine {
	case AnalyticsEngineAuto, AnalyticsEngineSQL, AnalyticsEngineDuckDB:
	default:
		return fmt.Errorf("invalid [analytics] engine %q (want %q, %q, or %q)",
			a.Engine,
			AnalyticsEngineAuto,
			AnalyticsEngineSQL,
			AnalyticsEngineDuckDB)
	}
	for _, size := range []struct {
		key   string
		value string
	}{
		{key: "builder_memory_limit", value: a.BuilderMemoryLimit},
		{key: "builder_temp_limit", value: a.BuilderTempLimit},
		{key: "query_memory_limit", value: a.QueryMemoryLimit},
		{key: "query_temp_limit", value: a.QueryTempLimit},
	} {
		if size.value != "" && !duckdbutil.ValidSize(size.value) {
			return fmt.Errorf("invalid [analytics] %s %q: want a positive integer followed by B, KB, MB, GB, TB, KiB, MiB, GiB, or TiB",
				size.key, size.value)
		}
	}
	if a.BuilderThreads < 0 {
		return fmt.Errorf("invalid [analytics] builder_threads %d: must be zero or positive", a.BuilderThreads)
	}
	if a.QueryThreads < 0 {
		return fmt.Errorf("invalid [analytics] query_threads %d: must be zero or positive", a.QueryThreads)
	}
	if a.MinRebuildInterval < 0 {
		return fmt.Errorf("invalid [analytics] min_rebuild_interval %q: must be zero or positive",
			a.MinRebuildInterval.String())
	}
	return nil
}

// ServerConfig holds HTTP API server configuration.
type ServerConfig struct {
	// Recording stream caps default to 4 GiB per file.
	HexRecordingMaxBytes    int64         `toml:"hex_recording_max_bytes"`
	MuesliRecordingMaxBytes int64         `toml:"muesli_recording_max_bytes"`
	APIPort                 int           `toml:"api_port"`  // HTTP server port; 0 (the default) auto-selects an open port at daemon startup and clients discover it via the daemon runtime record. Set api_port explicitly for a stable port (e.g. remote/NAS deployments).
	BindAddr                string        `toml:"bind_addr"` // Bind address (default: 127.0.0.1)
	APIKey                  string        `toml:"api_key"`   // API authentication key
	APIKeyFile              string        `toml:"api_key_file"`
	APIKeyEnv               string        `toml:"api_key_env"`
	AllowInsecure           bool          `toml:"allow_insecure"`            // Allow unauthenticated non-loopback access
	AgentAccess             bool          `toml:"agent_access"`              // Enable restricted agent grant tokens (requires an effective API key)
	CORSOrigins             []string      `toml:"cors_origins"`              // Allowed CORS origins (empty = disabled)
	CORSCredentials         bool          `toml:"cors_credentials"`          // Allow credentials in CORS
	CORSMaxAge              int           `toml:"cors_max_age"`              // Preflight cache duration in seconds
	TrustedProxies          []string      `toml:"trusted_proxies"`           // Reverse proxy IP/CIDR allowlist for forwarded scheme and host
	DaemonIdleTimeout       time.Duration `toml:"daemon_idle_timeout"`       // Automatically started daemon idle timeout (0 disables)
	DaemonAutoRestart       string        `toml:"daemon_auto_restart"`       // never, newer, or always
	DaemonAutoStart         *bool         `toml:"daemon_auto_start"`         // Let CLI commands start a local daemon when none is running; unset means true
	RateLimitRPS            float64       `toml:"rate_limit_rps,omitzero"`   // Per-IP requests/sec for unauthenticated, failed-auth, and session-login requests; 0 uses default (10)
	RateLimitBurst          int           `toml:"rate_limit_burst,omitzero"` // Per-IP burst for unauthenticated, failed-auth, and session-login requests; 0 uses default (20 or 2x rate_limit_rps)
	AuthRateLimitRPS        *float64      `toml:"auth_rate_limit_rps"`       // Per-credential requests/sec for authenticated requests; unset uses default (100), 0 disables authenticated rate limiting
	AuthRateLimitBurst      *int          `toml:"auth_rate_limit_burst"`     // Per-credential burst for authenticated requests; unset uses default (200 or 2x auth_rate_limit_rps)

	credential runtimeCredential

	RemoteClients []RemoteClientConfig `toml:"remote_clients,omitzero"` // Read-only API keys for remote CLIs (requires an effective API key)
}

const (
	DefaultServerRateLimitRPS       = 10.0
	DefaultServerRateLimitBurst     = 20
	DefaultServerAuthRateLimitRPS   = 100.0
	DefaultServerAuthRateLimitBurst = 200
)

func derivedRateLimitBurst(rps float64) int {
	if doubled := math.Ceil(rps * 2); doubled < float64(math.MaxInt32) {
		return max(int(doubled), 1)
	}
	return math.MaxInt32
}

// EffectiveRateLimit returns the per-IP requests/second and burst applied to
// unauthenticated, failed-auth, and session-login requests.
func (s *ServerConfig) EffectiveRateLimit() (float64, int) {
	rps := s.RateLimitRPS
	if rps == 0 {
		rps = DefaultServerRateLimitRPS
	}
	if s.RateLimitBurst > 0 {
		return rps, s.RateLimitBurst
	}
	return rps, derivedRateLimitBurst(rps)
}

// EffectiveAuthRateLimit returns the per-credential requests/second, burst,
// and whether authenticated rate limiting is enabled (auth_rate_limit_rps = 0 disables it).
func (s *ServerConfig) EffectiveAuthRateLimit() (float64, int, bool) {
	if s.AuthRateLimitRPS != nil && *s.AuthRateLimitRPS == 0 {
		return 0, 0, false
	}
	rps := DefaultServerAuthRateLimitRPS
	if s.AuthRateLimitRPS != nil {
		rps = *s.AuthRateLimitRPS
	}
	if s.AuthRateLimitBurst != nil {
		return rps, *s.AuthRateLimitBurst, true
	}
	return rps, derivedRateLimitBurst(rps), true
}

// RemoteClientConfig grants a remote CLI read-only API access with its own key.
type RemoteClientConfig struct {
	ClientID         string `toml:"client_id"`
	APIKeyFile       string `toml:"api_key_file"`
	CollectionsWrite bool   `toml:"collections_write,omitzero"` // Also allow creating, editing and deleting collections
	APIKey           string `toml:"-"`                          // Loaded from APIKeyFile when the server starts
}

func (s *ServerConfig) ApplyDefaults() {
	s.DaemonAutoRestart = strings.ToLower(strings.TrimSpace(s.DaemonAutoRestart))
	if s.DaemonAutoRestart == "" {
		s.DaemonAutoRestart = DaemonAutoRestartNewer
	}
}

// DaemonAutoStartEnabled reports whether CLI commands may start a local
// background daemon when none is running. An unset daemon_auto_start keeps
// the default of true.
func (s *ServerConfig) DaemonAutoStartEnabled() bool {
	return s.DaemonAutoStart == nil || *s.DaemonAutoStart
}

func (s *ServerConfig) Validate() error {
	if err := s.validateDaemonAutoRestart(); err != nil {
		return err
	}
	return s.validateDaemonSettings()
}

// validateDaemonSettings checks the [server] settings only the daemon reads.
func (s *ServerConfig) validateDaemonSettings() error {
	if s.APIPort < 0 || s.APIPort > 65535 {
		return fmt.Errorf("invalid [server] api_port %d: must be between 0 and 65535 (0 auto-selects an open port)", s.APIPort)
	}
	if s.RateLimitRPS < 0 || math.IsNaN(s.RateLimitRPS) || math.IsInf(s.RateLimitRPS, 0) {
		return fmt.Errorf("invalid [server] rate_limit_rps %v: must be zero or a finite positive number", s.RateLimitRPS)
	}
	if s.RateLimitBurst < 0 {
		return fmt.Errorf("invalid [server] rate_limit_burst %d: must be zero or positive", s.RateLimitBurst)
	}
	if s.AuthRateLimitRPS != nil && (*s.AuthRateLimitRPS < 0 || math.IsNaN(*s.AuthRateLimitRPS) || math.IsInf(*s.AuthRateLimitRPS, 0)) {
		return fmt.Errorf("invalid [server] auth_rate_limit_rps %v: must be zero or a finite positive number", *s.AuthRateLimitRPS)
	}
	if s.AuthRateLimitBurst != nil {
		if *s.AuthRateLimitBurst < 0 {
			return fmt.Errorf("invalid [server] auth_rate_limit_burst %d: must be zero or positive", *s.AuthRateLimitBurst)
		}
		if *s.AuthRateLimitBurst == 0 && (s.AuthRateLimitRPS == nil || *s.AuthRateLimitRPS > 0) {
			return errors.New("invalid [server] auth_rate_limit_burst 0: must be positive when authenticated rate limiting is enabled")
		}
	}
	clientIDs := make(map[string]bool, len(s.RemoteClients))
	for _, client := range s.RemoteClients {
		if client.ClientID == "" || clientIDs[client.ClientID] {
			return fmt.Errorf("invalid [server] remote_clients client_id %q: must be non-empty and unique", client.ClientID)
		}
		clientIDs[client.ClientID] = true
	}
	for _, entry := range s.TrustedProxies {
		if entry == "" {
			return errors.New("invalid [server] trusted_proxies entry: value must be an IP address or CIDR")
		}
		if ip := net.ParseIP(entry); ip != nil {
			continue
		}
		if _, _, err := net.ParseCIDR(entry); err != nil {
			return fmt.Errorf("invalid [server] trusted_proxies entry %q: must be an IP address or CIDR", entry)
		}
	}
	return nil
}

// validateDaemonAutoRestart checks the policy client commands read to decide
// whether to replace a running daemon, so it fails every load.
func (s *ServerConfig) validateDaemonAutoRestart() error {
	switch s.DaemonAutoRestart {
	case DaemonAutoRestartNewer, DaemonAutoRestartNever, DaemonAutoRestartAlways:
		return nil
	}
	return fmt.Errorf("invalid [server] daemon_auto_restart %q (want %q, %q, or %q)",
		s.DaemonAutoRestart,
		DaemonAutoRestartNewer,
		DaemonAutoRestartNever,
		DaemonAutoRestartAlways)
}

// IsLoopback returns true if the bind address is a loopback address.
// Handles the full 127.0.0.0/8 range, IPv6 ::1, and "localhost".
func (s *ServerConfig) IsLoopback() bool {
	addr := s.BindAddr
	if addr == "" || addr == "localhost" {
		return true
	}
	ip := net.ParseIP(addr)
	return ip != nil && ip.IsLoopback()
}

// ValidateSecure returns an error if the server is configured insecurely
// without an explicit opt-in via allow_insecure.
func (s *ServerConfig) ValidateSecure() error {
	if !s.IsLoopback() && s.AuthenticationKey() == "" && !s.AllowInsecure {
		return fmt.Errorf("refusing to start: bind address %q is not loopback and no api_key is set\n\n"+
			"Set [server] api_key in config.toml, or set allow_insecure = true to override", s.BindAddr)
	}
	return nil
}

// AccountSchedule defines sync settings for a single account.
type AccountSchedule struct {
	Email                     string `toml:"email"`    // Account identifier, display name, or alias
	Schedule                  string `toml:"schedule"` // Cron expression (e.g., "0 2 * * *" for 2am daily)
	Enabled                   bool   `toml:"enabled"`  // Whether scheduled sync is active
	GmailSkipSpamTrash        bool   `toml:"gmail_skip_spam_trash"`
	GmailStopOnExpiredHistory bool   `toml:"gmail_stop_on_expired_history"`
}

// CardDAVConfig contains non-secret connection settings for the external
// address book. The password is stored separately in tokens/carddav.json.
type CardDAVConfig struct {
	Provider         string   `toml:"provider"`
	OAuthApp         string   `toml:"oauth_app"`
	BaseURL          string   `toml:"base_url"`
	Username         string   `toml:"username"`
	Schedule         string   `toml:"schedule"`
	Enabled          bool     `toml:"enabled"`
	TrustedOrigin    string   `toml:"trusted_origin"`
	TrustedAddresses []string `toml:"trusted_addresses"`
}

// TrustedDestination parses and validates the local private-destination policy.
// It is independent of BaseURL so operators can approve a server before setup.
func (c CardDAVConfig) TrustedDestination() (*url.URL, []netip.Addr, error) {
	if c.TrustedOrigin == "" && len(c.TrustedAddresses) == 0 {
		return nil, nil, nil
	}
	origin, err := url.Parse(c.TrustedOrigin)
	if err != nil {
		return nil, nil, errors.New("carddav.trusted_origin: invalid URL")
	}
	addresses := make([]netip.Addr, 0, len(c.TrustedAddresses))
	for _, raw := range c.TrustedAddresses {
		address, err := netip.ParseAddr(raw)
		if err != nil {
			return nil, nil, fmt.Errorf("carddav.trusted_addresses: invalid IP address %q", raw)
		}
		addresses = append(addresses, address)
	}
	origin, addresses, err = netguard.ValidateTrustedDestination(origin, addresses)
	if err != nil {
		return nil, nil, fmt.Errorf("carddav: %w", err)
	}
	return origin, addresses, nil
}

// WhatsAppAppleSource schedules imports from a native macOS WhatsApp store.
type WhatsAppAppleSource struct {
	Name        string `toml:"name"`
	Enabled     bool   `toml:"enabled"`
	Path        string `toml:"path"`
	Phone       string `toml:"phone"`
	DisplayName string `toml:"display_name"`
	Schedule    string `toml:"schedule"`
}

type SynctechSMSConfig struct {
	Sources []SynctechSMSSource `toml:"sources"`
}

type SynctechSMSSource struct {
	Name               string `toml:"name"`
	Enabled            bool   `toml:"enabled"`
	Backend            string `toml:"backend"` // "local" or "drive"
	Path               string `toml:"path"`
	FolderID           string `toml:"folder_id"`
	GoogleAccount      string `toml:"google_account"`
	OwnerPhone         string `toml:"owner_phone"`
	Schedule           string `toml:"schedule"`
	IncludeSMS         bool   `toml:"include_sms"`
	IncludeMMS         bool   `toml:"include_mms"`
	IncludeCalls       bool   `toml:"include_calls"`
	IncludeAttachments bool   `toml:"include_attachments"`
	StableAfter        string `toml:"stable_after"`
	OAuthApp           string `toml:"oauth_app"`
}

// RemoteConfig holds configuration for a remote msgvault server.
// Remote-capable commands use [remote] unless --local is selected, or
// --remote selects one of the named [remotes.<name>] tables instead.
type RemoteConfig struct {
	URL           string `toml:"url"`     // Remote server URL (e.g., http://nas:8080)
	APIKey        string `toml:"api_key"` // API key for authentication
	APIKeyFile    string `toml:"api_key_file"`
	APIKeyEnv     string `toml:"api_key_env"`
	credential    runtimeCredential
	Certificate   string `toml:"certificate,omitempty"` // PEM trust anchors for this HTTPS origin only
	AllowInsecure bool   `toml:"allow_insecure"`        // Allow HTTP (insecure) for trusted networks
	// CredentialProvider runs a trusted local helper, as a command and its
	// arguments, for a bearer instead of using an API key. Delegation selects
	// the scoped HTTP read protocol instead of the simple token response.
	CredentialProvider []string          `toml:"credential_provider,omitempty"`
	Delegation         *RemoteDelegation `toml:"delegation,omitempty"`
}

// RemoteDelegation names the access a hosting service approved for this
// client. The credential helper is asked for exactly this access.
type RemoteDelegation struct {
	ArchiveID    string    `toml:"archive_id" json:"archive_id"`
	ClientID     uuid.UUID `toml:"client_id" json:"client_id"`
	DelegationID uuid.UUID `toml:"delegation_id" json:"delegation_id"`
	SourceIDs    []int64   `toml:"source_ids" json:"source_ids"`
}

// IdentityConfig holds the user's curated identity addresses.
type IdentityConfig struct {
	Addresses []string `toml:"addresses"`
}

// FastmailSource configures the optional Fastmail identity inventory for one
// message source. A source may be selected by its stable source ID or account
// identifier, but not both.
type FastmailSource struct {
	Account               string `toml:"account"`
	SourceID              int64  `toml:"source_id,omitzero"`
	APIToken              string `toml:"api_token"`
	AutoConfirmIdentities bool   `toml:"auto_confirm_identities"`

	sourceIDConfigured bool
}

// Selector returns the source selector represented by this configuration.
func (s FastmailSource) Selector() (identityops.SourceSelector, error) {
	account := strings.TrimSpace(s.Account)
	switch {
	case s.SourceID < 0:
		return identityops.SourceSelector{}, errors.New("source_id must be positive")
	case s.SourceID > 0 && account != "":
		return identityops.SourceSelector{}, errors.New("account and source_id are mutually exclusive")
	case s.SourceID > 0:
		return identityops.SourceSelector{SourceID: s.SourceID, SourceIDSet: true}, nil
	case account == "":
		return identityops.SourceSelector{}, errors.New("account or source_id is required")
	default:
		return identityops.SourceSelector{Account: account}, nil
	}
}

// BackupConfig holds default settings for `msgvault backup` (spec Section
// 10). Repo lets `--repo` be omitted on every invocation; ZstdLevel tunes
// the pack compression level (0 keeps kit/pack's own default).
type BackupConfig struct {
	Repo      string `toml:"repo"`       // Default snapshot repository directory
	ZstdLevel int    `toml:"zstd_level"` // 0 (default) or 1-19
}

const (
	// DefaultChatMaxMediaBytes is the per-attachment size cap for Beeper,
	// Inline, Slack, Teams, and iMessage when max_media_mb is unset. The
	// importers fall back to the same attachmentpolicy constant, so the
	// effective default is one number wherever the policy is resolved.
	DefaultChatMaxMediaBytes       int64         = attachmentpolicy.DefaultChatMaxBytes
	DefaultDiscordMaxMediaBytes    int64         = 50 << 20
	DefaultTelegramMaxMediaBytes   int64         = 8 << 20
	DefaultDiscordEditRescanWindow time.Duration = 7 * 24 * time.Hour

	// DefaultMediaMaxParticipants is the participant cap applied to Beeper,
	// Inline, Slack, Discord, Teams, iMessage, and Matrix media collection when a
	// config file omits media_max_participants. Media from rooms above this
	// size is skipped with a typed participant_threshold marker; direct chats
	// and small groups keep theirs. NewDefaultConfig pre-fills the seven provider
	// fields so a file that omits the key inherits the cap, while an explicit
	// media_max_participants = 0 still means "no cap" because TOML decoding
	// overwrites the pre-filled value with the operator's zero.
	DefaultMediaMaxParticipants = 20
)

// MediaAccountConfig overrides attachment download settings for one provider
// account. Pointer booleans distinguish an omitted value from explicit false.
type MediaAccountConfig struct {
	Media      *bool `toml:"media"`
	MaxMediaMB int   `toml:"max_media_mb"`
}

// DiscordConfig holds provider-wide Discord import settings and optional
// per-guild message-container filters.
//
//nolint:recvcheck // ApplyDefaults mutates; MediaPolicy keeps the value receiver shared by the sibling provider configs
type DiscordConfig struct {
	MaxParticipants      int                           `toml:"max_participants"`
	MaxMediaBytes        int64                         `toml:"max_media_bytes"`
	Media                *bool                         `toml:"media"`
	MediaScope           string                        `toml:"media_scope"`
	MediaMaxParticipants int                           `toml:"media_max_participants"`
	MaxMediaMB           int                           `toml:"max_media_mb"`
	EditRescanWindow     time.Duration                 `toml:"edit_rescan_window"`
	Guilds               map[string]DiscordGuildConfig `toml:"guilds"`
}

// DiscordGuildConfig filters channels, threads, and forum posts for one guild.
// Empty Include means every accessible message container is eligible.
type DiscordGuildConfig struct {
	Include    []string `toml:"include"`
	Exclude    []string `toml:"exclude"`
	Media      *bool    `toml:"media"`
	MaxMediaMB int      `toml:"max_media_mb"`
}

// ApplyDefaults restores Discord provider defaults for omitted or zero-valued
// settings while preserving explicitly configured filters.
func (d *DiscordConfig) ApplyDefaults() {
	if d.MaxMediaBytes <= 0 {
		d.MaxMediaBytes = DefaultDiscordMaxMediaBytes
	}
	if d.EditRescanWindow <= 0 {
		d.EditRescanWindow = DefaultDiscordEditRescanWindow
	}
	if d.Guilds == nil {
		d.Guilds = map[string]DiscordGuildConfig{}
	}
}

// Validate enforces the zstd compression level range: 0 (meaning "use
// kit/pack's default") or 1-19, matching the range the zstd encoder
// actually accepts.
func (b *BackupConfig) Validate() error {
	if b.ZstdLevel == 0 || (b.ZstdLevel >= 1 && b.ZstdLevel <= 19) {
		return nil
	}
	return fmt.Errorf("invalid [backup] zstd_level %d (want 0 or 1-19)", b.ZstdLevel)
}

// SenderAuthConfig pins receiver identities for each archive source.
type SenderAuthConfig struct {
	Sources []SenderAuthSource `toml:"sources"`
}

type SenderAuthSource struct {
	SourceID           int64    `toml:"source_id"`
	TrustedAuthservIDs []string `toml:"trusted_authserv_ids"`
}

// Pins returns a snapshot that callers can retain across config edits.
func (c SenderAuthConfig) Pins() map[int64][]string {
	pins := make(map[int64][]string, len(c.Sources))
	for _, source := range c.Sources {
		pins[source.SourceID] = append([]string(nil), source.TrustedAuthservIDs...)
	}
	return pins
}

type Config struct {
	// DisablePromo turns off the one-time notice about the Kenn app.
	DisablePromo       bool                      `toml:"disable_promo,omitempty"`
	RelayedSenders     []mime.RelayedSenderRule  `toml:"relayed_senders"`
	SenderAuth         SenderAuthConfig          `toml:"sender_auth"`
	ConversationPolicy ConversationPolicyConfig  `toml:"conversation_policy"`
	Data               DataConfig                `toml:"data"`
	Log                LogConfig                 `toml:"log"`
	OAuth              OAuthConfig               `toml:"oauth"`
	Microsoft          MicrosoftConfig           `toml:"microsoft"`
	Sync               SyncConfig                `toml:"sync"`
	Chat               ChatConfig                `toml:"chat"`
	Server             ServerConfig              `toml:"server"`
	Analytics          AnalyticsConfig           `toml:"analytics"`
	Web                WebConfig                 `toml:"web"`
	Search             SearchConfig              `toml:"search"`
	Integrations       IntegrationsConfig        `toml:"integrations"`
	Remote             RemoteConfig              `toml:"remote"`
	Remotes            map[string]RemoteConfig   `toml:"remotes,omitempty"`
	Vector             vector.Config             `toml:"vector"`
	Identity           IdentityConfig            `toml:"identity"`
	Fastmail           []FastmailSource          `toml:"fastmail"`
	CardDAV            CardDAVConfig             `toml:"carddav"`
	CardDAVConnections map[string]CardDAVConfig  `toml:"carddav_connections,omitempty"`
	CalDAV             []CalDAVSource            `toml:"caldav"`
	Accounts           []AccountSchedule         `toml:"accounts"`
	EmailPush          EmailPushConfig           `toml:"email_push"`
	WhatsAppApple      []WhatsAppAppleSource     `toml:"whatsapp_apple"`
	SynctechSMS        SynctechSMSConfig         `toml:"synctech_sms"`
	GCal               []GCalSource              `toml:"gcal"`
	Beeper             BeeperConfig              `toml:"beeper"`
	Chatwoot           []ChatwootSource          `toml:"chatwoot"`
	MetaWebhooks       MetaWebhooksConfig        `toml:"meta_webhooks"`
	FacebookComments   []FacebookCommentsSource  `toml:"facebook_comments"`
	InstagramComments  []InstagramCommentsSource `toml:"instagram_comments"`
	FacebookMessages   []FacebookCommentsSource  `toml:"facebook_messages"`
	InstagramMessages  []InstagramCommentsSource `toml:"instagram_messages"`
	Matrix             MatrixConfig              `toml:"matrix"`
	Telegram           TelegramConfig            `toml:"telegram"`
	Slack              SlackConfig               `toml:"slack"`
	Inline             InlineConfig              `toml:"inline"`
	Feeds              FeedsConfig               `toml:"feeds"`
	Parcel             ParcelConfig              `toml:"parcel"`
	GitHub             GitHubConfig              `toml:"github"`
	Omi                []OmiSource               `toml:"omi"`
	Granola            []GranolaSource           `toml:"granola"`
	Plaud              []PlaudSource             `toml:"plaud"`
	Circleback         []CirclebackSource        `toml:"circleback"`
	Pocket             []PocketSource            `toml:"pocket"`
	NotionMeetings     []NotionMeetingsSource    `toml:"notion_meetings"`
	Twilio             []TwilioSource            `toml:"twilio"`
	Hex                []HexSource               `toml:"hex"`
	Bland              []BlandSource             `toml:"bland"`
	Muesli             []MuesliSource            `toml:"muesli"`
	Twenty             []TwentySource            `toml:"twenty"`
	Backup             BackupConfig              `toml:"backup"`
	Discord            DiscordConfig             `toml:"discord"`
	Activity           ActivityConfig            `toml:"activity"`
	People             PeopleConfig              `toml:"people"`
	Teams              TeamsConfig               `toml:"teams"`
	IMessage           IMessageConfig            `toml:"imessage"`
	Deletion           DeletionConfig            `toml:"deletion"`
	IMAP               IMAPConfig                `toml:"imap"`
	Gmail              GmailConfig               `toml:"gmail"`
	MCPEvents          MCPEventsConfig           `toml:"mcp_events"`

	// MultimodalConfigured records whether the config file defines the visual section.
	MultimodalConfigured bool `toml:"-"`
	// dayLocation is the [activity] timezone the config file sets, nil when
	// it sets none. Activity.Timezone cannot tell, since it defaults to UTC.
	dayLocation *time.Location

	// Computed paths (not from config file)
	HomeDir            string `toml:"-"`
	bindSource         string
	configPath         string // resolved path to the loaded config file
	runtimeConfigState runtimeConfigState
	// daemonErrs holds validation errors from settings only the daemon reads.
	// Load joins them into its error; LoadClientWithOverrides keeps them here.
	daemonErrs []error
}

func (c *Config) deferDaemonError(err error) {
	if err != nil {
		c.daemonErrs = append(c.daemonErrs, err)
	}
}

// DaemonConfigError joins the invalid settings only the daemon reads, as
// recorded by LoadClientWithOverrides, or returns nil when there are none.
func (c *Config) DaemonConfigError() error {
	return errors.Join(c.daemonErrs...)
}

// PeopleTiersError returns the recorded [people.tiers] errors, or nil. Tier
// previews refuse to run on them instead of falling back to defaults.
func (c *Config) PeopleTiersError() error {
	var errs []error
	for _, err := range c.daemonErrs {
		if errors.Is(err, persontiers.ErrInvalidConfig) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// requireDaemonValid returns the config, or the recorded daemon errors.
func (c *Config) requireDaemonValid() (*Config, error) {
	if err := c.DaemonConfigError(); err != nil {
		return nil, err
	}
	return c, nil
}

// IMAPConfig contains operator-owned settings for IMAP mutations.
type IMAPConfig struct {
	Drafts []IMAPDraftSource `toml:"drafts"`
}

// IMAPDraftSource grants one source permission to create a draft in a literal
// mailbox. The daemon copies this grant at startup.
type IMAPDraftSource struct {
	SourceID int64  `toml:"source_id"`
	Enabled  bool   `toml:"enabled"`
	Mailbox  string `toml:"mailbox"`
}

// GmailConfig contains operator-owned settings for Gmail draft mutations.
type GmailConfig struct {
	Drafts []GmailDraftSource `toml:"drafts"`
}

// GmailDraftSource grants one Gmail source permission to create, edit, or
// delete drafts. The daemon copies this grant at startup.
type GmailDraftSource struct {
	SourceID int64 `toml:"source_id"`
	Enabled  bool  `toml:"enabled"`
}

// DeletionConfig records durable operator consent for remote deletion.
type DeletionConfig struct {
	RemoteEnabled bool `toml:"remote_enabled"`
}

// PeopleConfig keeps the existing archive sweep and external enrichment as
// sibling, independently disabled subsystems.
type PeopleConfig struct {
	Sweep           peoplesweep.Config      `toml:"sweep"`
	Enrichment      personenrichment.Config `toml:"enrichment"`
	IdentityScoring personmatch.Config      `toml:"identity_scoring"`
	Tiers           persontiers.Config      `toml:"tiers"`
}

// DayLocation returns the display and meeting-date zone: the [activity] timezone
// if the config file sets one, otherwise the computer's.
func (c *Config) DayLocation() *time.Location {
	if c.dayLocation == nil {
		return time.Local
	}
	return c.dayLocation
}

// ActivityConfig controls dated activity projection and contact-state
// maintenance. An empty schedule disables the scheduled job while retaining
// the CLI/backstop commands.
type ActivityConfig struct {
	Timezone              string `toml:"timezone"`
	MaxDirectCounterparts int    `toml:"max_direct_counterparts"`
	BatchSize             int    `toml:"batch_size"`
	Schedule              string `toml:"schedule"`
}

func (a *ActivityConfig) ApplyDefaults() {
	if a.Timezone == "" {
		a.Timezone = "UTC"
	}
	if a.MaxDirectCounterparts == 0 {
		a.MaxDirectCounterparts = 25
	}
	if a.BatchSize == 0 {
		a.BatchSize = 500
	}
}

func (a *ActivityConfig) Validate() error {
	a.ApplyDefaults()
	// "Local" resolves against the host's TZ setting, but the projection
	// keys replay on the persisted zone NAME: a host TZ change would leave
	// existing rows unreplayed while new rows use different local dates.
	if a.Timezone == "Local" {
		return fmt.Errorf(
			"invalid [activity] timezone %q: host-dependent timezones are not supported; use UTC or an IANA zone name",
			a.Timezone)
	}
	if _, err := time.LoadLocation(a.Timezone); err != nil {
		return fmt.Errorf("invalid [activity] timezone %q: %w", a.Timezone, err)
	}
	if a.MaxDirectCounterparts < 1 || a.MaxDirectCounterparts > 10_000 {
		return fmt.Errorf(
			"invalid [activity] max_direct_counterparts %d (want 1-10000)",
			a.MaxDirectCounterparts)
	}
	if a.BatchSize < 1 || a.BatchSize > 10_000 {
		return fmt.Errorf("invalid [activity] batch_size %d (want 1-10000)",
			a.BatchSize)
	}
	if a.Schedule == "" {
		return nil
	}
	if _, err := cronexpr.Parser.Parse(a.Schedule); err != nil {
		return fmt.Errorf("invalid [activity] schedule %q: %w", a.Schedule, err)
	}
	return nil
}

// LogConfig holds logging configuration. File logging is opt-in:
// set enabled = true or dir = "..." to write structured JSON logs
// to disk. Without either, msgvault only writes to stderr (which
// is the default behavior users already expect). The --log-file
// CLI flag also enables file logging for a single run.
type LogConfig struct {
	// Dir is the directory where log files live. Empty means
	// "<data dir>/logs". Setting this implicitly enables file
	// logging.
	Dir string `toml:"dir"`

	// Level overrides the default logging level. Accepted values
	// are "debug", "info", "warn", "error". Empty means "info"
	// (or "debug" when --verbose is passed).
	Level string `toml:"level"`

	// Enabled turns on persistent file logging. When false (the
	// default), the CLI only writes to stderr. Set to true, or
	// set dir, to opt in to durable on-disk logs.
	Enabled bool `toml:"enabled"`

	// SQLSlowMs is the threshold above which any individual SQL
	// query is logged at WARN regardless of the main level.
	// Zero means "use the built-in default" (100 ms). Set to a
	// very large value to effectively disable slow logging.
	SQLSlowMs int64 `toml:"sql_slow_ms"`

	// SQLTrace, when true, logs every SQL query at INFO level
	// with statement text, arg count, duration, and error. This
	// is voluminous — leave off in normal use and flip it on
	// (via config or --log-sql) only when debugging.
	SQLTrace bool `toml:"sql_trace"`
}

// DataConfig holds data storage configuration.
type DataConfig struct {
	DataDir          string `toml:"data_dir"`
	ExportDir        string `toml:"export_dir"`
	DatabaseURL      string `toml:"database_url"`
	LooseAttachments bool   `toml:"loose_attachments"`
}

// OAuthApp holds configuration for a named OAuth application.
type OAuthApp struct {
	ClientSecretsCommand []string `toml:"client_secrets_command"`
	ClientSecrets        string   `toml:"client_secrets"`
	ServiceAccountKey    string   `toml:"service_account_key"`
}

// OAuthConfig holds OAuth configuration.
type OAuthConfig struct {
	ClientSecretsCommand []string            `toml:"client_secrets_command"`
	Tokens               OAuthTokenCommands  `toml:"tokens"`
	ClientSecrets        string              `toml:"client_secrets"`
	ServiceAccountKey    string              `toml:"service_account_key"`
	Apps                 map[string]OAuthApp `toml:"apps"`
}

// ServiceAccountKeyFor returns the service account key path for the given app name.
// Empty name returns the default. Non-empty name looks up Apps[name].
// Returns "" if no service account key is configured for the given app.
func (o *OAuthConfig) ServiceAccountKeyFor(name string) string {
	if name == "" {
		return o.ServiceAccountKey
	}
	if app, ok := o.Apps[name]; ok {
		return app.ServiceAccountKey
	}
	return ""
}

// HasAnyConfig returns true if any OAuth configuration exists
// (default or named apps).
func (o *OAuthConfig) HasAnyConfig() bool {
	if o.ClientSecrets != "" || o.ClientSecretsCommand != nil || o.ServiceAccountKey != "" {
		return true
	}
	for _, app := range o.Apps {
		if app.ClientSecrets != "" || app.ClientSecretsCommand != nil || app.ServiceAccountKey != "" {
			return true
		}
	}
	return false
}

// MicrosoftConfig holds Microsoft 365 / Azure AD OAuth configuration.
type MicrosoftConfig struct {
	ClientID    string                  `toml:"client_id"`
	TenantID    string                  `toml:"tenant_id"`
	RedirectURI string                  `toml:"redirect_uri"`
	Apps        map[string]MicrosoftApp `toml:"apps"`
}

// MicrosoftApp holds credentials for one Microsoft app.
type MicrosoftApp struct {
	ClientID    string `toml:"client_id"`
	TenantID    string `toml:"tenant_id"`
	RedirectURI string `toml:"redirect_uri"`
}

// App resolves a named app or the default Microsoft configuration.
func (c *MicrosoftConfig) App(name string) (MicrosoftConfig, error) {
	if name == "" {
		return *c, nil
	}
	app, ok := c.Apps[name]
	if !ok || app.ClientID == "" {
		return MicrosoftConfig{}, fmt.Errorf("[microsoft.apps.%s] must specify client_id", name)
	}
	return MicrosoftConfig{ClientID: app.ClientID, TenantID: app.TenantID, RedirectURI: app.RedirectURI}, nil
}

// EffectiveRedirectURI returns the redirect URI, defaulting to the
// standard OAuth callback URI for local development.
func (c *MicrosoftConfig) EffectiveRedirectURI() string {
	if c.RedirectURI != "" {
		return c.RedirectURI
	}
	return "http://localhost:8089/callback/microsoft"
}

// EffectiveTenantID returns the tenant ID, defaulting to "common"
// (multi-tenant, works for personal + org accounts).
func (c *MicrosoftConfig) EffectiveTenantID() string {
	if c.TenantID == "" {
		return "common"
	}
	return c.TenantID
}

// SyncConfig holds sync-related configuration.
type SyncConfig struct {
	RateLimitQPS int `toml:"rate_limit_qps"`
	// IMAPMaxCommandsPerMinute paces each client's sync reads; zero disables pacing.
	IMAPMaxCommandsPerMinute int `toml:"imap_max_commands_per_minute"`
	// ArchiveRemoteImages opts into sender-controlled HTTP requests, which
	// can activate tracking pixels. Unset is deliberately false.
	ArchiveRemoteImages bool `toml:"archive_remote_images"`
	// IMAPSkipFolders maps exact source identifiers from list-accounts to
	// folders excluded from sync unless command folder flags override them.
	IMAPSkipFolders map[string][]string `toml:"imap_skip_folders"`
	// TrustedIMAPSentMailboxes maps an exact IMAP source identifier (the
	// ACCOUNT value printed by `msgvault list-accounts`, e.g.
	// "imaps://user@example.com@imap.example.com:993") to that source's
	// Sent-folder mailbox names, for servers whose (possibly localized) Sent
	// folder advertises no RFC 6154 \Sent role. The mapping is per source:
	// a same-named mailbox in another account never gains trust. Each entry
	// is an explicit trust assumption, not evidence. Untrusted-by-default:
	// a missing entry leaves snapshot refresh authorized only by
	// unambiguous advertised \Sent or \Drafts placement.
	TrustedIMAPSentMailboxes map[string][]string `toml:"trusted_imap_sent_mailboxes"`
	// AlertCommand is a program and its arguments the daemon runs when a
	// source starts failing and when it stops. Empty disables alerts.
	AlertCommand []string `toml:"alert_command"`
}

// Validate rejects invalid sync limits and blank saved IMAP folder names.
func (s *SyncConfig) Validate() error {
	if s.IMAPMaxCommandsPerMinute < 0 {
		return errors.New("sync.imap_max_commands_per_minute must be non-negative")
	}
	for identifier, folders := range s.IMAPSkipFolders {
		for _, folder := range folders {
			if strings.TrimSpace(folder) == "" {
				return fmt.Errorf("sync.imap_skip_folders[%q] contains a blank folder name", identifier)
			}
		}
	}
	return nil
}

// DefaultHome returns the default msgvault home directory.
// Respects MSGVAULT_HOME environment variable, expands ~ in its value and
// makes a relative one absolute.
func DefaultHome() string {
	if h := os.Getenv("MSGVAULT_HOME"); h != "" {
		return expandHomePath(h)
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ".msgvault"
	}
	return filepath.Join(home, ".msgvault")
}

// NewDefaultConfig returns a configuration with default values.
func NewDefaultConfig() *Config {
	homeDir := DefaultHome()
	cfg := &Config{
		HomeDir: homeDir,
		Data: DataConfig{
			DataDir: homeDir,
		},
		Sync: SyncConfig{
			RateLimitQPS: 5,
		},
		Chat: ChatConfig{
			Server:     "http://localhost:11434",
			Model:      "gpt-oss-128k",
			MaxResults: 20,
		},
		Server: ServerConfig{
			APIPort:           0,
			BindAddr:          "127.0.0.1",
			DaemonIdleTimeout: 20 * time.Minute,
			DaemonAutoRestart: DaemonAutoRestartNewer,
		},
		Analytics: AnalyticsConfig{
			Engine:         AnalyticsEngineAuto,
			AutoBuildCache: true,
		},
		Web: WebConfig{
			DefaultSearchMode: WebSearchModeFullText,
		},
		Search: SearchConfig{DefaultDeletionScope: string(search.DeletionScopeActive)},
		Integrations: IntegrationsConfig{
			Tasks: TaskIntegrationConfig{DefaultProject: "msgvault"},
			Kata:  TaskIntegrationConfig{DefaultProject: "msgvault"},
		},
		Activity: ActivityConfig{
			Timezone:              "UTC",
			MaxDirectCounterparts: 25,
			BatchSize:             500,
			Schedule:              "17 * * * *",
		},
		ConversationPolicy: ConversationPolicyConfig{ActivityWindowDays: conversationpolicy.DefaultActivityWindowDays},
		Accounts:           []AccountSchedule{},
		SynctechSMS:        SynctechSMSConfig{Sources: []SynctechSMSSource{}},
		GCal:               []GCalSource{},
		// Group-room media is capped by default; see DefaultMediaMaxParticipants.
		Beeper:   BeeperConfig{MediaMaxParticipants: DefaultMediaMaxParticipants},
		Matrix:   MatrixConfig{MediaMaxParticipants: DefaultMediaMaxParticipants},
		Slack:    SlackConfig{MediaMaxParticipants: DefaultMediaMaxParticipants},
		Inline:   InlineConfig{MediaMaxParticipants: DefaultMediaMaxParticipants},
		Discord:  DiscordConfig{MediaMaxParticipants: DefaultMediaMaxParticipants},
		Teams:    TeamsConfig{MediaMaxParticipants: DefaultMediaMaxParticipants},
		IMessage: IMessageConfig{MediaMaxParticipants: DefaultMediaMaxParticipants},
	}
	cfg.Vector.ApplyDefaults()
	cfg.resolveCredentialPaths()
	cfg.Server.ApplyDefaults()
	cfg.Discord.ApplyDefaults()
	cfg.Web.ApplyDefaults()
	cfg.Integrations.Tasks.ApplyDefaults()
	cfg.Integrations.Kata.ApplyDefaults()
	cfg.Activity.ApplyDefaults()
	cfg.People.Sweep.ApplyDefaults()
	cfg.People.Enrichment.ApplyDefaults()
	cfg.People.IdentityScoring.ApplyDefaults()
	cfg.People.Tiers = persontiers.DefaultConfig()
	return cfg
}

// ConfigPath resolves the path selected by --config or --home even before
// the file exists. An empty home uses MSGVAULT_HOME or the default directory.
// The home directory can come from this path, so a relative one becomes absolute.
func ConfigPath(path, home string) string {
	if path != "" {
		return expandHomePath(path)
	}
	if home == "" {
		home = DefaultHome()
	}
	return filepath.Join(expandHomePath(home), "config.toml")
}

// loadWithOverrides reads the configuration from the specified file.
// If path is empty, uses the default location (~/.msgvault/config.toml),
// which is optional (missing file returns defaults).
// If path is explicitly provided, the file must exist.
//
// homeDir overrides the home directory (equivalent to MSGVAULT_HOME).
// When set, config.toml is loaded from homeDir unless path is also set.
func loadWithOverrides(path, homeDir string, overrides RuntimeOverrides) (*Config, error) {
	explicit := path != ""

	cfg := NewDefaultConfig()

	// --home overrides the default home directory, just like MSGVAULT_HOME.
	if homeDir != "" {
		homeDir = expandHomePath(homeDir)
		cfg.HomeDir = homeDir
		cfg.Data.DataDir = homeDir
	}

	path = ConfigPath(path, cfg.HomeDir)

	if _, err := os.Stat(path); os.IsNotExist(err) {
		if explicit {
			return nil, fmt.Errorf("config file not found: %s", path)
		}
		// Default config file is optional; runtime controls still apply.
		cfg.configPath = path
		cfg.resolveCredentialPaths()
		if err := cfg.applyRuntimeOverrides(overrides); err != nil {
			return nil, err
		}
		cfg.deferDaemonError(cfg.Server.Validate())
		return cfg, nil
	}
	content, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read config: %w", err)
	}
	return decodeConfig(cfg, path, explicit, homeDir != "", content, &overrides)
}

// LoadConfigFile decodes the exact bytes captured by ReadConfigFile. Relative
// paths resolve against the operator-specified logical path, matching daemon
// startup even when that path is a symlink to a target in another directory.
func LoadConfigFile(snapshot ConfigFile, homeDir string) (*Config, error) {
	return loadConfigFile(snapshot, homeDir, nil)
}

// LoadConfigFileWithOverrides decodes the captured TOML bytes and applies
// runtime environment and explicit overrides before validating the result.
func LoadConfigFileWithOverrides(
	snapshot ConfigFile,
	homeDir string,
	overrides RuntimeOverrides,
) (*Config, error) {
	return loadConfigFile(snapshot, homeDir, &overrides)
}

// ReloadConfigFile returns the captured config with the original CLI overrides,
// so a flag that masked an environment value at startup still takes precedence.
func (c *Config) ReloadConfigFile(snapshot ConfigFile) (*Config, error) {
	return LoadConfigFileWithOverrides(snapshot, c.HomeDir, c.runtimeConfigState.flags)
}

// ReloadClientConfigFile preserves startup flags while deferring daemon-only
// validation errors, just as LoadClientWithOverrides does.
func (c *Config) ReloadClientConfigFile(snapshot ConfigFile) (*Config, error) {
	return loadConfigFileLenient(snapshot, c.HomeDir, &c.runtimeConfigState.flags)
}

func loadConfigFile(snapshot ConfigFile, homeDir string, overrides *RuntimeOverrides) (*Config, error) {
	cfg, err := loadConfigFileLenient(snapshot, homeDir, overrides)
	if err != nil {
		return nil, err
	}
	return cfg.requireDaemonValid()
}

// LoadClientConfigFile decodes a captured snapshot for read-only use by a
// client command. Like LoadClientWithOverrides, it records invalid daemon-only
// settings in DaemonConfigError instead of failing.
func LoadClientConfigFile(snapshot ConfigFile, homeDir string) (*Config, error) {
	return loadConfigFileLenient(snapshot, homeDir, nil)
}

func loadConfigFileLenient(snapshot ConfigFile, homeDir string, overrides *RuntimeOverrides) (*Config, error) {
	cfg := NewDefaultConfig()
	if homeDir != "" {
		homeDir = expandHomePath(homeDir)
		cfg.HomeDir = homeDir
		cfg.Data.DataDir = homeDir
	}
	decodePath := snapshot.LogicalPath
	if decodePath == "" {
		decodePath = snapshot.Path
	}
	if !snapshot.Exists {
		if homeDir == "" && decodePath != "" {
			cfg.HomeDir = filepath.Dir(decodePath)
			cfg.Data.DataDir = cfg.HomeDir
		}
		cfg.configPath = decodePath
		cfg.resolveCredentialPaths()
		if overrides != nil {
			if err := cfg.applyRuntimeOverrides(*overrides); err != nil {
				return nil, err
			}
			cfg.deferDaemonError(cfg.Server.Validate())
		}
		return cfg, nil
	}
	return decodeConfig(cfg, decodePath, true, homeDir != "", snapshot.Content, overrides)
}

// tomlKeyDefinedFold reports whether metadata defines a key matching path
// case-insensitively, matching BurntSushi/toml's struct field decoding.
func tomlKeyDefinedFold(metadata toml.MetaData, table, name string) bool {
	for _, key := range metadata.Keys() {
		if tomlKeyMatchesFold(key, table, name) {
			return true
		}
	}
	return false
}

func tomlKeyMatchesFold(key toml.Key, table, name string) bool {
	return len(key) == 2 && strings.EqualFold(key[0], table) && strings.EqualFold(key[1], name)
}

func decodeConfig(cfg *Config, path string, explicit, homeOverride bool, content []byte, overrides *RuntimeOverrides) (*Config, error) {
	cfg.configPath = path

	// When --config points to a custom location without --home,
	// derive HomeDir and default DataDir from the config file's parent
	// directory so that tokens, database, attachments, etc. live alongside
	// the config.
	if explicit && !homeOverride {
		cfg.HomeDir = filepath.Dir(path)
		cfg.Data.DataDir = cfg.HomeDir
	}

	// Multimodal and reranker credential defaults depend on the decoded endpoint.
	// Reset these sections so custom endpoints do not inherit a hosted
	// provider's default key environment variable.
	cfg.Vector.Multimodal = vector.MultimodalConfig{}
	cfg.Vector.Rerank = vector.RerankConfig{}
	// Embedding transport defaults depend on the decoded endpoint selection.
	cfg.Vector.Embeddings.BatchSize = 0
	cfg.Vector.Embeddings.Timeout = 0
	// People-sweep provider defaults include a generated profile. Decode into
	// an empty section so ApplyDefaults only fills it when the file defines
	// no profiles of its own.
	cfg.People.Sweep = peoplesweep.Config{}
	// Cleared so a value after decoding is one the file sets. ApplyDefaults
	// restores UTC.
	cfg.Activity.Timezone = ""
	metadata, err := toml.Decode(string(content), cfg)
	if err != nil {
		if strings.Contains(err.Error(), "invalid escape") ||
			strings.Contains(err.Error(), "hexadecimal digits after") {
			return nil, fmt.Errorf("decode config: %w -- hint: Windows paths in TOML must use "+
				"forward slashes (C:/Games/msgvault) or single quotes ('C:\\Games\\msgvault')", err)
		}
		return nil, fmt.Errorf("decode config: %w", err)
	}
	cfg.Vector.EnabledSet = tomlKeyDefinedFold(metadata, "vector", "enabled")
	cfg.MultimodalConfigured = metadata.IsDefined("vector", "multimodal")
	activityTimezoneSet := cfg.Activity.Timezone != ""
	if cfg.Vector.Enabled && !metadata.IsDefined("vector", "multimodal", "provider") &&
		!metadata.IsDefined("vector", "multimodal", "capabilities_file") &&
		!metadata.IsDefined("vector", "multimodal", "endpoint") &&
		!metadata.IsDefined("vector", "multimodal", "api_key_env") &&
		!metadata.IsDefined("vector", "multimodal", "model") &&
		cfg.Vector.Multimodal.ConfiguredImages() && !cfg.Vector.Multimodal.ConfiguredAnimatedGIFs() &&
		(cfg.Vector.Multimodal.IncludeVideo == nil || !*cfg.Vector.Multimodal.IncludeVideo) {
		cfg.Vector.Multimodal.Provider = "builtin"
		if !metadata.IsDefined("vector", "multimodal", "enabled") {
			cfg.Vector.Multimodal.Enabled = true
		}
	}
	if cfg.Vector.Multimodal.Provider == "builtin" && cfg.Vector.Multimodal.Enabled && !metadata.IsDefined("vector", "multimodal", "schedule") {
		cfg.Vector.Multimodal.Schedule = cfg.Vector.Embed.Schedule
		if cfg.Vector.Multimodal.Schedule.Cron == "" && !cfg.Vector.Multimodal.Schedule.RunAfterSync {
			cfg.Vector.Multimodal.Schedule.Cron = "*/15 * * * *"
			cfg.Vector.Multimodal.Schedule.RunAfterSync = true
		}
	}
	if metadata.IsDefined("server", "bind_addr") {
		cfg.bindSource = path
	}
	if metadata.IsDefined("people", "identity_scoring", "minimum_probability") &&
		cfg.People.IdentityScoring.MinimumProbability == 0 {
		cfg.deferDaemonError(errors.New("people.identity_scoring.minimum_probability must be at least 0.80 and less than 1.00"))
	}
	if metadata.IsDefined("people", "identity_scoring", "batch_size") &&
		cfg.People.IdentityScoring.BatchSize == 0 {
		cfg.deferDaemonError(errors.New("people.identity_scoring.batch_size must be between 1 and 100"))
	}
	cfg.People.Sweep.ApplyDefaults()
	if metadata.IsDefined("attachments", "documents") && !warnedRemovedDocuments.Swap(true) {
		slog.Warn("[attachments.documents] was removed; delete it and set [integrations.docbank] document_profile, see the Docbank section of docs/configuration.md; for Mistral run docbank processing probe --profile <name> --seeds <dir> (Docbank v0.17.0 or later)")
	}
	for _, key := range metadata.Undecoded() {
		if len(key) > 0 && (key[0] == "facebook_messages" || key[0] == "instagram_messages") {
			return nil, fmt.Errorf("unknown Meta inbox config key %q", key.String())
		}
		if len(key) > 0 && key[0] == "meta_webhooks" {
			return nil, fmt.Errorf("unknown Meta webhooks config key %q", key.String())
		}
		if len(key) > 0 && key[0] == "instagram_comments" {
			return nil, fmt.Errorf("unknown Instagram comments config key %q", key.String())
		}
		if len(key) > 0 && key[0] == "facebook_comments" {
			return nil, fmt.Errorf("unknown Facebook comments config key %q", key.String())
		}
		if len(key) > 0 && key[0] == "chatwoot" {
			return nil, fmt.Errorf("unknown Chatwoot config key %q", key.String())
		}
		if key.String() == "carddav.password" {
			cfg.deferDaemonError(errors.New("[carddav] password is not allowed in config; store it in tokens/carddav.json"))
		}
		if len(key) >= 3 && key[0] == "carddav_connections" && key[2] == "password" {
			cfg.deferDaemonError(errors.New("carddav_connections passwords are not allowed in config; store them in private connection token files"))
		}
		if strings.HasPrefix(key.String(), "people.identity_scoring.") {
			cfg.deferDaemonError(fmt.Errorf("unknown people.identity_scoring config key %q", key.String()))
		}
		if strings.HasPrefix(key.String(), "people.tiers.") {
			cfg.deferDaemonError(fmt.Errorf("%w: unknown people.tiers config key %q", persontiers.ErrInvalidConfig, key.String()))
		}
		if strings.HasPrefix(key.String(), "imap.drafts.") {
			cfg.deferDaemonError(fmt.Errorf("unknown IMAP draft config key %q", key.String()))
		}
		if strings.HasPrefix(key.String(), "gmail.drafts.") {
			cfg.deferDaemonError(fmt.Errorf("unknown Gmail draft config key %q", key.String()))
		}
		if strings.HasPrefix(key.String(), "beeper.drafts.") {
			cfg.deferDaemonError(fmt.Errorf("unknown Beeper draft config key %q", key.String()))
		}
	}
	cfg.normalizeFastmailSources(fastmailSourceIDConfigured(content))
	cfg.deferDaemonError(cfg.validateFastmailSources())
	cfg.deferDaemonError(cfg.validateDraftSources(content))

	// Expand ~ in paths
	cfg.Data.DataDir = expandPath(cfg.Data.DataDir)
	cfg.Data.ExportDir = expandPath(cfg.Data.ExportDir)
	cfg.Log.Dir = expandPath(cfg.Log.Dir)
	cfg.OAuth.ClientSecrets = expandPath(cfg.OAuth.ClientSecrets)
	cfg.OAuth.ServiceAccountKey = expandPath(cfg.OAuth.ServiceAccountKey)
	cfg.Vector.DBPath = expandPath(cfg.Vector.DBPath)
	cfg.Vector.Multimodal.CapabilitiesFile = expandPath(cfg.Vector.Multimodal.CapabilitiesFile)
	cfg.IMessage.DBPath = expandPath(cfg.IMessage.DBPath)
	cfg.Matrix.WhatsAppBridgeDB = expandPath(cfg.Matrix.WhatsAppBridgeDB)
	for i := range cfg.WhatsAppApple {
		cfg.WhatsAppApple[i].Path = expandPath(cfg.WhatsAppApple[i].Path)
		if !cfg.WhatsAppApple[i].Enabled {
			continue
		}
		if !strings.HasPrefix(cfg.WhatsAppApple[i].Phone, "+") {
			cfg.deferDaemonError(fmt.Errorf("whatsapp_apple[%d].phone must start with +", i))
		}
	}
	cfg.Backup.Repo = expandPath(cfg.Backup.Repo)
	for i := range cfg.SynctechSMS.Sources {
		cfg.SynctechSMS.Sources[i].Path = expandPath(cfg.SynctechSMS.Sources[i].Path)
	}
	for i := range cfg.Hex {
		dir, err := absoluteHexDir(cfg.Hex[i].MeetingsDir, cfg.HomeDir)
		if err != nil {
			return nil, fmt.Errorf("resolve Hex meetings_dir: %w", err)
		}
		cfg.Hex[i].resolvedMeetingsDir = dir
	}
	for i := range cfg.Muesli {
		cfg.Muesli[i].DBPath = expandPath(cfg.Muesli[i].DBPath)
		cfg.Muesli[i].ContactsPath = expandPath(cfg.Muesli[i].ContactsPath)
	}
	for name, app := range cfg.OAuth.Apps {
		app.ClientSecrets = expandPath(app.ClientSecrets)
		app.ServiceAccountKey = expandPath(app.ServiceAccountKey)
		cfg.OAuth.Apps[name] = app
	}

	// Resolve relative database paths against the absolute config directory
	// regardless of --home or working directory, so each run opens the same
	// archive and Save() does not rewrite a relative path twice.
	configDir := cfg.HomeDir
	if path != "" {
		configDir = filepath.Dir(path)
	}
	if absDir, err := filepath.Abs(configDir); err == nil {
		configDir = absDir
	}
	cfg.Data.DatabaseURL = resolveDatabaseURL(cfg.Data.DatabaseURL, configDir)

	// When --config is used, resolve relative paths against the config file's
	// directory so behavior doesn't depend on the working directory.
	if explicit {
		cfg.Data.DataDir = resolveRelative(cfg.Data.DataDir, cfg.HomeDir)
		cfg.Data.ExportDir = resolveRelative(cfg.Data.ExportDir, cfg.HomeDir)
		cfg.Log.Dir = resolveRelative(cfg.Log.Dir, cfg.HomeDir)
		cfg.OAuth.ClientSecrets = resolveRelative(cfg.OAuth.ClientSecrets, cfg.HomeDir)
		cfg.OAuth.ServiceAccountKey = resolveRelative(cfg.OAuth.ServiceAccountKey, cfg.HomeDir)
		cfg.Vector.DBPath = resolveRelative(cfg.Vector.DBPath, cfg.HomeDir)
		cfg.Vector.Multimodal.CapabilitiesFile = resolveRelative(cfg.Vector.Multimodal.CapabilitiesFile, cfg.HomeDir)
		cfg.IMessage.DBPath = resolveRelative(cfg.IMessage.DBPath, cfg.HomeDir)
		cfg.Matrix.WhatsAppBridgeDB = resolveRelative(cfg.Matrix.WhatsAppBridgeDB, cfg.HomeDir)
		for i := range cfg.WhatsAppApple {
			cfg.WhatsAppApple[i].Path = resolveRelative(cfg.WhatsAppApple[i].Path, cfg.HomeDir)
		}
		cfg.Backup.Repo = resolveRelative(cfg.Backup.Repo, cfg.HomeDir)
		for i := range cfg.Muesli {
			cfg.Muesli[i].DBPath = resolveRelative(cfg.Muesli[i].DBPath, cfg.HomeDir)
			cfg.Muesli[i].ContactsPath = resolveRelative(cfg.Muesli[i].ContactsPath, cfg.HomeDir)
		}
		for name, app := range cfg.OAuth.Apps {
			app.ClientSecrets = resolveRelative(app.ClientSecrets, cfg.HomeDir)
			app.ServiceAccountKey = resolveRelative(app.ServiceAccountKey, cfg.HomeDir)
			cfg.OAuth.Apps[name] = app
		}
	}

	// Re-apply numeric defaults over any zero-valued vector fields that
	// survived decode (e.g. `max_retries = 0` or an omitted timeout).
	// Preprocess booleans are *bool so pointer-nil still means "default";
	// an explicit false in the file stays false.
	if err := cfg.validateConversationPolicy(); err != nil {
		return nil, err
	}
	cfg.Vector.ApplyDefaults()
	if err := cfg.Vector.Validate(); err != nil {
		return nil, fmt.Errorf("vector config: %w", err)
	}
	cfg.resolveCredentialPaths()
	if overrides != nil {
		if err := cfg.applyRuntimeOverrides(*overrides); err != nil {
			return nil, err
		}
	}
	cfg.Server.ApplyDefaults()
	cfg.Discord.ApplyDefaults()
	seen := make(map[string]int, len(cfg.RelayedSenders))
	for i, rule := range cfg.RelayedSenders {
		if !mime.ValidateRelayedSenderRule(rule) {
			return nil, fmt.Errorf("relayed_senders[%d]: invalid address, header, or identifier type", i)
		}
		key := strings.ToLower(rule.Address)
		if j, ok := seen[key]; ok {
			return nil, fmt.Errorf("relayed_senders[%d]: address duplicates relayed_senders[%d]", i, j)
		}
		seen[key] = i
	}
	if err := cfg.OAuth.Validate(); err != nil {
		return nil, fmt.Errorf("oauth: %w", err)
	}
	if err := cfg.Server.validateDaemonAutoRestart(); err != nil {
		return nil, err
	}
	cfg.deferDaemonError(cfg.Server.validateDaemonSettings())
	cfg.deferDaemonError(cfg.Sync.Validate())
	for _, acc := range cfg.ScheduledAccounts() {
		if err := cronexpr.Validate(acc.Schedule); err != nil {
			cfg.deferDaemonError(fmt.Errorf("invalid schedule %q for account %q: %w", acc.Schedule, acc.Email, err))
		}
	}
	cfg.validateScheduledSourceCronExprs()
	cfg.Analytics.ApplyDefaults()
	if err := cfg.Analytics.Validate(); err != nil {
		return nil, err
	}
	cfg.Web.ApplyDefaults()
	cfg.deferDaemonError(cfg.Web.Validate())
	cfg.Search.ApplyDefaults()
	if err := cfg.Search.Validate(); err != nil {
		return nil, err
	}
	if !ValidCardDAVProvider(cfg.CardDAV.Provider) {
		cfg.deferDaemonError(errors.New("carddav.provider must be empty, \"google\" or \"microsoft\""))
	}
	_, _, err = cfg.CardDAV.TrustedDestination()
	cfg.deferDaemonError(err)
	cfg.deferDaemonError(cfg.validateCardDAVConnections())
	cfg.deferDaemonError(cfg.validateCalDAV())
	cfg.deferDaemonError(cfg.EmailPush.Validate())
	cfg.Integrations.Tasks.ApplyDefaults()
	cfg.deferDaemonError(cfg.Integrations.Tasks.Validate("tasks"))
	cfg.Integrations.Kata.ApplyDefaults()
	cfg.deferDaemonError(cfg.Integrations.Kata.Validate("kata"))
	cfg.Integrations.Docbank.DocumentProfile = strings.TrimSpace(cfg.Integrations.Docbank.DocumentProfile)
	cfg.deferDaemonError(cfg.Integrations.Docbank.validate())
	cfg.Activity.ApplyDefaults()
	if err := cfg.Activity.Validate(); err != nil {
		return nil, err
	}
	if activityTimezoneSet {
		cfg.dayLocation, _ = time.LoadLocation(cfg.Activity.Timezone) // Validate loaded it.
	}
	if err := cfg.People.Sweep.Validate(); err != nil {
		return nil, err
	}
	cfg.People.Enrichment.ApplyDefaults()
	cfg.People.IdentityScoring.ApplyDefaults()
	cfg.deferDaemonError(cfg.People.IdentityScoring.Validate())
	cfg.deferDaemonError(cfg.People.Tiers.Validate())
	if err := cfg.Backup.Validate(); err != nil {
		return nil, err
	}
	if err := cfg.validateMediaPolicies(); err != nil {
		return nil, err
	}
	if err := cfg.validateInlineAccounts(); err != nil {
		return nil, err
	}
	cfg.applySynctechSMSDefaults()
	cfg.applyGCalDefaults()
	if err := cfg.validateChatwootSources(); err != nil {
		return nil, err
	}
	if err := cfg.Parcel.normalize(); err != nil {
		return nil, err
	}
	if err := cfg.GitHub.validate(); err != nil {
		return nil, err
	}
	if err := cfg.validateMetaWebhooks(); err != nil {
		return nil, err
	}
	if err := cfg.validateFacebookCommentsSources(); err != nil {
		return nil, err
	}
	if err := cfg.validateInstagramCommentsSources(); err != nil {
		return nil, err
	}
	cfg.applyMeetingSourceDefaults()
	if err := cfg.validateMeetingSources(); err != nil {
		return nil, err
	}

	return cfg, nil
}

type draftSelector struct {
	SourceID *int64 `toml:"source_id"`
}

func (c *Config) validateDraftSources(content []byte) error {
	var raw struct {
		SenderAuth struct {
			Sources []draftSelector `toml:"sources"`
		} `toml:"sender_auth"`
		IMAP struct {
			Drafts []draftSelector `toml:"drafts"`
		} `toml:"imap"`
		Gmail struct {
			Drafts []draftSelector `toml:"drafts"`
		} `toml:"gmail"`
		Beeper struct {
			Drafts []draftSelector `toml:"drafts"`
		} `toml:"beeper"`
	}
	_, _ = toml.Decode(string(content), &raw)
	if err := validateDraftSelectors("imap.drafts", c.IMAP.Drafts, raw.IMAP.Drafts,
		func(d IMAPDraftSource) int64 { return d.SourceID }, validateIMAPDraftMailbox); err != nil {
		return err
	}
	if err := validateDraftSelectors("gmail.drafts", c.Gmail.Drafts, raw.Gmail.Drafts,
		func(d GmailDraftSource) int64 { return d.SourceID }, nil); err != nil {
		return err
	}
	if err := validateDraftSelectors("beeper.drafts", c.Beeper.Drafts, raw.Beeper.Drafts,
		func(d GmailDraftSource) int64 { return d.SourceID }, nil); err != nil {
		return err
	}
	return validateDraftSelectors("sender_auth.sources", c.SenderAuth.Sources, raw.SenderAuth.Sources,
		func(s SenderAuthSource) int64 { return s.SourceID }, func(s SenderAuthSource) error {
			if len(s.TrustedAuthservIDs) == 0 {
				return errors.New("trusted_authserv_ids must contain at least one ID")
			}
			for _, id := range s.TrustedAuthservIDs {
				if id == "" || strings.ContainsFunc(id, unicode.IsSpace) {
					return errors.New("trusted_authserv_ids must be nonblank and contain no whitespace")
				}
			}
			return nil
		})
}

func validateDraftSelectors[T any](section string, entries []T, raw []draftSelector, sourceID func(T) int64, check func(T) error) error {
	seen := make(map[int64]struct{}, len(entries))
	for i, entry := range entries {
		id := sourceID(entry)
		if i >= len(raw) || raw[i].SourceID == nil {
			return fmt.Errorf("[[%s]] entry %d: source_id is required", section, i+1)
		}
		if id <= 0 {
			return fmt.Errorf("[[%s]] entry %d: source_id must be positive", section, i+1)
		}
		if _, ok := seen[id]; ok {
			return fmt.Errorf("[[%s]] entry %d: duplicate source_id selector %d", section, i+1, id)
		}
		seen[id] = struct{}{}
		if check != nil {
			if err := check(entry); err != nil {
				return fmt.Errorf("[[%s]] entry %d: %w", section, i+1, err)
			}
		}
	}
	return nil
}

func validateIMAPDraftMailbox(d IMAPDraftSource) error {
	if !utf8.ValidString(d.Mailbox) || strings.TrimSpace(d.Mailbox) == "" {
		return errors.New("mailbox must be nonblank UTF-8")
	}
	if strings.ContainsAny(d.Mailbox, "\x00\r\n") {
		return errors.New("mailbox contains control characters")
	}
	return nil
}

func fastmailSourceIDConfigured(content []byte) []bool {
	var raw struct {
		Fastmail []struct {
			SourceID *int64 `toml:"source_id"`
		} `toml:"fastmail"`
	}
	_, _ = toml.Decode(string(content), &raw)
	configured := make([]bool, len(raw.Fastmail))
	for i := range raw.Fastmail {
		configured[i] = raw.Fastmail[i].SourceID != nil
	}
	return configured
}

// normalizeFastmailSources trims selectors and records which entries set
// source_id, for every entry, so validation has no order-dependent side effects.
func (c *Config) normalizeFastmailSources(sourceIDConfigured []bool) {
	for i := range c.Fastmail {
		source := &c.Fastmail[i]
		source.Account = strings.TrimSpace(source.Account)
		source.sourceIDConfigured = i < len(sourceIDConfigured) && sourceIDConfigured[i]
	}
}

func (c *Config) validateFastmailSources() error {
	seenAccounts := []string{}
	seenSourceIDs := map[int64]bool{}
	for i := range c.Fastmail {
		source := &c.Fastmail[i]
		if source.sourceIDConfigured && source.SourceID <= 0 {
			return fmt.Errorf("[[fastmail]] entry %d: source_id must be positive", i+1)
		}
		if _, err := source.Selector(); err != nil {
			return fmt.Errorf("[[fastmail]] entry %d: %w", i+1, err)
		}
		if source.APIToken == "" {
			return fmt.Errorf("[[fastmail]] entry %d: api_token is required", i+1)
		}
		if source.SourceID > 0 {
			if seenSourceIDs[source.SourceID] {
				return fmt.Errorf("[[fastmail]] entry %d: duplicate source_id selector %d", i+1, source.SourceID)
			}
			seenSourceIDs[source.SourceID] = true
			continue
		}
		if slices.ContainsFunc(seenAccounts, func(account string) bool {
			return strings.EqualFold(account, source.Account)
		}) {
			return fmt.Errorf("[[fastmail]] entry %d: duplicate account selector %q", i+1, source.Account)
		}
		seenAccounts = append(seenAccounts, source.Account)
	}
	return nil
}

// FastmailSourceStore is the complete source-listing surface required to
// resolve an account selector without losing duplicate-source ambiguity.
type FastmailSourceStore interface {
	ListSources(sourceType string) ([]*store.Source, error)
}

// ErrFastmailSourceLookup marks infrastructure failures while resolving
// [[fastmail]] configuration, as opposed to configuration errors.
var ErrFastmailSourceLookup = errors.New("fastmail source lookup failed")

// FastmailSourceFor returns a copy of the optional Fastmail configuration for
// sourceID. Account selectors are resolved against every archive source so a
// duplicate identifier or display name cannot silently attach one provider
// inventory to multiple ingestion sources. Explicit source ID entries take
// precedence over account matches.
func (c *Config) FastmailSourceFor(st FastmailSourceStore, sourceID int64) (*FastmailSource, error) {
	if err := c.validateFastmailSources(); err != nil {
		return nil, err
	}
	if st == nil {
		return nil, errors.New("fastmail source lookup requires a source store")
	}
	if sourceID <= 0 {
		return nil, errors.New("fastmail source lookup requires a positive source ID")
	}
	sources, err := st.ListSources("")
	if err != nil {
		return nil, fmt.Errorf("%w: list sources for Fastmail configuration: %w", ErrFastmailSourceLookup, err)
	}
	var source *store.Source
	for _, candidate := range sources {
		if candidate != nil && candidate.ID == sourceID {
			source = candidate
			break
		}
	}
	if source == nil {
		return nil, fmt.Errorf("fastmail source lookup: source %d not found", sourceID)
	}
	for i := range c.Fastmail {
		configured := c.Fastmail[i]
		if configured.SourceID > 0 && configured.SourceID == sourceID {
			return &configured, nil
		}
	}

	var matched *FastmailSource
	for i := range c.Fastmail {
		configured := c.Fastmail[i]
		if configured.SourceID > 0 {
			continue
		}
		account := strings.TrimSpace(configured.Account)
		if account == "" {
			continue
		}
		if !fastmailAccountMatchesSource(account, source) {
			continue
		}
		matchingSources := 0
		for _, candidate := range sources {
			if candidate != nil && fastmailAccountMatchesSource(account, candidate) {
				matchingSources++
			}
		}
		if matchingSources > 1 {
			return nil, fmt.Errorf(
				"fastmail account selector %q matches multiple sources; configure source_id",
				account,
			)
		}
		if matched != nil {
			return nil, fmt.Errorf("ambiguous Fastmail configuration for source %d", sourceID)
		}
		matched = &configured
	}
	return matched, nil
}

func fastmailAccountMatchesSource(account string, source *store.Source) bool {
	return strings.EqualFold(account, source.Identifier) ||
		(source.DisplayName.Valid && strings.EqualFold(account, source.DisplayName.String))
}

func (c *Config) applySynctechSMSDefaults() {
	for i := range c.SynctechSMS.Sources {
		src := &c.SynctechSMS.Sources[i]
		if src.Backend == "" {
			src.Backend = "local"
		}
		if !src.IncludeSMS && !src.IncludeMMS && !src.IncludeCalls {
			src.IncludeSMS = true
			src.IncludeMMS = true
			src.IncludeCalls = true
		}
		if src.StableAfter == "" {
			src.StableAfter = "10m"
		}
	}
}

func isURLStyleDSN(trimmed string) bool {
	if scheme, ok := sqliteutil.HasURLScheme(trimmed); ok && !strings.EqualFold(scheme, "file") {
		return true
	}
	return strings.HasPrefix(trimmed, "file:") || strings.HasPrefix(trimmed, ":memory:")
}

// DatabaseDSN returns the database connection string or file path.
func (c *Config) DatabaseDSN() string {
	if trimmed := strings.TrimSpace(c.Data.DatabaseURL); trimmed != "" {
		if isURLStyleDSN(trimmed) {
			return trimmed
		}
		return c.Data.DatabaseURL
	}
	path := filepath.Join(c.Data.DataDir, "msgvault.db")
	if strings.ContainsAny(path, "?#") {
		return sqliteutil.FileURI(path)
	}
	return path
}

// DatabaseLabel returns the database location for output and logs. A server URL
// or libpq keyword DSN loses its password and options.
func (c *Config) DatabaseLabel() string {
	return sqliteutil.RedactDatabaseDSN(c.DatabaseDSN())
}

// DatabasePath returns the on-disk SQLite filesystem path for backup
// operations (VACUUM INTO, copies). It accepts the plain filesystem
// path and the SQLite "file:" URI form, decoding any percent-encoded
// bytes (e.g. "file:/var/lib/my%20vault.db" -> "/var/lib/my vault.db")
// and dropping the URI query string. Returns an error for non-file
// DSNs (e.g. "postgres://..." or "host=..."), which the SQLite-only backup
// helpers cannot operate on.
func (c *Config) DatabasePath() (string, error) {
	dsn := c.DatabaseDSN()
	if sqliteutil.IsPostgresDSN(dsn) || sqliteutil.ValidateSQLiteDSN(dsn) != nil {
		// postgres://, host=..., mysql://, etc. — non-file DSN; backup is
		// SQLite-specific and the caller can't operate on these.
		return "", fmt.Errorf(
			"backup operations require a SQLite filesystem DSN; "+
				"got non-file DSN %q (set [data].database_url to a "+
				"plain filesystem path or file: URI)", c.DatabaseLabel(),
		)
	}
	_, path, err := sqliteutil.ResolveDSN(dsn)
	return path, err
}

func (c *Config) validateScheduledSourceCronExprs() {
	check := func(kind, name, schedule string) {
		if schedule == "" {
			return
		}
		if err := cronexpr.Validate(schedule); err != nil {
			if name != "" {
				c.deferDaemonError(fmt.Errorf("invalid schedule %q for %s %q: %w", schedule, kind, name, err))
			} else {
				c.deferDaemonError(fmt.Errorf("invalid schedule %q for %s: %w", schedule, kind, err))
			}
		}
	}
	if c.Feeds.Enabled {
		check("feeds", "", c.Feeds.Schedule)
	}
	if c.GitHub.Enabled {
		check("github", "", c.GitHub.Schedule)
	}
	for _, src := range c.ScheduledWhatsAppAppleSources() {
		check("whatsapp_apple", src.Name, src.Schedule)
	}
}

// AttachmentsDir returns the path to the attachments directory.
func (c *Config) AttachmentsDir() string {
	return filepath.Join(c.Data.DataDir, "attachments")
}

// ExportDir returns the directory used for user-requested file exports.
func (c *Config) ExportDir() string {
	if c.Data.ExportDir != "" {
		return c.Data.ExportDir
	}
	return filepath.Join(c.Data.DataDir, "exports")
}

// TokensDir returns the path to the OAuth tokens directory.
func (c *Config) TokensDir() string {
	return filepath.Join(c.Data.DataDir, "tokens")
}

// AnalyticsDir returns the path to the Parquet analytics directory.
func (c *Config) AnalyticsDir() string {
	return filepath.Join(c.Data.DataDir, "analytics")
}

// LogsDir returns the path to the logs directory. Uses [log].dir
// from config when set; otherwise falls back to <data_dir>/logs.
func (c *Config) LogsDir() string {
	if c.Log.Dir != "" {
		return c.Log.Dir
	}
	return filepath.Join(c.Data.DataDir, "logs")
}

// EnsureHomeDir creates the msgvault home directory if it doesn't exist.
func (c *Config) EnsureHomeDir() error {
	return fileutil.SecureMkdirAll(c.HomeDir, 0700)
}

// ConfigFilePath returns the path to the config file.
// If a config was loaded (including via --config), returns the actual path used.
// Otherwise returns the default location based on HomeDir.
func (c *Config) ConfigFilePath() string {
	if c.configPath != "" {
		return c.configPath
	}
	return filepath.Join(c.HomeDir, "config.toml")
}

// Save writes the current configuration to disk atomically.
// Uses temp file + rename to prevent partial writes on crash.
// Enforces 0600 permissions regardless of existing file mode.
// Values still matching runtime overrides are not persisted. Use EditConfigFile
// for explicit assignments, including values equal to an active override.
func (c *Config) Save() error {
	return c.saveWithHooks(configSaveHooks{})
}

// ErrSaveRefused marks a save that would rewrite a file the daemon cannot load.
var ErrSaveRefused = errors.New("refusing to save config")

func (c *Config) saveWithHooks(hooks configSaveHooks) error {
	// Saving re-encodes the decoded struct, which would drop unknown keys and
	// default explicit zeros in a file the daemon would reject.
	snapshot, err := ReadConfigFile(c.ConfigFilePath())
	if err != nil && !errors.Is(err, os.ErrNotExist) && !errors.Is(err, errConfigSymlinkTargetMissing) {
		return fmt.Errorf("%w: %w", ErrSaveRefused, err)
	}
	if err == nil && snapshot.Exists {
		if _, err := LoadConfigFile(snapshot, c.HomeDir); err != nil {
			return fmt.Errorf("%w: %w", ErrSaveRefused, err)
		}
	}
	// Ensure home directory exists
	if err := c.EnsureHomeDir(); err != nil {
		return fmt.Errorf("create config directory: %w", err)
	}
	if err := ensureConfigParentDirectories(c.ConfigFilePath()); err != nil {
		return err
	}
	path, pathRelease, err := prepareConfigSavePath(c.ConfigFilePath())
	if err != nil {
		return fmt.Errorf("validate config path: %w", err)
	}
	if pathRelease != nil {
		defer func() { _ = pathRelease() }()
	}

	dir := filepath.Dir(path)
	created, err := createConfigCandidate(dir)
	if err != nil {
		return fmt.Errorf("create temp config file: %w", err)
	}
	tmp, tmpPath := created.file, created.path

	// Clean up temp file on any failure path
	success := false
	defer func() {
		if !success {
			_ = tmp.Close()
			_ = created.cleanup()
		}
		if created.release != nil {
			_ = created.release()
		}
	}()

	if err := secureConfigCandidate(tmp, tmpPath, 0o600); err != nil {
		return fmt.Errorf("set config file permissions: %w", err)
	}

	persisted := *c
	c.runtimeConfigState.restore(&persisted)
	if err := toml.NewEncoder(tmp).Encode(&persisted); err != nil {
		return fmt.Errorf("encode config: %w", err)
	}

	if err := tmp.Sync(); err != nil {
		return fmt.Errorf("sync config file: %w", err)
	}

	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close config file: %w", err)
	}

	published, err := publishSavedConfig(tmpPath, path, created.retained, hooks)
	if published {
		// Publication transfers ownership of the candidate to the live config
		// immediately. A later recovery-file error must not run candidate cleanup.
		success = true
	}
	if err != nil {
		return fmt.Errorf("publish config file: %w", err)
	}

	success = true
	return nil
}

// ScheduledAccounts returns accounts with scheduling enabled.
func (c *Config) ScheduledAccounts() []AccountSchedule {
	var scheduled []AccountSchedule
	for _, acc := range c.Accounts {
		if acc.Enabled && acc.Schedule != "" {
			scheduled = append(scheduled, acc)
		}
	}
	return scheduled
}

// GetAccountSchedule returns the schedule for a specific account email.
// Returns nil if the account is not configured for scheduling.
// The returned value is a copy, so mutations won't affect the config.
func (c *Config) GetAccountSchedule(email string) *AccountSchedule {
	for i := range c.Accounts {
		if c.Accounts[i].Email == email {
			acc := c.Accounts[i]
			return &acc
		}
	}
	return nil
}

// BeeperConfig configures the Beeper Desktop archive source ([beeper] table).
// A single block, not a slice: the Beeper Desktop API is loopback-only, so
// there is exactly one instance per machine and the daemon must be co-located
// with it.
type BeeperConfig struct {
	MaxParticipants int `toml:"max_participants"`
	// URL is the Beeper Desktop API base URL. Empty means the default
	// loopback address (http://localhost:23373).
	URL string `toml:"url"`
	// Enabled gates the daemon scheduler job.
	Enabled bool `toml:"enabled"`
	// Schedule is a 5-field cron expression; empty = not daemon-scheduled.
	Schedule string `toml:"schedule"`
	// Events opts into live event hints for the successfully scheduled importer.
	Events bool `toml:"events"`
	// Accounts is an accountID include filter (empty = sync all accounts).
	Accounts []string `toml:"accounts"`
	// ExcludeAccounts skips specific accountIDs — e.g. ["whatsapp"] when the
	// native import-whatsapp path already archives that network.
	ExcludeAccounts []string `toml:"exclude_accounts"`
	// RateLimitQPS bounds request rate against the local Beeper Desktop app
	// (0 = default 20).
	RateLimitQPS float64 `toml:"rate_limit_qps"`
	// Media toggles attachment download (nil/absent = enabled).
	Media *bool `toml:"media"`
	// MaxMediaMB caps individual attachment downloads in MiB (0 = 250).
	MaxMediaMB int `toml:"max_media_mb"`
	// MediaScope is all, direct, or none (empty = all).
	MediaScope string `toml:"media_scope"`
	// MediaMaxParticipants caps eligible conversation membership (omitted =
	// DefaultMediaMaxParticipants; explicit 0 = no cap).
	MediaMaxParticipants int `toml:"media_max_participants"`
	// AccountsConfig holds per-Beeper-account media overrides.
	AccountsConfig map[string]MediaAccountConfig `toml:"accounts_config"`
	// Drafts lets the daemon write native chat drafts on these sources. The
	// entries have the same shape as [[gmail.drafts]].
	Drafts []GmailDraftSource `toml:"drafts"`
}

// MatrixConfig configures native Matrix archive sources ([matrix] table).
// Credentials and encryption keys live under the data directory, never here.
type MatrixConfig struct {
	Enabled              bool                          `toml:"enabled"`
	Schedule             string                        `toml:"schedule"`
	Rooms                []string                      `toml:"rooms"`
	ExcludeRooms         []string                      `toml:"exclude_rooms"`
	Media                *bool                         `toml:"media"`
	MaxMediaMB           int                           `toml:"max_media_mb"`
	MediaScope           string                        `toml:"media_scope"`
	MediaMaxParticipants int                           `toml:"media_max_participants"`
	AccountsConfig       map[string]MediaAccountConfig `toml:"accounts_config"`
	// WhatsAppBridgeDB is the SQLite database of a mautrix-whatsapp bridge
	// that the Matrix account uses. Its portal rooms are archived into
	// native whatsapp sources, one per bridge login, instead of as Matrix
	// rooms. Empty disables it.
	WhatsAppBridgeDB string `toml:"whatsapp_bridge_db"`
}

type TelegramConfig struct {
	Enabled      bool     `toml:"enabled"`
	Schedule     string   `toml:"schedule"`
	Chats        []string `toml:"chats"`
	ExcludeChats []string `toml:"exclude_chats"`
	Channels     bool     `toml:"channels"`
	// Media toggles media download (nil/absent = disabled).
	Media *bool `toml:"media"`
	// MaxMediaMB caps individual media downloads in MiB (0 = 8).
	MaxMediaMB int `toml:"max_media_mb"`
}

// MediaEnabled reports whether media download is on (default false).
func (t TelegramConfig) MediaEnabled() bool {
	return t.Media != nil && *t.Media
}

// MediaPolicy resolves the [telegram] media settings. Telegram has no scope
// or participant limit, so only media and max_media_mb apply.
func (t TelegramConfig) MediaPolicy() attachmentpolicy.Policy {
	media := t.MediaEnabled()
	return resolveMediaPolicy(&media, "", 0, t.MaxMediaMB, DefaultTelegramMaxMediaBytes, MediaAccountConfig{}, false)
}

// SlackConfig configures Slack workspace archive sources ([slack] table).
// One block covers every registered workspace: tokens are per-workspace
// files, so no per-workspace config entries are needed.
type SlackConfig struct {
	MaxParticipants int `toml:"max_participants"`
	// Enabled gates the daemon scheduler job.
	Enabled bool `toml:"enabled"`
	// Schedule is a 5-field cron expression; empty = not daemon-scheduled.
	Schedule string `toml:"schedule"`
	// Channels is a channel-name include filter (no "#"; empty = archive
	// every channel membership). Name filters never apply to DMs or group
	// DMs; DMs and GroupDMs select those.
	Channels []string `toml:"channels"`
	// ExcludeChannels skips specific channel names.
	ExcludeChannels []string `toml:"exclude_channels"`
	// PrivateChannels toggles private-channel sync (nil/absent = enabled).
	PrivateChannels *bool `toml:"private_channels"`
	// DMs toggles one-to-one DM sync (nil/absent = enabled).
	DMs *bool `toml:"dms"`
	// GroupDMs toggles group DM sync (nil/absent = enabled).
	GroupDMs *bool `toml:"group_dms"`
	// Media toggles file download (nil/absent = enabled).
	Media *bool `toml:"media"`
	// MaxMediaMB caps individual file downloads in MiB (0 = 250).
	MaxMediaMB int `toml:"max_media_mb"`
	// MediaScope is all, direct, or none (empty = all).
	MediaScope string `toml:"media_scope"`
	// MediaMaxParticipants caps eligible conversation membership (omitted =
	// DefaultMediaMaxParticipants; explicit 0 = no cap).
	MediaMaxParticipants int `toml:"media_max_participants"`
	// AccountsConfig holds per-workspace media overrides keyed by team ID.
	AccountsConfig map[string]MediaAccountConfig `toml:"accounts_config"`
}

// TeamsConfig configures provider-wide and per-account Teams media policy.
// MediaMaxParticipants follows the same omitted-versus-explicit-zero rule as
// the other providers.
type TeamsConfig struct {
	MaxParticipants      int                           `toml:"max_participants"`
	Media                *bool                         `toml:"media"`
	MediaScope           string                        `toml:"media_scope"`
	MediaMaxParticipants int                           `toml:"media_max_participants"`
	MaxMediaMB           int                           `toml:"max_media_mb"`
	AccountsConfig       map[string]MediaAccountConfig `toml:"accounts_config"`
}

// IMessageConfig configures scheduled imports and media limits for Messages.
// MediaMaxParticipants distinguishes omitted values from explicit zero.
type IMessageConfig struct {
	Enabled              bool   `toml:"enabled"`
	Schedule             string `toml:"schedule"`
	DBPath               string `toml:"db_path"`
	Me                   string `toml:"me"`
	MediaMaxParticipants int    `toml:"media_max_participants"`
	MaxMediaMB           int    `toml:"max_media_mb"`
}

// MediaEnabled reports whether file download is on (default true).
func (s SlackConfig) MediaEnabled() bool {
	return s.Media == nil || *s.Media
}

// PrivateChannelsEnabled reports whether private channels sync (default true).
func (s SlackConfig) PrivateChannelsEnabled() bool {
	return s.PrivateChannels == nil || *s.PrivateChannels
}

// DMsEnabled reports whether one-to-one DMs sync (default true).
func (s SlackConfig) DMsEnabled() bool {
	return s.DMs == nil || *s.DMs
}

// GroupDMsEnabled reports whether group DMs sync (default true).
func (s SlackConfig) GroupDMsEnabled() bool {
	return s.GroupDMs == nil || *s.GroupDMs
}

// MaxMediaBytes returns the per-file download cap in bytes (0 = importer default).
func (s SlackConfig) MaxMediaBytes() int64 {
	if s.MaxMediaMB > 0 {
		return int64(s.MaxMediaMB) << 20
	}
	return 0
}

// MediaEnabled reports whether attachment download is on (default true).
func (b BeeperConfig) MediaEnabled() bool {
	return b.Media == nil || *b.Media
}

// MaxMediaBytes returns the per-attachment download cap in bytes.
func (b BeeperConfig) MaxMediaBytes() int64 {
	if b.MaxMediaMB > 0 {
		return int64(b.MaxMediaMB) << 20
	}
	return DefaultChatMaxMediaBytes
}

// MediaPolicy resolves Beeper provider settings and an account override.
func (b BeeperConfig) MediaPolicy(accountID string) attachmentpolicy.Policy {
	account, ok := b.AccountsConfig[accountID]
	return resolveMediaPolicy(b.Media, b.MediaScope, b.MediaMaxParticipants,
		b.MaxMediaMB, DefaultChatMaxMediaBytes, account, ok)
}

// MediaPolicy resolves Matrix provider settings and a user-account override.
func (m MatrixConfig) MediaPolicy(userID string) attachmentpolicy.Policy {
	account, ok := m.AccountsConfig[userID]
	return resolveMediaPolicy(m.Media, m.MediaScope, m.MediaMaxParticipants,
		m.MaxMediaMB, DefaultChatMaxMediaBytes, account, ok)
}

// MediaPolicy resolves Slack provider settings and a workspace override.
func (s SlackConfig) MediaPolicy(teamID string) attachmentpolicy.Policy {
	account, ok := s.AccountsConfig[teamID]
	return resolveMediaPolicy(s.Media, s.MediaScope, s.MediaMaxParticipants,
		s.MaxMediaMB, DefaultChatMaxMediaBytes, account, ok)
}

// MediaPolicy resolves Discord provider settings and a guild override.
func (d DiscordConfig) MediaPolicy(guildID string) attachmentpolicy.Policy {
	guild, ok := d.Guilds[guildID]
	account := MediaAccountConfig{Media: guild.Media, MaxMediaMB: guild.MaxMediaMB}
	defaultBytes := d.MaxMediaBytes
	if defaultBytes <= 0 {
		defaultBytes = DefaultDiscordMaxMediaBytes
	}
	return resolveMediaPolicy(d.Media, d.MediaScope, d.MediaMaxParticipants,
		d.MaxMediaMB, defaultBytes, account, ok)
}

// MediaPolicy resolves Teams provider settings and an email-account override.
func (t TeamsConfig) MediaPolicy(email string) attachmentpolicy.Policy {
	account, ok := t.AccountsConfig[email]
	return resolveMediaPolicy(t.Media, t.MediaScope, t.MediaMaxParticipants,
		t.MaxMediaMB, DefaultChatMaxMediaBytes, account, ok)
}

// MediaPolicy resolves the [imessage] media limits.
func (i IMessageConfig) MediaPolicy() attachmentpolicy.Policy {
	return resolveMediaPolicy(nil, "", i.MediaMaxParticipants,
		i.MaxMediaMB, DefaultChatMaxMediaBytes, MediaAccountConfig{}, false)
}

func resolveMediaPolicy(
	providerMedia *bool,
	scope string,
	maxParticipants, providerMaxMB int,
	defaultMaxBytes int64,
	account MediaAccountConfig,
	hasAccount bool,
) attachmentpolicy.Policy {
	resolvedScope := attachmentpolicy.Scope(scope)
	if resolvedScope == "" {
		resolvedScope = attachmentpolicy.ScopeAll
	}
	maxBytes := defaultMaxBytes
	if providerMaxMB > 0 {
		maxBytes = int64(providerMaxMB) << 20
	}
	disabled := attachmentpolicy.SkipReason("")
	if providerMedia != nil && !*providerMedia {
		disabled = attachmentpolicy.SkipPolicyScope
	}
	if hasAccount {
		if account.MaxMediaMB > 0 {
			maxBytes = int64(account.MaxMediaMB) << 20
		}
		if account.Media != nil {
			if *account.Media {
				disabled = ""
			} else {
				disabled = attachmentpolicy.SkipAccountPolicy
			}
		}
	}
	return attachmentpolicy.Policy{
		Scope: resolvedScope, MaxParticipants: maxParticipants,
		MaxBytes: maxBytes, DisabledReason: disabled,
	}
}

func (c *Config) validateMediaPolicies() error {
	providers := []struct {
		name            string
		policy          attachmentpolicy.Policy
		providerMaxMB   int
		accountMaxMedia map[string]int
	}{
		{name: "beeper", policy: c.Beeper.MediaPolicy(""), providerMaxMB: c.Beeper.MaxMediaMB,
			accountMaxMedia: mediaAccountMaximums(c.Beeper.AccountsConfig)},
		{name: "matrix", policy: c.Matrix.MediaPolicy(""), providerMaxMB: c.Matrix.MaxMediaMB,
			accountMaxMedia: mediaAccountMaximums(c.Matrix.AccountsConfig)},
		{name: "slack", policy: c.Slack.MediaPolicy(""), providerMaxMB: c.Slack.MaxMediaMB,
			accountMaxMedia: mediaAccountMaximums(c.Slack.AccountsConfig)},
		{name: "inline", policy: c.Inline.MediaPolicy(""), providerMaxMB: c.Inline.MaxMediaMB,
			accountMaxMedia: mediaAccountMaximums(c.Inline.AccountsConfig)},
		{name: "discord", policy: c.Discord.MediaPolicy(""), providerMaxMB: c.Discord.MaxMediaMB,
			accountMaxMedia: discordGuildMaximums(c.Discord.Guilds)},
		{name: "teams", policy: c.Teams.MediaPolicy(""), providerMaxMB: c.Teams.MaxMediaMB,
			accountMaxMedia: mediaAccountMaximums(c.Teams.AccountsConfig)},
		{name: "imessage", policy: c.IMessage.MediaPolicy(), providerMaxMB: c.IMessage.MaxMediaMB},
		{name: "telegram", policy: c.Telegram.MediaPolicy(), providerMaxMB: c.Telegram.MaxMediaMB},
	}
	for _, provider := range providers {
		if !validMaxMediaMB(provider.providerMaxMB) {
			return fmt.Errorf("invalid [%s] max_media_mb %d: must be between 0 and %d", provider.name, provider.providerMaxMB, maxMediaMBLimit)
		}
		if err := provider.policy.Validate(); err != nil {
			return fmt.Errorf("invalid [%s] attachment policy: %w", provider.name, err)
		}
		for account, maxMediaMB := range provider.accountMaxMedia {
			if !validMaxMediaMB(maxMediaMB) {
				return fmt.Errorf("invalid [%s] account %q max_media_mb %d: must be between 0 and %d",
					provider.name, account, maxMediaMB, maxMediaMBLimit)
			}
		}
	}
	return nil
}

// maxMediaMBLimit is the largest max_media_mb whose byte count fits in an int64.
const maxMediaMBLimit = math.MaxInt64 >> 20

func validMaxMediaMB(mb int) bool {
	return mb >= 0 && int64(mb) <= maxMediaMBLimit
}

func mediaAccountMaximums(accounts map[string]MediaAccountConfig) map[string]int {
	maximums := make(map[string]int, len(accounts))
	for account, cfg := range accounts {
		maximums[account] = cfg.MaxMediaMB
	}
	return maximums
}

func discordGuildMaximums(guilds map[string]DiscordGuildConfig) map[string]int {
	maximums := make(map[string]int, len(guilds))
	for guild, cfg := range guilds {
		maximums[guild] = cfg.MaxMediaMB
	}
	return maximums
}

// Source exclusion reasons returned by SourceFilterReason.
const (
	SourceFilterExcludedByConfig = "excluded_by_config"
	SourceFilterNotInAllowlist   = "not_in_allowlist"
)

// AccountFilterReason reports why Beeper config excludes accountID from
// scheduled syncing ("excluded_by_config" or "not_in_allowlist"), or ""
// when accountID is included.
func (b BeeperConfig) AccountFilterReason(accountID string) string {
	if slices.Contains(b.ExcludeAccounts, accountID) {
		return SourceFilterExcludedByConfig
	}
	if len(b.Accounts) > 0 && !slices.Contains(b.Accounts, accountID) {
		return SourceFilterNotInAllowlist
	}
	return ""
}

// AccountIncluded reports whether a Beeper accountID passes the
// include/exclude filters.
func (b BeeperConfig) AccountIncluded(accountID string) bool {
	return b.AccountFilterReason(accountID) == ""
}

// SourceFilterReason reports why config excludes an active source from
// scheduled syncing ("excluded_by_config" or "not_in_allowlist"), or ""
// when config does not filter the source out.
func (c *Config) SourceFilterReason(sourceType, identifier string) string {
	if c == nil {
		return ""
	}
	switch sourceType {
	case "beeper":
		return c.Beeper.AccountFilterReason(identifier)
	case "chatwoot":
		return c.chatwootInboxFilterReason(identifier)
	case "gcal":
		return c.gcalCalendarFilterReason(identifier)
	default:
		return ""
	}
}

func (c *Config) gcalCalendarFilterReason(identifier string) string {
	email, calendarID, found := strings.Cut(identifier, "/")
	if !found || email == "" || calendarID == "" {
		return ""
	}
	var active *GCalSource
	for i := range c.GCal {
		src := &c.GCal[i]
		if !src.Enabled || src.Schedule == "" {
			continue
		}
		if strings.EqualFold(strings.TrimSpace(src.Email), email) {
			active = src
		}
	}
	if active == nil {
		return ""
	}
	if len(active.Calendars) > 0 && !slices.Contains(active.Calendars, calendarID) {
		return SourceFilterNotInAllowlist
	}
	return ""
}

// GCalSource is one configured Google Calendar sync target. Each entry is a
// top-level [[gcal]] table.
type GCalSource struct {
	Name            string            `toml:"name"`      // identifier for sync-calendar <name>; defaults to Email
	Email           string            `toml:"email"`     // the OAuth account = token key
	OAuthApp        string            `toml:"oauth_app"` // optional named OAuth app
	Calendars       []string          `toml:"calendars"` // optional calendarId filter; empty = owner+writer
	Schedule        string            `toml:"schedule"`  // 5-field cron; empty = not daemon-scheduled
	Enabled         bool              `toml:"enabled"`
	WriteCalendars  []string          `toml:"write_calendars"`  // explicit calendar IDs; empty denies writes
	InviteCalendars []string          `toml:"invite_calendars"` // IDs allowed to change guests or notify them
	CalendarAliases map[string]string `toml:"calendar_aliases"`
}

// applyGCalDefaults normalizes [[gcal]] entries: a source with no name takes its
// email, so `sync-calendar <email>` resolves it.
func (c *Config) applyGCalDefaults() {
	for i := range c.GCal {
		if c.GCal[i].Name == "" {
			c.GCal[i].Name = c.GCal[i].Email
		}
	}
}

// GetGCalSource returns the configured calendar source matching name or email
// (case-insensitive), or nil.
func (c *Config) GetGCalSource(name string) *GCalSource {
	for _, src := range c.GCal {
		if strings.EqualFold(src.Name, name) || strings.EqualFold(src.Email, name) {
			cp := src
			return &cp
		}
	}
	return nil
}

// ScheduledGCalSources returns enabled calendar sources with a cron schedule.
func (c *Config) ScheduledGCalSources() []GCalSource {
	var out []GCalSource
	for _, src := range c.GCal {
		if src.Enabled && src.Schedule != "" {
			out = append(out, src)
		}
	}
	return out
}

// OmiSource configures a hosted or self-hosted Omi Developer API account.
type OmiSource struct {
	Identifier   string `toml:"identifier"`
	AccountEmail string `toml:"account_email"`
	APIKey       string `toml:"api_key"`
	BaseURL      string `toml:"base_url"`
	Schedule     string `toml:"schedule"`
	Enabled      bool   `toml:"enabled"`
}

func (s OmiSource) EffectiveAccountEmail() (string, error) {
	return effectiveMeetingAccountEmail("omi", s.Identifier, s.AccountEmail)
}

func (c *Config) GetOmiSource(identifier string) *OmiSource {
	for _, src := range c.Omi {
		if strings.EqualFold(src.Identifier, identifier) {
			cp := src
			return &cp
		}
	}
	return nil
}

func (c *Config) ScheduledOmiSources() []OmiSource {
	var out []OmiSource
	for _, src := range c.Omi {
		if src.Enabled && src.Schedule != "" {
			out = append(out, src)
		}
	}
	return out
}

// GranolaSource is one configured Granola account. Each entry is a top-level
// [[granola]] table.
type GranolaSource struct {
	Identifier   string `toml:"identifier"`    // stable source label for add-/sync-granola; defaults to "default" for a single entry
	AccountEmail string `toml:"account_email"` // primary account identity
	APIKey       string `toml:"api_key"`       // grn_… key from the desktop app's settings (Business plan)
	Schedule     string `toml:"schedule"`      // 5-field cron; empty = not daemon-scheduled
	Enabled      bool   `toml:"enabled"`
}

// EffectiveAccountEmail returns the normalized primary identity configured
// for this source.
func (s GranolaSource) EffectiveAccountEmail() (string, error) {
	return effectiveMeetingAccountEmail("granola", s.Identifier, s.AccountEmail)
}

// CirclebackSource is one configured Circleback account. Each entry is a
// top-level [[circleback]] table. Authentication is OAuth (add-circleback);
// no secret lives in the config file.
type CirclebackSource struct {
	Identifier   string `toml:"identifier"`    // stable source label for add-/sync-circleback; defaults to "default" for a single entry
	AccountEmail string `toml:"account_email"` // primary account identity
	Endpoint     string `toml:"endpoint"`      // MCP endpoint override; empty = production
	Schedule     string `toml:"schedule"`      // 5-field cron; empty = not daemon-scheduled
	Enabled      bool   `toml:"enabled"`
}

// PlaudSource configures one browser-authorized Plaud cloud account.
type PlaudSource struct {
	Identifier   string `toml:"identifier"`
	AccountEmail string `toml:"account_email"`
	Endpoint     string `toml:"endpoint"`
	Schedule     string `toml:"schedule"`
	Limit        int    `toml:"limit"` // max recordings checked per scheduled run; 0 = all
	Enabled      bool   `toml:"enabled"`
}

func (s PlaudSource) EffectiveAccountEmail() (string, error) {
	return effectiveMeetingAccountEmail("plaud", s.Identifier, s.AccountEmail)
}

// NotionMeetingsSource is one configured Notion AI Meeting Notes identity.
// Meeting access and optional workspace user access use separate credentials.
type NotionMeetingsSource struct {
	Identifier   string `toml:"identifier"`
	AccountEmail string `toml:"account_email"`
	Token        string `toml:"token"`
	UsersToken   string `toml:"users_token"`
	Schedule     string `toml:"schedule"`
	Enabled      bool   `toml:"enabled"`
}

// TwentySource reads Call Recorder evidence through a role-scoped API key.
type TwentySource struct {
	Identifier   string `toml:"identifier"`
	AccountEmail string `toml:"account_email"`
	BaseURL      string `toml:"base_url"`
	APIKey       string `toml:"api_key"`
	Schedule     string `toml:"schedule"`
	Enabled      bool   `toml:"enabled"`
}

func (s TwentySource) EffectiveAccountEmail() (string, error) {
	return effectiveMeetingAccountEmail("twenty", s.Identifier, s.AccountEmail)
}

// EffectiveAccountEmail returns the normalized primary identity configured
// for this source.
func (s NotionMeetingsSource) EffectiveAccountEmail() (string, error) {
	return effectiveMeetingAccountEmail("notion_meetings", s.Identifier, s.AccountEmail)
}

// MuesliSource is one local Muesli meeting database. Each entry is a
// top-level [[muesli]] table. In remote mode the client reads local files;
// same-host mode uses the daemon reader.
type MuesliSource struct {
	Recordings        bool   `toml:"recordings"`          // opt in to retaining saved audio
	RecordingMaxBytes int64  `toml:"recording_max_bytes"` // 0 = 4 GiB per file
	Identifier        string `toml:"identifier"`          // stable source label for add-/sync-muesli; defaults to "default" for a single entry
	AccountEmail      string `toml:"account_email"`       // the person who records; attributed as each meeting's organizer
	DBPath            string `toml:"db_path"`             // muesli.db path; empty = the stable app's default location
	Schedule          string `toml:"schedule"`            // 5-field cron for the daemon or remote --watch; empty = manual only
	Enabled           bool   `toml:"enabled"`
	// Contacts resolves attendees through the Mac's Contacts app; nil = on.
	Contacts *bool `toml:"contacts"`
	// ContactsPath is the Contacts data folder; empty = macOS's default.
	ContactsPath string `toml:"contacts_path"`
	// PhoneCountryCode lets national-format Contacts phone numbers convert to
	// E.164, for example "1" or "44". Empty = only international numbers.
	PhoneCountryCode string `toml:"phone_country_code"`
}

// DefaultMeetingRecordingMaxBytes permits long WAV recordings without buffering them.
const DefaultMeetingRecordingMaxBytes int64 = 4 << 30

func (s MuesliSource) EffectiveRecordingMaxBytes() int64 {
	if s.RecordingMaxBytes > 0 {
		return s.RecordingMaxBytes
	}
	return DefaultMeetingRecordingMaxBytes
}

// EffectiveAccountEmail returns the normalized primary identity configured
// for this source.
func (s MuesliSource) EffectiveAccountEmail() (string, error) {
	return effectiveMeetingAccountEmail("muesli", s.Identifier, s.AccountEmail)
}

// DefaultMuesliDBPath is where the stable Muesli app keeps its database.
func DefaultMuesliDBPath() string {
	return expandPath(filepath.Join("~", "Library", "Application Support", "Muesli", "muesli.db"))
}

// ContactsEnabled reports whether attendees are resolved through Contacts.
func (s MuesliSource) ContactsEnabled() bool {
	return s.Contacts == nil || *s.Contacts
}

// DefaultContactsPath is where macOS keeps the Contacts stores.
func DefaultContactsPath() string {
	return expandPath(filepath.Join("~", "Library", "Application Support", "AddressBook"))
}

// EffectiveContactsPath returns the configured Contacts folder, or macOS's.
func (s MuesliSource) EffectiveContactsPath() string {
	if strings.TrimSpace(s.ContactsPath) == "" {
		return DefaultContactsPath()
	}
	return s.ContactsPath
}

// EffectiveDBPath returns the configured database path, or Muesli's default.
func (s MuesliSource) EffectiveDBPath() string {
	if strings.TrimSpace(s.DBPath) == "" {
		return DefaultMuesliDBPath()
	}
	return s.DBPath
}

// EffectiveAccountEmail returns the normalized primary identity configured
// for this source.
func (s CirclebackSource) EffectiveAccountEmail() (string, error) {
	return effectiveMeetingAccountEmail("circleback", s.Identifier, s.AccountEmail)
}

func effectiveMeetingAccountEmail(kind, identifier, configured string) (string, error) {
	identifier = strings.TrimSpace(identifier)
	if strings.TrimSpace(configured) != "" {
		if email, ok := normalizedMeetingAccountEmail(configured); ok {
			return email, nil
		}
		return "", fmt.Errorf("[[%s]] identifier %q has invalid account_email %q; preserve the identifier and set account_email to the account's email address",
			kind, identifier, configured)
	}
	return "", fmt.Errorf("[[%s]] identifier %q requires account_email; preserve identifier = %q and add account_email = \"you@example.com\"",
		kind, identifier, identifier)
}

func normalizedMeetingAccountEmail(value string) (string, bool) {
	email := strings.ToLower(strings.TrimSpace(value))
	if email == "" || strings.ContainsAny(email, " \t\r\n") {
		return "", false
	}
	parsed, err := mail.ParseAddress(email)
	if err != nil || parsed.Name != "" || !strings.EqualFold(parsed.Address, email) {
		return "", false
	}
	return email, true
}

// defaultMeetingSourceIdentifier names the single unlabeled meeting source.
const defaultMeetingSourceIdentifier = "default"

// applyMeetingSourceDefaults normalizes native meeting-source entries: a
// single entry with no identifier becomes "default" so the CLI argument can
// be omitted in the common one-account case.
func (c *Config) applyMeetingSourceDefaults() {
	if len(c.Omi) == 1 && c.Omi[0].Identifier == "" {
		c.Omi[0].Identifier = defaultMeetingSourceIdentifier
	}
	if len(c.Plaud) == 1 && c.Plaud[0].Identifier == "" {
		c.Plaud[0].Identifier = defaultMeetingSourceIdentifier
	}
	if len(c.Twenty) == 1 && c.Twenty[0].Identifier == "" {
		c.Twenty[0].Identifier = defaultMeetingSourceIdentifier
	}
	for i := range c.Pocket {
		c.Pocket[i].Identifier = strings.TrimSpace(c.Pocket[i].Identifier)
	}
	if len(c.Pocket) == 1 && c.Pocket[0].Identifier == "" {
		c.Pocket[0].Identifier = defaultMeetingSourceIdentifier
	}
	for i := range c.Pocket {
		if c.Pocket[i].APIKeyEnv == "" {
			c.Pocket[i].APIKeyEnv = "POCKET_API_KEY"
		}
	}
	if len(c.Granola) == 1 && c.Granola[0].Identifier == "" {
		c.Granola[0].Identifier = defaultMeetingSourceIdentifier
	}
	if len(c.Circleback) == 1 && c.Circleback[0].Identifier == "" {
		c.Circleback[0].Identifier = defaultMeetingSourceIdentifier
	}
	if len(c.NotionMeetings) == 1 && c.NotionMeetings[0].Identifier == "" {
		c.NotionMeetings[0].Identifier = defaultMeetingSourceIdentifier
	}
	if len(c.Hex) == 1 && c.Hex[0].Identifier == "" {
		c.Hex[0].Identifier = defaultMeetingSourceIdentifier
	}
	if len(c.Muesli) == 1 && c.Muesli[0].Identifier == "" {
		c.Muesli[0].Identifier = defaultMeetingSourceIdentifier
	}
	if len(c.Twilio) == 1 && c.Twilio[0].Identifier == "" {
		c.Twilio[0].Identifier = defaultMeetingSourceIdentifier
	}
	if len(c.Bland) == 1 && c.Bland[0].Identifier == "" {
		c.Bland[0].Identifier = defaultMeetingSourceIdentifier
	}
}

// checkSafeIdentifier rejects identifiers that would key the source row,
// receipts and remote identity differently once a request trims them.
func checkSafeIdentifier(kind, id string) error {
	if strings.TrimSpace(id) != id {
		return fmt.Errorf("[[%s]]: unsafe identifier %q; use a label without surrounding whitespace", kind, id)
	}
	for _, r := range id {
		if r < 32 || r == 127 {
			return fmt.Errorf("[[%s]]: unsafe identifier %q", kind, id)
		}
	}
	return nil
}

// validateMeetingSources rejects native meeting-source lists with empty
// or duplicate identifiers — the identifier keys the source row and token
// file, so a collision would silently merge two accounts.
func (c *Config) validateMeetingSources() error {
	check := func(kind string, ids []string) error {
		seen := map[string]bool{}
		for _, id := range ids {
			key := strings.ToLower(id)
			if key == "" {
				return fmt.Errorf("[[%s]]: every entry needs an identifier when more than one is configured", kind)
			}
			if seen[key] {
				return fmt.Errorf("[[%s]]: duplicate identifier %q", kind, id)
			}
			seen[key] = true
		}
		return nil
	}
	pocketIDs := make([]string, len(c.Pocket))
	for i, src := range c.Pocket {
		pocketIDs[i] = src.Identifier
	}
	if err := check("pocket", pocketIDs); err != nil {
		return err
	}
	for i := range c.Pocket {
		src := &c.Pocket[i]
		email, err := src.EffectiveAccountEmail()
		if err != nil {
			return err
		}
		src.AccountEmail = email
		for j, char := range src.APIKeyEnv {
			valid := char == '_' || char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || j > 0 && char >= '0' && char <= '9'
			if !valid {
				return fmt.Errorf("[[pocket]] identifier %q has invalid api_key_env", src.Identifier)
			}
		}
	}
	twentyIDs := make([]string, len(c.Twenty))
	for i, s := range c.Twenty {
		twentyIDs[i] = strings.TrimSpace(s.Identifier)
		c.Twenty[i].Identifier = twentyIDs[i]
	}
	if err := check("twenty", twentyIDs); err != nil {
		return err
	}
	for i := range c.Twenty {
		email, err := c.Twenty[i].EffectiveAccountEmail()
		if err != nil {
			return err
		}
		c.Twenty[i].AccountEmail = email
		baseURL, err := twenty.ValidateBaseURL(c.Twenty[i].BaseURL)
		if err != nil {
			return fmt.Errorf("[[twenty]] identifier %q: %w", c.Twenty[i].Identifier, err)
		}
		c.Twenty[i].BaseURL = baseURL
	}
	omiIDs := make([]string, len(c.Omi))
	for i, src := range c.Omi {
		omiIDs[i] = src.Identifier
	}
	if err := check("omi", omiIDs); err != nil {
		return err
	}
	for i := range c.Omi {
		email, err := c.Omi[i].EffectiveAccountEmail()
		if err != nil {
			return err
		}
		c.Omi[i].AccountEmail = email
		endpoint, err := omi.NormalizeBaseURL(c.Omi[i].BaseURL)
		if err != nil {
			return fmt.Errorf("[[omi]] entry %q: %w", c.Omi[i].Identifier, err)
		}
		c.Omi[i].BaseURL = endpoint
	}
	granolaIDs := make([]string, len(c.Granola))
	for i, s := range c.Granola {
		granolaIDs[i] = s.Identifier
	}
	if err := check("granola", granolaIDs); err != nil {
		return err
	}
	for i := range c.Granola {
		email, err := c.Granola[i].EffectiveAccountEmail()
		if err != nil {
			return err
		}
		if strings.TrimSpace(c.Granola[i].AccountEmail) != "" {
			c.Granola[i].AccountEmail = email
		}
	}
	circlebackIDs := make([]string, len(c.Circleback))
	for i, s := range c.Circleback {
		circlebackIDs[i] = s.Identifier
	}
	if err := check("circleback", circlebackIDs); err != nil {
		return err
	}
	for i := range c.Circleback {
		email, err := c.Circleback[i].EffectiveAccountEmail()
		if err != nil {
			return err
		}
		if strings.TrimSpace(c.Circleback[i].AccountEmail) != "" {
			c.Circleback[i].AccountEmail = email
		}
	}
	plaudIDs := make([]string, len(c.Plaud))
	for i, src := range c.Plaud {
		plaudIDs[i] = src.Identifier
	}
	if err := check("plaud", plaudIDs); err != nil {
		return err
	}
	for i := range c.Plaud {
		id := c.Plaud[i].Identifier
		if err := checkSafeIdentifier("plaud", id); err != nil {
			return err
		}
		if c.Plaud[i].Limit < 0 {
			return fmt.Errorf("[[plaud]] %q: limit must be nonnegative", id)
		}
		email, err := c.Plaud[i].EffectiveAccountEmail()
		if err != nil {
			return err
		}
		c.Plaud[i].AccountEmail = email
	}
	notionIDs := make([]string, len(c.NotionMeetings))
	for i, s := range c.NotionMeetings {
		notionIDs[i] = s.Identifier
	}
	if err := check("notion_meetings", notionIDs); err != nil {
		return err
	}
	for i := range c.NotionMeetings {
		email, err := c.NotionMeetings[i].EffectiveAccountEmail()
		if err != nil {
			return err
		}
		if strings.TrimSpace(c.NotionMeetings[i].AccountEmail) != "" {
			c.NotionMeetings[i].AccountEmail = email
		}
	}
	hexIDs := make([]string, len(c.Hex))
	for i, src := range c.Hex {
		hexIDs[i] = src.Identifier
	}
	if err := check("hex", hexIDs); err != nil {
		return err
	}
	if c.Server.HexRecordingMaxBytes < 0 || c.Server.HexRecordingMaxBytes == int64(^uint64(0)>>1) {
		return errors.New("server.hex_recording_max_bytes must be nonnegative and below MaxInt64")
	}
	for i := range c.Hex {
		if c.Hex[i].RecordingMaxBytes < 0 || c.Hex[i].RecordingMaxBytes == int64(^uint64(0)>>1) {
			return errors.New("hex recording_max_bytes must be nonnegative and below MaxInt64")
		}
		email, err := c.Hex[i].EffectiveAccountEmail()
		if err != nil {
			return err
		}
		normalized, err := meetingimport.NormalizeRecorderSource(meetingimport.Source{Identifier: c.Hex[i].Identifier, AccountEmail: email})
		if err != nil {
			return fmt.Errorf("[[hex]] identifier %q: %w", c.Hex[i].Identifier, err)
		}
		if normalized.Identifier != c.Hex[i].Identifier {
			return fmt.Errorf("[[hex]]: unsafe identifier %q; use a label without surrounding whitespace", c.Hex[i].Identifier)
		}
		c.Hex[i].AccountEmail = email
	}
	muesliIDs := make([]string, len(c.Muesli))
	for i, s := range c.Muesli {
		muesliIDs[i] = s.Identifier
	}
	if err := check("muesli", muesliIDs); err != nil {
		return err
	}
	if c.Server.MuesliRecordingMaxBytes < 0 || c.Server.MuesliRecordingMaxBytes == int64(^uint64(0)>>1) {
		return errors.New("server.muesli_recording_max_bytes must be nonnegative and below MaxInt64")
	}
	for i := range c.Muesli {
		if c.Muesli[i].RecordingMaxBytes < 0 || c.Muesli[i].RecordingMaxBytes == int64(^uint64(0)>>1) {
			return errors.New("muesli recording_max_bytes must be nonnegative and below MaxInt64")
		}
		email, err := c.Muesli[i].EffectiveAccountEmail()
		if err != nil {
			return err
		}
		c.Muesli[i].AccountEmail = email
		code := strings.TrimPrefix(strings.TrimSpace(c.Muesli[i].PhoneCountryCode), "+")
		if code != "" && (len(code) > 3 || strings.Trim(code, "0123456789") != "" || code[0] == '0') {
			return fmt.Errorf("[[muesli]] identifier %q has invalid phone_country_code %q; use 1 to 3 digits such as \"1\" or \"44\"",
				c.Muesli[i].Identifier, c.Muesli[i].PhoneCountryCode)
		}
		c.Muesli[i].PhoneCountryCode = code
	}
	twilioIDs := make([]string, len(c.Twilio))
	for i, s := range c.Twilio {
		twilioIDs[i] = s.Identifier
	}
	if err := check("twilio", twilioIDs); err != nil {
		return err
	}
	// Twilio credentials are checked when the source is used, so a half-filled
	// entry never breaks other commands.
	for i := range c.Twilio {
		src := &c.Twilio[i]
		email, err := src.EffectiveAccountEmail()
		if err != nil {
			return err
		}
		src.AccountEmail = email
		if src.Region == "" {
			src.Region = "us1"
		}
		if err := validateCallRecordingCap("twilio", src.Identifier, src.MaxMediaMB); err != nil {
			return err
		}
	}
	blandIDs := make([]string, len(c.Bland))
	for i, s := range c.Bland {
		blandIDs[i] = s.Identifier
	}
	if err := check("bland", blandIDs); err != nil {
		return err
	}
	// Bland API keys are checked when the source is used.
	for i := range c.Bland {
		src := &c.Bland[i]
		email, err := src.EffectiveAccountEmail()
		if err != nil {
			return err
		}
		src.AccountEmail = email
		if err := validateCallRecordingCap("bland", src.Identifier, src.MaxMediaMB); err != nil {
			return err
		}
	}
	return nil
}

// GetGranolaSource returns the configured Granola source matching identifier
// (case-insensitive), or nil.
func (c *Config) GetGranolaSource(identifier string) *GranolaSource {
	for _, src := range c.Granola {
		if strings.EqualFold(src.Identifier, identifier) {
			cp := src
			return &cp
		}
	}
	return nil
}

// ScheduledGranolaSources returns enabled Granola sources with a cron schedule.
func (c *Config) ScheduledGranolaSources() []GranolaSource {
	var out []GranolaSource
	for _, src := range c.Granola {
		if src.Enabled && src.Schedule != "" {
			out = append(out, src)
		}
	}
	return out
}

// GetCirclebackSource returns the configured Circleback source matching
// identifier (case-insensitive), or nil.
func (c *Config) GetCirclebackSource(identifier string) *CirclebackSource {
	for _, src := range c.Circleback {
		if strings.EqualFold(src.Identifier, identifier) {
			cp := src
			return &cp
		}
	}
	return nil
}

// ScheduledCirclebackSources returns enabled Circleback sources with a cron schedule.
func (c *Config) ScheduledCirclebackSources() []CirclebackSource {
	var out []CirclebackSource
	for _, src := range c.Circleback {
		if src.Enabled && src.Schedule != "" {
			out = append(out, src)
		}
	}
	return out
}

// GetNotionMeetingsSource returns the configured Notion meeting source
// matching identifier (case-insensitive), or nil.
func (c *Config) GetNotionMeetingsSource(identifier string) *NotionMeetingsSource {
	for _, src := range c.NotionMeetings {
		if strings.EqualFold(src.Identifier, identifier) {
			cp := src
			return &cp
		}
	}
	return nil
}

// ScheduledNotionMeetingsSources returns enabled Notion meeting sources with
// a cron schedule.
func (c *Config) ScheduledNotionMeetingsSources() []NotionMeetingsSource {
	var out []NotionMeetingsSource
	for _, src := range c.NotionMeetings {
		if src.Enabled && src.Schedule != "" {
			out = append(out, src)
		}
	}
	return out
}

// GetMuesliSource returns the configured Muesli source matching identifier
// (case-insensitive), or nil.
func (c *Config) GetMuesliSource(identifier string) *MuesliSource {
	for _, src := range c.Muesli {
		if strings.EqualFold(src.Identifier, identifier) {
			cp := src
			return &cp
		}
	}
	return nil
}

// ScheduledMuesliSources returns enabled Muesli sources with a cron schedule.
func (c *Config) ScheduledMuesliSources() []MuesliSource {
	var out []MuesliSource
	for _, src := range c.Muesli {
		if src.Enabled && src.Schedule != "" {
			out = append(out, src)
		}
	}
	return out
}

func (c *Config) GetTwentySource(identifier string) *TwentySource {
	for _, src := range c.Twenty {
		if strings.EqualFold(src.Identifier, identifier) {
			cp := src
			return &cp
		}
	}
	return nil
}

func (c *Config) ScheduledTwentySources() []TwentySource {
	var out []TwentySource
	for _, src := range c.Twenty {
		if src.Enabled && src.Schedule != "" {
			out = append(out, src)
		}
	}
	return out
}

func (c *Config) GetSynctechSMSSource(name string) *SynctechSMSSource {
	for _, src := range c.SynctechSMS.Sources {
		if strings.EqualFold(src.Name, name) {
			cp := src
			return &cp
		}
	}
	return nil
}

func (c *Config) ScheduledSynctechSMSSources() []SynctechSMSSource {
	var out []SynctechSMSSource
	for _, src := range c.SynctechSMS.Sources {
		if src.Enabled && src.Schedule != "" {
			out = append(out, src)
		}
	}
	return out
}

// ScheduledWhatsAppAppleSources returns enabled stores with a cron schedule.
func (c *Config) ScheduledWhatsAppAppleSources() []WhatsAppAppleSource {
	var out []WhatsAppAppleSource
	for _, src := range c.WhatsAppApple {
		if src.Enabled && src.Schedule != "" {
			out = append(out, src)
		}
	}
	return out
}

// MkTempDir creates a temporary directory with fallback logic for restricted
// environments (e.g. Windows where %TEMP% may be inaccessible due to
// permissions, antivirus, or group policy).
//
// It tries the following locations in order:
//  1. Each directory in preferredDirs (if any)
//  2. The system default temp directory (os.TempDir())
//  3. A "tmp" subdirectory under the msgvault home directory (~/.msgvault/tmp/)
//
// The first successful location is used. If all locations fail, the error
// from the system temp dir attempt is returned along with the final fallback error.
func MkTempDir(pattern string, preferredDirs ...string) (string, error) {
	// Try preferred directories first
	for _, base := range preferredDirs {
		if base == "" {
			continue
		}
		dir, err := os.MkdirTemp(base, pattern)
		if err == nil {
			secureTempDir(dir)
			return dir, nil
		}
	}

	// Try system temp dir
	dir, sysErr := os.MkdirTemp("", pattern)
	if sysErr == nil {
		secureTempDir(dir)
		return dir, nil
	}

	// Fallback: use ~/.msgvault/tmp/
	fallbackBase := filepath.Join(DefaultHome(), "tmp")
	if err := fileutil.SecureMkdirAll(fallbackBase, 0700); err != nil {
		return "", fmt.Errorf("create temp dir: %w (fallback also failed: %w)", sysErr, err)
	}
	dir, err := os.MkdirTemp(fallbackBase, pattern)
	if err != nil {
		return "", fmt.Errorf("create temp dir: %w (fallback also failed: %w)", sysErr, err)
	}
	secureTempDir(dir)
	return dir, nil
}

// secureTempDir applies owner-only permissions to a temp directory created by
// os.MkdirTemp, which uses default permissions. On Windows, this also sets an
// owner-only DACL. Failures are logged but non-fatal.
func secureTempDir(dir string) {
	if err := fileutil.SecureChmod(dir, 0700); err != nil {
		slog.Warn("failed to secure temp directory permissions", "path", dir, "err", err)
	}
}

// resolveRelative makes a relative path absolute by joining it with base.
// Absolute paths and empty strings are returned unchanged.
func resolveRelative(path, base string) string {
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	return filepath.Join(base, path)
}

// resolveDatabaseURL expands ~ in a SQLite file path and joins a relative one
// with base. URL-style DSNs (including file: and :memory:) are trimmed;
// PostgreSQL libpq keyword DSNs and rejected keyword DSNs are returned
// unchanged without trimming or path resolution.
func resolveDatabaseURL(dsn, base string) string {
	trimmed := strings.TrimSpace(dsn)
	if trimmed == "" {
		return dsn
	}
	if isURLStyleDSN(trimmed) {
		return trimmed
	}
	if sqliteutil.IsPostgresDSN(dsn) || sqliteutil.ValidateSQLiteDSN(dsn) != nil {
		return dsn
	}
	return resolveRelative(expandPath(dsn), base)
}

// expandPath expands ~ to the user's home directory.
// Only expands paths that are exactly "~" or start with "~/".
// It also strips surrounding single or double quotes, which Windows CMD
// passes through literally (unlike Unix shells which strip them).
func expandPath(path string) string {
	if path == "" {
		return path
	}
	// Strip surrounding quotes left by Windows CMD (e.g. --home 'C:\Users\foo').
	// Only on Windows — Unix shells strip quotes before the process sees them,
	// and literal quote characters in Unix paths are valid (if unusual).
	if runtime.GOOS == windowsOS && len(path) >= 2 &&
		((path[0] == '\'' && path[len(path)-1] == '\'') ||
			(path[0] == '"' && path[len(path)-1] == '"')) {
		path = path[1 : len(path)-1]
	}
	return ExpandTilde(path)
}

// expandHomePath is expandPath for the home directory: a relative path becomes
// absolute against the working directory. The daemon runs in the background and
// keeps its runtime records under this directory, so it needs one fixed place.
func expandHomePath(path string) string {
	path = expandPath(path)
	if path == "" || filepath.IsAbs(path) {
		return path
	}
	if abs, err := filepath.Abs(path); err == nil {
		return abs
	}
	return path
}

// ExpandTilde replaces a leading "~" with the user's home directory. Unlike
// expandPath it keeps quotes, which can be part of a file name.
func ExpandTilde(path string) string {
	if path == "~" || strings.HasPrefix(path, "~"+string(os.PathSeparator)) || strings.HasPrefix(path, "~/") {
		home, err := os.UserHomeDir()
		if err != nil {
			return path
		}
		if path == "~" {
			return home
		}
		// Trim leading slashes from the suffix to handle cases like "~//foo"
		suffix := path[2:]
		for len(suffix) > 0 && (suffix[0] == '/' || suffix[0] == os.PathSeparator) {
			suffix = suffix[1:]
		}
		return filepath.Join(home, suffix)
	}
	return path
}

// GetPlaudSource resolves a configured source without changing its stable label.
func (c *Config) GetPlaudSource(identifier string) *PlaudSource {
	for _, src := range c.Plaud {
		if strings.EqualFold(src.Identifier, identifier) {
			cp := src
			return &cp
		}
	}
	return nil
}

// ScheduledPlaudSources returns enabled sources with a configured cron schedule.
func (c *Config) ScheduledPlaudSources() []PlaudSource {
	var out []PlaudSource
	for _, src := range c.Plaud {
		if src.Enabled && src.Schedule != "" {
			out = append(out, src)
		}
	}
	return out
}
