package deletioncmd

import (
	"bytes"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfirmDestructive_YesNo_YesAccepted(t *testing.T) {
	var out bytes.Buffer
	ok, err := ConfirmPurge(strings.NewReader("y\n"), &out)
	require.NoError(t, err)
	assert.True(t, ok, "want true on 'y' under YesNo mode")
}

func TestConfirmDestructive_YesNo_NoRejected(t *testing.T) {
	var out bytes.Buffer
	ok, err := ConfirmPurge(strings.NewReader("n\n"), &out)
	require.NoError(t, err)
	assert.False(t, ok, "want false on 'n'")
}

func TestConfirmDestructive_YesNo_StdinClosed(t *testing.T) {
	var out bytes.Buffer
	ok, err := ConfirmPurge(strings.NewReader(""), &out)
	require.NoError(t, err, "want nil (cancel-on-EOF) on closed stdin")
	assert.False(t, ok, "want false on closed stdin")
}
