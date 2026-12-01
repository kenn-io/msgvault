package cmd

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/mailkind"
	"go.kenn.io/msgvault/internal/mailkindworker"
	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/search"
	"go.kenn.io/msgvault/internal/testutil"
)

func TestMailKindLabelsRefreshAnalyticsCache(t *testing.T) {
	testutil.SkipIfPostgres(t, "analytics cache uses a SQLite snapshot")
	for _, outcome := range []string{"success", "provider failure", "cancel", "cancel after commit", "refresh failure"} {
		t.Run(outcome, func(t *testing.T) {
			root := t.TempDir()
			dbPath := filepath.Join(root, "archive.db")
			analyticsDir := filepath.Join(root, "analytics")
			st := testutil.NewSQLiteTestStoreAt(t, dbPath)
			_, first, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "fixture@example.test", "first", "Purchase A", "Your purchase is paid.")
			require.NoError(t, err)
			_, second, err := testutil.CreateIndexedSourceMessage(t.Context(), st, "fixture@example.test", "second", "Purchase B", "Another purchase is paid.")
			require.NoError(t, err)
			_, err = st.DB().ExecContext(t.Context(), `UPDATE messages SET sent_at = ?`, time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC))
			require.NoError(t, err)
			cfg := mailkind.Config{Enabled: true, CredentialEnv: "MSGVAULT_MAIL_KIND_CACHE_TEST_KEY", RetentionDeclaration: "synthetic policy"}
			cfg.ApplyDefaults()
			t.Setenv(cfg.CredentialEnv, "synthetic-key")
			disclosure, err := cfg.Disclosure()
			require.NoError(t, err)
			_, _, err = st.GrantMailKindConsentContext(t.Context(), disclosure, "fixture", nil)
			require.NoError(t, err)
			_, err = buildCache(t.Context(), dbPath, analyticsDir, true)
			require.NoError(t, err)
			cachedIDs := func(text string) []int64 {
				engine, err := query.NewDuckDBEngine(t.Context(), analyticsDir, "", nil)
				require.NoError(t, err)
				defer func() { require.NoError(t, engine.Close()) }()
				rows, err := engine.SearchFast(t.Context(), search.Parse(text), query.MessageFilter{}, 100, 0)
				require.NoError(t, err)
				ids := make([]int64, 0, len(rows))
				for _, row := range rows {
					ids = append(ids, row.ID)
				}
				if text != "" {
					aggregates, err := engine.Aggregate(t.Context(), query.ViewLabels, query.DefaultAggregateOptions())
					require.NoError(t, err)
					var count int64
					for _, row := range aggregates {
						if row.Key == "mv:kind/receipt" {
							count = row.Count
						}
					}
					assert.Equal(t, int64(len(ids)), count, "label analytics and cached search must agree")
				}
				return ids
			}
			require.ElementsMatch(t, []int64{first, second}, cachedIDs(""), "both fixture messages must be cache eligible")
			require.Empty(t, cachedIDs("label:mv:kind/receipt"))
			refreshes := 0
			adapter := &storeAPIAdapter{store: st, draftCacheRefresh: func(ctx context.Context, _ string) error {
				refreshes++
				require.NoError(t, ctx.Err(), "durable label refresh must survive client cancellation")
				if outcome == "refresh failure" {
					return errors.New("synthetic cache unavailable")
				}
				// Use the existing snapshot/build owner, with no live archive or subprocess.
				snapshot := filepath.Join(t.TempDir(), "cache.db")
				if err := st.BackupDatabaseContext(t.Context(), snapshot); err != nil {
					return err
				}
				_, err := buildCache(t.Context(), snapshot, analyticsDir, true)
				return err
			}}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			requests := 0
			provider := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				_, _ = io.Copy(io.Discard, r.Body)
				requests++
				if requests == 2 {
					if outcome == "provider failure" {
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if outcome == "cancel" {
						cancel()
						return
					}
				}
				_, _ = w.Write([]byte(`{"model":"jev-1.13.0","answers":{"transactional":{"type":"noul","noul":0.95},"kind":{"type":"choice","choice":"receipt","confidence":0.2,"probabilities":{"order":0,"shipment":0,"receipt":0.9,"invoice":0.1,"flight":0,"lodging":0,"reservation":0,"event_ticket":0,"subscription":0,"other":0}}}}`))
			}))
			defer provider.Close()
			worker := mailkindworker.Worker{Store: adapter, Config: cfg, Endpoint: provider.URL}
			if outcome == "cancel after commit" {
				worker.BeginMutation = func(context.Context) (func(), error) { return cancel, nil }
			}
			counts, err := worker.Run(ctx, 2, nil)
			want := []int64{first, second}
			if outcome == "provider failure" || outcome == "cancel" || outcome == "cancel after commit" {
				require.Error(t, err)
				want = []int64{first}
			} else {
				require.NoError(t, err)
			}
			assert.Equal(t, len(want), counts.Labeled)
			live, _, err := st.SearchMessagesQueryContext(t.Context(), search.Parse("label:mv:kind/receipt"), 0, 100)
			require.NoError(t, err)
			assert.Len(t, live, len(want), "later failure must preserve the durable labeled prefix")
			assert.Equal(t, len(want), refreshes, "each durable changed label requests the existing refresh owner")
			if outcome == "refresh failure" {
				assert.Empty(t, cachedIDs("label:mv:kind/receipt"), "cache failure must not roll back durable labels or turn success into retry")
			} else {
				assert.ElementsMatch(t, want, cachedIDs("label:mv:kind/receipt"))
			}
		})
	}
}
