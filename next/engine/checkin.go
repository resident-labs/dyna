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

// Checkins wakes sessions that owe a reply, and looks at the lists of every room.
func (s *Service) Checkins(ctx context.Context) error {
	if err := s.store.WakeOwedReplies(ctx, s.now()); err != nil {
		return err
	}
	return s.store.SendTodoNotices(ctx, s.now(), s.engineEvent)
}
