package repaircmd

import (
	"io"
	"log/slog"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
)

func BenchmarkRepairMessageFieldsClean(b *testing.B) {
	for _, count := range []int{16, 128} {
		b.Run(strconv.Itoa(count), func(b *testing.B) {
			ctx := b.Context()
			st, err := store.OpenForTest(ctx, filepath.Join(b.TempDir(), "archive.db"))
			require.NoError(b, err)
			b.Cleanup(func() { require.NoError(b, st.CloseForTest()) })
			require.NoError(b, st.InitSchemaContext(ctx))
			src, err := st.GetOrCreateSourceContext(ctx, "gmail", "archive@example.com")
			require.NoError(b, err)
			convID, err := st.EnsureConversation(ctx, src.ID, "thread", "Thread")
			require.NoError(b, err)
			_, err = st.DB().ExecContext(ctx, `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i < ?)
				INSERT INTO messages (id, conversation_id, source_id, source_message_id, message_type, subject)
				SELECT i, ?, ?, 'msg-' || i, 'email', 'clean' FROM n`, count, convID, src.ID)
			require.NoError(b, err)
			_, err = st.DB().ExecContext(ctx, `INSERT INTO message_bodies (message_id, body_text)
				SELECT id, 'clean body' FROM messages`)
			require.NoError(b, err)
			_, err = st.DB().ExecContext(ctx, `INSERT INTO message_raw (message_id, raw_data, raw_format, compression)
				SELECT id, zeroblob(128 * 1024), 'mime', NULL FROM messages`)
			require.NoError(b, err)
			logger := slog.New(slog.DiscardHandler)
			for b.Loop() {
				_, err := repairMessageFields(ctx, st, &repairStats{out: io.Discard}, logger)
				require.NoError(b, err)
			}
		})
	}
}
