package testutil

import (
	"context"
	"sync"

	"go.kenn.io/kit/embedclient"
)

// KitBackend records requests and returns a configurable vector for each input.
type KitBackend struct {
	Vector         []float32
	VectorForInput func(embedclient.Input, int) []float32
	mu             sync.Mutex
	dims           []int
	inputs         []embedclient.Input
}

func (b *KitBackend) Encode(_ context.Context, dim int, inputs []embedclient.Input) ([][]float32, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.dims = append(b.dims, dim)
	b.inputs = append(b.inputs, inputs...)
	vectors := make([][]float32, len(inputs))
	for i := range vectors {
		vectors[i] = make([]float32, dim)
		if b.VectorForInput != nil {
			copy(vectors[i], b.VectorForInput(inputs[i], dim))
		} else if len(b.Vector) == 0 {
			vectors[i][0] = 1
		} else {
			copy(vectors[i], b.Vector)
		}
	}
	return vectors, nil
}

func (b *KitBackend) Snapshot() ([]int, []embedclient.Input) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]int(nil), b.dims...), append([]embedclient.Input(nil), b.inputs...)
}

func (b *KitBackend) Counts() (text, media int) {
	_, inputs := b.Snapshot()
	for _, input := range inputs {
		if input.MediaType == "" {
			text++
		} else {
			media++
		}
	}
	return text, media
}
