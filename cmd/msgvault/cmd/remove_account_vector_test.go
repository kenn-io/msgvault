//go:build sqlite_vec

package cmd

import (
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/sqlitevec"
)

func TestRemoveAccountPrunesVectorsAndPreventsReusedIDMatch(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite vectors.db cleanup test requires SQLite")
	require := require.New(t)
	assert := assert.New(t)

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "msgvault.db")
	vecPath := filepath.Join(tmpDir, "vectors.db")

	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	srcA, err := st.GetOrCreateSource("gmail", "removed@example.com")
	require.NoError(err)
	convA, err := st.EnsureConversation(t.Context(), srcA.ID, "thread-a", "Removed Subject")
	require.NoError(err)
	removedMsgID, err := st.UpsertMessage(&store.Message{
		ConversationID:  convA,
		SourceID:        srcA.ID,
		SourceMessageID: "msg-a-1",
		MessageType:     "email",
		Subject:         sql.NullString{String: "Confidential merger notes", Valid: true},
		SentAt:          sql.NullTime{Time: time.Date(2025, 1, 1, 12, 0, 0, 0, time.UTC), Valid: true},
	})
	require.NoError(err)
	require.NoError(st.UpsertMessageBody(removedMsgID, sql.NullString{String: "Private content from removed account", Valid: true}, sql.NullString{}))

	backend, err := sqlitevec.Open(t.Context(), sqlitevec.Options{
		Path:        vecPath,
		MainPath:    dbPath,
		MainDB:      st.DB(),
		PolicyStore: st,
		Dimension:   4,
	})
	require.NoError(err)
	gen, err := backend.CreateGeneration(t.Context(), "test-model", 4, "test:4")
	require.NoError(err)
	removedVec := []float32{1, 0, 0, 0}
	require.NoError(backend.Upsert(t.Context(), gen, []vector.Chunk{
		{MessageID: removedMsgID, ChunkIndex: 0, Vector: removedVec},
	}))
	require.NoError(backend.ActivateGeneration(t.Context(), gen, true))
	require.NoError(backend.Close())
	require.NoError(st.Close())

	testCfg := &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
	}
	testCtx := testInvocationContext(t.Context(), testCfg, invocationOptions{})

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{"remove-account", "removed@example.com", "--yes"})
	getOutput := captureStdout(t)
	require.NoError(root.Execute())
	output := getOutput()
	assert.Contains(output, "Removed 1 message vector(s).")

	// Import a brand-new message in another account. Because removedMsgID was
	// the only message, SQLite reuses that exact row ID for the new message.
	reopened, err := store.Open(dbPath)
	require.NoError(err)
	t.Cleanup(func() { _ = reopened.Close() })
	srcB, err := reopened.GetOrCreateSource("gmail", "kept@example.com")
	require.NoError(err)
	convB, err := reopened.EnsureConversation(t.Context(), srcB.ID, "thread-b", "Unrelated Receipt")
	require.NoError(err)
	reusedMsgID, err := reopened.UpsertMessage(&store.Message{
		ConversationID:  convB,
		SourceID:        srcB.ID,
		SourceMessageID: "msg-b-1",
		MessageType:     "email",
		Subject:         sql.NullString{String: "Unrelated bakery receipt", Valid: true},
		SentAt:          sql.NullTime{Time: time.Date(2025, 1, 2, 12, 0, 0, 0, time.UTC), Valid: true},
	})
	require.NoError(err)
	require.Equal(removedMsgID, reusedMsgID, "new message must reuse the freed SQLite message ID")

	verifyBackend, err := sqlitevec.Open(t.Context(), sqlitevec.Options{
		Path:         vecPath,
		ExistingOnly: true,
		MainPath:     dbPath,
		MainDB:       reopened.DB(),
		PolicyStore:  reopened,
		ReadOnly:     true,
	})
	require.NoError(err)
	t.Cleanup(func() { _ = verifyBackend.Close() })

	hits, err := verifyBackend.Search(t.Context(), gen, removedVec, 10, vector.Filter{})
	require.NoError(err)
	assert.Empty(hits, "removed account's vector must not match a newly imported message reusing its ID")

	fusedHits, _, err := verifyBackend.FusedSearch(t.Context(), vector.FusedRequest{
		Generation: gen,
		QueryVec:   removedVec,
		KPerSignal: 10,
		Limit:      10,
		RRFK:       60,
	})
	require.NoError(err)
	assert.Empty(fusedHits, "fused search must return no hits for removed account's vector")
}

func TestRemoveAccountDoesNotCreateMissingVectorsDB(t *testing.T) {
	testutil.SkipIfPostgres(t, "SQLite vectors.db absence test requires SQLite")
	require := require.New(t)
	assert := assert.New(t)

	tmpDir := t.TempDir()
	dbPath := filepath.Join(tmpDir, "msgvault.db")
	vecPath := filepath.Join(tmpDir, "vectors.db")

	st := testutil.NewSQLiteTestStoreAt(t, dbPath)
	_, err := st.GetOrCreateSource("gmail", "novec@example.com")
	require.NoError(err)
	require.NoError(st.Close())

	testCfg := &config.Config{
		HomeDir: tmpDir,
		Data:    config.DataConfig{DataDir: tmpDir},
	}
	testCtx := testInvocationContext(t.Context(), testCfg, invocationOptions{})

	root := newTestRootCmd()
	root.SetContext(testCtx)
	root.AddCommand(newRemoveAccountLocalTestCmd())
	root.SetArgs([]string{"remove-account", "novec@example.com", "--yes"})
	require.NoError(root.Execute())

	assert.NoFileExists(vecPath, "remove-account must not create vectors.db when embeddings are absent")
}
