package store

import (
	"encoding/json/v2"
	"fmt"
	"math"
	"os"
	"strconv"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestSnowflakeIntervalQueryPlansUseSnowflakeIndex(t *testing.T) {
	req := require.New(t)
	check := assert.New(t)

	var st *Store
	if IsPostgresURL(os.Getenv("MSGVAULT_TEST_DB")) {
		st = newPGStoreInternal(t)
	} else {
		st = openTestStore(t)
	}
	ctx := t.Context()

	source, err := st.GetOrCreateSourceContext(ctx, "discord", "plan-guild")
	req.NoError(err)
	otherSource, err := st.GetOrCreateSourceContext(ctx, "discord", "plan-guild-other")
	req.NoError(err)

	conversations := make([]int64, 5)
	for i := range conversations {
		convID, err := st.EnsureConversationWithTypeContext(ctx, source.ID, fmt.Sprintf("chan-%d", i), "channel", fmt.Sprintf("chan-%d", i))
		req.NoError(err)
		conversations[i] = convID
	}
	otherConv, err := st.EnsureConversationWithTypeContext(ctx, otherSource.ID, "chan-0", "channel", "chan-0")
	req.NoError(err)

	// Seed enough rows across multiple conversations and sources so the
	// planner must choose the snowflake index over a conversation scan + sort.
	req.NoError(st.withTxContext(ctx, func(tx *loggedTx) error {
		for i := range 500 {
			convID := conversations[i%len(conversations)]
			id := strconv.FormatInt(1000000000000000000+int64(i), 10)
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO messages (source_id, conversation_id, source_message_id, message_type)
				VALUES (?, ?, ?, 'discord')
			`, source.ID, convID, id); err != nil {
				return err
			}
		}
		for i := range 50 {
			id := strconv.FormatUint(10000000000000000000+uint64(i), 10)
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO messages (source_id, conversation_id, source_message_id, message_type)
				VALUES (?, ?, ?, 'discord')
			`, source.ID, conversations[0], id); err != nil {
				return err
			}
		}
		for i := range 50 {
			id := strconv.FormatInt(1000000000000000000+int64(i), 10)
			if _, err := tx.ExecContext(ctx, `
				INSERT INTO messages (source_id, conversation_id, source_message_id, message_type)
				VALUES (?, ?, ?, 'discord')
			`, otherSource.ID, otherConv, id); err != nil {
				return err
			}
		}
		return nil
	}))
	_, err = st.DB().ExecContext(ctx, `ANALYZE messages`)
	req.NoError(err)

	cases := []struct {
		name           string
		lower, upper   string
		upperInclusive bool
		descending     bool
		limit          int
	}{
		{
			name:           "same-length-desc-page",
			lower:          "1000000000000000000",
			upper:          "1000000000000000400",
			upperInclusive: false,
			descending:     true,
			limit:          100,
		},
		{
			name:           "same-length-desc-max",
			lower:          "1000000000000000000",
			upper:          "1000000000000000499",
			upperInclusive: true,
			descending:     true,
			limit:          1,
		},
		{
			name:           "cross-length-desc-max",
			lower:          "1000000000000000000",
			upper:          strconv.FormatUint(math.MaxUint64, 10),
			upperInclusive: true,
			descending:     true,
			limit:          1,
		},
		{
			name:           "cross-length-asc-interval",
			lower:          "1000000000000000000",
			upper:          strconv.FormatUint(math.MaxUint64, 10),
			upperInclusive: true,
			descending:     false,
			limit:          0,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require := require.New(t)
			assert := assert.New(t)
			query, args := buildSnowflakeIntervalQuery(
				source.ID, conversations[0],
				tc.lower, tc.upper, tc.upperInclusive, tc.descending, tc.limit,
			)
			if st.IsPostgreSQL() {
				// On small test tables (or when concurrent test databases hold an
				// older xmin that blocks visibility-map freezing), PostgreSQL's cost
				// model can prefer a bitmap heap scan + sort over an ordered index
				// scan. Penalizing those fallbacks inside a rolled-back transaction
				// proves idx_messages_source_conversation_snowflake structurally
				// satisfies both the range predicate and ORDER BY without a Sort.
				conn, err := st.DB().Conn(ctx)
				require.NoError(err)
				defer func() { _ = conn.Close() }()
				tx, err := conn.BeginTx(ctx, nil)
				require.NoError(err)
				defer func() { _ = tx.Rollback() }()
				for _, setting := range []string{"enable_seqscan", "enable_bitmapscan", "enable_sort"} {
					_, err := tx.ExecContext(ctx, "SET LOCAL "+setting+" = off")
					require.NoError(err)
				}

				var rawPlan string
				require.NoError(tx.QueryRowContext(ctx,
					`EXPLAIN (FORMAT JSON) `+st.Rebind(query), args...,
				).Scan(&rawPlan))
				var plan []map[string]any
				require.NoError(json.Unmarshal([]byte(rawPlan), &plan))
				require.NotEmpty(plan)
				root, ok := plan[0]["Plan"].(map[string]any)
				require.True(ok)

				usedSnowflakeIndex := false
				hasRangeIndexCond := false
				var inspect func(map[string]any)
				inspect = func(node map[string]any) {
					kind, _ := node["Node Type"].(string)
					disabled, _ := node["Disabled"].(bool)
					assert.False(disabled, rawPlan)
					assert.NotEqual("Sort", kind, rawPlan)
					assert.NotEqual("Seq Scan", kind, rawPlan)
					assert.NotEqual("Bitmap Heap Scan", kind, rawPlan)
					if idxName, _ := node["Index Name"].(string); idxName == "idx_messages_source_conversation_snowflake" {
						usedSnowflakeIndex = true
						cond, _ := node["Index Cond"].(string)
						if strings.Contains(cond, "source_message_id") {
							hasRangeIndexCond = true
						}
					}
					if children, ok := node["Plans"].([]any); ok {
						for _, child := range children {
							childPlan, ok := child.(map[string]any)
							require.True(ok)
							inspect(childPlan)
						}
					}
				}
				inspect(root)
				assert.True(usedSnowflakeIndex, "expected idx_messages_source_conversation_snowflake in plan: %s", rawPlan)
				assert.True(hasRangeIndexCond, "expected range predicate in Index Cond: %s", rawPlan)
			} else {
				rows, err := st.DB().QueryContext(ctx, `EXPLAIN QUERY PLAN `+query, args...)
				require.NoError(err)
				defer func() { require.NoError(rows.Close()) }()
				usedCoveringIndex := false
				for rows.Next() {
					var id, parent, unused int
					var detail string
					require.NoError(rows.Scan(&id, &parent, &unused, &detail))
					assert.NotContains(detail, "TEMP B-TREE", detail)
					assert.NotContains(detail, "SCAN ", detail)
					if strings.Contains(detail, "COVERING INDEX idx_messages_source_conversation_snowflake") {
						usedCoveringIndex = true
					}
				}
				require.NoError(rows.Err())
				assert.True(usedCoveringIndex, "expected COVERING INDEX idx_messages_source_conversation_snowflake")
			}
		})
	}

	// Verify upgrade path recreates the index when missing.
	_, err = st.DB().ExecContext(ctx, `DROP INDEX idx_messages_source_conversation_snowflake`)
	req.NoError(err)
	req.NoError(st.InitSchemaContext(ctx))
	var indexCount int
	if st.IsPostgreSQL() {
		req.NoError(st.DB().QueryRowContext(ctx,
			`SELECT count(*) FROM pg_indexes WHERE schemaname = current_schema() AND indexname = 'idx_messages_source_conversation_snowflake'`,
		).Scan(&indexCount))
	} else {
		req.NoError(st.DB().QueryRowContext(ctx,
			`SELECT count(*) FROM sqlite_master WHERE type = 'index' AND name = 'idx_messages_source_conversation_snowflake'`,
		).Scan(&indexCount))
	}
	check.Equal(1, indexCount)
}
