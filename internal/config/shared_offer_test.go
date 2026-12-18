package config_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/config"
)

func TestSharedOfferReader(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	read := config.SharedOfferReader(path)
	_, err := read()
	require.Error(t, err)
	require.NoError(t, os.WriteFile(path, []byte("[people.sweep.shared]\nlabel='first'\n"), 0o600))
	offer, err := read()
	require.NoError(t, err)
	assert.Equal(t, "first", offer.Label)
	require.NoError(t, os.WriteFile(path, []byte("[people.sweep.shared]\nlabel='second'\n"), 0o600))
	offer, err = read()
	require.NoError(t, err)
	assert.Equal(t, "second", offer.Label)
	require.NoError(t, os.WriteFile(path, []byte("[invalid"), 0o600))
	_, err = read()
	require.Error(t, err)
}
