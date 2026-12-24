package mcp

import (
	"encoding/json/jsontext"
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestAttributeValidationValueReadsNumbers(t *testing.T) {
	for _, tc := range []struct {
		literal string
		want    any
	}{
		{"7", 7.0},
		{"0", 0.0},
		{"0.00e-5", 0.0},
		// Not a whole number, and too small to be told apart from zero.
		{"1e-999999", math.SmallestNonzeroFloat64},
		{"-1e-999999", -math.SmallestNonzeroFloat64},
		{"1e999999", math.MaxFloat64},
		{"3.0000000000000000001", math.Nextafter(3, 4)},
		{strings.Repeat("1", 1001), strings.Repeat("1", 1001)},
	} {
		t.Run(tc.literal[:min(len(tc.literal), 24)], func(t *testing.T) {
			assert.Equal(t, tc.want, attributeValidationValue(jsontext.Value(tc.literal)))
		})
	}
}
