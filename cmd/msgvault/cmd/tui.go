package cmd

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"time"

	tea "charm.land/bubbletea/v2"
	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/logging"
	"go.kenn.io/msgvault/internal/peoplebrowser"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/telemetry"
	"go.kenn.io/msgvault/internal/tui"
	"go.kenn.io/msgvault/internal/tui/daemonsettings"
	tuisettings "go.kenn.io/msgvault/internal/tui/settings"
	"go.uber.org/fx"
)

var forceLocalTUI bool
var deprecatedTUIForceSQL bool
var deprecatedTUISkipCacheBuild bool
var deprecatedTUINoSQLiteScanner bool

var _ peoplebrowser.Backend = (*daemonclient.PeopleBrowser)(nil)

var tuiCmd = &cobra.Command{
	Use:   "tui",
	Short: "Open the interactive terminal UI",
	Long: `Open an interactive terminal UI for browsing email, text messages,
meeting transcripts, people, and archived activity.

Email mode provides aggregate views by:
  - Senders: Who sends you the most email
  - Recipients: Who you email most frequently
  - Domains: Which domains you interact with
  - Labels: Gmail label distribution
  - Time: Message volume over time

Press 'm' to cycle through Email, Texts, Meetings, People, and Timeline. Texts is skipped
when its engine is unavailable. Meetings remains available before a source is
configured. People browses every observed contact and remains available when
Texts is absent. Timeline requires daemon API schema 5.98.0 or newer.

Navigation:
  ↑/k, ↓/j    Move up/down
  PgUp/PgDn   Page up/down
  Enter       Drill down / view message
  Esc         Go back
  m           Cycle Email / Texts / Meetings / People / Timeline
  ,           Open Settings
  g           Cycle aggregate view (Email and Texts)
  /           Search; Tab adds active-message-only Semantic mode
  A           Filter by account or named Email collection
  s           Cycle sort field
  r           Reverse sort direction
  t           Toggle time granularity (Time view only)

Email selection:
  Space       Toggle selection
  x           Clear selection
  d           Stage selected/current messages for deletion
  D           Stage all current row/filter matches for deletion

Meeting browsing is read-only; selection and deletion keys are disabled.
Press '?' in any mode for its complete key reference, or 'q' to quit.

Performance:
  The TUI talks to the msgvault HTTP API. Local runs use the daemon, which owns
  database access and server-side cache selection. Run 'msgvault build-cache'
  on the daemon host to prebuild analytics cache files for large archives.

HTTP Mode:
  When [remote].url is configured, the TUI connects to that remote server.
  Otherwise it starts or reuses the local daemon. Use --local to force the local
  daemon when a remote is configured.`,
	RunE: func(cmd *cobra.Command, args []string) error {
		state := invocationFromCommand(cmd)
		if state == nil || state.cfg == nil {
			return errors.New("configuration is unavailable")
		}
		local, err := cmd.Flags().GetBool(localValue)
		if err != nil {
			return fmt.Errorf("read --local flag: %w", err)
		}
		ctx, err := tuiClientContext(withInvocation(cmd.Context(), state), local)
		if err != nil {
			return err
		}
		return runClientCommand(ctx, runTUI,
			fx.Supply(state),
			fx.Provide(openCommandClient, newTUIBackend, newTUIGate, newTUIProgram),
		)
	},
}

type tuiSession struct {
	fx.In

	Program *tea.Program
	Backend *tuiBackend
	Gate    *tuiTelemetryGate
	State   *invocation
}

func newTUIGate(state *invocation, backend *tuiBackend) *tuiTelemetryGate {
	return newTUITelemetryGate(state.cfg.Data.DataDir, backend.client.BaseURL())
}

func newTUIProgram(ctx context.Context, lc fx.Lifecycle, state *invocation, backend *tuiBackend, gate *tuiTelemetryGate) *tea.Program {
	currentCfg := state.cfg
	if backend.info.Kind == HTTPStoreConfiguredRemote {
		fmt.Printf("Connected to remote: %s\n", currentCfg.Remote.URL)
	}

	// The shipped daemon engine provides Texts directly. People uses the
	// focused wrapper because Engine.Search has a different query contract.
	peopleBackend := tuiPeopleBackend(backend.client, backend.engine)

	notice := analyticsCacheNotice(ctx, backend.client)
	if notice != "" {
		fmt.Println(notice)
	}

	semanticSearch := tuiSemanticSearcher(ctx, backend.client, backend.engine)
	collectionScopes := tuiCollectionScopes(backend.client, backend.engine)

	localTimezone, _ := resolveLocalTimezone()
	model := tui.New(backend.engine, tui.Options{
		DataDir:               currentCfg.Data.DataDir,
		ExportDir:             currentCfg.ExportDir(),
		Version:               Version,
		Distribution:          Distribution,
		TextEngine:            backend.engine,
		PeopleBackend:         peopleBackend,
		LocalTimezone:         localTimezone,
		DisplayLocation:       currentCfg.DayLocation(),
		Timeline:              tuiTimelineBackend(ctx, backend.client),
		ManifestSaver:         backend.client,
		AttachmentReader:      tuiAttachmentOpener{client: backend.client},
		SemanticSearch:        semanticSearch,
		RemoteDaemon:          backend.info.Kind == HTTPStoreConfiguredRemote,
		AnalyticsNotice:       notice,
		SettingsBackend:       backend.settings,
		CollectionScopeLister: collectionScopes,
		ReportScreen:          tuiScreenReporter(gate, backend.client),
		ReportAction:          tuiActionReporter(gate, backend.client),
	})

	// Canceling the program also unblocks Send if the terminal never opened.
	programCtx, cancel := context.WithCancel(ctx)
	p := tea.NewProgram(model, tea.WithContext(programCtx))
	var refresh sync.WaitGroup
	lc.Append(fx.Hook{
		OnStart: func(context.Context) error {
			if notice != "" {
				refresh.Go(func() {
					refreshAnalyticsCacheNotice(programCtx, backend.client, analyticsCacheNoticeRefreshInterval, p.Send)
				})
			}
			return nil
		},
		OnStop: func(context.Context) error {
			cancel()
			refresh.Wait()
			return nil
		},
	})
	return p
}

func runTUI(ctx context.Context, session tuiSession) error {
	// Bubble Tea owns the terminal. Keep diagnostics in the daily log.
	return withTUIFileLogger(session.State.logResult, func() error {
		started := time.Now()
		_, err := session.Program.Run()
		if err == nil || errors.Is(err, tea.ErrInterrupted) {
			reportTUISession(ctx, session.State.cfg, session.Backend.info, time.Since(started), session.Gate)
		}
		if err != nil {
			return fmt.Errorf("run tui: %w", err)
		}
		return nil
	})
}

func reportTUISession(ctx context.Context, cfg *config.Config, info HTTPStoreInfo, duration time.Duration, gate *tuiTelemetryGate) {
	if !clientTelemetryEnabled() {
		return
	}
	inv := invocationFromContext(ctx)
	if inv == nil {
		return
	}
	clientConfig := daemonclient.Config{URL: info.URL, APIKey: httpStoreAPIKey(info, cfg), LocalDaemonToken: info.localToken, AllowInsecure: true, HTTPClient: info.httpClient(cfg)}
	if info.Kind == HTTPStoreConfiguredRemote {
		clientConfig.AllowInsecure = cfg.Remote.AllowInsecure
	}
	inv.sends.Go(func() {
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		client, err := newDaemonCLIClient(ctx, clientConfig)
		if err != nil {
			return
		}
		defer func() { _ = client.Close() }()
		_ = gate.report(ctx, client, telemetry.EventSessionEnded, "duration_bucket", telemetry.DurationBucket(duration))
	})
}

func tuiScreenReporter(gate *tuiTelemetryGate, client *daemonclient.Client) func(context.Context, string) error {
	return func(ctx context.Context, screen string) error {
		if !clientTelemetryEnabled() {
			return nil
		}
		return gate.report(ctx, client, telemetry.EventScreenViewed, "screen", screen)
	}
}

func withTUIFileLogger(result *logging.Result, run func() error) error {
	previous := slog.Default()
	if result != nil {
		slog.SetDefault(result.FileOnlyLogger())
	}
	defer slog.SetDefault(previous)
	return run()
}

func tuiSemanticSearcher(
	ctx context.Context,
	client *daemonclient.Client,
	engine query.Engine,
) query.SemanticMessageSearcher {
	if client == nil || engine == nil {
		return nil
	}
	available, err := client.VectorIndexCoversMessageType(ctx, tuiSemanticMessageType)
	if err != nil || !available {
		return nil
	}
	searcher, _ := engine.(query.SemanticMessageSearcher)
	return searcher
}

// tuiPeopleBackend returns the People backend for the selected daemon.
func tuiPeopleBackend(
	client *daemonclient.Client,
	engine *daemonclient.Engine,
) peoplebrowser.Backend {
	if client == nil || engine == nil {
		return nil
	}
	return daemonclient.NewPeopleBrowser(engine)
}

const tuiSemanticMessageType = "email"

func tuiCollectionScopes(
	client *daemonclient.Client,
	engine query.Engine,
) query.CollectionScopeLister {
	if client == nil || engine == nil {
		return nil
	}
	lister, _ := engine.(query.CollectionScopeLister)
	return lister
}

type tuiAttachmentOpener struct {
	client *daemonclient.Client
}

func (o tuiAttachmentOpener) OpenAttachment(ctx context.Context, contentHash string) (io.ReadCloser, error) {
	return o.client.OpenCLIAttachment(ctx, contentHash)
}

type tuiBackend struct {
	engine   *daemonclient.Engine
	client   *daemonclient.Client
	settings tuisettings.Backend
	info     HTTPStoreInfo
}

const (
	analyticsCacheNoticeRefreshInterval = time.Second
	analyticsCacheFallbackNotice        = "Aggregate views are using live SQL while the analytics cache initializes or because no usable cache is available; they may load slowly. If this continues, run 'msgvault build-cache', then restart the daemon."
)

// analyticsCacheNotice asks the daemon which analytics engine currently
// serves requests (GET /health, no cache scans or archive access). Deliberate
// live SQL (engine = "sql", PostgreSQL) reports a different mode and stays
// silent, as do daemons predating the field. Best-effort: errors return an
// empty notice rather than blocking launch.
func analyticsCacheNotice(ctx context.Context, client *daemonclient.Client) string {
	mode, err := currentAnalyticsMode(ctx, client)
	if err != nil || mode != api.AnalyticsModeSQLFallback {
		return ""
	}
	return analyticsCacheFallbackNotice
}

func currentAnalyticsMode(ctx context.Context, client *daemonclient.Client) (string, error) {
	if client == nil {
		return "", errors.New("daemon client unavailable")
	}
	ctx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	health, err := client.GetHealth(ctx)
	if err != nil {
		return "", err
	}
	return health.AnalyticsEngine, nil
}

// refreshAnalyticsCacheNotice clears the launch notice when a background
// cache initialization swaps the daemon to DuckDB. Health errors are
// transient and leave the current notice unchanged.
func refreshAnalyticsCacheNotice(
	ctx context.Context,
	client *daemonclient.Client,
	interval time.Duration,
	send func(tea.Msg),
) {
	if client == nil || send == nil {
		return
	}
	if interval <= 0 {
		interval = analyticsCacheNoticeRefreshInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			mode, err := currentAnalyticsMode(ctx, client)
			if err != nil {
				continue
			}
			if mode == api.AnalyticsModeDuckDB {
				send(tui.AnalyticsNoticeMsg{})
				return
			}
		}
	}
}

func tuiClientContext(ctx context.Context, forceLocal bool) (context.Context, error) {
	if forceLocal {
		inv := invocationFromContext(ctx)
		if inv == nil {
			return nil, errors.New("configuration is unavailable")
		}
		if inv.options.remoteName != "" {
			return nil, errors.New("--local and --remote are incompatible")
		}
		local := *inv
		local.options.useLocal = true
		ctx = withInvocation(ctx, &local)
	}

	return ctx, nil
}

func newTUIBackend(st *daemonclient.Client, info HTTPStoreInfo) *tuiBackend {
	return &tuiBackend{
		engine:   daemonclient.NewEngineAdapter(st),
		client:   st,
		settings: daemonsettings.New(st),
		info:     info,
	}
}

func init() {
	rootCmd.AddCommand(tuiCmd)
	tuiCmd.Flags().BoolVar(&forceLocalTUI, localValue, false, "Use the local daemon instead of the configured remote server")
	tuiCmd.Flags().BoolVar(&deprecatedTUIForceSQL, "force-sql", false, "Deprecated in 0.17.0: set [analytics].engine = \"sql\" in config.toml")
	tuiCmd.Flags().BoolVar(&deprecatedTUISkipCacheBuild, "no-cache-build", false, "Deprecated in 0.17.0: set [analytics].auto_build_cache = false in config.toml")
	tuiCmd.Flags().BoolVar(&deprecatedTUINoSQLiteScanner, "no-sqlite-scanner", false, "Deprecated in 0.17.0: cache engine selection is daemon-managed")
	_ = tuiCmd.Flags().MarkDeprecated("force-sql", "deprecated in 0.17.0; set [analytics].engine = \"sql\" in config.toml")
	_ = tuiCmd.Flags().MarkDeprecated("no-cache-build", "deprecated in 0.17.0; set [analytics].auto_build_cache = false in config.toml")
	_ = tuiCmd.Flags().MarkDeprecated("no-sqlite-scanner", "deprecated in 0.17.0; cache engine selection is daemon-managed; use [analytics].engine = \"sql\" for live SQL")
	_ = tuiCmd.Flags().MarkHidden("force-sql")
	_ = tuiCmd.Flags().MarkHidden("no-cache-build")
	_ = tuiCmd.Flags().MarkHidden("no-sqlite-scanner")
}

func tuiActionReporter(gate *tuiTelemetryGate, client *daemonclient.Client) func(context.Context, string, string, string) error {
	return func(ctx context.Context, event, property, value string) error {
		if !clientTelemetryEnabled() {
			return nil
		}
		return gate.report(ctx, client, event, property, value)
	}
}

const timelineMinAPISchemaVersion = "5.98.0"

// tuiTimelineBackend gates the mode on the selected daemon's actual schema.
func tuiTimelineBackend(ctx context.Context, client *daemonclient.Client) tui.TimelineBackend {
	if client == nil {
		return nil
	}
	health, err := client.Health(ctx)
	if err != nil {
		slog.Warn("Timeline capability probe failed", "error", err)
		return nil
	}
	if health == nil || health.APISchemaVersion == nil || !daemonclient.APISchemaVersionAtLeast(*health.APISchemaVersion, timelineMinAPISchemaVersion) {
		return nil
	}
	return client
}
