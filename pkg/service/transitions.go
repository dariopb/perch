package service

// unlockAndEmit drains transitions while holding the commit lock, then emits
// them after releasing it. The caller must hold s.mu.
func (s *Service) unlockAndEmit() {
	records := s.pendingTransitions
	s.pendingTransitions = nil
	s.mu.Unlock()
	s.emitTransitions(records)
}
