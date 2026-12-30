package personnetwork

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestPersonNetworkIDValuesCTECastsEveryParameterOnlyIDRowAsBigint(t *testing.T) {
	tests := []struct {
		name    string
		cteName string
		want    string
	}{
		{
			name:    "person frontier",
			cteName: "frontier_people",
			want:    "frontier_people(id) AS (VALUES (CAST(? AS BIGINT)), (CAST(? AS BIGINT)))",
		},
		{
			name:    "organization frontier",
			cteName: "frontier_organizations",
			want:    "frontier_organizations(id) AS (VALUES (CAST(? AS BIGINT)), (CAST(? AS BIGINT)))",
		},
		{
			name:    "seen relationship edges",
			cteName: "admitted_relationships",
			want:    "admitted_relationships(id) AS (VALUES (CAST(? AS BIGINT)), (CAST(? AS BIGINT)))",
		},
		{
			name:    "seen employment edges",
			cteName: "admitted_employments",
			want:    "admitted_employments(id) AS (VALUES (CAST(? AS BIGINT)), (CAST(? AS BIGINT)))",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			query, args := personNetworkIDValuesCTE(test.cteName, []int64{9, 3})

			assert.Equal(t, test.want, query)
			assert.Equal(t, []any{int64(3), int64(9)}, args)
		})
	}
}
