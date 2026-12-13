package engine

import (
	"context"

	"github.com/resident-labs/dyna/contract"
	"github.com/resident-labs/dyna/engine/store"
)

// ownerInput gives the owner session an input from one of its in-box agents or runs: a post from the session to its own DM that
// is delivered to the session itself, waking it. The turn it starts answers the session's parent, as any notice about work it
// holds does. via names where it comes from. The box uploaded the files.
func (s *Service) ownerInput(ctx context.Context, owner store.Session, via contract.WorkflowVia, attempt contract.AgentID, req contract.PostRequest) *contract.Error {
	// A closing owner hears nothing: no turn of its will read it.
	if owner.Closing {
		return nil
	}
	data, files, index, err := s.preparePostData(ctx, owner.Room, req.Data, req.Attachments)
	if err != nil {
		return invalid(err.Error())
	}
	from := contract.Principal{Kind: contract.PrincipalSession, Session: owner.ID}
	home := contract.Conversation{Kind: contract.ConversationDM, Session: owner.ID}
	event, err := s.event(owner.Room, from, contract.PostCreated{Text: req.Text, Data: data, DataAttachment: index, Attachments: files, Home: home, Via: &via, ClientID: req.ClientID})
	if err != nil {
		return failure(err)
	}
	reply, err := store.NoticeReply(ctx, s.store.Read(), owner.ID)
	if err != nil {
		return failure(err)
	}
	if err := s.store.PostWorkflowInput(ctx, event, contract.Delivery{To: from, Surface: contract.SurfaceDM, Reply: reply, Wake: true}, attempt); err != nil {
		return failure(err)
	}
	return nil
}
