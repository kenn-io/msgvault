package contract

import (
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestConfirmationChallengesRejectChangedDisclosureAndExpiry(t *testing.T) {
	cases := []struct {
		name, message string
		expired       bool
	}{
		{"changed disclosure", "Sync source 2", false},
		{"expired", "Sync source 1", true},
	}
	for _, tt := range cases {
		t.Run(tt.name, func(t *testing.T) {
			requirements := require.New(t)
			assertions := assert.New(t)
			manager := NewConfirmationChallenges()
			now := time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC)
			manager.now = func() time.Time { return now }
			state, err := manager.Issue(nil, "client-a", "sync_source", map[string]any{"source_id": float64(1)}, "Sync source 1")
			requirements.NoError(err)
			if tt.expired {
				now = now.Add(confirmationChallengeTTL)
			}
			assertions.False(manager.Consume(state, nil, "client-a", "sync_source", map[string]any{"source_id": float64(1)}, tt.message))
			assertions.False(manager.Consume(state, nil, "client-a", "sync_source", map[string]any{"source_id": float64(1)}, "Sync source 1"))
		})
	}
}

func TestConfirmationChallengesBoundAndPurge(t *testing.T) {
	requirements := require.New(t)
	assertions := assert.New(t)
	manager := NewConfirmationChallenges()
	now := time.Date(2026, 9, 30, 0, 0, 0, 0, time.UTC)
	manager.now = func() time.Time { return now }
	for range maxPendingConfirmations {
		_, err := manager.Issue(nil, "client-a", "sync_source", nil, "Sync")
		requirements.NoError(err)
	}
	_, err := manager.Issue(nil, "client-a", "sync_source", nil, "Sync")
	requirements.Error(err)
	now = now.Add(confirmationChallengeTTL)
	_, err = manager.Issue(nil, "client-a", "sync_source", nil, "Sync")
	requirements.NoError(err)
	assertions.Len(manager.pending, 1)
}
