package query

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.kenn.io/msgvault/internal/identityindex"
	"go.kenn.io/msgvault/internal/query/parquettest"
)

// A test that reads a dataset its fixture left out must fail, even when its
// filter matches nothing. Otherwise it could pass without checking anything.
func TestFixtureRejectsReadsOfOmittedRelationshipDatasets(t *testing.T) {
	b := parquettest.NewBuilder(t)
	source := b.AddSource("owner@example.test")
	person := b.AddParticipant("alice@example.test", "example.test", "Alice")
	message := b.AddMessage(parquettest.MessageOpt{SourceID: source, SentAt: time.Date(2026, 1, 2, 0, 0, 0, 0, time.UTC)})
	b.AddFrom(message, person, "Alice")
	engine := BuildEngine(b)

	for dataset, column := range map[string]string{
		identityindex.DatasetPeople:                   "canonical_id",
		identityindex.DatasetDomains:                  "domain",
		identityindex.DatasetExploreGroupTotals:       "group_value",
		identityindex.DatasetDomainMembers:            "domain",
		identityindex.DatasetRelationshipDaily:        "canonical_id",
		identityindex.DatasetLogicalContributions:     "canonical_id",
		identityindex.DatasetTemperatureContributions: "canonical_id",
		identityindex.DatasetMeetingGroups:            "message_id",
	} {
		t.Run(dataset, func(t *testing.T) {
			relation := "read_parquet('" + parquettest.EscapePath(engine.analyticsDir) + "/" + dataset + "/data.parquet')"
			// The column must exist, or the reads below would fail for that reason.
			_, err := engine.db.ExecContext(t.Context(), "SELECT "+column+" FROM "+relation+" LIMIT 0")
			require.NoError(t, err, "schema stays readable")
			for _, filter := range []string{"", " WHERE " + column + "::VARCHAR = 'absent'", " WHERE " + column + " = '-99'"} {
				var rows int64
				err = engine.db.QueryRowContext(t.Context(), "SELECT count("+column+") FROM "+relation+filter).Scan(&rows)
				require.Error(t, err, "filter %q", filter)
			}
		})
	}
}
