//go:build sqlite_vec

package evalcmd

import (
	"context"
	"database/sql"
	"encoding/json/v2"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"go.kenn.io/msgvault/internal/config"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
	"go.kenn.io/msgvault/internal/vector/sqlitevec"
)

// OpenVector attaches the SQLite vector index to the evaluation archive.
func OpenVector(ctx context.Context, mainStore *store.Store, cfg *config.Config,
	vecCfg vector.Config, embedClient hybrid.EmbeddingClient,
) (*Vector, error) {
	mainPath := cfg.DatabaseDSN()
	mainDB := mainStore.DB()

	vecDBPath := vecCfg.DBPath
	if vecDBPath == "" {
		vecDBPath = filepath.Join(cfg.Data.DataDir, "vectors.db")
	}
	if err := sqlitevec.RegisterExtension(); err != nil {
		return nil, fmt.Errorf("register sqlite-vec: %w", err)
	}
	backend, err := sqlitevec.Open(ctx, sqlitevec.Options{
		PolicyStore:     mainStore,
		Path:            vecDBPath,
		MainPath:        mainPath,
		Dimension:       vecCfg.Embeddings.Dimension,
		MainDB:          mainDB,
		BuildScope:      vecCfg.Embed.Scope.BuildScope(),
		ANNOversample:   vecCfg.Search.ANNOversample,
		ANNNProbe:       vecCfg.Search.ANNNProbe,
		AcceleratorMode: vecCfg.Search.SQLiteAccelerator,
	})
	if err != nil {
		return nil, fmt.Errorf("open vectors.db: %w", err)
	}
	// Keep the resolved generation: it is the one the hybrid engine will
	// search, and therefore the only one whose vector count describes this
	// run's index.
	active, err := vector.ResolveActiveForFingerprint(ctx, backend, vecCfg.GenerationFingerprint())
	if err != nil {
		_ = backend.Close()
		return nil, fmt.Errorf("resolve active generation: %w", err)
	}

	engine := hybrid.NewEngine(backend, mainDB, embedClient, hybrid.Config{
		ExpectedFingerprint: vecCfg.GenerationFingerprint(),
		RRFK:                vecCfg.Search.RRFK,
		KPerSignal:          vecCfg.Search.KPerSignal,
		SubjectBoost:        vecCfg.Search.SubjectBoost,
		// Without this the engine's index-scope check short-circuits to nil,
		// so an out-of-scope filter would run against an index holding no
		// vectors for that scope and its near-zero hit count would be scored
		// as genuinely poor retrieval instead of erroring.
		BuildScope: vecCfg.Embed.Scope.BuildScope(),
	})

	v := &Vector{Engine: engine, Close: func() { _ = backend.Close() }}
	v.collectVectorStats(ctx, mainDB, vecCfg, backend, vecDBPath, active.ID)
	return v, nil
}

// collectVectorStats records the embedding model, fusion parameters and index
// size in force for this run, so a score can never be read without knowing
// what produced it.
func (v *Vector) collectVectorStats(
	ctx context.Context, mainDB *sql.DB, vecCfg vector.Config, backend *sqlitevec.Backend, vecDBPath string, activeGen vector.GenerationID,
) {
	v.Provenance.VectorEnabled = true
	v.Provenance.EmbeddingModel = vecCfg.Embeddings.Model
	v.Provenance.APIFormat = string(vecCfg.Embeddings.EffectiveAPIFormat())
	v.Provenance.Dimension = vecCfg.Embeddings.Dimension
	v.Provenance.Endpoint = vecCfg.Embeddings.Endpoint
	v.Provenance.Backend = vecCfg.Backend
	v.Provenance.Fingerprint = vecCfg.GenerationFingerprint()
	v.Provenance.RRFK = vecCfg.Search.RRFK
	v.Provenance.KPerSignal = vecCfg.Search.KPerSignal
	v.Provenance.SubjectBoost = vecCfg.Search.SubjectBoost
	v.Provenance.IndexPath = vecDBPath

	if fi, err := os.Stat(vecDBPath); err == nil {
		v.Provenance.IndexSizeBytes = fi.Size()
	}
	// Backend.DB() is the backend's own accessor for exactly this kind of
	// read-only query, so the row count goes through it rather than opening a
	// second connection to the same file.
	//
	// Scope the count to the generation search reads. vectors.db keeps a
	// retired generation's rows — vec0 partition-key isolation means retiring
	// does not delete them — and a half-finished rebuild sits in the same
	// table, so COUNT(*) over the whole table describes the file on disk, not
	// the index this run queried. IndexSizeBytes already reports the file;
	// this number has to report the index.
	if vdb := backend.DB(); vdb != nil {
		_ = vdb.QueryRowContext(ctx,
			"SELECT COUNT(*) FROM embeddings WHERE generation_id = ?", int64(activeGen)).
			Scan(&v.Provenance.IndexedVectors)
		v.collectVectorCorpusStats(ctx, mainDB, vdb, vecCfg, activeGen)
	}
}

// collectVectorCorpusStats records the live population an account-scoped
// vector generation actually searches, when [vector.embed.scope] narrows it
// below the archive-wide Messages/Conversations collectCorpusStats already
// recorded.
//
// This deliberately does NOT require messages.embed_gen = gen, unlike
// Backend.EmbeddedMessageCount (production's own coverage accessor, built for
// a different question: "is this message's CURRENT content embedded"). A
// content change resets embed_gen to mark a message as needing re-embedding,
// but Backend.Search reads vectors.db purely by generation_id — it returns a
// message's stale vector until the re-embed actually runs, embed_gen or not.
// Requiring the stamp here would undercount relative to what a run can
// actually retrieve, the same "corpus" mismatch this field exists to fix in
// the other direction. So membership is: present in vectors.db for this
// generation, live, and in scope — exactly what Search can return, nothing
// narrower.
//
// Both counts are read from one query — the embedded message ids come from
// vectors.db, same as IndexedVectors reads, intersected once against
// main.db's live, scoped population — rather than a separate call per count,
// so a transient failure can only leave both at zero together, never one
// populated and the other not.
//
// Failures degrade the report rather than the run, same policy as
// collectCorpusStats: provenance is a courtesy to the reader, not a
// precondition for scoring.
func (v *Vector) collectVectorCorpusStats(
	ctx context.Context, mainDB *sql.DB, vdb *sql.DB, vecCfg vector.Config, gen vector.GenerationID,
) {
	if mainDB == nil || vdb == nil {
		return
	}

	rows, err := vdb.QueryContext(ctx,
		`SELECT DISTINCT message_id FROM embeddings WHERE generation_id = ?`, int64(gen))
	if err != nil {
		return
	}
	defer func() { _ = rows.Close() }()
	var ids []int64
	for rows.Next() {
		var id int64
		if err := rows.Scan(&id); err != nil {
			return
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil || len(ids) == 0 {
		return
	}

	blob, err := json.Marshal(ids)
	if err != nil {
		return
	}
	// BuildScope, not the raw config fields: it lowercases/trims message
	// types and drops non-positive source ids the same way the embed and
	// search paths already do, so a config value like "EMAIL" matches the
	// lowercase message_type rows the archive actually stores instead of
	// silently matching nothing.
	scope := vecCfg.Embed.Scope.BuildScope()
	where := `id IN (SELECT value FROM json_each(?))
		AND ` + store.LiveMessagesWhere("", true)
	args := []any{string(blob)}
	if len(scope.MessageTypes) > 0 {
		placeholders := make([]string, len(scope.MessageTypes))
		for i, typ := range scope.MessageTypes {
			placeholders[i] = "?"
			args = append(args, typ)
		}
		where += fmt.Sprintf(" AND message_type IN (%s)", strings.Join(placeholders, ","))
	}
	if len(scope.SourceIDs) > 0 {
		placeholders := make([]string, len(scope.SourceIDs))
		for i, id := range scope.SourceIDs {
			placeholders[i] = "?"
			args = append(args, id)
		}
		where += fmt.Sprintf(" AND source_id IN (%s)", strings.Join(placeholders, ","))
	}
	// One row, one query: reading both counts off the same scan means a
	// transient failure here can only leave both fields at their zero value
	// together, never one populated and the other not — a partial success
	// would print a self-contradictory line no error report explains.
	_ = mainDB.QueryRowContext(ctx,
		"SELECT COUNT(DISTINCT id), COUNT(DISTINCT conversation_id) FROM messages WHERE "+where, args...).
		Scan(&v.Provenance.VectorMessages, &v.Provenance.VectorConversations)
}
