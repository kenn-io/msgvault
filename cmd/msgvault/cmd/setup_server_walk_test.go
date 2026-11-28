//go:build sqlite_vec

package cmd

import (
	"bytes"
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

	"github.com/spf13/cobra"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/docbank/document/voyage"
	"go.kenn.io/kit/embedclient"
	"go.kenn.io/kit/embedserver"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/attachmentstore"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/daemonclient"
	"go.kenn.io/msgvault/internal/scheduler"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector/sqlitevec"
)

func TestEmbeddingServerSwitchRecoveryArchive(t *testing.T) {
	ctx := t.Context()
	photoVectors := map[[32]byte]int{}
	backend := &testutil.KitBackend{VectorForInput: func(input embedclient.Input, dim int) []float32 {
		v := make([]float32, dim)
		if input.MediaType != "" {
			v[photoVectors[sha256.Sum256(input.Data)]] = 1
		} else if input.Role == "query" {
			v[1] = 1
		} else {
			v[0] = 1
		}
		return v
	}}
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
		photoVectors[digest] = i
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
	opener, err := attachmentstore.New(store.NewPackCatalog(st), attachmentsDir)
	require.NoError(t, err)
	t.Cleanup(func() { _ = opener.Close() })
	deps := f.deps(t)
	deps.textBuild = func(command *cobra.Command) error {
		c := f.load(t)
		cmd := &cobra.Command{}
		cmd.SetContext(testInvocationContext(command.Context(), c, invocationOptions{}))
		cmd.SetOut(io.Discard)
		cmd.SetErr(io.Discard)
		return runEmbedWithOptions(cmd, managedEmbedOptions{setupIfNeeded: true, backstop: true, yes: true})
	}
	attempts := 0
	var daemon *httptest.Server
	startDaemon := func(c *config.Config) error {
		b, err := sqlitevec.Open(ctx, sqlitevec.Options{Path: filepath.Join(f.dir, "vectors.db"), MainPath: c.DatabaseDSN(), MainDB: st.DB(), Dimension: c.Vector.Embeddings.Dimension})
		if err != nil {
			return err
		}
		t.Cleanup(func() { _ = b.Close() })
		vf, err := newVisualRuntime(ctx, c.Vector, st, b, opener, visualRuntimeCredential{})
		if err != nil {
			return err
		}
		apiServer := api.NewServer(c, st, nil, testDiscardLogger())
		publishVisualVectorFeatures(st, apiServer, scheduler.New(nil), &vectorFeatures{Visual: vf}, testInvocationWithConfig(c))
		daemon = httptest.NewServer(apiServer.Router())
		t.Cleanup(daemon.Close)
		return nil
	}
	deps.restart = func(_ *cobra.Command, c *config.Config) error { return startDaemon(c) }
	deps.visualBuild = func(command *cobra.Command) error {
		attempts++
		if attempts == 1 {
			return errors.New("synthetic visual interruption")
		}
		c := f.load(t)
		c.Remote.URL, c.Remote.AllowInsecure = daemon.URL, true
		cmd := &cobra.Command{}
		cmd.SetContext(testInvocationContext(command.Context(), c, invocationOptions{}))
		cmd.SetErr(io.Discard)
		return runVisualBuildLoop(cmd, true)
	}
	args := []string{"providers", "--embedding-server", server.URL + "/v1", "--embedding-model", "gemini-embedding-2", "--embedding-dimensions", "1024", "--yes"}
	_, err = runServerSetup(t, deps, nil, args...)
	require.ErrorContains(t, err, "synthetic visual interruption")
	textCount, _ := backend.Counts()
	require.Positive(t, textCount)
	before := embedGenByID(t, f.dir)
	assert.NotEqual(t, oldGeneration, before)
	_, err = runServerSetup(t, deps, nil, args...)
	require.NoError(t, err)
	textAfter, mediaAfter := backend.Counts()
	assert.Equal(t, textCount, textAfter)
	assert.Equal(t, before, embedGenByID(t, f.dir))
	assert.Equal(t, 3, mediaAfter)
	client, err := daemonclient.New(daemonclient.Config{URL: daemon.URL, AllowInsecure: true, HTTPClient: daemon.Client()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	response, err := client.SearchVisualAttachments(ctx, "image", nil, 5)
	require.NoError(t, err)
	require.Len(t, response.Results, 3)
	assert.Equal(t, "message-1", response.Results[0].SourceMessageID)
	visualConfig := f.load(t).Vector.Multimodal
	args = []string{"providers", "--embedding-server", server.URL + "/v1", "--embedding-model", "nomic-embed-text", "--embedding-dimensions", "768", "--yes"}
	_, err = runServerSetup(t, deps, nil, args...)
	require.NoError(t, err)
	assert.Equal(t, visualConfig, f.load(t).Vector.Multimodal)
	_, mediaAfter = backend.Counts()
	assert.Equal(t, 3, mediaAfter)
	newClient, err := daemonclient.New(daemonclient.Config{URL: daemon.URL, AllowInsecure: true, HTTPClient: daemon.Client()})
	require.NoError(t, err)
	t.Cleanup(func() { _ = newClient.Close() })
	response, err = newClient.SearchVisualAttachments(ctx, "image", nil, 5)
	require.NoError(t, err)
	require.Len(t, response.Results, 3)
	assert.Equal(t, "message-1", response.Results[0].SourceMessageID)
}
