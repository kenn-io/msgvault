package loops_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/loops"
)

func TestCommitmentIDFormattingAndParsing(t *testing.T) {
	t.Parallel()
	assert.Equal(t, "c42", loops.FormatCommitmentID(42))

	id, err := loops.ParseCommitmentID("c42")
	require.NoError(t, err)
	assert.Equal(t, int64(42), id)

	for _, bad := range []string{"", "42", "c", "c0", "c-1", "c01", "c+1", "C12", "c12a"} {
		_, err := loops.ParseCommitmentID(bad)
		assert.ErrorIs(t, err, loops.ErrInvalidCommitmentID, "input %q", bad)
	}
}
