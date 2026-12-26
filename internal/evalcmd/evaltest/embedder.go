//go:build sqlite_vec

// Package evaltest supplies archives and query embeddings for evaluation tests.
package evaltest

import "context"

// Embedder returns a fixed query vector; the fake backend never looks at
// it, but the engine insists on embedding before it will search.
type Embedder struct{}

func (Embedder) EmbedQuery(context.Context, string) ([]float32, error) {
	return []float32{1, 0, 0, 0}, nil
}
