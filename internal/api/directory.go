package api

import "go.kenn.io/msgvault/internal/api/directory"

func (s *Server) directoryHandler() *directory.Handler {
	return &directory.Handler{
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
