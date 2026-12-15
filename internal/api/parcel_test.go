package api

import (
	"github.com/stretchr/testify/assert"
	"testing"
)

func TestParcelSyncCLIAllowed(t *testing.T) {
	assert.True(t, cliRunCommandAllowed([]string{"source", "parcel", "sync"}))
	assert.False(t, cliRunCommandAllowed([]string{"source", "parcel", "other"}))
}
