package cmd

import (
	"testing"

	"github.com/stretchr/testify/require"
	"go.uber.org/fx"
)

// A component that asks for a type nothing provides fails here with
// "missing type", before any daemon tries to start with it.
func TestServeGraphProvidesEveryDependency(t *testing.T) {
	var daemon serveDaemon
	require.NoError(t, fx.ValidateApp(
		fx.NopLogger,
		fx.Supply(serveFlags{}, &serveLifetime{}, &serveRun{}),
		serveComponents,
		fx.Populate(&daemon),
	))
}
