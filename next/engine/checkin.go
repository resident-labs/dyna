package engine

import "context"

// FailureNotices tells ancestors of sessions that just failed, and closes votes whose time is up.
func (s *Service) FailureNotices(ctx context.Context) error {
	if err := s.store.CloseVotes(ctx, s.now()); err != nil {
		return err
	}
	if err := s.AdmissionNotices(ctx); err != nil {
		return err
	}
	return s.store.SendFailureNotices(ctx, s.now(), s.engineEvent)
}

// Checkins runs one check-in pass. Each report wakes its reader, so the pass decides who pays for a model turn.
func (s *Service) Checkins(ctx context.Context) error {
	if err := s.store.WakeOwedReplies(ctx, s.now()); err != nil {
		return err
	}
	return s.store.SendCheckins(ctx, s.now(), s.engineEvent)
}
