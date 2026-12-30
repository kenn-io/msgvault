package deletioncmd

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestParseStageDeleteMessageIDs(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		want    []int64
		wantErr string
	}{
		{name: "trims_and_preserves_order", raw: " 123, 456 ,+789 ", want: []int64{123, 456, 789}},
		{name: "empty", raw: "", wantErr: "--ids must not contain empty message IDs"},
		{name: "empty_entry", raw: "123,,456", wantErr: "--ids must not contain empty message IDs"},
		{name: "malformed", raw: "abc", wantErr: `message ID "abc" must be a positive integer`},
		{name: "overflowed", raw: "9223372036854775808", wantErr: `message ID "9223372036854775808" must be a positive integer`},
		{name: "decimal", raw: "0.0", wantErr: `message ID "0.0" must be a positive integer`},
		{name: "zero", raw: "0", wantErr: `message ID "0" must be a positive integer`},
		{name: "negative", raw: "-5", wantErr: `message ID "-5" must be a positive integer`},
		{name: "duplicate", raw: "7,+7", wantErr: "duplicate message ID 7"},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			assert := assert.New(t)
			require := require.New(t)
			got, err := ParseMessageIDs(tt.raw)
			if tt.wantErr != "" {
				require.EqualError(err, tt.wantErr)
				assert.Nil(got)
				return
			}
			require.NoError(err)
			assert.Equal(tt.want, got)
		})
	}
}
