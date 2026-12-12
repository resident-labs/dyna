package engine

import (
	"context"
	"errors"
	"fmt"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

// retireWorkflowsV1 stops what is left of workflows v1, which nothing can start since v2 replaced it: it disables each v1
// workflow subscription and stops each running v1 run, closing its crew session, whose transcript agents can still read. Each tells
// the room's root what to do instead. It runs with every subscription pass and finds nothing after the first. Removed with v1
// in PR 7.
func (s *Service) retireWorkflowsV1(ctx context.Context) error {
	var failures []error
	subs, err := s.store.EnabledWorkflowSubscriptionsV1(ctx)
	if err != nil {
		return err
	}
	for _, id := range subs {
		sub, err := s.store.SubscriptionByID(ctx, id)
		if err == nil {
			err = s.store.SetSubscriptionEnabled(ctx, id, false)
		}
		if err == nil {
			err = s.noticeRoot(ctx, sub.Room, fmt.Sprintf("Workflow subscription %s (service %s) is disabled: workflows v1 was removed. Events from now until an --inbox subscription replaces it are not kept; send any you need with dyna workflow send. To handle them with v2, give the script meta.inbox and pipeline(inbox(), …), start it once with dyna workflow run, then remove %s and add the subscription again with --inbox NAME (skill dyna-workflows).", id, serviceName(sub), id))
		}
		failures = append(failures, err)
	}
	runs, err := s.store.RunningWorkflowsV1(ctx)
	if err != nil {
		return errors.Join(append(failures, err)...)
	}
	for _, run := range runs {
		session, err := s.store.Session(ctx, run.Session)
		switch {
		case err == nil && !session.Closing:
			if _, problem := s.closeSession(ctx, session, false, false); problem != nil {
				err = errors.New(problem.Message)
			}
		case err == nil || errors.Is(err, store.ErrNotFound):
			err = s.stopWorkflows(ctx, []contract.SessionID{run.Session})
		}
		if err == nil {
			err = s.noticeRoot(ctx, run.Room, fmt.Sprintf("Workflow run %s (%s) was stopped: workflows v1 was removed. Its crew session %s is closed; agents can read its transcript with the transcript tool. Run the script again with v2 (skill dyna-workflows).", run.Name, run.ID, run.Session))
		}
		failures = append(failures, err)
	}
	return errors.Join(failures...)
}

// noticeRoot tells a room's root something the engine did.
func (s *Service) noticeRoot(ctx context.Context, room contract.RoomID, text string) error {
	tree, err := s.store.RoomTree(ctx, room)
	if err != nil {
		return err
	}
	notice, err := s.event(room, engineSender, contract.NoticePosted{Text: text})
	if err != nil {
		return err
	}
	return s.store.NoticeSession(ctx, tree.Root(), notice)
}
