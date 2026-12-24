package analytics

import (
	_ "time/tzdata" // Calendar tests load named time zones on Windows and in trimmed builds.

	"github.com/stretchr/testify/require"

	"go.kenn.io/msgvault/internal/query/parquettest"
)

func buildEngine(b *parquettest.Builder) *Engine {
	b.T.Helper()
	dir, cleanup := b.Build()
	b.T.Cleanup(cleanup)
	engine, err := Open(b.T.Context(), dir, "", nil)
	require.NoError(b.T, err, "NewDuckDBEngine")
	b.T.Cleanup(func() { _ = engine.Close() })
	return engine
}
