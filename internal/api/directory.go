package api

import (
	"go.kenn.io/msgvault/internal/api/directory"
	"go.kenn.io/msgvault/internal/loops"
)

func (s *Server) directoryHandler() *directory.Handler {
	// Cards require the same meeting capabilities as the meeting endpoints.
	meetings, _ := s.store.(MeetingStore)
	return &directory.Handler{
		MeetingActions: meetings,
		LoopEvidence: func(st loops.Store) loops.Store {
			return &gatedLoopEvidence{Store: st, gate: s.operationGate}
		},
		ClockNow:             s.clockNow,
		Store:                s.store,
		Agenda:               s.personAgendaOperations,
		BriefGenerator:       s.personBriefGeneratorFunc,
		SenderAuth:           s.senderAuth,
		Config:               s.cfg,
		Logger:               s.logger,
		RefreshIdentityCache: s.refreshIdentityCacheState,
		FillSenderCeiling:    s.fillPersonSenderCeiling,
	}
}
