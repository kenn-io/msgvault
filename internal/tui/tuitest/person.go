package tuitest

import (
	"fmt"
	"time"

	"go.kenn.io/msgvault/internal/query"
)

func Person(id int64, label string) query.PersonSummary {
	return query.PersonSummary{
		ID:           id,
		DisplayLabel: label,
		Identifiers: []query.PersonIdentifier{{
			Type: "email", Value: fmt.Sprintf("person-%d@example.test", id),
			DisplayValue: fmt.Sprintf("person-%d@example.test", id), ParticipantID: id,
		}},
		ActivityCount: id * 10,
		FileCount:     id,
		FirstAt:       time.Date(2026, 1, 2, 3, 4, 0, 0, time.UTC),
		LastAt:        time.Date(2026, 8, int(id), 12, 30, 0, 0, time.UTC),
		CacheRevision: "cache-1",
	}
}
