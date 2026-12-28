//go:build sqlite_vec

package cmd

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"image"
	"image/color"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/media"
	"go.kenn.io/docbank/document/media/mediatest"
	"go.kenn.io/docbank/document/voyage"
	"go.kenn.io/docbank/document/voyage/voyagetest"
	"go.kenn.io/kit/embedlocal"
	"go.kenn.io/kit/embedlocal/embedassets"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/operations"
	"go.kenn.io/msgvault/internal/providercredentials"
	"go.kenn.io/msgvault/internal/query/analytics"
	"go.kenn.io/msgvault/internal/query/parquettest"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector/sqlitevec"
	"go.kenn.io/msgvault/internal/vector/visual"
)

type visualCredentialRoundTripFunc func(*http.Request) (*http.Response, error)

func TestSetupVisualConsentMatchesCurrentGenerationAndManifest(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	c := config.NewDefaultConfig()
	c.HomeDir = t.TempDir()
	c.Vector.Multimodal.Enabled = true
	policy, err := voyage.NewPolicy(voyage.PolicyConfig{
		Model: c.Vector.Multimodal.Model, Dimension: c.Vector.Multimodal.Dimension,
		Media: media.Policy{MaxBytes: 20 << 20, MaxPixels: 16_000_000, AllowStill: true, AllowVideo: true},
	})
	require.NoError(err)
	manifest, err := voyagetest.SyntheticManifest(policy, voyage.CapabilityQueryText)
	require.NoError(err)
	c.Vector.Multimodal.CapabilitiesFile = filepath.Join(c.HomeDir, "capabilities.json")
	require.NoError(writeVisualCapabilityManifest(c.Vector.Multimodal.CapabilitiesFile, manifest))
	fingerprint, err := policy.Fingerprint(manifest)
	require.NoError(err)
	st := testutil.NewSQLiteTestStore(t)
	generation, err := st.EnsureVisualGeneration(t.Context(), store.VisualGenerationSpec{
		Fingerprint: c.Vector.MultimodalGenerationFingerprint(),
		Model:       c.Vector.Multimodal.Model, Dimension: c.Vector.Multimodal.Dimension,
	})
	require.NoError(err)
	require.NoError(st.ConsentVisualGeneration(t.Context(), generation.ID, c.Vector.MultimodalPolicyFingerprint(fingerprint)))
	assert.True(setupConsentFromStore(t.Context(), c, st).Visual, "matching building generation")
	_, err = st.ActivateVisualGeneration(t.Context(), generation.ID, 0)
	require.NoError(err)
	assert.True(setupConsentFromStore(t.Context(), c, st).Visual, "matching active generation")

	contextChars := c.Vector.Multimodal.MaxContextChars
	c.Vector.Multimodal.MaxContextChars++
	assert.False(setupConsentFromStore(t.Context(), c, st).Visual, "configuration changed")
	c.Vector.Multimodal.MaxContextChars = contextChars
	changed, err := voyagetest.SyntheticManifest(policy, voyage.CapabilityQueryText, voyage.CapabilityImagePNG)
	require.NoError(err)
	c.Vector.Multimodal.CapabilitiesFile = filepath.Join(c.HomeDir, "changed-capabilities.json")
	require.NoError(writeVisualCapabilityManifest(c.Vector.Multimodal.CapabilitiesFile, changed))
	env := setupEnvironment{
		lookupEnv: func(string) (string, bool) { return "synthetic-key", true }, fileExists: defaultFileExists,
		consent: setupConsentFromStore(t.Context(), c, st),
	}
	lane := visualSearchLane(c, env)
	assert.Equal(laneStatePending, lane.State)
	assert.Equal([]string{"msgvault multimodal build --yes"}, lane.Next)
	changedFingerprint, err := policy.Fingerprint(changed)
	require.NoError(err)
	changedFingerprint = c.Vector.MultimodalPolicyFingerprint(changedFingerprint)
	vf := &visualFeatures{Archive: st, Generation: generation, PolicyFingerprint: changedFingerprint,
		Reconciler: newVectorInitVisualReconciler(t, st, generation.ID, "visual-test/consent"),
	}
	require.ErrorContains(requireVisualConsent(t.Context(), vf), "changed since you consented")
	require.NoError(st.ConsentVisualGeneration(t.Context(), generation.ID, changedFingerprint))
	require.NoError(requireVisualConsent(t.Context(), vf))
	assert.True(setupConsentFromStore(t.Context(), c, st).Visual, "new policy consent")
	c.Vector.Multimodal.CapabilitiesFile = filepath.Join(c.HomeDir, "missing.json")
	assert.False(setupConsentFromStore(t.Context(), c, st).Visual, "manifest cannot be read")
}

func (f visualCredentialRoundTripFunc) RoundTrip(request *http.Request) (*http.Response, error) {
	return f(request)
}

func TestSetupVisualConsentResolvesAccountScope(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)
	c := config.NewDefaultConfig()
	c.HomeDir = t.TempDir()
	c.Vector.Multimodal.Enabled = true
	c.Vector.Multimodal.Scope.Accounts = []string{"visual@example.com"}
	policy, err := voyage.NewPolicy(voyage.PolicyConfig{
		Model: c.Vector.Multimodal.Model, Dimension: c.Vector.Multimodal.Dimension,
		Media: media.Policy{MaxBytes: 20 << 20, MaxPixels: 16_000_000, AllowStill: true, AllowVideo: true},
	})
	require.NoError(err)
	manifest, err := voyagetest.SyntheticManifest(policy, voyage.CapabilityQueryText)
	require.NoError(err)
	c.Vector.Multimodal.CapabilitiesFile = filepath.Join(c.HomeDir, "capabilities.json")
	require.NoError(writeVisualCapabilityManifest(c.Vector.Multimodal.CapabilitiesFile, manifest))
	policyFingerprint, err := policy.Fingerprint(manifest)
	require.NoError(err)
	st := testutil.NewSQLiteTestStore(t)
	source, err := st.GetOrCreateSource("gmail", "visual@example.com")
	require.NoError(err)
	// Runtime generations bind source IDs, not the account names in TOML.
	runtimeConfig := c.Vector
	runtimeConfig.Multimodal.Scope.SourceIDs = []int64{source.ID}
	generation, err := st.EnsureVisualGeneration(t.Context(), store.VisualGenerationSpec{
		Fingerprint: runtimeConfig.MultimodalGenerationFingerprint(),
		Model:       c.Vector.Multimodal.Model, Dimension: c.Vector.Multimodal.Dimension,
	})
	require.NoError(err)
	require.NoError(st.ConsentVisualGeneration(t.Context(), generation.ID, runtimeConfig.MultimodalPolicyFingerprint(policyFingerprint)))
	assert.True(setupConsentFromStore(t.Context(), c, st).Visual, "matching building account scope")
	_, err = st.ActivateVisualGeneration(t.Context(), generation.ID, 0)
	require.NoError(err)
	assert.True(setupConsentFromStore(t.Context(), c, st).Visual, "matching active account scope")
	assert.Empty(c.Vector.Multimodal.Scope.SourceIDs, "status must not mutate the supplied config")
	_, err = st.GetOrCreateSource("gmail", "other@example.com")
	require.NoError(err)
	for _, account := range []string{"other@example.com", "missing@example.com"} {
		changed := *c
		changed.Vector.Multimodal.Scope.Accounts = []string{account}
		env := setupEnvironment{
			lookupEnv: func(string) (string, bool) { return "synthetic-key", true }, fileExists: defaultFileExists,
			consent: setupConsentFromStore(t.Context(), &changed, st),
		}
		assert.Equal(laneStatePending, visualSearchLane(&changed, env).State, account)
	}
}

type unavailableVisualCredentialOpener struct{}

func (unavailableVisualCredentialOpener) OpenStream(
	context.Context, string,
) (io.ReadCloser, int64, error) {
	return nil, 0, errors.New("content unavailable in credential test")
}

func TestNewVisualRuntimeUsesStoredCredentialSnapshotAndRejectsRedirectReplay(t *testing.T) {
	t.Setenv("VOYAGE_API_KEY", "")
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "msgvault.db")
	mainStore := testutil.NewSQLiteTestStoreAt(t, mainPath)
	backend, err := sqlitevec.Open(t.Context(), sqlitevec.Options{
		Path: filepath.Join(dir, "vectors.db"), MainPath: mainPath,
		MainDB: mainStore.DB(), Dimension: 4,
	})
	require.NoError(t, err)
	t.Cleanup(func() { _ = backend.Close() })

	policy, err := voyage.NewPolicy(voyage.PolicyConfig{
		Model: voyage.DefaultModel, Dimension: 1024,
		Media: media.Policy{MaxBytes: 20 << 20, MaxPixels: 16_000_000, AllowStill: true, AllowVideo: true},
	})
	require.NoError(t, err)
	manifest, err := voyagetest.SyntheticManifest(policy, voyage.CapabilityQueryText)
	require.NoError(t, err)
	manifestPath := filepath.Join(dir, "voyage-capabilities.json")
	require.NoError(t, writeVisualCapabilityManifest(manifestPath, manifest))

	cfg := config.NewDefaultConfig()
	testCtx := testInvocationContext(t.Context(), cfg, invocationOptions{})
	_ = testCtx
	cfg.Data.DataDir = dir
	cfg.Vector.Multimodal.Enabled = true
	cfg.Vector.Multimodal.CapabilitiesFile = manifestPath
	empty, err := providercredentials.Read(cfg.TokensDir())
	require.NoError(t, err)
	stored, err := providercredentials.Put(cfg.TokensDir(), empty.ETag,
		providercredentials.VectorMultimodalID, cfg.Vector.Multimodal.Endpoint, "stored-at-startup")
	require.NoError(t, err)
	startup, err := providercredentials.Read(cfg.TokensDir())
	require.NoError(t, err)
	apiKey, err := resolveProviderCredentialFromSnapshot(startup,
		providercredentials.VectorMultimodalID, cfg.Vector.Multimodal.Endpoint,
		cfg.Vector.Multimodal.APIKeyEnv)
	require.NoError(t, err)
	_, err = providercredentials.Put(cfg.TokensDir(), stored.ETag,
		providercredentials.VectorMultimodalID, cfg.Vector.Multimodal.Endpoint, "stored-after-startup")
	require.NoError(t, err)

	var authorization string
	var redirectedAuthorization string
	target := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		redirectedAuthorization = r.Header.Get("Authorization")
	}))
	t.Cleanup(target.Close)
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		authorization = r.Header.Get("Authorization")
		w.Header().Set("Location", target.URL+"/replayed")
		w.WriteHeader(http.StatusTemporaryRedirect)
	}))
	t.Cleanup(origin.Close)
	targetURL, err := url.Parse(origin.URL)
	require.NoError(t, err)
	transport := origin.Client().Transport
	httpClient := &http.Client{Timeout: 5 * time.Second, Transport: visualCredentialRoundTripFunc(
		func(request *http.Request) (*http.Response, error) {
			clone := request.Clone(request.Context())
			clone.URL.Scheme = targetURL.Scheme
			clone.URL.Host = targetURL.Host
			return transport.RoundTrip(clone)
		},
	)}

	runtime, err := newVisualRuntime(
		testCtx, cfg.Vector, mainStore, backend, unavailableVisualCredentialOpener{},
		visualRuntimeCredential{APIKey: apiKey, HTTPClient: httpClient},
	)
	require.NoError(t, err)
	search := visualSearchFixture(t, cfg, runtime)
	response := search("")
	require.Equal(t, http.StatusServiceUnavailable, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), visual.ErrSearchNotReady.Error())
	_, _, err = runtime.Provider.EmbedQuery(testCtx, visual.QueryInput{Text: "private query"})
	require.Error(t, err)
	assert.Equal(t, "Bearer stored-at-startup", authorization)
	assert.Empty(t, redirectedAuthorization)
}

type kitTestOpener map[string][]byte

func (o kitTestOpener) OpenStream(_ context.Context, hash string) (io.ReadCloser, int64, error) {
	data := o[hash]
	return io.NopCloser(bytes.NewReader(data)), int64(len(data)), nil
}

type builtinMissingOpener kitTestOpener

func (o builtinMissingOpener) OpenStream(ctx context.Context, hash string) (io.ReadCloser, int64, error) {
	if _, ok := o[hash]; !ok {
		return nil, 0, visual.ErrContentUnavailable
	}
	return kitTestOpener(o).OpenStream(ctx, hash)
}

func TestBuiltinVisualRetrySkipsMissingFilesAndActivatesSearch(t *testing.T) {
	var outage atomic.Bool
	outage.Store(true)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if outage.Load() {
			http.Error(w, "unavailable", http.StatusInternalServerError)
			return
		}
		vec := make([]float32, 768)
		vec[0] = 1
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"index": 0, "embedding": vec}}}))
	}))
	t.Cleanup(server.Close)
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, mainPath)
	backend, err := sqlitevec.Open(t.Context(), sqlitevec.Options{Path: filepath.Join(dir, "vectors.db"), MainPath: mainPath, MainDB: st.DB(), Dimension: 1024})
	require.NoError(t, err)
	t.Cleanup(func() { _ = backend.Close() })
	source, err := st.GetOrCreateSource("gmail", "visual@example.test")
	require.NoError(t, err)
	conversation, err := st.EnsureConversation(t.Context(), source.ID, "thread", "Thread")
	require.NoError(t, err)
	opener := builtinMissingOpener{}
	var healthy []int64
	for i := range 8 {
		id, err := st.UpsertMessage(&store.Message{ConversationID: conversation, SourceID: source.ID, SourceMessageID: fmt.Sprintf("photo-%d", i), MessageType: "email"})
		require.NoError(t, err)
		hash := fmt.Sprintf("%064x", i+1)
		data := mediatest.JPEG(4, 4, color.White)
		opener[hash] = data
		require.NoError(t, st.UpsertAttachmentRecord(t.Context(), id, store.AttachmentWrite{Filename: "photo.jpg", MIMEType: "image/jpeg", StoragePath: hash[:2] + "/" + hash, ContentHash: hash, Size: int64(len(data)), Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceImporterSemantics, SourcePartKey: "part:1"}))
		if i >= 4 {
			healthy = append(healthy, id)
		}
	}
	cfg := config.NewDefaultConfig()
	cfg.Vector.Multimodal.Enabled = true
	cfg.Vector.Multimodal.Provider = "builtin"
	cfg.Vector.ApplyDefaults()
	runtime, err := newVisualRuntime(t.Context(), cfg.Vector, st, backend, opener, visualRuntimeCredential{HTTPClient: server.Client(), ConnectBuiltin: func(context.Context, bool) (string, error) { return server.URL + "/v1", nil }})
	require.NoError(t, err)
	builtin, ok := runtime.Provider.(*visual.BuiltinProvider)
	require.True(t, ok)
	fingerprint := runtime.Generation.Fingerprint
	runtime.Reconciler, err = visual.NewReconciler(st, opener, visual.ReconcileConfig{GenerationID: runtime.Generation.ID, ConsumerKey: "visual/" + fingerprint, PageSize: 2, MaxScanPagesPerPass: 1, LeaseOwner: "visual/" + fingerprint, LeaseDuration: 6 * time.Minute, MediaPolicy: builtin.VisualPolicy(), ContextPolicy: visual.ContextPolicy{ExcludeContext: true, InputVersion: fingerprint, EligibilityVersion: fingerprint}})
	require.NoError(t, err)
	require.NoError(t, runBuiltinVisualJob(t.Context(), runtime, builtin))
	for i := 1; i <= 4; i++ {
		delete(opener, fmt.Sprintf("%064x", i))
	}
	outage.Store(false)
	require.NoError(t, runBuiltinVisualJob(t.Context(), runtime, builtin))
	_, err = st.ActiveVisualGeneration(t.Context())
	require.NoError(t, err)
	search, err := visual.NewSearchService(st, runtime.Provider, runtime.Backend, true)
	require.NoError(t, err)
	response, err := search.Search(t.Context(), visual.SearchQuery{Text: "photo", Limit: 10})
	require.NoError(t, err)
	var found []int64
	for _, result := range response.Results {
		found = append(found, result.MessageID)
	}
	assert.ElementsMatch(t, healthy, found)
}

func TestKitVisualRuntimeConsentWithoutManifest(t *testing.T) {
	for _, tc := range []struct {
		name      string
		retryable bool
	}{{"success", false}, {"retryable photo", true}} {
		t.Run(tc.name, func(t *testing.T) {
			images := make([][]byte, 2)
			for i, shade := range []uint8{50, 200} {
				width, height := 2, 2
				if i == 0 {
					width, height = 4001, 4000
				}
				images[i] = mediatest.PNG(width, height, color.RGBA{R: shade, A: 255})
				require.LessOrEqual(t, len(images[i]), 20<<20)
			}
			documentRequests := 0
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				assert.Equal(t, "Bearer synthetic-kit-key", r.Header.Get("Authorization"))
				assert.Equal(t, "/v1/embed", r.URL.Path)
				var payload struct {
					Inputs []struct {
						Data string `json:"data"`
					} `json:"inputs"`
				}
				if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&payload)) || !assert.Len(t, payload.Inputs, 1) {
					return
				}
				data := payload.Inputs[0].Data
				if data != "" {
					documentRequests++
				}
				if tc.retryable && data == base64.StdEncoding.EncodeToString(images[1]) {
					http.Error(w, "unavailable", http.StatusInternalServerError)
					return
				}
				vector := make([]float32, 1024)
				vector[0] = 1
				if data == base64.StdEncoding.EncodeToString(images[1]) {
					vector[0], vector[1] = 0, 1
				}
				assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"index": 0, "embedding": vector}}}))
			}))
			t.Cleanup(server.Close)
			dir := t.TempDir()
			mainPath := filepath.Join(dir, "msgvault.db")
			st := testutil.NewSQLiteTestStoreAt(t, mainPath)
			backend, err := sqlitevec.Open(t.Context(), sqlitevec.Options{Path: filepath.Join(dir, "vectors.db"), MainPath: mainPath, MainDB: st.DB(), Dimension: 1024})
			require.NoError(t, err)
			t.Cleanup(func() { _ = backend.Close() })
			source, err := st.GetOrCreateSource("gmail", "visual@example.com")
			require.NoError(t, err)
			conversation, err := st.EnsureConversation(t.Context(), source.ID, "thread", "Thread")
			require.NoError(t, err)
			opener := kitTestOpener{}
			var messages []int64
			for i, hash := range []string{strings.Repeat("a1", 32), strings.Repeat("b2", 32)} {
				id, err := st.UpsertMessage(&store.Message{ConversationID: conversation, SourceID: source.ID, SourceMessageID: fmt.Sprintf("photo-%d", i), MessageType: "email"})
				require.NoError(t, err)
				messages = append(messages, id)
				opener[hash] = images[i]
				require.NoError(t, st.UpsertAttachmentRecord(t.Context(), id, store.AttachmentWrite{Filename: "photo.png", MIMEType: "image/png", StoragePath: hash[:2] + "/" + hash, ContentHash: hash, Size: int64(len(images[i])), Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceImporterSemantics, SourcePartKey: "part:1"}))
			}
			cfg := config.NewDefaultConfig()
			cfg.Vector.Multimodal.Enabled = true
			cfg.Vector.Multimodal.Provider = "kit"
			cfg.Vector.Multimodal.Endpoint = server.URL + "/v1"
			cfg.Vector.Multimodal.Model = "model"
			cfg.Vector.Multimodal.Dimension = 1024
			cfg.Vector.Multimodal.APIKeyEnv = ""
			cfg.Vector.Multimodal.CapabilitiesFile = ""
			start := func() *visualFeatures {
				t.Helper()
				runtime, err := newVisualRuntime(t.Context(), cfg.Vector, st, backend, opener, visualRuntimeCredential{HTTPClient: server.Client(), APIKey: "synthetic-kit-key"})
				require.NoError(t, err)
				return runtime
			}
			runtime := start()
			require.NoError(t, st.ConsentVisualGeneration(t.Context(), runtime.Generation.ID, runtime.PolicyFingerprint))
			assert.True(t, setupVisualConsent(t.Context(), cfg, st))
			for range 10 {
				_, err = executeVisualPass(t.Context(), runtime)
				require.NoError(t, err)
				if _, err = st.ActiveVisualGeneration(t.Context()); err == nil {
					break
				}
			}
			generation, err := st.GetVisualGeneration(t.Context(), runtime.Generation.ID)
			require.NoError(t, err)
			if tc.retryable {
				assert.Equal(t, store.VisualGenerationBuilding, generation.State)
				status, err := runtime.Reconciler.Status(t.Context(), visual.ProviderUsage{}, false, false)
				require.NoError(t, err)
				assert.EqualValues(t, 1, status.Retryable)
				assert.GreaterOrEqual(t, documentRequests, 2)
				return
			}
			_, err = st.ActiveVisualGeneration(t.Context())
			require.NoError(t, err)
			search, err := visual.NewSearchService(st, runtime.Provider, runtime.Backend, true)
			require.NoError(t, err)
			response, err := search.Search(t.Context(), visual.SearchQuery{Text: "beach at sunset", Limit: 5})
			require.NoError(t, err)
			require.Len(t, response.Results, 2)
			assert.Equal(t, 2, documentRequests)
			assert.Equal(t, messages[0], response.Results[0].MessageID)

			// Reproduce an archive whose last scan skipped a body photo under the old policy.
			ctx := t.Context()
			hash := strings.Repeat("c3", 32)
			opener[hash] = mediatest.PNG(320, 240, color.White)
			require.NoError(t, st.UpsertAttachmentRecord(ctx, messages[0], store.AttachmentWrite{
				Filename: "body.png", MIMEType: "image/png", StoragePath: hash[:2] + "/" + hash, ContentHash: hash,
				Size: int64(len(opener[hash])), Role: store.AttachmentRoleInline, RoleSource: store.AttachmentRoleSourceMIMEDisposition, SourcePartKey: "part:2",
			}))
			key := "visual/" + generation.Fingerprint
			_, err = st.SyncVisualGenerationCapabilityFingerprint(ctx, generation.ID, key, generation.Fingerprint)
			require.NoError(t, err)
			require.NoError(t, st.ConsentVisualGeneration(ctx, generation.ID, generation.Fingerprint))
			consumer, err := st.GetAttachmentChangeConsumer(ctx, key)
			require.NoError(t, err)
			require.NoError(t, st.CompleteAttachmentChangeReconciliation(ctx, key, consumer.BaselineSequence))

			cfg.Vector.Multimodal.Schedule.Cron = "0 0 1 1 *"
			runtime = start()
			assert.Equal(t, generation.ID, runtime.Generation.ID)
			assert.False(t, setupVisualConsent(ctx, cfg, st))
			needsScan, err := runtime.Reconciler.NeedsFullReconcile(ctx)
			require.NoError(t, err)
			assert.False(t, needsScan)
			search, err = visual.NewSearchService(st, runtime.Provider, runtime.Backend, true)
			require.NoError(t, err)
			response, err = search.Search(ctx, visual.SearchQuery{Text: "beach at sunset", Limit: 5})
			require.NoError(t, err)
			assert.Len(t, response.Results, 2)

			srv := api.NewServerWithOptions(api.ServerOptions{Config: cfg, OperationHistoryReader: st, Store: &storeAPIAdapter{store: st}, Logger: testDiscardLogger()})
			sched := scheduler.New(nil)
			t.Cleanup(func() {
				assert.NoError(t, srv.Shutdown(context.WithoutCancel(ctx)))
				<-sched.Stop().Done()
			})
			publishVisualVectorFeatures(st, srv, sched, &vectorFeatures{Cfg: cfg.Vector, Visual: runtime}, &invocation{cfg: cfg, logger: testDiscardLogger()})
			newBody := strings.Repeat("e5", 32)
			opener[newBody] = mediatest.PNG(320, 240, color.Black)
			require.NoError(t, st.UpsertAttachmentRecord(ctx, messages[1], store.AttachmentWrite{
				Filename: "inline.png", MIMEType: "image/png", StoragePath: newBody[:2] + "/" + newBody, ContentHash: newBody,
				Size: int64(len(opener[newBody])), Role: store.AttachmentRoleInline, RoleSource: store.AttachmentRoleSourceMIMEDisposition, SourcePartKey: "part:3",
			}))
			attachment := strings.Repeat("d4", 32)
			opener[attachment] = mediatest.PNG(64, 64, color.Black)
			require.NoError(t, st.UpsertAttachmentRecord(ctx, messages[1], store.AttachmentWrite{
				Filename: "attached.png", MIMEType: "image/png", StoragePath: attachment[:2] + "/" + attachment, ContentHash: attachment,
				Size: int64(len(opener[attachment])), Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceMIMEDisposition, SourcePartKey: "part:2",
			}))
			status := httptest.NewRecorder()
			srv.Router().ServeHTTP(status, httptest.NewRequestWithContext(ctx, http.MethodGet, "/api/v1/operations/status", nil))
			require.Equal(t, http.StatusOK, status.Code)
			var body api.OperationStatusResponse
			require.NoError(t, json.Unmarshal(status.Body.Bytes(), &body))
			assert.Equal(t, []operations.ActionID{operations.ActionVisualBuild, operations.ActionVisualResume}, body.Lanes[6].SupportedActions)
			require.NoError(t, sched.TriggerJob("multimodal-attachments"))
			require.Equal(t, 3, documentRequests)
			response, err = search.Search(ctx, visual.SearchQuery{Text: "beach at sunset", Limit: 5})
			require.NoError(t, err)
			require.Len(t, response.Results, 3)
			for _, photo := range response.Results {
				assert.NotEqual(t, hash, photo.BlobHash)
				assert.NotEqual(t, newBody, photo.BlobHash)
			}

			router := srv.Router()
			retry := fmt.Sprintf(`{"message_id":%d,"blob_hash":"%s"}`, messages[0], hash)
			result := serveVisualOperationRequest(t, router, "/api/v1/multimodal/retry", retry)
			assert.Equal(t, http.StatusBadGateway, result.Code, result.Body.String())
			result = serveVisualOperationRequest(t, router, "/api/v1/multimodal/run", "")
			require.Equal(t, http.StatusOK, result.Code, result.Body.String())
			assert.Equal(t, 3, documentRequests)
			result = serveVisualOperationRequest(t, router, "/api/v1/multimodal/build", `{"consent":true}`)
			require.Equal(t, http.StatusOK, result.Code, result.Body.String())
			require.NoError(t, sched.TriggerJob("multimodal-attachments"))
			assert.Equal(t, 5, documentRequests)
			response, err = search.Search(ctx, visual.SearchQuery{Text: "beach at sunset", Limit: 5})
			require.NoError(t, err)
			assert.Len(t, response.Results, 5)
			needsScan, err = start().Reconciler.NeedsFullReconcile(ctx)
			require.NoError(t, err)
			assert.False(t, needsScan)
		})
	}
}

func TestVisualCredentialMismatch(t *testing.T) {
	for _, tc := range []struct {
		provider, storedEndpoint string
		wantError                bool
	}{
		{"kit", "https://api.voyageai.com/v1", false}, {"voyage", "https://embed.example.com/v1", true},
	} {
		t.Run(tc.provider, func(t *testing.T) {
			dir := t.TempDir()
			mainPath := filepath.Join(dir, "msgvault.db")
			cfg := config.NewDefaultConfig()
			cfg.HomeDir, cfg.Data.DataDir = dir, dir
			cfg.Vector.Enabled = true
			cfg.Vector.DBPath = filepath.Join(dir, "vectors.db")
			cfg.Vector.Embeddings.Endpoint = "https://example.com/v1"
			cfg.Vector.Embeddings.Model = "text-model"
			cfg.Vector.Embeddings.Dimension = 4
			cfg.Vector.Multimodal.Enabled = true
			if tc.provider == "kit" {
				cfg.Vector.Multimodal.Provider = "kit"
				cfg.Vector.Multimodal.Endpoint = "https://embed.example.com/v1"
				cfg.Vector.Multimodal.Model = "model"
				cfg.Vector.Multimodal.Dimension = 1024
				cfg.Vector.Multimodal.APIKeyEnv = ""
			}
			empty, err := providercredentials.Read(cfg.TokensDir())
			require.NoError(t, err)
			_, err = providercredentials.Put(cfg.TokensDir(), empty.ETag, providercredentials.VectorMultimodalID, tc.storedEndpoint, "old-key")
			require.NoError(t, err)
			ctx := withTestConfig(t, cfg)
			st := testutil.NewSQLiteTestStoreAt(t, mainPath)
			features, err := setupVectorFeatures(ctx, st, mainPath, false, unavailableVisualCredentialOpener{})
			if tc.wantError {
				require.ErrorIs(t, err, providercredentials.ErrOriginMismatch)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, features)
			t.Cleanup(func() { _ = features.Close() })
			assert.NotNil(t, features.HybridEngine)
			assert.Nil(t, features.Visual)
		})
	}
}

func TestKitVisualSetupReportsCredentials(t *testing.T) {
	cfg := config.NewDefaultConfig()
	cfg.Vector.Multimodal.Enabled = true
	cfg.Vector.Multimodal.Provider = "builtin"
	assert.Equal(t, laneStateOn, visualSearchLane(cfg, setupEnvironment{}).State)
	cfg.Vector.Multimodal.Provider = "kit"
	cfg.Vector.Multimodal.Endpoint = "https://embed.example.com/v1"
	cfg.Vector.Multimodal.Model = "model"
	cfg.Vector.Multimodal.APIKeyEnv = "EMBED_KEY"
	require.NoError(t, cfg.Vector.Multimodal.Validate())
	env := setupEnvironment{consent: &setupConsentState{Visual: true}, lookupEnv: func(string) (string, bool) { return "", false }}
	assert.Equal(t, laneStatePending, visualSearchLane(cfg, env).State)
	env.lookupEnv = func(string) (string, bool) { return "key", true }
	assert.Equal(t, laneStateOn, visualSearchLane(cfg, env).State)
	cfg.Vector.Multimodal.Provider = "vertex"
	cfg.Vector.Multimodal.APIKeyEnv = ""
	cfg.Vector.Multimodal.Endpoint = "https://aiplatform.googleapis.com/v1/projects/project-a/locations/global/publishers/google/models"
	cfg.Vector.Multimodal.Model = "gemini-embedding-2"
	require.NoError(t, cfg.Vector.Multimodal.Validate())
	env.googleADC = func() error { return errors.New("missing") }
	assert.Equal(t, laneStatePending, visualSearchLane(cfg, env).State)
	env.googleADC = func() error { return nil }
	assert.Equal(t, laneStateOn, visualSearchLane(cfg, env).State)
}

type builtinVisualFixture struct {
	server   *httptest.Server
	fail     atomic.Bool
	st       *store.Store
	backend  *sqlitevec.Backend
	opener   kitTestOpener
	cfg      *config.Config
	addPhoto func([]byte) int64
}

func newBuiltinVisualFixture(t *testing.T) *builtinVisualFixture {
	t.Helper()
	f := &builtinVisualFixture{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if f.fail.Load() {
			w.WriteHeader(http.StatusUnauthorized)
			return
		}
		var payload struct {
			Inputs []struct {
				Role string `json:"role"`
				Text string `json:"text"`
				Data string `json:"data"`
			} `json:"inputs"`
		}
		if !assert.NoError(t, json.NewDecoder(r.Body).Decode(&payload)) || !assert.Len(t, payload.Inputs, 1) {
			return
		}
		if payload.Inputs[0].Data != "" {
			data, err := base64.StdEncoding.DecodeString(payload.Inputs[0].Data)
			if !assert.NoError(t, err) {
				return
			}
			img, _, err := image.Decode(bytes.NewReader(data))
			if !assert.NoError(t, err) {
				return
			}
			r, _, _, _ := img.At(0, 0).RGBA()
			if r < 0x8000 {
				http.Error(w, "unavailable", http.StatusInternalServerError)
				return
			}
		}
		vec := make([]float32, 768)
		vec[0] = 1
		assert.NoError(t, json.NewEncoder(w).Encode(map[string]any{"data": []any{map[string]any{"index": 0, "embedding": vec}}}))
	}))
	t.Cleanup(server.Close)
	dir := t.TempDir()
	mainPath := filepath.Join(dir, "msgvault.db")
	st := testutil.NewSQLiteTestStoreAt(t, mainPath)
	backend, err := sqlitevec.Open(t.Context(), sqlitevec.Options{Path: filepath.Join(dir, "vectors.db"), MainPath: mainPath, MainDB: st.DB(), Dimension: 1024})
	require.NoError(t, err)
	t.Cleanup(func() { _ = backend.Close() })
	source, err := st.GetOrCreateSource("gmail", "visual@example.test")
	require.NoError(t, err)
	conversation, err := st.EnsureConversation(t.Context(), source.ID, "thread", "Thread")
	require.NoError(t, err)
	opener := kitTestOpener{}
	f.server, f.st, f.backend, f.opener = server, st, backend, opener
	f.addPhoto = func(data []byte) int64 {
		t.Helper()
		i := len(opener) + 1
		id, err := st.UpsertMessage(&store.Message{ConversationID: conversation, SourceID: source.ID, SourceMessageID: fmt.Sprintf("photo-%d", i), MessageType: "email"})
		require.NoError(t, err)
		hash := fmt.Sprintf("%064x", i)
		opener[hash] = data
		require.NoError(t, st.UpsertAttachmentRecord(t.Context(), id, store.AttachmentWrite{Filename: "beach.jpg", MIMEType: "image/jpeg", StoragePath: hash[:2] + "/" + hash, ContentHash: hash, Size: int64(len(data)), Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceImporterSemantics, SourcePartKey: "part:1"}))
		return id
	}
	f.cfg = config.NewDefaultConfig()
	f.cfg.Vector.Multimodal.Enabled = true
	f.cfg.Vector.Multimodal.Provider = "builtin"
	f.cfg.Vector.ApplyDefaults()
	return f
}

func TestBuiltinVisualRuntimeIndexesAndSearches(t *testing.T) {
	f := newBuiltinVisualFixture(t)
	st, opener := f.st, f.opener
	f.addPhoto(mediatest.JPEG(64, 64, color.Black))
	photo := mediatest.JPEG(64, 64, color.White)
	truncated := photo[:len(photo)-2]
	_, _, err := image.DecodeConfig(bytes.NewReader(truncated))
	require.NoError(t, err)
	_, _, err = image.Decode(bytes.NewReader(truncated))
	require.Error(t, err)
	f.addPhoto(truncated)
	id := f.addPhoto(photo)
	addInline := func(width, height int, cid string, source store.AttachmentRoleSource) int64 {
		msg := f.addPhoto(mediatest.JPEG(width, height, color.White))
		role, _ := store.AttachmentRoleFromMIME("inline", true, cid)
		_, err := st.DB().ExecContext(t.Context(), "UPDATE attachments SET attachment_role=?, role_source=?, content_id=? WHERE message_id=?", role, source, cid, msg)
		require.NoError(t, err)
		return msg
	}
	body := addInline(320, 240, "", store.AttachmentRoleSourceMIMEDisposition)
	embedded := addInline(640, 480, "photo@example.com", store.AttachmentRoleSourceMIMEDisposition)
	addInline(100, 40, "", store.AttachmentRoleSourceMIMEDisposition)
	addInline(640, 480, "", store.AttachmentRoleSourceImporterSemantics)
	runtime, err := newVisualRuntime(t.Context(), f.cfg.Vector, st, f.backend, opener, visualRuntimeCredential{HTTPClient: f.server.Client(), ConnectBuiltin: func(context.Context, bool) (string, error) { return f.server.URL + "/v1", nil }})
	require.NoError(t, err)
	builtin, ok := runtime.Provider.(*visual.BuiltinProvider)
	require.True(t, ok)
	fingerprint := runtime.Generation.Fingerprint
	runtime.Reconciler, err = visual.NewReconciler(st, opener, visual.ReconcileConfig{
		GenerationID: runtime.Generation.ID, ConsumerKey: "visual/" + fingerprint,
		PageSize: 1, MaxScanPagesPerPass: 1, LeaseOwner: "visual/" + fingerprint, LeaseDuration: 6 * time.Minute,
		MediaPolicy: builtin.VisualPolicy(), ContextPolicy: visual.ContextPolicy{ExcludeContext: true, InputVersion: fingerprint, EligibilityVersion: fingerprint},
	})
	require.NoError(t, err)
	require.NoError(t, runBuiltinVisualJob(t.Context(), runtime, builtin))
	status, err := runtime.Reconciler.Status(t.Context(), visual.ProviderUsage{}, false, false)
	require.NoError(t, err)
	assert.EqualValues(t, 2, status.Terminal)
	assert.EqualValues(t, 1, status.Retryable)
	_, err = st.ActiveVisualGeneration(t.Context())
	require.NoError(t, err)
	search, err := visual.NewSearchService(st, runtime.Provider, runtime.Backend, true)
	require.NoError(t, err)
	response, err := search.Search(t.Context(), visual.SearchQuery{Text: "dog on the beach", Limit: 10})
	require.NoError(t, err)
	var found []int64
	for _, result := range response.Results {
		found = append(found, result.MessageID)
	}
	assert.ElementsMatch(t, []int64{id, body, embedded}, found)
	f.addPhoto(photo)
	require.NoError(t, runBuiltinVisualJob(t.Context(), runtime, builtin))
	response, err = search.Search(t.Context(), visual.SearchQuery{Text: "dog on the beach", Limit: 10})
	require.NoError(t, err)
	require.Len(t, response.Results, 4)
	f.addPhoto(photo)
	f.fail.Store(true)
	err = runBuiltinVisualJob(t.Context(), runtime, builtin)
	require.ErrorIs(t, err, visual.ErrProviderUnauthorized)
}

func TestBuiltinVisualOutageDoesNotReplaceGeneration(t *testing.T) {
	for _, existing := range []bool{false, true} {
		t.Run(fmt.Sprintf("existing=%t", existing), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				http.Error(w, "unavailable", http.StatusInternalServerError)
			}))
			t.Cleanup(server.Close)
			dir := t.TempDir()
			mainPath := filepath.Join(dir, "msgvault.db")
			st := testutil.NewSQLiteTestStoreAt(t, mainPath)
			backend, err := sqlitevec.Open(t.Context(), sqlitevec.Options{Path: filepath.Join(dir, "vectors.db"), MainPath: mainPath, MainDB: st.DB(), Dimension: 1024})
			require.NoError(t, err)
			t.Cleanup(func() { _ = backend.Close() })
			var old store.VisualGeneration
			if existing {
				old, err = st.EnsureVisualGeneration(t.Context(), store.VisualGenerationSpec{Fingerprint: "old", Model: "old", Dimension: 1024})
				require.NoError(t, err)
				require.NoError(t, st.ConsentVisualGeneration(t.Context(), old.ID, "old"))
				_, err = st.ActivateVisualGeneration(t.Context(), old.ID, 0)
				require.NoError(t, err)
			}
			source, err := st.GetOrCreateSource("gmail", "visual@example.test")
			require.NoError(t, err)
			conversation, err := st.EnsureConversation(t.Context(), source.ID, "thread", "Thread")
			require.NoError(t, err)
			id, err := st.UpsertMessage(&store.Message{ConversationID: conversation, SourceID: source.ID, SourceMessageID: "photo", MessageType: "email"})
			require.NoError(t, err)
			hash := fmt.Sprintf("%064x", 1)
			data := mediatest.JPEG(64, 64, color.White)
			opener := kitTestOpener{hash: data}
			require.NoError(t, st.UpsertAttachmentRecord(t.Context(), id, store.AttachmentWrite{Filename: "photo.jpg", MIMEType: "image/jpeg", StoragePath: hash[:2] + "/" + hash, ContentHash: hash, Size: int64(len(data)), Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceImporterSemantics, SourcePartKey: "part:1"}))
			cfg := config.NewDefaultConfig()
			cfg.Vector.Multimodal.Enabled = true
			cfg.Vector.Multimodal.Provider = "builtin"
			cfg.Vector.ApplyDefaults()
			runtime, err := newVisualRuntime(t.Context(), cfg.Vector, st, backend, opener, visualRuntimeCredential{HTTPClient: server.Client(), ConnectBuiltin: func(context.Context, bool) (string, error) { return server.URL + "/v1", nil }})
			require.NoError(t, err)
			builtin, ok := runtime.Provider.(*visual.BuiltinProvider)
			require.True(t, ok)
			ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
			defer cancel()
			require.NoError(t, runBuiltinVisualJob(ctx, runtime, builtin))
			generation, err := st.GetVisualGeneration(t.Context(), runtime.Generation.ID)
			require.NoError(t, err)
			assert.Equal(t, store.VisualGenerationBuilding, generation.State)
			active, err := st.ActiveVisualGeneration(t.Context())
			if existing {
				require.NoError(t, err)
				assert.Equal(t, old.ID, active.ID)
			} else {
				assert.Error(t, err)
			}
		})
	}
}

func builtinWithoutSetup(t *testing.T) (*builtinVisualFixture, *visualFeatures) {
	t.Helper()
	f := newBuiltinVisualFixture(t)
	connect := func(context.Context, bool) (string, error) {
		assert.Fail(t, "rejected requests must not start photo setup")
		return "", visual.ErrModelsMissing
	}
	vf, err := newVisualRuntime(t.Context(), f.cfg.Vector, f.st, f.backend, f.opener, visualRuntimeCredential{ConnectBuiltin: connect})
	require.NoError(t, err)
	return f, vf
}

func TestBuiltinVisualScheduledOffline(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("kennembed.exe cannot be a shell script")
	}
	files, err := embedassets.CurrentBundleNativeFiles()
	if err != nil {
		t.Skip(err)
	}
	dir := t.TempDir()
	bin := filepath.Join(dir, "bin", embedassets.BundleTag)
	require.NoError(t, os.MkdirAll(bin, 0o700))
	for _, name := range files {
		require.NoError(t, os.WriteFile(filepath.Join(bin, name), []byte("x"), 0o600))
	}
	const script = `#!/bin/sh
orig="$*"
model=""
offline=0
while [ "$#" -gt 0 ]; do
  case "$1" in
    --data-dir)
      [ "$#" -ge 2 ] || exit 1
      shift 2
      ;;
    --resolve-model)
      shift
      [ "$#" -ge 1 ] || exit 1
      model="$1"
      shift
      ;;
    --offline)
      offline=1
      shift
      ;;
    *)
      exit 1
      ;;
  esac
done
[ -n "$model" ] || exit 1
printf '%s|%s\n' "$LLAMA_CACHE" "$orig" >> "$PROBES"
[ "$offline" = 1 ] || exit 3
case "$model" in
  nomic-embed-multimodal-v1.5) exit "$PHOTO_EXIT" ;;
  *) exit "$TEXT_EXIT" ;;
esac
`
	require.NoError(t, os.WriteFile(filepath.Join(bin, "kennembed"), []byte(script), 0o700))
	t.Setenv("LLAMA_ARG_OFFLINE", "")
	for _, key := range []string{"LLAMA_CACHE", "HF_HUB_CACHE", "HUGGINGFACE_HUB_CACHE", "HF_HOME"} {
		t.Setenv(key, "")
	}
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	oldDir, oldEndpoint, oldTransport := localEmbeddingsDir, localEmbeddingEndpoint, http.DefaultTransport
	t.Cleanup(func() {
		localEmbeddingsDir, localEmbeddingEndpoint, http.DefaultTransport = oldDir, oldEndpoint, oldTransport
	})
	localEmbeddingsDir = func() (string, error) { return dir, nil }
	localEmbeddingEndpoint = func(context.Context, embedlocal.Options) (string, error) { return "http://127.0.0.1:0/v1", nil }
	http.DefaultTransport = visualCredentialRoundTripFunc(func(r *http.Request) (*http.Response, error) {
		assert.Fail(t, "unexpected download", "%s", r.URL)
		return nil, errors.New("unexpected download")
	})

	for _, tc := range []struct {
		name, textExit, photoExit string
		explicitCache             bool
	}{
		{"no models", "1", "1", false},
		{"missing photo model", "0", "1", false},
		{"photo resolver error", "0", "2", false},
		{"explicit cache/no models", "1", "1", true},
		{"explicit cache/missing photo model", "0", "1", true},
		{"explicit cache/photo resolver error", "0", "2", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cache := filepath.Join(dir, "hf")
			if tc.explicitCache {
				cache = filepath.Join(t.TempDir(), "models")
				t.Setenv("LLAMA_CACHE", cache)
			}
			log := filepath.Join(t.TempDir(), "probes")
			t.Setenv("PROBES", log)
			t.Setenv("TEXT_EXIT", tc.textExit)
			t.Setenv("PHOTO_EXIT", tc.photoExit)
			f := newBuiltinVisualFixture(t)
			f.cfg.Vector.Multimodal.Schedule.Cron = "0 0 1 1 *"
			vf, err := newVisualRuntime(t.Context(), f.cfg.Vector, f.st, f.backend, f.opener, visualRuntimeCredential{HTTPClient: f.server.Client()})
			require.NoError(t, err)
			sched := scheduler.New(nil)
			t.Cleanup(func() { <-sched.Stop().Done() })
			require.NoError(t, registerVisualJob(sched, vf, f.cfg))
			jobErr := sched.TriggerJob("multimodal-attachments")
			textProbe := "--resolve-model " + embedassets.DefaultTextHFRef + " --data-dir " + dir + " --offline\n"
			want := cache + "|" + textProbe
			if tc.textExit != "0" && !tc.explicitCache {
				// Kit also checks the inherited cache for existing models.
				want += "|" + textProbe
			}
			if tc.textExit == "0" {
				want += cache + "|--data-dir " + dir + " --resolve-model nomic-embed-multimodal-v1.5 --offline\n"
			}
			got, err := os.ReadFile(log)
			require.NoError(t, err)
			assert.Equal(t, want, string(got))
			if tc.photoExit == "2" {
				var exit *exec.ExitError
				require.ErrorAs(t, jobErr, &exit)
				assert.Equal(t, 2, exit.ExitCode())
				require.NotErrorIs(t, jobErr, visual.ErrModelsMissing)
			} else {
				require.NoError(t, jobErr)
			}
		})
	}
}

func TestBuiltinVisualFirstSearch(t *testing.T) {
	for _, tc := range []struct {
		name      string
		installed bool
	}{
		{name: "retry"},
		{name: "installed without schedule", installed: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newBuiltinVisualFixture(t)
			f.addPhoto(mediatest.JPEG(64, 64, color.White))
			cfg, st := f.cfg, f.st
			cfg.Vector.Multimodal.Schedule.Cron = ""
			var downloads atomic.Int32
			release := make(chan struct{})
			connect := func(ctx context.Context, download bool) (string, error) {
				if download {
					if downloads.Add(1) == 1 {
						return "", errors.New("download failed")
					}
					select {
					case <-ctx.Done():
						return "", ctx.Err()
					case <-release:
					}
				} else if !tc.installed {
					return "", visual.ErrModelsMissing
				}
				return f.server.URL + "/v1", nil
			}
			vf, err := newVisualRuntime(t.Context(), cfg.Vector, st, f.backend, f.opener, visualRuntimeCredential{HTTPClient: f.server.Client(), ConnectBuiltin: connect})
			require.NoError(t, err)
			search := visualSearchFixture(t, cfg, vf)
			response := search("!")
			require.Equal(t, http.StatusConflict, response.Code, response.Body.String())
			assert.Contains(t, response.Body.String(), "visual_cursor_changed")

			notice := func(check assert.TestingT, message string) {
				t.Helper()
				response := search("")
				assert.Equal(check, http.StatusServiceUnavailable, response.Code, response.Body.String())
				assert.Contains(check, response.Body.String(), "visual_search_not_ready")
				assert.Contains(check, response.Body.String(), message)
			}
			var want int32
			if tc.installed {
				notice(t, "Indexing photos.")
			} else {
				notice(t, "Downloading photo models (about 650 MB).")
				provider, ok := vf.Provider.(*visual.BuiltinProvider)
				require.True(t, ok)
				require.Eventually(t, provider.DownloadFailed, 5*time.Second, time.Millisecond)
				want = 2
				require.EventuallyWithT(t, func(c *assert.CollectT) {
					notice(c, "The last photo model download failed. Trying again (about 650 MB).")
					assert.Equal(c, want, downloads.Load())
				}, 5*time.Second, 100*time.Millisecond)
				notice(t, "about 650 MB")
				assert.Empty(t, visualOperationRuns(t, st))
				close(release)
			}
			require.Eventually(t, func() bool {
				gen, err := st.ActiveVisualGeneration(t.Context())
				return err == nil && gen.Consented
			}, 5*time.Second, 10*time.Millisecond)
			response = search("")
			require.Equal(t, http.StatusOK, response.Code, response.Body.String())
			assert.Contains(t, response.Body.String(), "beach.jpg")
			assert.Equal(t, want, downloads.Load())
		})
	}
}

func TestBuiltinVisualInvalidFilesFiltersSkipSetup(t *testing.T) {
	f, vf := builtinWithoutSetup(t)
	dir, cleanup := parquettest.NewBuilder(t).Build()
	t.Cleanup(cleanup)
	engine, err := analytics.Open(t.Context(), dir, "", nil)
	require.NoError(t, err)
	t.Cleanup(func() { assert.NoError(t, engine.Close()) })
	router := visualHTTPFixture(t, f.cfg, vf, engine)
	for filter, message := range map[string]string{
		`"sort":{"field":"bogus","direction":"desc"}`: "unknown file sort field",
		`"mime_families":["bogus"]`:                   "unknown MIME family",
	} {
		response := serveVisualOperationRequest(t, router, "/api/v1/files/search", `{"predicate":{},"visual_query":"beach",`+filter+`}`)
		assert.Equal(t, http.StatusBadRequest, response.Code, response.Body.String())
		assert.Contains(t, response.Body.String(), message)
		assert.Contains(t, response.Body.String(), "bogus")
	}
}

func TestBuiltinVisualBuildAfterRetireSkipsDownload(t *testing.T) {
	f, vf := builtinWithoutSetup(t)
	router := visualHTTPFixture(t, f.cfg, vf, nil)
	require.NoError(t, f.st.RetireVisualGeneration(t.Context(), vf.Generation.ID))
	response := serveVisualOperationRequest(t, router, "/api/v1/multimodal/build", `{"consent":true}`)
	require.Equal(t, http.StatusBadGateway, response.Code, response.Body.String())
	assert.Contains(t, response.Body.String(), "restart the daemon")
}
