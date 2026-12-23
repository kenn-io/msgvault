package store

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestDirectoryDeleteKeysSkipsDuplicateDeletions(t *testing.T) {
	for _, tc := range []struct {
		value string
		want  []string
	}{
		{"", []string{}},
		{"a", []string{""}},
		{"anna", []string{"nna", "ana", "ann"}},
		{"aaa", []string{"aa"}},
		{"abab", []string{"bab", "aab", "abb", "aba"}},
		{"雪雪人", []string{"雪人", "雪雪"}},
	} {
		assert.Equal(t, tc.want, directoryDeleteKeys(tc.value), "value %q", tc.value)
	}
}
