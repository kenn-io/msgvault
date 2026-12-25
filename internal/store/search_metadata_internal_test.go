package store

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestBoundedMatchSnippetStartsOnWholeCharacter(t *testing.T) {
	t.Parallel()
	got := boundedMatchSnippet(strings.Repeat("a ", 60) + "👨‍👩‍👧\x01match\x02 tail")
	assert.Equal(t, "…👨‍👩‍👧match tail", got)
}
