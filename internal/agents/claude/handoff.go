package claude

// UserPromptSubmit is session-scoped. Consume the note once, before a
// steer or an autonomous follow-up can use the same process.
func (s *liveSession) promptContext(sessionID string) string {
	s.mu.Lock()
	if sessionID != s.id || s.io == nil || s.handoff == nil || !s.promptSent {
		s.mu.Unlock()
		return ""
	}
	h := s.handoff
	s.handoff = nil
	s.mu.Unlock()
	h.Observe("UserPromptSubmit", "provided")
	return h.Take(false)
}
