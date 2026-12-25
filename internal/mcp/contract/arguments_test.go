package contract

import (
	"math"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestLimitArgClamping(t *testing.T) {
	tests := []struct {
		name string
		val  float64
		want int
	}{
		{"negative clamped to 0", -5, 0},
		{"zero stays zero", 0, 0},
		{"normal value", 50, 50},
		{"above max clamped", 5000, MaxLimit},
		{"huge float clamped", 1e18, MaxLimit},
		{"NaN clamped to 0", math.NaN(), 0},
		{"Inf clamped", math.Inf(1), MaxLimit},
		{"negative Inf clamped to 0", math.Inf(-1), 0},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := LimitArg(map[string]any{"x": tt.val}, "x", 20)
			assert.Equal(t, tt.want, got, "LimitArg(%v)", tt.val)
		})
	}
}
