package store_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/store"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestMigrateSourceIDs(t *testing.T) {
	for _, tc := range []struct {
		name, field, value string
		empty              bool
	}{
		// TestMigrationSourceIDs covers the other filter forms.
		{"saved view", "source_id", " 3 ", false},
		{"empty archive", "account", "unattributed:3", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			var st *store.Store
			if tc.empty {
				// An in-memory archive has one connection for the whole upgrade.
				var err error
				st, err = store.OpenForTest(ctx, ":memory:")
				require.NoError(t, err)
				t.Cleanup(func() { require.NoError(t, st.Close()) })
				require.NoError(t, st.InitSchemaContext(ctx))
			} else {
				st = testutil.NewSQLiteTestStore(t)
			}
			var ddl string
			require.NoError(t, st.DB().QueryRowContext(ctx, "SELECT sql FROM sqlite_master WHERE name = 'sources'").Scan(&ddl))
			exec := func(query string, args ...any) {
				t.Helper()
				_, err := st.DB().ExecContext(ctx, query, args...)
				require.NoError(t, err)
			}
			// These triggers read sources; schema 73 did not have them.
			exec("DELETE FROM applied_migrations WHERE name LIKE 'chat_message_participants_v1:%'")
			for _, trigger := range []string{"sender_insert", "sender_update", "recipient_insert", "recipient_update"} {
				exec("DROP TRIGGER trg_chat_message_participants_" + trigger)
			}
			exec("DROP TABLE sources")
			exec(strings.Replace(ddl, " AUTOINCREMENT", "", 1))
			exec("CREATE INDEX sources_display_test ON sources(display_name)")
			exec("DELETE FROM applied_migrations WHERE name = 'source_ids'")
			exec("UPDATE archive_metadata SET value='73' WHERE key='schema_version'")
			exec("INSERT INTO sources (source_type, identifier) VALUES ('mbox','a'), ('mbox','b'), ('mbox','c')")
			exec("DELETE FROM sources WHERE id = 3")
			if tc.empty {
				exec("DELETE FROM sources")
			} else {
				exec("INSERT INTO source_messaging_route_failures(source_id, failure) VALUES (2, 'network_unverified')")
			}
			exec(`INSERT INTO saved_views(name, canonical_state, schema_version) VALUES
				('future', '{"query":{"text":"invoice"},"layout":"future"}', 2),
				('oversized', '{"filters":[{"field":"source","operator":"in","values":["bad","9223372036854775807"]}]}', 1),
				('work', ?, 1)`, `{"filters":[{"field":"`+tc.field+`","operator":"in","values":["`+tc.value+`"]}]}`)
			require.NoError(t, st.InitSchemaContext(ctx))
			if !tc.empty {
				var identifier string
				require.NoError(t, st.DB().QueryRowContext(ctx, "SELECT identifier FROM sources INDEXED BY sources_display_test WHERE id IN (SELECT source_id FROM source_messaging_route_failures)").Scan(&identifier))
				assert.Equal(t, "b", identifier)
			}
			var violations int
			require.NoError(t, st.DB().QueryRowContext(ctx, "SELECT count(*) FROM pragma_foreign_key_check").Scan(&violations))
			assert.Zero(t, violations)
			next, err := st.GetOrCreateSource("mbox", "d")
			require.NoError(t, err)
			assert.Equal(t, int64(4), next.ID)
		})
	}
}
