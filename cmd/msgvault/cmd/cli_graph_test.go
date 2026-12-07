package cmd

import (
	"context"
	"errors"
	"io/fs"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.uber.org/fx"
)

// A call type that asks for something nothing provides fails here with
// "missing type", before any command asks for it.
func TestCLIGraphProvidesEveryCallType(t *testing.T) {
	require.NoError(t, fx.ValidateApp(
		fx.NopLogger,
		fx.Supply(fx.Annotate(t.Context(), fx.As(new(context.Context))), (*invocation)(nil), startupCacheBuildIntentNone),
		cliProviders,
		fx.Invoke(func(daemonCall, ingestStore, writableStore, readOnlyStore, initializedStore) {}),
	))
}

// archiveForCallTest creates an archive database and returns the invocation
// that opens it.
func archiveForCallTest(t *testing.T) *invocation {
	t.Helper()
	state := newInvocation()
	state.cfg = lifecycleTestConfig(t.TempDir())
	require.NoError(t, withArchive(t.Context(), state, func(context.Context, writableStore) error { return nil }))
	return state
}

func TestWithArchiveClosesTheDatabaseWhenTheBodyFails(t *testing.T) {
	state := archiveForCallTest(t)
	bodyFailure := errors.New("the command failed")
	var opened *store.Store

	err := withArchive(t.Context(), state, func(ctx context.Context, archive readOnlyStore) error {
		opened = archive.Store
		require.NoError(t, opened.DB().PingContext(ctx), "the body got a closed database")
		return bodyFailure
	})

	require.ErrorIs(t, err, bodyFailure)
	assert.Error(t, opened.DB().PingContext(t.Context()), "the database stayed open after the command")
}

func TestWithArchiveReportsAFailedOpenWithoutRunningTheBody(t *testing.T) {
	state := newInvocation()
	state.cfg = lifecycleTestConfig(t.TempDir())
	ran := false
	body := func(context.Context, initializedStore) error {
		ran = true
		return nil
	}

	plain := withArchive(t.Context(), state, body)
	named := withArchive(t.Context(), state, body, openErrorf("open store: %w"))

	require.ErrorContains(t, plain, "open initialized archive")
	assert.NotContains(t, plain.Error(), "open store")
	require.ErrorContains(t, named, "open store: open initialized archive")
	require.ErrorIs(t, named, fs.ErrNotExist, "the wrapped failure lost its cause")
	assert.False(t, ran, "the body ran without an archive")
}
