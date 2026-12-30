package deletioncmd

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRunDeleteStagedExecutionRefreshesAfterPartialRunFailure(t *testing.T) {
	claimErr := errors.New("claim second batch")
	refreshCalls := 0

	err := runExecution(func(markCacheDirty func()) error {
		markCacheDirty()
		return claimErr
	}, func() error {
		refreshCalls++
		return nil
	})

	require.ErrorIs(t, err, claimErr)
	assert.Equal(t, 1, refreshCalls)
}

func TestRunDeleteStagedExecutionSkipsRefreshBeforeExecution(t *testing.T) {
	claimErr := errors.New("claim first batch")
	refreshCalls := 0

	err := runExecution(func(func()) error {
		return claimErr
	}, func() error {
		refreshCalls++
		return nil
	})

	require.ErrorIs(t, err, claimErr)
	assert.Zero(t, refreshCalls)
}
