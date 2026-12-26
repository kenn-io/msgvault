package api

import (
	"go.kenn.io/msgvault/internal/vector"
)

var SummarySendersForTest = (*Server).summarySenders

func SenderBackendForTest(fp string) (*fakeVectorBackend, realEmbedder, func(int64)) {
	backend := &fakeVectorBackend{
		active:  &vector.Generation{ID: 1, Model: "fake", Dimension: 4, Fingerprint: fp, State: vector.GenerationActive},
		loadVec: []float32{1, 0, 0, 0},
	}
	return backend, realEmbedder{dim: 4}, func(id int64) {
		rank := len(backend.searchHits) + 1
		backend.searchHits = append(backend.searchHits, vector.Hit{MessageID: id, Rank: rank, Score: 1 / float64(rank)})
	}
}

var SenderAuthForTest = (*Server).senderAuth
