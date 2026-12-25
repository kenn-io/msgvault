package api

import (
	"go.kenn.io/msgvault/internal/vector"
	"go.kenn.io/msgvault/internal/vector/hybrid"
)

var SummarySendersForTest = (*Server).summarySenders

func NewSenderRowsServerForTest(opts ServerOptions) (*Server, func(int64)) {
	vc := vector.Config{Embeddings: vector.EmbeddingsConfig{Model: "fake", Dimension: 4}}
	fp := vc.GenerationFingerprint()
	backend := &fakeVectorBackend{
		active:  &vector.Generation{ID: 1, Model: "fake", Dimension: 4, Fingerprint: fp, State: vector.GenerationActive},
		loadVec: []float32{1, 0, 0, 0},
	}
	search := hybrid.NewEngine(backend, nil, realEmbedder{dim: 4}, hybrid.Config{ExpectedFingerprint: fp, RRFK: 60, KPerSignal: 10})
	opts.VectorCfg, opts.Backend, opts.HybridEngine = vc, backend, search
	return NewServerWithOptions(opts), func(id int64) {
		rank := len(backend.searchHits) + 1
		backend.searchHits = append(backend.searchHits, vector.Hit{MessageID: id, Rank: rank, Score: 1 / float64(rank)})
	}
}
