package cmd

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/deletion"
	mcpserver "go.kenn.io/msgvault/internal/mcp"
	"go.kenn.io/msgvault/internal/mcp/searchapi"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector/visual"
	"go.kenn.io/msgvault/pkg/client/generated"
	"go.uber.org/fx"
)

var mcpForceSQL bool
var mcpNoSQLiteScanner bool
var mcpHTTPAddr string
var mcpHTTPAllowInsecure bool
var mcpHTTPAllowWrites bool
var mcpConfirmSensitiveDrafts bool
var mcpAllowProfileWrites bool
var mcpAllowIdentityDecisions bool
var mcpAllowIdentityScoring bool
var mcpAllowPersonMerges bool
var mcpAllowDeliveryPolicyWrites bool
var mcpAllowCardDAVWrites bool
var mcpAllowKataWrites bool
var mcpAllowCalendarWrites bool
var serveMCPStdioWithOptions = mcpserver.ServeWithOptions
var mcpAllowSourceWrites bool
var mcpAllowEnrichmentSettingsWrites bool
var mcpAllowLoopWrites bool
var mcpAllowSweepWrites bool
var mcpAllowImportWrites bool
var mcpAllowAttributeWrites bool
var mcpAllowCuratedWrites bool
var mcpAllowBriefWrites bool
var mcpAllowRelationshipWrites bool
var mcpAllowPersonFactWrites bool
var serveMCPHTTPWithOptions = mcpserver.ServeHTTPWithOptions

var mcpCmd = &cobra.Command{
	Use:   "mcp",
	Short: "Run MCP server for Claude Desktop integration",
	Long: `Start an MCP (Model Context Protocol) server over stdio.

This allows Claude Desktop (or any MCP client) to query your archive
using tools like search_metadata, search_message_bodies, search_media, semantic_search_messages, get_message, list_messages, list_thread, export_eml, get_stats,
aggregate, get_person_agenda, list_saved_views, run_saved_view, stage_deletion,
draft_reply, draft_compose, draft_forward, draft_get, draft_edit, draft_delete,
draft_recover, and draft_send_as.
Draft tools create, read, edit, delete, and recover managed drafts through the
daemon. Msgvault never sends. With --agent-url and --agent-token-file, stdio
exposes scoped read, draft and calendar tools and the daemon enforces the
agent grant.

Add to Claude Desktop config:
  {
    "mcpServers": {
      "msgvault": {
        "command": "msgvault",
        "args": ["mcp"]
      }
      }
    }`,
	RunE: func(cmd *cobra.Command, args []string) error {
		state := invocationFromCommand(cmd)
		if state == nil || (state.cfg == nil && !isAgentMode(state)) {
			return errors.New("configuration is unavailable")
		}
		if isAgentMode(state) && mcpHTTPAddr != "" {
			return usageErr(cmd, errors.New("delegated MCP supports stdio only"))
		}
		cfg := state.cfg
		httpAddr, inboundKey, err := prepareMCPHTTP(cmd, cfg)
		if err != nil {
			return usageErr(cmd, err)
		}
		ownKey := cmd.Flags().Changed("http-token-file") || cmd.Flags().Changed("http-token-env")
		ctx, cancel := context.WithCancelCause(withInvocation(cmd.Context(), state))
		defer cancel(nil)
		listener := mcpListener{addr: httpAddr, key: inboundKey, ownKey: ownKey}
		err = runClientCommand(ctx, serveMCP, fx.Supply(cmd, state, listener, cancel),
			fx.Provide(openMCPBackend, newMCPHTTPOptions, newMCPServeOptions))
		if errors.Is(context.Cause(ctx), errMCPServerKeyChanged) {
			return errMCPServerKeyChanged
		}
		return err
	},
}

type mcpListener struct {
	addr, key string
	ownKey    bool
}

type mcpBackend struct {
	client    *daemonclient.Client
	info      HTTPStoreInfo
	upgrading bool
}

func openMCPBackend(ctx context.Context, lc fx.Lifecycle, state *invocation, listener mcpListener, cancel context.CancelCauseFunc) (*mcpBackend, error) {
	backend := &mcpBackend{}
	backend.upgrading = listener.addr == "" && !isAgentMode(state) && !isRemoteModeFor(state) && mcpDaemonUpgradePending(ctx, state.cfg)
	var err error
	if backend.upgrading {
		backend.client, err = openUpgradingMCPStore(ctx, lc, cancel)
	} else {
		// A listener borrowing the daemon key must stop when the owner rotates it.
		var keyChanged func(error)
		if listener.addr != "" && !listener.ownKey {
			keyChanged = cancel
		}
		backend.client, backend.info, err = openMCPHTTPStore(ctx, keyChanged)
		if err == nil {
			lc.Append(fx.StopHook(backend.client.Close))
		}
	}
	if err != nil {
		return nil, fmt.Errorf("open daemon: %w", err)
	}
	return backend, nil
}

func newMCPHTTPOptions(cmd *cobra.Command, state *invocation, listener mcpListener, backend *mcpBackend) (mcpserver.HTTPOptions, error) {
	if listener.addr == "" {
		return mcpserver.HTTPOptions{}, nil
	}
	if !listener.ownKey {
		// Local startup may have created the key. Read it after daemon discovery.
		listener.key = state.cfg.Server.AuthenticationKey()
	}
	addr, err := normalizeMCPHTTPAddr(listener.addr, mcpHTTPAllowInsecure, listener.key != "")
	if err != nil {
		return mcpserver.HTTPOptions{}, usageErr(cmd, err)
	}
	return mcpserver.HTTPOptions{
		Addr:               addr,
		DiscoveryDirectory: filepath.Join(state.cfg.HomeDir, "mcp"),
		BackendURL:         backend.info.URL,
		APIKey:             listener.key,
		AllowWrites:        mcpHTTPAllowWrites,
	}, nil
}

func newMCPServeOptions(ctx context.Context, cmd *cobra.Command, state *invocation, backend *mcpBackend) (mcpserver.ServeOptions, error) {
	var opts mcpserver.ServeOptions
	switch {
	case isAgentMode(state):
		var err error
		opts, err = delegatedMCPServeOptions(ctx, backend.client)
		if err != nil {
			return opts, err
		}
	case backend.upgrading:
		opts = upgradingMCPServeOptions(backend.client, state.cfg)
	default:
		var err error
		opts, err = daemonMCPServeOptionsE(ctx, backend.client, state)
		if err != nil {
			return opts, err
		}
	}
	applyMCPWriteFlags(cmd, "", &opts)
	return opts, nil
}

type mcpSession struct {
	fx.In

	HTTP    mcpserver.HTTPOptions
	Options mcpserver.ServeOptions
}

func serveMCP(ctx context.Context, session mcpSession) error {
	if session.HTTP.Addr != "" {
		return serveMCPHTTPWithOptions(ctx, session.Options, session.HTTP)
	}
	return serveMCPStdioWithOptions(ctx, session.Options)
}

// prepareMCPHTTP validates inbound sources and the address without creating keys.
// Explicit inbound sources leave the daemon's unused server credential alone.
func prepareMCPHTTP(cmd *cobra.Command, cfg *config.Config) (string, string, error) {
	fileSet := cmd.Flags().Changed("http-token-file")
	envSet := cmd.Flags().Changed("http-token-env")
	if mcpHTTPAddr == "" {
		if fileSet || envSet || cmd.Flags().Changed("http") {
			return "", "", errors.New("HTTP token flags require --http with an address")
		}
		return "", "", nil
	}
	var key string
	var err error
	var deferKeyCheck bool
	switch {
	case fileSet:
		path, _ := cmd.Flags().GetString("http-token-file")
		if path == "" {
			return "", "", errors.New("--http-token-file must not be empty")
		}
		key, err = providercredentials.ReadSecretFile(path)
	case envSet:
		name, _ := cmd.Flags().GetString("http-token-env")
		if name == "" {
			return "", "", errors.New("--http-token-env must not be empty")
		}
		key, err = providercredentials.ResolveSecret("", "", name)
	default:
		err = cfg.ResolveServerKey()
		key = cfg.Server.AuthenticationKey()
		// A local daemon may create the default key during startup. Enforce
		// the inbound key requirement after OpenHTTPStore has resolved it.
		deferKeyCheck = !isRemoteModeFor(invocationFromCommand(cmd))
	}
	if err != nil {
		return "", "", fmt.Errorf("MCP inbound credential: %w", err)
	}
	address, err := normalizeMCPHTTPAddr(mcpHTTPAddr, mcpHTTPAllowInsecure, key != "" || deferKeyCheck)
	return address, key, err
}

// delegatedMCPServeOptions offers only the tools an agent grant can use.
// Source inventory is required to select tools within the grant.
func delegatedMCPServeOptions(ctx context.Context, st *daemonclient.Client) (mcpserver.ServeOptions, error) {
	grant, err := st.AgentTokenSelf(ctx)
	if err != nil {
		return mcpserver.ServeOptions{}, fmt.Errorf("read agent grant: %w", err)
	}
	families := &mcpserver.ArchiveFamilies{}
	for _, source := range grant.Sources {
		addMCPSourceFamilies(families, source.Type)
	}
	opts := mcpserver.ServeOptions{
		Drafts: daemonMCPDraftRunner{client: st}, DraftCommands: mcpDraftCommands(true), DelegatedOnly: true,
		Engine: daemonclient.NewEngineAdapter(st), AttachmentReader: st,
		Calendar: st, CalEvents: st, Timeline: st, GrantPermissions: grant.Permissions, Families: families,
		Meetings: st, MeetingRecords: true, MeetingSuggestions: true,
		MessageArchive:        st,
		OperationCapabilities: []string{mcpserver.ToolListChanges},
	}
	opts.Operations = &daemonMCPOperations{client: st, now: time.Now, supported: opts.OperationCapabilities, delegated: true}
	return opts, nil
}

func daemonMCPServeOptions(ctx context.Context, st *daemonclient.Client, state *invocation) mcpserver.ServeOptions {
	opts, _ := daemonMCPServeOptionsE(ctx, st, state)
	return opts
}

func daemonMCPServeOptionsE(ctx context.Context, st *daemonclient.Client, state *invocation) (mcpserver.ServeOptions, error) {
	if state == nil {
		state = invocationFromContext(ctx)
	}
	var cfg *config.Config
	log := slog.New(slog.DiscardHandler)
	if state != nil {
		cfg = state.cfg
		if state.logger != nil {
			log = state.logger
		}
	}
	capabilities, discoveryErr := st.MCPCapabilities(ctx)
	if discoveryErr != nil {
		if apiErr, ok := errors.AsType[*daemonclient.APIError](discoveryErr); ok && apiErr.Status == http.StatusForbidden && apiErr.Code == "forbidden" {
			return mcpserver.ServeOptions{}, apiErr
		}
		log.Warn("operational MCP tools disabled because daemon discovery failed", "error", discoveryErr)
	}
	health, healthErr := st.Health(ctx)
	opts := buildDaemonMCPServeOptions(st, cfg, capabilities, health)
	opts.DiscoverFamilies = func(ctx context.Context) *mcpserver.ArchiveFamilies { return discoverMCPFamilies(ctx, st, log) }
	if healthErr != nil {
		log.Warn("daemon-backed MCP tools disabled because the daemon health check failed", "error", healthErr)
	} else {
		opts.KataDocbank = probeKataDocbank(ctx, st, log)
	}
	return opts, nil
}

// The replacement runs this binary. Advertise its tools without probing
// archive families or transcript support until the next session.
func upgradingMCPServeOptions(st *daemonclient.Client, cfg *config.Config) mcpserver.ServeOptions {
	capabilities := api.MCPCapabilities(api.OpenAPIDocument(), cfg.MCPEvents.Enabled)
	health := &generated.HealthResponse{}
	if cfg.Vector.AnyLaneEnabled() {
		health.Vector = &generated.VectorHealth{TextEnabled: &cfg.Vector.Enabled, VisualEnabled: &cfg.Vector.Multimodal.Enabled}
	}
	if store.IsPostgresURL(cfg.DatabaseDSN()) {
		mode := api.AnalyticsModePostgres
		health.AnalyticsEngine = &mode
	}
	return buildDaemonMCPServeOptions(st, cfg, &capabilities, health)
}

func buildDaemonMCPServeOptions(st *daemonclient.Client, cfg *config.Config, capabilities *api.MCPCapabilitiesResponse, health *generated.HealthResponse) mcpserver.ServeOptions {
	engine := daemonclient.NewEngineAdapter(st)
	opts := mcpserver.ServeOptions{
		Engine:             engine,
		AttachmentReader:   st,
		ManifestSaver:      daemonMCPManifestSaver{client: st},
		MediaSearcher:      st,
		PersonFileSearcher: daemonMCPPersonFileSearcher{client: st},
		Drafts:             daemonMCPDraftRunner{client: st},
	}
	if cfg != nil {
		opts.AttachmentsDir = cfg.AttachmentsDir()
		opts.DataDir = cfg.Data.DataDir
		if loc, err := time.LoadLocation(cfg.Activity.Timezone); err == nil {
			opts.SearchLocation = loc
		}
	}
	if capabilities != nil {
		opts.CollectionScopesAvailable = mcpCollectionScopesAvailable(capabilities)
		backend := newDaemonMCPOperations(st, capabilities)
		opts.Operations = backend
		opts.OperationCapabilities = backend.capabilities()
		if mcpHasRoute(capabilities, "mcpEventsSubscribe", http.MethodPost, "/api/v1/mcp-events/subscribe") &&
			mcpHasRoute(capabilities, "mcpEventsUnsubscribe", http.MethodPost, "/api/v1/mcp-events/unsubscribe") {
			opts.Events = st
		}
	}
	// Turn on can enable text search after this server starts.
	activatable := mcpRequestPropertiesPresent(capabilities, "enableLocalEmbeddings")
	lanes := health != nil && health.Vector != nil
	if activatable || lanes && health.Vector.TextEnabled != nil && *health.Vector.TextEnabled {
		opts.HybridSearcher = daemonMCPHybridSearcher{client: st}
		opts.SimilarSearcher = daemonMCPSimilarSearcher{client: st}
	}
	if lanes && health.Vector.VisualEnabled != nil && *health.Vector.VisualEnabled {
		opts.VisualSearcher = daemonMCPVisualSearcher{client: st}
	}
	if activatable || lanes {
		opts.EmbeddingStatus = st
	}
	if health == nil {
		return opts
	}
	people := daemonclient.NewPeopleBrowser(engine)
	opts.DirectoryBackend = people
	opts.SemanticPeopleBackend = people
	opts.OrganizationBackend = people
	opts.PeopleBackend = people
	if supportsNamedPromotion(capabilities) {
		opts.PeopleBackend = daemonMCPNamedPeopleBrowser{PeopleBrowser: people, client: st}
	}
	opts.PersonCreator = people
	opts.PersonCreateIfExists = true
	opts.ChatDiscoveryBackend = st
	opts.SavedViews = st
	opts.Meetings = st
	opts.MeetingRecords = true
	opts.MeetingSuggestions = true
	opts.MeetingDecisions = true
	opts.Calendar = st
	opts.CalEvents = st
	opts.Timeline = st
	opts.ContactRoutesBackend = st
	opts.EmailFamilyBackend = st
	opts.PersonAgendaBackend = st
	opts.PersonCardsBackend = st
	opts.PersonTierBackend = st
	opts.Kata = st
	opts.KataLookup = true
	if health.AnalyticsEngine == nil || *health.AnalyticsEngine != api.AnalyticsModePostgres {
		opts.ArchiveSQLQuerier = engine
	}
	opts.IdentityReview = st
	opts.PersonCardDAV = newDaemonMCPCardDAV(st, capabilities)
	opts.MessageTags = st
	opts.MessageArchive = st
	opts.IdentityScoring = st
	opts.DeliveryPolicies = st
	opts.DraftCommands = mcpDraftCommands(false)
	return opts
}

// probeKataDocbank reports whether the daemon can cite Docbank transcripts.
// A failed probe leaves transcript citations out of the tool description.
func probeKataDocbank(ctx context.Context, st *daemonclient.Client, log *slog.Logger) bool {
	client, err := st.GeneratedClient()
	if err != nil {
		log.Warn("Kata transcript citations hidden because the daemon client failed", "error", err)
		return false
	}
	status, err := client.GetMediaSearchStatusWithResponse(ctx)
	if err != nil {
		log.Warn("Kata transcript citations hidden because the Docbank status probe failed", "error", err)
		return false
	}
	if status.JSON200 == nil {
		log.Warn("Kata transcript citations hidden because the Docbank status probe failed", "status", status.StatusCode)
		return false
	}
	return status.JSON200.Configured
}

type daemonMCPPersonFileSearcher struct{ client *daemonclient.Client }

func (s daemonMCPPersonFileSearcher) SearchPersonFiles(
	ctx context.Context,
	request searchapi.PersonFileSearchRequest,
) (generated.PersonFileSearchHTTPResponse, error) {
	return s.client.SearchPersonFiles(ctx, daemonclient.PersonFileSearchOptions{
		PersonID: request.PersonID, Directions: request.Directions,
		After: request.After, Before: request.Before, Filename: request.Filename,
		MIMEFamilies: request.MIMEFamilies, Limit: request.Limit, Cursor: request.Cursor,
	})
}

type daemonMCPVisualSearcher struct{ client *daemonclient.Client }

func (s daemonMCPVisualSearcher) SearchVisualAttachments(ctx context.Context, request searchapi.VisualSearchRequest) (*visual.SearchResponse, error) {
	return s.client.SearchVisualAttachmentsFiltered(ctx, daemonclient.VisualSearchOptions{
		Text: request.Text, Image: request.Image, Limit: request.Limit, Cursor: request.Cursor,
		SenderPersonID: request.SenderPersonID, SourceID: request.SourceID, MessageID: request.MessageID,
		PersonID: request.PersonID, ParticipantID: request.ParticipantID, Directions: request.Directions,
		Filename: request.Filename, MIMEPrefix: request.MIMEPrefix, After: request.After, Before: request.Before,
	})
}

type daemonMCPHybridSearcher struct {
	client *daemonclient.Client
}

type daemonMCPManifestSaver struct {
	client *daemonclient.Client
}

func (s daemonMCPManifestSaver) SaveManifest(ctx context.Context, manifest *deletion.Manifest) error {
	_, err := s.client.CreateCLIDeletionManifest(ctx, manifest)
	return err
}

func (s daemonMCPHybridSearcher) SearchHybrid(
	ctx context.Context,
	req searchapi.HybridSearchRequest,
) (*searchapi.HybridSearchResult, error) {
	resp, err := s.client.GetCLIHybridSearch(ctx, daemonclient.CLIHybridSearchRequest{
		Query:          req.Query,
		Account:        req.Account,
		Filter:         query.MessageFilter{SourceID: req.SourceID, AccountScopes: search.CloneAccountScopes(req.AccountScopes)},
		Collection:     req.Collection,
		Mode:           req.Mode,
		Limit:          req.Limit,
		Offset:         req.Offset,
		IncludeMatches: req.IncludeMatches,
		MinScore:       req.MinScore,
		Rerank:         req.Rerank,
	})
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return &searchapi.HybridSearchResult{}, nil
	}

	hits := make([]searchapi.HybridSearchHit, len(resp.Results))
	for i, hit := range resp.Results {
		out := searchapi.HybridSearchHit{
			ID:               hit.ID,
			Summary:          new(hit.Message),
			RRFScore:         hit.RRFScore,
			BM25Score:        hit.BM25Score,
			VectorScore:      hit.VectorScore,
			RerankScore:      hit.RerankScore,
			SubjectBoosted:   hit.SubjectBoosted,
			MatchesTruncated: hit.MatchesTruncated,
		}
		if len(hit.Matches) > 0 {
			out.Matches = make([]searchapi.HybridSearchMatch, len(hit.Matches))
			for j, match := range hit.Matches {
				out.Matches[j] = searchapi.HybridSearchMatch{
					CharOffset: match.CharOffset,
					Snippet:    match.Snippet,
					Line:       match.Line,
					Score:      match.Score,
				}
			}
		}
		hits[i] = out
	}
	return &searchapi.HybridSearchResult{
		Hits:          hits,
		PoolSaturated: resp.PoolSaturated,
		Accelerator:   resp.Accelerator,
		HasMore:       resp.HasMore,
		TookMS:        resp.TookMS,
		Timings: searchapi.HybridSearchTimings{
			QueryEmbeddingMS: resp.Timings.QueryEmbeddingMS,
			RetrievalMS:      resp.Timings.RetrievalMS,
			HydrationMS:      resp.Timings.HydrationMS,
			RerankMS:         resp.Timings.RerankMS,
		},
		Rerank: mcpHybridRerank(resp.Rerank),
		Generation: searchapi.HybridGeneration{
			ID:          resp.Generation.ID,
			Model:       resp.Generation.Model,
			Dimension:   resp.Generation.Dimension,
			Fingerprint: resp.Generation.Fingerprint,
			State:       resp.Generation.State,
		},
	}, nil
}

func mcpHybridRerank(rerank *daemonclient.CLIHybridRerank) *searchapi.HybridRerank {
	if rerank == nil {
		return nil
	}
	return &searchapi.HybridRerank{
		Applied:    rerank.Applied,
		Model:      rerank.Model,
		Candidates: rerank.Candidates,
		Fallback:   rerank.Fallback,
	}
}

type daemonMCPSimilarSearcher struct {
	client *daemonclient.Client
}

func (s daemonMCPSimilarSearcher) FindSimilar(
	ctx context.Context,
	req searchapi.SimilarSearchRequest,
) (*searchapi.SimilarSearchResult, error) {
	resp, err := s.client.FindSimilarMessages(ctx, daemonclient.SimilarSearchRequest{
		SourceID:      req.SourceID,
		AccountScopes: search.CloneAccountScopes(req.AccountScopes),
		MessageID:     req.MessageID,
		Limit:         req.Limit,
		Account:       req.Account,
		MessageType:   req.MessageType,
		After:         req.After,
		Before:        req.Before,
		HasAttachment: req.HasAttachment,
	})
	if err != nil {
		return nil, err
	}
	if resp == nil {
		return &searchapi.SimilarSearchResult{SeedMessageID: req.MessageID}, nil
	}
	return &searchapi.SimilarSearchResult{
		SeedMessageID: resp.SeedMessageID,
		Accelerator:   resp.Accelerator,
		Generation: searchapi.HybridGeneration{
			ID:          resp.Generation.ID,
			Model:       resp.Generation.Model,
			Dimension:   resp.Generation.Dimension,
			Fingerprint: resp.Generation.Fingerprint,
			State:       resp.Generation.State,
		},
		TookMS: resp.TookMS,
		Timings: searchapi.SimilarSearchTimings{
			SeedLookupMS: resp.Timings.SeedLookupMS,
			RetrievalMS:  resp.Timings.RetrievalMS,
			HydrationMS:  resp.Timings.HydrationMS,
		},
		Messages: resp.Messages,
	}, nil
}

func init() {
	mcpCmd.AddCommand(newMCPStatusCommand())
	rootCmd.AddCommand(mcpCmd)
	mcpCmd.Flags().BoolVar(&mcpForceSQL, "force-sql", false, "Deprecated in 0.17.0: set [analytics].engine = \"sql\" in config.toml")
	mcpCmd.Flags().BoolVar(&mcpNoSQLiteScanner, "no-sqlite-scanner", false, "Deprecated in 0.17.0: cache engine selection is daemon-managed")
	mcpCmd.Flags().StringVar(&mcpHTTPAddr, "http", "",
		"Serve over StreamableHTTP on this address (e.g. 127.0.0.1:8080) "+
			"instead of stdio. Bare port forms (':8080', '8080') bind to "+
			"loopback only; non-loopback hosts require an inbound key or "+
			"--http-allow-insecure.")
	mcpCmd.Flags().String("http-token-file", "", "Read an independent inbound bearer key from an owner-only file (requires --http)")
	mcpCmd.Flags().String("http-token-env", "", "Name the environment variable holding an inbound bearer key (requires --http; file takes priority)")
	mcpCmd.Flags().BoolVar(&mcpHTTPAllowInsecure, "http-allow-insecure", false,
		"Allow --http to bind a non-loopback address without an inbound key. "+
			"Any configured key still requires bearer authentication. Without a "+
			"key, any reachable client can read your archive; only set this behind "+
			"a trusted network boundary or authenticating reverse proxy.")
	mcpCmd.Flags().BoolVar(&mcpHTTPAllowWrites, "http-allow-writes", false,
		"Expose write-class MCP tools over HTTP. This permits attachment exports, "+
			"deletion manifests, Saved View management, managed draft writes, and profile writes separately enabled with "+
			"--allow-profile-writes, identity decisions, identity scoring, person merges, CardDAV writes, calendar writes, source writes, delivery-policy writes, people sweep runs, and Kata issue writes enabled "+
			"with their separate opt-ins; enable it only for trusted, authenticated clients.")
	addMCPWriteFlags(mcpCmd, "")
	_ = mcpCmd.Flags().MarkDeprecated("force-sql", "deprecated in 0.17.0; set [analytics].engine = \"sql\" in config.toml")
	_ = mcpCmd.Flags().MarkDeprecated("no-sqlite-scanner", "deprecated in 0.17.0; cache engine selection is daemon-managed; use [analytics].engine = \"sql\" for live SQL")
	_ = mcpCmd.Flags().MarkHidden("force-sql")
	_ = mcpCmd.Flags().MarkHidden("no-sqlite-scanner")
}

// normalizeMCPHTTPAddr canonicalises a --http argument and rejects values
// that would expose an unauthenticated MCP server on a non-loopback interface
// unless the user has configured authentication or explicitly opted in.
//
// Forms accepted:
//   - "8080"            → "127.0.0.1:8080" (loopback)
//   - ":8080"           → "127.0.0.1:8080" (loopback; Go's default would be
//     all-interfaces, which is the footgun this guards against)
//   - "127.0.0.1:8080"  → unchanged (loopback, allowed)
//   - "[::1]:8080"      → unchanged (loopback, allowed)
//   - "192.168.1.5:8080", "0.0.0.0:8080", "vault.local:8080" → rejected
//     unless [server].api_key or --http-allow-insecure is set
func normalizeMCPHTTPAddr(addr string, allowInsecure, authenticated bool) (string, error) {
	trimmed := strings.TrimSpace(addr)
	if trimmed == "" {
		return "", errors.New("--http requires an address")
	}

	// Bare port: "8080" or ":8080".
	if !strings.Contains(trimmed, ":") {
		if _, convErr := strconv.Atoi(trimmed); convErr == nil {
			return "127.0.0.1:" + trimmed, nil
		}
		return "", fmt.Errorf(
			"--http %q: not a port and not host:port", trimmed)
	}
	if strings.HasPrefix(trimmed, ":") {
		return "127.0.0.1" + trimmed, nil
	}

	host, _, splitErr := net.SplitHostPort(trimmed)
	if splitErr != nil {
		return "", fmt.Errorf("--http %q: %w", trimmed, splitErr)
	}

	if isLoopbackHost(host) {
		return trimmed, nil
	}
	if !authenticated && !allowInsecure {
		return "", fmt.Errorf(
			"--http %q: refusing to bind a non-loopback address without "+
				"an inbound key or --http-allow-insecure (configure an API key "+
				"for bearer authentication, or only opt into unauthenticated "+
				"access behind a trusted network boundary)", trimmed)
	}
	return trimmed, nil
}

// isLoopbackHost reports whether host resolves to a loopback address.
// Empty host is NOT treated as loopback: net.Listen on a host:port pair
// with an empty host binds to all interfaces, which is the exact footgun
// this guard exists to catch (e.g. "[]:8080" passes net.SplitHostPort
// with an empty host but binds to all-interfaces).
func isLoopbackHost(host string) bool {
	if host == "" {
		return false
	}
	if host == "localhost" {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func addMCPWriteFlags(cmd *cobra.Command, prefix string) {
	flags := cmd.Flags()
	bind := func(standalone *bool) *bool {
		if prefix == "" {
			return standalone
		}
		return new(bool)
	}
	flags.BoolVar(bind(&mcpConfirmSensitiveDrafts), prefix+"confirm-sensitive-drafts", false,
		"Require MCP client confirmation before creating or editing drafts with likely sensitive content.")
	flags.BoolVar(bind(&mcpAllowProfileWrites), prefix+"allow-profile-writes", false,
		"Expose person promotion, display-name editing, and private Notes writes. Model tool calls "+
			"can persist profile data, so enable this only for sessions where the user "+
			"has explicitly authorized profile writes.")
	flags.BoolVar(bind(&mcpAllowIdentityDecisions), prefix+"allow-identity-decisions", false,
		"Expose identity match accept/reject tools. Each call requires MCP client confirmation; the client must obtain user approval.")
	flags.BoolVar(bind(&mcpAllowIdentityScoring), prefix+"allow-identity-scoring", false,
		"Expose manual identity scoring that sends evidence to the fixed Jev provider. Each call requires MCP client confirmation; the client must obtain user approval.")
	flags.BoolVar(bind(&mcpAllowPersonMerges), prefix+"allow-person-merges", false,
		"Expose local person merge, merge review and split tools. Each call requires MCP client confirmation; the client must obtain user approval.")
	flags.BoolVar(bind(&mcpAllowDeliveryPolicyWrites), prefix+"allow-delivery-policy-writes", false,
		"Expose separate owner-authorized contact delivery policy writes with client confirmation.")
	flags.BoolVar(bind(&mcpAllowKataWrites), prefix+"allow-kata-writes", false,
		"Expose Kata issue creation and evidence linking tools. Archive text is untrusted input; enable only when the user explicitly authorizes Kata issue writes.")
	flags.BoolVar(bind(&mcpAllowCardDAVWrites), prefix+"allow-carddav-writes", false,
		"Expose CardDAV publication, sync, book-role, conflict resolution, and unpublication tools. Each call requires MCP client confirmation; the client must obtain user approval.")
	flags.BoolVar(bind(&mcpAllowCalendarWrites), prefix+"allow-calendar-writes", false,
		"Expose calendar event mutation tools. Calendar event text is untrusted input; enable only when the user explicitly authorizes calendar writes.")
	flags.BoolVar(bind(&mcpAllowSweepWrites), prefix+"allow-sweep-writes", false, "Allow approved people sweep runs")
	flags.BoolVar(bind(&mcpAllowAttributeWrites), prefix+"allow-attribute-writes", false,
		"Expose person attribute and definition writes. Each call requires client confirmation; HTTP also requires the general write opt-in.")
	flags.BoolVar(bind(&mcpAllowBriefWrites), prefix+"allow-brief-writes", false, "Allow approved person brief enrollment changes")
	flags.BoolVar(bind(&mcpAllowPersonFactWrites), prefix+"allow-person-fact-writes", false,
		"Expose person fact pin and tracking writes; each call requires confirmation.")
	flags.BoolVar(bind(&mcpAllowLoopWrites), prefix+"allow-loop-writes", false,
		"Allow approved open-loop done, snooze, and reopen decisions")
	flags.BoolVar(bind(&mcpAllowEnrichmentSettingsWrites), prefix+"allow-enrichment-settings-writes", false,
		"Expose approved edits to existing enrichment provider policy. HTTP also requires the general write opt-in.")
	flags.BoolVar(bind(&mcpAllowImportWrites), prefix+"allow-import-writes", false,
		"Expose bounded historical import jobs. Each call requires confirmation; HTTP also requires the general write opt-in.")
	flags.BoolVar(bind(&mcpAllowCuratedWrites), prefix+"allow-curated-writes", false,
		"Expose approved structured person profile writes")
	flags.BoolVar(bind(&mcpAllowRelationshipWrites), prefix+"allow-relationship-writes", false,
		"Expose approved person relationship and relationship type writes")
	flags.BoolVar(bind(&mcpAllowSourceWrites), prefix+"allow-source-writes", false,
		"Expose source synchronization and source policy writes. Each operation requires client confirmation; HTTP also requires the general write opt-in.")
}

func applyMCPWriteFlags(cmd *cobra.Command, prefix string, opts *mcpserver.ServeOptions) {
	opts.ConfirmSensitiveDrafts, _ = cmd.Flags().GetBool(prefix + "confirm-sensitive-drafts")
	opts.AllowProfileWrites, _ = cmd.Flags().GetBool(prefix + "allow-profile-writes")
	opts.AllowIdentityDecisions, _ = cmd.Flags().GetBool(prefix + "allow-identity-decisions")
	opts.AllowIdentityScoring, _ = cmd.Flags().GetBool(prefix + "allow-identity-scoring")
	opts.AllowPersonMerges, _ = cmd.Flags().GetBool(prefix + "allow-person-merges")
	if opts.AllowPersonMerges {
		opts.OperationWriteFamilies = append(opts.OperationWriteFamilies, mcpserver.OperationFamilyPersonMerges)
	}
	opts.AllowDeliveryPolicyWrites, _ = cmd.Flags().GetBool(prefix + "allow-delivery-policy-writes")
	opts.AllowKataWrites, _ = cmd.Flags().GetBool(prefix + "allow-kata-writes")
	opts.AllowCardDAVWrites, _ = cmd.Flags().GetBool(prefix + "allow-carddav-writes")
	if opts.AllowCardDAVWrites {
		opts.OperationWriteFamilies = append(opts.OperationWriteFamilies, mcpserver.OperationFamilyCardDAV)
	}
	opts.AllowCalendarWrites, _ = cmd.Flags().GetBool(prefix + "allow-calendar-writes")
	if opts.AllowProfileWrites {
		opts.OperationWriteFamilies = append(opts.OperationWriteFamilies, mcpserver.OperationFamilyRecords)
	}
	if enabled, _ := cmd.Flags().GetBool(prefix + "allow-sweep-writes"); enabled {
		opts.OperationWriteFamilies = append(opts.OperationWriteFamilies, mcpserver.OperationFamilySweep)
	}
	if enabled, _ := cmd.Flags().GetBool(prefix + "allow-attribute-writes"); enabled {
		opts.OperationWriteFamilies = append(opts.OperationWriteFamilies, mcpserver.OperationFamilyAttributes)
	}
	if enabled, _ := cmd.Flags().GetBool(prefix + "allow-brief-writes"); enabled {
		opts.OperationWriteFamilies = append(opts.OperationWriteFamilies, mcpserver.OperationFamilyBriefs)
	}
	if enabled, _ := cmd.Flags().GetBool(prefix + "allow-person-fact-writes"); enabled {
		opts.OperationWriteFamilies = append(opts.OperationWriteFamilies, mcpserver.OperationFamilyPersonFacts)
	}
	if enabled, _ := cmd.Flags().GetBool(prefix + "allow-loop-writes"); enabled {
		opts.OperationWriteFamilies = append(opts.OperationWriteFamilies, mcpserver.OperationFamilyLoops)
	}
	if enabled, _ := cmd.Flags().GetBool(prefix + "allow-enrichment-settings-writes"); enabled {
		opts.OperationWriteFamilies = append(opts.OperationWriteFamilies, mcpserver.OperationFamilyEnrichmentSettings)
	}
	if enabled, _ := cmd.Flags().GetBool(prefix + "allow-import-writes"); enabled {
		opts.OperationWriteFamilies = append(opts.OperationWriteFamilies, mcpserver.OperationFamilyImports)
	}
	if enabled, _ := cmd.Flags().GetBool(prefix + "allow-curated-writes"); enabled {
		opts.OperationWriteFamilies = append(opts.OperationWriteFamilies, mcpserver.OperationFamilyCurated)
	}
	if enabled, _ := cmd.Flags().GetBool(prefix + "allow-relationship-writes"); enabled {
		opts.OperationWriteFamilies = append(opts.OperationWriteFamilies, mcpserver.OperationFamilyRelationshipRecords)
	}
	if enabled, _ := cmd.Flags().GetBool(prefix + "allow-source-writes"); enabled {
		opts.OperationWriteFamilies = append(opts.OperationWriteFamilies, mcpserver.OperationFamilySources)
	}
}
