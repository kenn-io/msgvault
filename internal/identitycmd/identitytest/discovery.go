// Package identitytest supplies discovery results shared by command and daemon routing tests.
package identitytest

import (
	"time"

	"go.kenn.io/msgvault/internal/identityops"
	"go.kenn.io/msgvault/internal/store"
)

// DiscoverResult includes confirmed, strong, weak and rejected evidence.
func DiscoverResult() identityops.DiscoverResult {
	return identityops.DiscoverResult{
		Account:         "primary@example.test",
		SourceID:        14,
		SourceType:      "imap",
		ScannedMessages: 5,
		Candidates: []identityops.Candidate{
			{
				Identifier:           "known@example.test",
				NormalizedIdentifier: "known@example.test",
				Classification:       "confirmed",
				AlreadyConfirmed:     true,
				Signals:              []string{"is_from_me", "manual"},
				ProviderStates:       []string{"deleted", "enabled"},
				SentMessageCount:     2,
				ReceivedMessageCount: 1,
				FirstSeenAt:          time.Date(2026, 7, 1, 1, 2, 3, 0, time.UTC),
				LastSeenAt:           time.Date(2026, 7, 2, 4, 5, 6, 0, time.UTC),
			},
			{
				Identifier:           "strong@example.test",
				NormalizedIdentifier: "strong@example.test",
				Classification:       "strong",
				Signals:              []string{"sent-folder"},
				ProviderStates:       []string{"enabled"},
				SentMessageCount:     1,
				FirstSeenAt:          time.Date(2026, 7, 3, 1, 2, 3, 0, time.UTC),
				LastSeenAt:           time.Date(2026, 7, 3, 1, 2, 3, 0, time.UTC),
			},
			{
				Identifier:           "weak@example.test",
				NormalizedIdentifier: "weak@example.test",
				Classification:       "weak",
				Signals:              []string{},
				ProviderStates:       []string{"pending"},
				ReceivedMessageCount: 2,
				FirstSeenAt:          time.Date(2026, 7, 4, 1, 2, 3, 0, time.UTC),
				LastSeenAt:           time.Date(2026, 7, 5, 1, 2, 3, 0, time.UTC),
			},
		},
		Rejected: []identityops.RejectedCandidate{{Identifier: "*@example.test", Reason: "wildcard address"}},
		Applied: []store.IdentityConfirmationOutcome{{
			Identifier: "strong@example.test", Added: true, Signals: []string{"sent-folder"},
		}},
	}
}
