package store

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

// Each form can be the last trace of a removed account, whose ID a new account
// must not take over.
func TestMigrationSourceIDs(t *testing.T) {
	for _, tc := range []struct{ field, value string }{
		{"source_id", " 3 "},
		{"conversation_scope", " source:3 "},
		{"account", VirtualIdentityKey(3, "work@example.com")},
		{"account", "unattributed:3"},
	} {
		filter := SavedViewFilter{Field: tc.field, Operator: "in", Values: []string{tc.value}}
		assert.Equal(t, []int64{3}, migrationSourceIDs(filter), "%s=%q", tc.field, tc.value)
	}
}
