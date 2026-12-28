package api

import (
	"context"
	"time"
)

const (
	messageCodeCheckInterval  = 5 * time.Second
	messageCodeCheckBatchSize = 500
)

// StartMessageCodeChecks checks messages for sign-in codes until Shutdown, which
// searches by agents without verification.read depend on. The msgvault daemon
// has a scheduled job for this instead. Without agent access it does nothing.
func (s *Server) StartMessageCodeChecks() {
	st, ok := s.store.(interface {
		CheckMessageCodesContext(ctx context.Context, limit int) (checked int, more bool, err error)
	})
	if !ok || s.agentGrants == nil {
		return
	}
	s.importMu.Lock()
	defer s.importMu.Unlock()
	if s.importsClosed {
		return
	}
	s.importWG.Go(func() {
		ticker := time.NewTicker(messageCodeCheckInterval)
		defer ticker.Stop()
		failing := false
		for {
			more := false
			if done, ok := s.beginBackgroundOperationGateWork(s.importContext, "sign-in code checks"); ok {
				var err error
				_, more, err = st.CheckMessageCodesContext(s.importContext, messageCodeCheckBatchSize)
				done()
				if err != nil && !failing && s.importContext.Err() == nil {
					s.logger.Warn("checking messages for sign-in codes", "error", err)
				}
				failing = err != nil
			}
			if more && s.importContext.Err() == nil {
				continue
			}
			select {
			case <-ticker.C:
			case <-s.importContext.Done():
				return
			}
		}
	})
}
