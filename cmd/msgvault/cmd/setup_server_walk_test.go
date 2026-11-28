//go:build sqlite_vec

package cmd

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"io"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/voyage"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedserver"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/sqlitevec"
	"go.kenn.io/msgvault/internal/vector/visual"
)

type setupWalkBackend struct {
	text, media int
	read        func(context.Context) error
	readTime    time.Duration
}

func TestEmbeddingBuildIncompleteCallerContracts(t *testing.T) {
	state := scheduler.ConvergenceResult{MessageCoverageMissing: 2, PersonCoverageComplete: true, ReconciliationComplete: true}
	var out bytes.Buffer
	activated, err := activateBuiltGeneration(t.Context(), &cliActivationBackend{}, cliConvergenceChecker{state: state}, 7, vector.APIFormatOpenAI, &out, activationOptions{stderr: &out})
	require.NoError(t, err)
	assert.False(t, activated)
	assert.Contains(t, out.String(), "2 message(s)")
}

func (b *setupWalkBackend) Encode(ctx context.Context, dim int, inputs []embedclient.Input) ([][]float32, error) {
	if b.read != nil {
		start := time.Now()
		if err := b.read(ctx); err != nil {
			return nil, err
		}
		b.readTime = max(b.readTime, time.Since(start))
	}
	result := make([][]float32, len(inputs))
	for i, input := range inputs {
		if input.MediaType != "" {
			b.media++
		} else {
			b.text++
		}
		result[i] = make([]float32, dim)
		result[i][0] = 1
	}
	return result, nil
}

func TestEmbeddingServerSwitchRecoveryArchive(t *testing.T) {
	ctx := t.Context()
	backend := &setupWalkBackend{}
	server := httptest.NewServer(embedserver.Handler(backend, []string{"gemini-embedding-2", "nomic-embed-text"}))
	t.Cleanup(server.Close)
	oldCount := 0
	oldServer := fakeEmbeddingsServer(t, &oldCount, 768)
	oldConfig := strings.Replace(serverSetupOllamaText, "http://127.0.0.1:11434/v1", oldServer.URL, 1)
	f := newSetupProvidersFixture(t, oldConfig+serverSetupVoyagePhotos)
	f.writeVisualManifest(t, filepath.Join(f.dir, "capabilities.json"), voyage.CapabilityQueryText, voyage.CapabilityImagePNG)
	cfg := f.load(t)
	st, err := store.OpenForTest(ctx, cfg.DatabaseDSN())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	require.NoError(t, st.InitSchemaContext(ctx))
	f.store = st
	attachmentsDir := filepath.Join(f.dir, "attachments")
	for i := range 3 {
		_, id, err := testutil.CreateIndexedSourceMessage(ctx, st, "archive@example.test", fmt.Sprintf("message-%d", i), fmt.Sprintf("subject-%d", i), fmt.Sprintf("body-%d", i))
		require.NoError(t, err)
		pic := image.NewRGBA(image.Rect(0, 0, 2, 2))
		pic.Set(0, 0, color.RGBA{R: uint8(i + 1), A: 255})
		var data bytes.Buffer
		require.NoError(t, png.Encode(&data, pic))
		digest := sha256.Sum256(data.Bytes())
		hash := hex.EncodeToString(digest[:])
		path := filepath.Join(attachmentsDir, hash[:2], hash)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o700))
		require.NoError(t, os.WriteFile(path, data.Bytes(), 0o600))
		require.NoError(t, st.UpsertAttachmentRecord(ctx, id, store.AttachmentWrite{Filename: "image.png", MIMEType: "image/png", StoragePath: hash[:2] + "/" + hash, ContentHash: hash, Size: int64(data.Len()), State: "stored", Role: store.AttachmentRoleStandalone, RoleSource: store.AttachmentRoleSourceImporterSemantics, SourcePartKey: "image"}))
	}
	oldBuild := &cobra.Command{}
	oldBuild.SetContext(testInvocationContext(ctx, cfg, invocationOptions{}))
	oldBuild.SetOut(io.Discard)
	oldBuild.SetErr(io.Discard)
	require.NoError(t, runEmbedWithOptions(oldBuild, managedEmbedOptions{fullRebuild: true, yes: true}))
	assert.Equal(t, 3, oldCount)
	oldGeneration := embedGenByID(t, f.dir)
	oldBackend, err := sqlitevec.Open(ctx, sqlitevec.Options{Path: filepath.Join(f.dir, "vectors.db"), MainPath: cfg.DatabaseDSN(), MainDB: st.DB(), Dimension: 768})
	require.NoError(t, err)
	_, err = oldBackend.CreateGeneration(ctx, "old-model", 768, "old-model:768")
	require.NoError(t, err)
	require.NoError(t, oldBackend.Close())
	opener, err := attachmentstore.New(store.NewPackCatalog(st), attachmentsDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = opener.Close() })
	deps := f.deps(t)
	deps.restart = func(*cobra.Command, *config.Config) error { return nil }
	deps.textBuild = func(command *cobra.Command) error {
		c := f.load(t)
		cmd := &cobra.Command{}
		cmd.SetContext(testInvocationContext(command.Context(), c, invocationOptions{}))
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		return runEmbedWithOptions(cmd, managedEmbedOptions{setupIfNeeded: true, yes: true})
	}
	attempts := 0
	deps.visualBuild = func(command *cobra.Command) error {
		attempts++
		if attempts == 1 {
			return errors.New("synthetic visual interruption")
		}
		c := f.load(t)
		b, err := sqlitevec.Open(ctx, sqlitevec.Options{Path: filepath.Join(f.dir, "vectors.db"), MainPath: c.DatabaseDSN(), MainDB: st.DB(), Dimension: 1024})
		if err != nil {
			return err
		}
		defer func() { _ = b.Close() }()
		vf, err := newVisualRuntime(ctx, c.Vector, st, b, opener, visualRuntimeCredential{})
		if err != nil {
			return err
		}
		if err := st.ConsentVisualGeneration(ctx, vf.Generation.ID, vf.PolicyFingerprint); err != nil {
			return err
		}
		for range 10 {
			if _, err := runVisualOnce(ctx, vf); err != nil {
				return err
			}
			if _, err := st.ActiveVisualGeneration(ctx); err == nil {
				return nil
			}
		}
		status, err := vf.Reconciler.Status(ctx, visual.ProviderUsage{}, false, true)
		if err != nil {
			return err
		}
		return fmt.Errorf("visual build did not converge: %+v", status)
	}
	args := []string{"providers", "--embedding-server", server.URL + "/v1", "--embedding-model", "unsupported-model", "--embedding-dimensions", "1024", "--yes"}
	_, err = runServerSetup(t, deps, nil, args...)
	require.Error(t, err)
	failedBackend, err := sqlitevec.Open(ctx, sqlitevec.Options{Path: filepath.Join(f.dir, "vectors.db"), MainPath: cfg.DatabaseDSN(), MainDB: st.DB(), Dimension: 1024})
	require.NoError(t, err)
	failedBuild, err := failedBackend.BuildingGeneration(ctx)
	require.NoError(t, err)
	require.NotNil(t, failedBuild)
	assert.Equal(t, "unsupported-model", failedBuild.Model)
	active, err := failedBackend.ActiveGeneration(ctx)
	require.NoError(t, err)
	assert.Equal(t, oldGeneration[1].Int64, int64(active.ID))
	require.NoError(t, failedBackend.Close())
	_, err = runServerSetup(t, deps, nil, args...)
	require.Error(t, err)
	failedBackend, err = sqlitevec.Open(ctx, sqlitevec.Options{Path: filepath.Join(f.dir, "vectors.db"), MainPath: cfg.DatabaseDSN(), MainDB: st.DB(), Dimension: 1024})
	require.NoError(t, err)
	retriedBuild, err := failedBackend.BuildingGeneration(ctx)
	require.NoError(t, err)
	require.NotNil(t, retriedBuild)
	assert.Equal(t, failedBuild.ID, retriedBuild.ID)
	require.NoError(t, failedBackend.Close())
	args = []string{"providers", "--embedding-server", server.URL + "/v1", "--embedding-model", "gemini-embedding-2", "--embedding-dimensions", "1024", "--yes"}
	_, err = runServerSetup(t, deps, nil, args...)
	require.ErrorContains(t, err, "synthetic visual interruption")
	textCount := backend.text
	require.Positive(t, textCount)
	before := embedGenByID(t, f.dir)
	assert.NotEqual(t, oldGeneration, before)
	var subject string
	require.NoError(t, st.DB().QueryRowContext(ctx, `SELECT subject FROM messages WHERE subject = ?`, "subject-0").Scan(&subject))
	assert.Equal(t, "subject-0", subject)
	_, err = runServerSetup(t, deps, nil, args...)
	require.NoError(t, err)
	assert.Equal(t, textCount, backend.text)
	assert.Equal(t, before, embedGenByID(t, f.dir))
	assert.Equal(t, 3, backend.media)
	c := f.load(t)
	visualBackend, err := sqlitevec.Open(ctx, sqlitevec.Options{Path: filepath.Join(f.dir, "vectors.db"), MainPath: c.DatabaseDSN(), MainDB: st.DB(), Dimension: 1024})
	require.NoError(t, err)
	t.Cleanup(func() { _ = visualBackend.Close() })
	vf, err := newVisualRuntime(ctx, c.Vector, st, visualBackend, opener, visualRuntimeCredential{})
	require.NoError(t, err)
	search, err := visual.NewSearchService(st, vf.Provider, vf.Backend, false)
	require.NoError(t, err)
	search.ExpectFingerprint(vf.Generation.Fingerprint)
	query := make([]float32, 1024)
	query[0] = 1
	reads := 0
	backend.read = func(ctx context.Context) error {
		response, err := search.Search(ctx, visual.SearchQuery{Text: "image", QueryVector: query, Limit: 5})
		if err == nil && len(response.Results) != 3 {
			return fmt.Errorf("visual search returned %d results", len(response.Results))
		}
		reads++
		return err
	}
	args = []string{"providers", "--embedding-server", server.URL + "/v1", "--embedding-model", "nomic-embed-text", "--embedding-dimensions", "768", "--yes"}
	_, err = runServerSetup(t, deps, nil, args...)
	require.NoError(t, err)
	assert.Positive(t, reads)
	assert.Equal(t, 3, backend.media)
	t.Logf("slowest visual search during text switch: %s", backend.readTime)
}
