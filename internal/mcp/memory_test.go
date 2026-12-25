package mcp

import (
	"maps"
	"reflect"
	"runtime"
	"slices"
	"testing"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mcp/searchapi"
	"go.kenn.io/msgvault/internal/peoplebrowser"
	"go.kenn.io/msgvault/internal/query/querytest"
	"go.kenn.io/msgvault/internal/savedview"
)

func TestDaemonProxyCatalogCoversCapabilities(t *testing.T) {
	require := require.New(t)
	opts := daemonProxyMemoryOptions()
	requireDaemonProxyCapabilities(t, capabilitiesFor(opts))
	peer := newTask5RawStdioPeer(t, opts)
	initialized := peer.call(t, `{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-11-25","capabilities":{},"clientInfo":{"name":"catalog-test","version":"1"}}}`)
	require.Nil(initialized.Error)
	peer.writeLiteralLine(t, `{"jsonrpc":"2.0","method":"notifications/initialized","params":{}}`)
	listed := peer.call(t, `{"jsonrpc":"2.0","id":2,"method":"tools/list","params":{}}`)
	require.Nil(listed.Error)
	names := task3ToolNames(t, listed)
	require.Contains(names, ToolDraftReply)
	require.Contains(names, ToolGetIdentityScoringStatus)
}

// daemonProxyMemoryOptions enables the backends a stdio proxy sets when its
// daemon serves every capability. Building and listing the catalog never calls
// a backend, so empty implementations suffice.
func daemonProxyMemoryOptions() ServeOptions {
	return ServeOptions{
		EmailFamilyBackend:        struct{ EmailFamilyBackend }{},
		EmbeddingStatus:           struct{ EmbeddingStatusReader }{},
		Engine:                    &collectionTestEngine{Engine: &querytest.MockEngine{}},
		CollectionScopesAvailable: true,
		AttachmentReader:          struct{ AttachmentReader }{},
		ManifestSaver:             struct{ DeletionManifestSaver }{},
		HybridSearcher:            struct{ searchapi.HybridSearcher }{},
		SimilarSearcher:           struct{ searchapi.SimilarSearcher }{},
		MediaSearcher:             struct{ MediaSearcher }{},
		PersonFileSearcher:        struct{ searchapi.PersonFileSearcher }{},
		PeopleBackend:             struct{ peoplebrowser.Backend }{},
		DirectoryBackend:          struct{ peoplebrowser.DirectoryLister }{},
		SemanticPeopleBackend: struct {
			peoplebrowser.SemanticPeopleSearcher
		}{},
		OrganizationBackend: struct {
			peoplebrowser.OrganizationLister
		}{},
		PersonAgendaBackend:  struct{ PersonAgendaBackend }{},
		PersonCardsBackend:   struct{ PersonCardsBackend }{},
		PersonTierBackend:    struct{ PersonTierBackend }{},
		ContactRoutesBackend: struct{ ContactRoutesBackend }{},
		Kata:                 struct{ KataBackend }{},
		KataLookup:           true,
		KataDocbank:          true,
		VisualSearcher:       struct{ searchapi.VisualSearcher }{},
		SavedViews:           struct{ savedview.Service }{},
		CalEvents:            struct{ CalendarEventsBackend }{},
		Timeline:             struct{ TimelineBackend }{},
		Meetings:             struct{ MeetingBackend }{},
		MeetingRecords:       true,
		MeetingSuggestions:   true,
		MeetingDecisions:     true,
		Calendar:             struct{ CalendarBackend }{},
		MessageTags:          struct{ MessageTagBackend }{},
		MessageArchive:       struct{ MessageArchiveBackend }{},
		ArchiveSQLQuerier:    struct{ ArchiveSQLQuerier }{},
		IdentityReview:       struct{ IdentityReviewBackend }{},
		PersonCreator:        struct{ PersonCreator }{},
		PersonCreateIfExists: true,
		PersonCardDAV:        struct{ PersonCardDAVBackend }{},
		IdentityScoring:      struct{ IdentityScoringBackend }{},
		Drafts:               struct{ DraftRunner }{},
		DraftCommands:        slices.Sorted(maps.Keys(stableDraftDefinitions)),
		ChatDiscoveryBackend: struct{ ChatDiscoveryBackend }{},
		Events:               struct{ EventsBackend }{},
		DeliveryPolicies:     struct{ DeliveryPolicyBackend }{},
		Operations:           struct{ OperationBackend }{},
		OperationCapabilities: []string{
			toolExploreDeletionSelection, operationPreflightDeletionSelection, operationStageDeletionSelection,
		},
	}
}

// requireDaemonProxyCapabilities fails when a new catalog capability is not
// enabled by daemonProxyMemoryOptions, so catalog tests and benchmarks cover
// every served tool.
func requireDaemonProxyCapabilities(t *testing.T, capabilities catalogCapabilities) {
	t.Helper()
	value := reflect.ValueOf(capabilities)
	for i := range value.NumField() {
		name := value.Type().Field(i).Name
		if name == "vectorInMessage" {
			continue // Requires a local vector backend; a daemon proxy never has one.
		}
		require.True(t, value.Field(i).Bool(), "daemonProxyMemoryOptions must enable %s", name)
	}
}

func BenchmarkOperationCatalogMemory(b *testing.B) {
	b.Run("cold", func(b *testing.B) {
		b.ReportAllocs()
		for b.Loop() {
			var cache operationCatalogCache
			definitions := cache.get(catalogCapabilities{})
			runtime.KeepAlive(definitions)
		}
	})
	b.Run("cached", func(b *testing.B) {
		var cache operationCatalogCache
		cache.get(catalogCapabilities{})
		b.ReportAllocs()
		for b.Loop() {
			definitions := cache.get(catalogCapabilities{})
			runtime.KeepAlive(definitions)
		}
	})
	b.Run("server", func(b *testing.B) {
		opts := daemonProxyMemoryOptions()
		// Explicitly measure warmed schema reuse, as in the stateless HTTP listener.
		newMCPServer(opts, false)
		b.ReportAllocs()
		for b.Loop() {
			server := newMCPServer(opts, false)
			runtime.KeepAlive(server)
		}
	})
	b.Run("initialized", func(b *testing.B) {
		opts := daemonProxyMemoryOptions()
		b.ReportAllocs()
		for b.Loop() {
			clientTransport, serverTransport := sdkmcp.NewInMemoryTransports()
			serverSession, err := newMCPServer(opts, true).Connect(b.Context(), serverTransport, nil)
			require.NoError(b, err)
			client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "memory-bench", Version: "1"}, nil)
			clientSession, err := client.Connect(b.Context(), clientTransport, nil)
			require.NoError(b, err)
			listed, err := clientSession.ListTools(b.Context(), &sdkmcp.ListToolsParams{})
			require.NoError(b, err)
			require.NotEmpty(b, listed.Tools)
			require.NoError(b, clientSession.Close())
			require.NoError(b, serverSession.Close())
		}
	})
}
