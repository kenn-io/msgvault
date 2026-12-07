package api

import (
	"context"

	"go.kenn.io/msgvault/internal/query"
	"go.kenn.io/msgvault/internal/sourcescope"
	"go.kenn.io/msgvault/internal/store"
)

type senderCeilingStore interface {
	SenderClassCeilingsContext(ctx context.Context, participantIDs, personIDs, allowedSourceIDs []int64) (store.SenderClassCeilings, error)
}

// readSenderCeilings returns no ceilings when the lookup is unavailable, so
// callers omit the fields rather than report an unrelated mailbox.
func (s *Server) readSenderCeilings(ctx context.Context, participants, persons []int64) store.SenderClassCeilings {
	reader, ok := s.store.(senderCeilingStore)
	if !ok {
		return store.SenderClassCeilings{}
	}
	result, err := reader.SenderClassCeilingsContext(ctx, participants, persons, sourcescope.IDs(ctx))
	if err != nil {
		s.logger.Warn("sender ceiling evidence unavailable", "error", err)
		return store.SenderClassCeilings{}
	}
	return result
}

func (s *Server) fillParticipantSenderCeiling(ctx context.Context, person *query.PersonSummary, requestedID int64) {
	if person != nil {
		person.SenderCeilingReadout = store.SenderCeiling(s.readSenderCeilings(ctx, []int64{requestedID}, nil).Participants[requestedID])
	}
}

func (s *Server) fillPersonSenderCeiling(ctx context.Context, person *store.Person) {
	if person != nil {
		person.SenderCeilingReadout = store.SenderCeiling(s.readSenderCeilings(ctx, nil, []int64{person.ID}).Persons[person.ID])
	}
}

// fillDirectorySenderCeilings isolates each person's lookup budget.
func (s *Server) fillDirectorySenderCeilings(ctx context.Context, people []store.DirectoryPersonSummary) {
	for i := range people {
		id := people[i].ID
		people[i].SenderCeilingReadout = store.SenderCeiling(s.readSenderCeilings(ctx, nil, []int64{id}).Persons[id])
	}
}
