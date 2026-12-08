package store

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

func BenchmarkDiscordSkippedRows(b *testing.B) {
	for _, count := range []int{500, 5000} {
		b.Run(fmt.Sprintf("%d", count), func(b *testing.B) {
			s, err := OpenForTest(b.Context(), filepath.Join(b.TempDir(), "skips.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, s.Close()) })
			require.NoError(b, s.InitSchema())
			source, err := s.GetOrCreateSourceContext(b.Context(), "discord_package", "synthetic")
			require.NoError(b, err)
			run, err := s.StartSyncContext(b.Context(), source.ID, "import-discord-package")
			require.NoError(b, err)
			_, err = s.db.ExecContext(b.Context(), `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i + 1 FROM n WHERE i < ?)
 INSERT INTO sync_run_items (sync_run_id, source_message_id, phase, status, error_kind, error_message)
 SELECT ?, '', 'messages.json', 'skipped', 'missing_id', 'record ' || i FROM n`, count, run)
			require.NoError(b, err)
			b.ResetTimer()
			for b.Loop() {
				_, err := s.SummarizeUnresolved(b.Context(), source.ID)
				require.NoError(b, err)
			}
		})
	}
}
