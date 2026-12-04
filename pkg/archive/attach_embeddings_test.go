package archive

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/api"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
)

func TestArchiveAttachEmbeddingsInPlace(t *testing.T) {
	assert := assert.New(t)
	require := require.New(t)

	st := testutil.NewTestStore(t)
	srv := NewServer(ServerOptions{Store: st})
	t.Cleanup(func() { require.NoError(srv.Shutdown(context.WithoutCancel(t.Context()))) })

	// Nil receiver, nil server, and empty archive are safe no-ops.
	var nilArchive *Archive
	nilArchive.AttachEmbeddings(srv)
	(&Archive{}).AttachEmbeddings(nil)
	(&Archive{}).AttachEmbeddings(srv)
	status, detail := srv.VectorStatus()
	assert.Equal(api.VectorStatusDisabled, status)
	assert.Empty(detail)

	// Error attachment transitions initializing -> error in place.
	srv.SetVectorInitializing()
	(&Archive{vectorErr: errors.New("pgvector missing")}).AttachEmbeddings(srv)
	status, detail = srv.VectorStatus()
	assert.Equal(api.VectorStatusError, status)
	assert.Equal("pgvector missing", detail)

	// Clearing back to initializing works before runtime components install.
	srv.SetVectorInitializing()
	status, detail = srv.VectorStatus()
	assert.Equal(api.VectorStatusInitializing, status)
	assert.Empty(detail)

	// Attaching an initialized embedding runtime transitions to ready in place
	// and locks out SetVectorInitializing / SetVectorDisabled.
	cfg := vector.Config{
		Enabled:    true,
		Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4},
	}
	engine := hybrid.NewEngine(nil, st.DB(), nil, hybrid.Config{
		ExpectedFingerprint: cfg.GenerationFingerprint(),
	})
	(&Archive{
		embeddings: &embeddingRuntime{
			config: cfg,
			engine: engine,
		},
	}).AttachEmbeddings(srv)

	status, detail = srv.VectorStatus()
	assert.Equal(api.VectorStatusReady, status)
	assert.Empty(detail)

	srv.SetVectorInitializing()
	srv.SetVectorDisabled()
	status, _ = srv.VectorStatus()
	assert.Equal(api.VectorStatusReady, status, "ready server attached via AttachEmbeddings must not demote")
}
